"use strict";

// The page works like this: pick a file, start the upload at once, and ask the
// server once a second how the transfer is doing. When the server says that it is
// waiting for a receiver, show the link.

const TICK = 1000; // milliseconds
const STATUS_TIMEOUT = 5000; // milliseconds to wait for an answer about the status
const SPEED_SAMPLES = 6; // one per second, so the speed covers the last 5 seconds
const MAX_RETRY_DELAY = 15000;

// What to tell the sender for each way a transfer can end. The names are the
// final states in relay.go.
const ENDINGS = {
  delivered: "Delivered. You can close this tab.",
  failed: "The transfer stopped before the file arrived. Please send the file again.",
  cancelled:
    "The upload was interrupted. Check your connection, and that the file has not been moved or changed. Then send it again.",
  expired: "Nobody started the download within 10 minutes, so the link has expired.",
  stopped: "Hopper is restarting. Please wait a minute and send the file again.",
};

const UPLOAD_ERRORS = {
  400: ENDINGS.cancelled,
  408: ENDINGS.expired,
  413: "This file is larger than Hopper allows. Choose a smaller file.",
  502: ENDINGS.failed,
  503: "Hopper is busy or restarting. Please try again in a minute.",
};

const byId = (id) => document.getElementById(id);

// The transfer in progress, or null. Answers from the network can arrive late,
// so code that handles them first checks that its transfer is still this one.
let current = null;

// The transfer that was started last, also after it has ended.
let latest = null;

// ---- Starting and ending a transfer ----

function startTransfer(file) {
  const transfer = {
    id: newID(),
    key: newID(), // private to this tab, separate from the shared link
    file,
    state: "connecting",
    loaded: 0, // position in the download, reported by Hopper
    samples: [], // recent values of loaded, to work out the speed
    asking: false, // true while a status request is on its way
    wakeLock: null, // keeps the screen on, see keepScreenOn
    xhr: null,
    problem: "",
    attempt: 0, // increased for each new PUT, including retries
    retryDelay: TICK,
    retryAt: 0,
    timer: 0,
  };
  current = transfer;
  latest = transfer;

  showTransfer(transfer);
  upload(transfer);
  transfer.timer = setInterval(() => askStatus(transfer), TICK);
  askStatus(transfer);
  keepScreenOn(transfer);
}

function upload(transfer, offset) {
  const { file } = transfer;
  const params = new URLSearchParams({ name: file.name });
  if (offset !== undefined) {
    params.set("offset", offset);
  }
  // Given a File, the browser reads it from disk piece by piece while it
  // uploads. slice can point it at the remaining bytes without reading
  // the whole file into memory.
  const xhr = new XMLHttpRequest();
  transfer.xhr = xhr;
  transfer.problem = "";
  xhr.open("PUT", `/send/${transfer.id}?${params}`);
  xhr.setRequestHeader("Hopper-Resume-Key", transfer.key);
  xhr.setRequestHeader("Hopper-Upload-Attempt", ++transfer.attempt);
  xhr.onload = xhr.onerror = () => finishUpload(transfer, xhr);
  xhr.send(offset === undefined ? file : file.slice(offset));
}

function finishUpload(transfer, xhr) {
  if (current !== transfer || transfer.xhr !== xhr) {
    return;
  }
  transfer.xhr = null;
  if (xhr.status === 200) {
    endTransfer(transfer, ENDINGS.delivered, true);
    return;
  }
  // A proxy or browser can cut the request before we see the actual reply.
  // The status comes from a separate request and tells us where to start.
  transfer.problem = uploadError(xhr);
  scheduleRetry(transfer, Number(xhr.getResponseHeader("Retry-After")) * 1000 || 0);
  askStatus(transfer);
}

function scheduleRetry(transfer, minimum = 0) {
  transfer.retryAt = performance.now() + Math.max(transfer.retryDelay, minimum);
  transfer.retryDelay = Math.min(transfer.retryDelay * 2, MAX_RETRY_DELAY);
}

function uploadError(xhr) {
  if (xhr.status === 0 || xhr.status === 409) {
    return ENDINGS.cancelled;
  }
  if (xhr.status === 429) {
    if (xhr.responseText.trim() === "too many transfers from this IP") {
      return "Too many transfers are running or waiting on this connection. Try again after one finishes.";
    }
    const wait = xhr.getResponseHeader("Retry-After");
    if (!/^[1-9][0-9]*$/.test(wait)) {
      return "Too many upload attempts. Please try again later.";
    }
    const seconds = Number(wait);
    const delay = seconds > 90
      ? `about ${Math.round(seconds / 60)} minutes`
      : `${seconds} ${seconds === 1 ? "second" : "seconds"}`;
    return `Too many upload attempts. Try again in ${delay}.`;
  }
  return UPLOAD_ERRORS[xhr.status] ?? `Something went wrong (code ${xhr.status}). Please send the file again.`;
}

function endTransfer(transfer, message, delivered) {
  if (current === transfer) {
    stopTransfer(transfer);
    showEnding(message, delivered);
  }
}

function stopTransfer(transfer) {
  current = null;
  clearInterval(transfer.timer);
  transfer.xhr?.abort();
  transfer.wakeLock?.release();
}

// newID makes the secret part of the link: 16 random bytes, written as 22
// characters that are safe in a URL. There are far too many to guess one.
function newID() {
  const bytes = crypto.getRandomValues(new Uint8Array(16));
  return btoa(String.fromCharCode(...bytes))
    .replaceAll("+", "-")
    .replaceAll("/", "_")
    .replaceAll("=", "");
}

// ---- Checking progress and reconnecting ----

async function askStatus(transfer) {
  if (transfer.asking) {
    return;
  }
  transfer.asking = true;
  const problem = transfer.problem;
  const status = await fetchStatus(transfer.id);
  transfer.asking = false;
  if (current !== transfer) {
    return;
  }

  if (!status) {
    showState("Reconnecting to Hopper…");
    return;
  }
  const { state, bytes, waitingFor, offset, attempt } = status;
  if (Object.hasOwn(ENDINGS, state)) {
    endTransfer(transfer, ENDINGS[state], state === "delivered");
    return;
  }
  if (state === "unknown") {
    // An answer to a poll that began before the PUT failed can be stale.
    if (problem && problem === transfer.problem) {
      endTransfer(transfer, problem, false);
    }
    return;
  }
  if (state !== transfer.state || bytes < transfer.loaded) {
    transfer.samples = [];
  }
  if (state === "sending" && bytes > transfer.loaded) {
    transfer.retryDelay = TICK;
  }
  transfer.state = state;
  transfer.loaded = bytes;
  showLiveState(transfer, waitingFor);
  if (state === "paused" && transfer.xhr && attempt >= transfer.attempt) {
    // The server has already stopped this PUT. A suspended tab may still
    // think it is running. Keep a newer PUT while the server is accepting it.
    const oldUpload = transfer.xhr;
    transfer.xhr = null;
    oldUpload.abort();
    scheduleRetry(transfer);
  }
  // The old socket can still look connected to Hopper after an XHR error.
  // Ask to replace it from the latest byte we saw. Hopper will tell us if
  // the old upload got farther, so the next retry can use the exact offset.
  const canReplace = state === "sending" && transfer.problem;
  const nextByte = canReplace ? bytes : offset;
  if ((canReplace || waitingFor === "sender") && !transfer.xhr &&
      Number.isSafeInteger(nextByte) && nextByte >= 0 && nextByte < transfer.file.size &&
      performance.now() >= transfer.retryAt) {
    upload(transfer, nextByte);
  }
}

// A status request has a deadline of its own, so a slow reply cannot hold up
// every later check.
async function fetchStatus(id) {
  const giveUp = new AbortController();
  const timer = setTimeout(() => giveUp.abort(), STATUS_TIMEOUT);
  try {
    const response = await fetch(`/status/${id}`, { signal: giveUp.signal });
    const status = await response.json();
    const { state } = status;
    const isLive = ["waiting", "sending", "paused"].includes(state);
    if (response.ok && (isLive || Object.hasOwn(ENDINGS, state))) {
      return status;
    }
    if (response.status === 404 && state === "unknown") {
      return status;
    }
  } catch {
    // No connection, too slow, or not JSON.
  } finally {
    clearTimeout(timer);
  }
  return null;
}

function showProgress(transfer) {
  const { file, loaded, samples } = transfer;

  // The server can measure what it wrote, and confirms completion separately.
  const percent = Math.min(99, Math.floor((loaded / file.size) * 100) || 0);
  byId("bar").value = percent;
  byId("amount").textContent =
    `${percent}% (${formatSize(Math.min(loaded, file.size))} of ${formatSize(file.size)})`;

  samples.push({ time: performance.now(), loaded });
  if (samples.length > SPEED_SAMPLES) {
    samples.shift();
  }
  const first = samples[0];
  const last = samples[samples.length - 1];
  const seconds = (last.time - first.time) / 1000;
  byId("speed").textContent =
    seconds > 0 ? `${formatSize(Math.round((last.loaded - first.loaded) / seconds))}/s` : "";
}

// ---- What the page shows ----

function showLiveState(transfer, waitingFor) {
  const { state } = transfer;
  byId("share").hidden = state !== "waiting";
  byId("progress").hidden = state === "waiting";
  if (state === "waiting") {
    showState("Waiting for the other person to open the link and press Download.");
    return;
  }
  showProgress(transfer);
  if (state === "sending") {
    showState("Sending");
  } else if (waitingFor === "receiver") {
    showState("The other person's download was interrupted. Waiting for them to press Resume in their downloads.");
  } else {
    showState("Upload interrupted. Reconnecting…");
  }
}

function showEnding(message, delivered) {
  showState(message, delivered ? "done" : "problem");
  byId("share").hidden = true;
  byId("progress").hidden = true;
  byId("keep-open").hidden = true;
  byId("cancel").hidden = true;
  byId("again").hidden = delivered;
  byId("another").hidden = false;
}

function showPicker() {
  byId("file-input").value = ""; // so that the same file can be chosen again
  byId("pick-problem").hidden = true;
  byId("transfer").hidden = true;
  byId("pick").hidden = false;
}

function showTransfer(transfer) {
  // textContent shows the name as plain text, even if it looks like HTML.
  byId("file-name").textContent = transfer.file.name;
  byId("file-size").textContent = formatSize(transfer.file.size);
  byId("link").value = `${location.origin}/r/${transfer.id}`;
  byId("copy").textContent = "Copy link";
  drawShareQR(byId("link").value);
  showState("Connecting");

  byId("pick").hidden = true;
  byId("transfer").hidden = false;
  byId("share").hidden = true;
  byId("progress").hidden = true;
  byId("keep-open").hidden = false;
  byId("cancel").hidden = false;
  byId("again").hidden = true;
  byId("another").hidden = true;
}

function showState(text, kind = "") {
  const element = byId("state");
  element.className = `state ${kind}`;
  if (element.textContent !== text) { // screen readers read it out at each change
    element.textContent = text;
  }
}

function setQRExpanded(expanded) {
  const button = byId("qr-toggle");
  button.setAttribute("aria-expanded", expanded);
  button.textContent = expanded ? "Hide QR code" : "Show QR code";
}

function drawShareQR(link) {
  const shareQR = byId("share-qr");
  const image = byId("qr-image");
  shareQR.hidden = true;
  image.replaceChildren();
  setQRExpanded(false);
  if (typeof qrMatrix !== "function") {
    return;
  }

  // Use the exact URL people can copy, including any fragment. Keep it in
  // this tab instead of asking the server to make an image.
  let matrix;
  try {
    matrix = qrMatrix(link);
  } catch (error) {
    if (error instanceof RangeError) {
      return; // a long URL can still be copied or shared
    }
    throw error;
  }

  const quiet = 4; // the white border helps a scanner find the edges
  const size = matrix.length + quiet * 2;
  const svgNS = "http://www.w3.org/2000/svg";
  const svg = document.createElementNS(svgNS, "svg");
  svg.setAttribute("viewBox", `0 0 ${size} ${size}`);
  svg.setAttribute("role", "img");
  svg.setAttribute("aria-label", "QR code for this link");
  svg.setAttribute("shape-rendering", "crispEdges");

  // SVG fill attributes set the colors without an inline style.
  const background = document.createElementNS(svgNS, "rect");
  background.setAttribute("width", size);
  background.setAttribute("height", size);
  background.setAttribute("fill", "white");

  const squares = [];
  for (const [y, row] of matrix.entries()) {
    for (const [x, dark] of row.entries()) {
      if (dark) {
        squares.push(`M${x + quiet} ${y + quiet}h1v1h-1z`);
      }
    }
  }
  const modules = document.createElementNS(svgNS, "path");
  modules.setAttribute("fill", "black");
  modules.setAttribute("d", squares.join(""));
  svg.append(background, modules);
  image.append(svg);
  shareQR.hidden = false;
}

// formatSize follows the same rules as humanSize in pages.go.
function formatSize(bytes) {
  if (bytes < 1000) {
    return `${bytes} B`;
  }
  let size = bytes / 1000;
  let unit = "KB";
  for (const larger of ["MB", "GB", "TB"]) {
    if (size < 999.95) {
      break;
    }
    size /= 1000;
    unit = larger;
  }
  return `${size.toFixed(1)} ${unit}`;
}

// ---- Choosing a file ----

byId("file-input").addEventListener("change", (event) => {
  const file = event.target.files[0];
  if (file) {
    startTransfer(file);
  }
});

// The whole window accepts a drop. If only the box did, a near miss would make
// the browser leave this page and open the file.
window.addEventListener("dragover", (event) => {
  event.preventDefault();
  byId("drop-zone").classList.add("dragging");
});
window.addEventListener("dragleave", (event) => {
  if (!event.relatedTarget) { // the pointer has left the window
    byId("drop-zone").classList.remove("dragging");
  }
});
window.addEventListener("drop", (event) => {
  event.preventDefault();
  byId("drop-zone").classList.remove("dragging");
  const { files, items } = event.dataTransfer;
  if (byId("pick").hidden || files.length === 0) {
    return;
  }
  if (files.length > 1) {
    showPickProblem("Hopper sends one file at a time. Put the files in a zip first.");
  } else if (items[0].webkitGetAsEntry?.()?.isDirectory) {
    showPickProblem("That is a folder. Put it in a zip first.");
  } else {
    startTransfer(files[0]);
  }
});

function showPickProblem(text) {
  byId("pick-problem").textContent = text;
  byId("pick-problem").hidden = false;
}

// ---- Buttons ----

byId("qr-toggle").addEventListener("click", (event) => {
  setQRExpanded(event.currentTarget.getAttribute("aria-expanded") === "false");
});

byId("copy").addEventListener("click", async () => {
  const link = byId("link");
  link.select();
  let copied = false;
  try {
    await navigator.clipboard.writeText(link.value);
    copied = true;
  } catch {
    // Browsers offer the clipboard only over HTTPS or on localhost. Elsewhere,
    // such as when testing over Wi-Fi, this older way still works.
    copied = document.execCommand("copy");
  }
  byId("copy").textContent = copied ? "Copied" : "Copy it from the box above";
});

// Phones have a share menu that leads straight to WhatsApp and the others.
if (navigator.share && matchMedia("(pointer: coarse)").matches) {
  byId("share-button").hidden = false;
  byId("share-button").addEventListener("click", () => {
    // Closing the menu without sharing counts as an error. Nothing to do then.
    navigator.share({ url: byId("link").value }).catch(() => {});
  });
}

byId("cancel").addEventListener("click", () => {
  if (current) {
    stopTransfer(current);
  }
  showPicker();
});

byId("again").addEventListener("click", () => startTransfer(latest.file));
byId("another").addEventListener("click", showPicker);

// ---- Keeping the transfer alive ----

// Closing the tab ends the upload, so ask first. The browser chooses the words.
window.addEventListener("beforeunload", (event) => {
  if (current) {
    event.preventDefault();
  }
});

// A phone that goes to sleep also stops the upload. A wake lock keeps the screen
// on, in browsers that have it. Every lock belongs to one transfer and is given
// back when that transfer ends.
async function keepScreenOn(transfer) {
  let lock;
  try {
    lock = await navigator.wakeLock?.request("screen");
  } catch {
    // Refused, for example because the battery is low. The hint on the page
    // asks people to keep the screen on.
  }
  if (!lock) {
    return;
  }
  if (current !== transfer) {
    lock.release(); // the transfer ended while we were asking
    return;
  }
  transfer.wakeLock?.release(); // replace the older one, if there is one
  transfer.wakeLock = lock;
}

// The browser drops the wake lock when the person looks at another tab or app,
// and slows our timer down. Catch up as soon as they are back.
document.addEventListener("visibilitychange", () => {
  if (current && document.visibilityState === "visible") {
    keepScreenOn(current);
    askStatus(current);
  }
});

window.addEventListener("online", () => {
  if (current) {
    askStatus(current);
  }
});
