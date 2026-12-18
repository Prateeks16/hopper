"use strict";

// The page works like this: pick a file, start the upload at once, and ask the
// server once a second how the transfer is doing. When the server says that it is
// waiting for a receiver, show the link.

const TICK = 1000; // milliseconds
const STATUS_TIMEOUT = 5000; // milliseconds to wait for an answer about the status
const SPEED_SAMPLES = 6; // one per second, so the speed covers the last 5 seconds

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
    file,
    state: "connecting", // after that, what the server says: "waiting", "sending"
    loaded: 0, // bytes that have left the page
    samples: [], // recent values of loaded, to work out the speed
    asking: false, // true while a status request is on its way
    wakeLock: null, // keeps the screen on, see keepScreenOn
    xhr: new XMLHttpRequest(),
    timer: 0,
  };
  current = transfer;
  latest = transfer;

  // Given a File, the browser reads it from disk piece by piece while it
  // uploads. The whole file is never in memory.
  const xhr = transfer.xhr;
  xhr.open("PUT", `/send/${transfer.id}?${new URLSearchParams({ name: file.name })}`);
  xhr.upload.onprogress = (event) => {
    transfer.loaded = event.loaded;
  };
  xhr.onload = () => finishUpload(transfer);
  xhr.onerror = () => explainInterruption(transfer);
  xhr.send(file);

  showTransfer(transfer);
  transfer.timer = setInterval(() => tick(transfer), TICK);
  tick(transfer);
  keepScreenOn(transfer);
}

function finishUpload(transfer) {
  const xhr = transfer.xhr;
  if (xhr.status === 409) {
    explainInterruption(transfer);
    return;
  }
  if (xhr.status === 200) {
    endTransfer(transfer, ENDINGS.delivered, true);
    return;
  }
  endTransfer(transfer, uploadError(xhr), false);
}

function uploadError(xhr) {
  if (xhr.status === 408 && xhr.responseText.trim() === "upload stalled") {
    return "The upload stalled. Check your connection and send the file again.";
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
  transfer.xhr.abort(); // does nothing if the upload has already ended
  transfer.wakeLock?.release();
}

// Sometimes the browser cannot tell us why an upload ended:
//
// - The server has to cut the connection to stop an upload that is still running,
//   and the browser may then report a network error and not the server's answer.
// - Some browsers repeat a broken upload by themselves. The server refuses the
//   copy with 409, because every ID works only once. That says nothing about what
//   happened to the first one.
//
// So end the transfer at once, and then ask the server what happened. If it knows,
// show a better message. If it does not answer, nobody is kept waiting.
async function explainInterruption(transfer) {
  if (current !== transfer) {
    return;
  }
  endTransfer(transfer, ENDINGS.cancelled, false);

  const state = await fetchStatus(transfer.id);
  if (latest === transfer && state in ENDINGS) {
    showEnding(ENDINGS[state], state === "delivered");
  }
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

// ---- Once a second ----

function tick(transfer) {
  if (transfer.state === "sending") {
    showProgress(transfer);
  }
  askStatus(transfer);
}

// The browser counts the first megabytes as uploaded while they still sit in a
// buffer, with nobody receiving. So ask the server what is really going on.
async function askStatus(transfer) {
  if (transfer.asking) {
    return;
  }
  transfer.asking = true;
  const state = await fetchStatus(transfer.id);
  transfer.asking = false;
  if (current !== transfer) {
    return;
  }

  if (state in ENDINGS) {
    endTransfer(transfer, ENDINGS[state], state === "delivered");
  } else if (state === "waiting" || state === "sending") {
    showLiveState(transfer, state);
  } else if (state === "no answer" && transfer.state !== "connecting") {
    // Only the question got lost. The upload has its own connection and may be
    // fine, so leave it alone. If it breaks, it will tell us itself.
    showState("Reconnecting to Hopper. The upload goes on if it can.");
  }
  // "unknown" means that the upload has not reached the server yet.
}

// fetchStatus returns the state that the server reports, or "no answer" if there
// is no answer in time, or one that is not from Hopper. For example, a proxy in
// between can have an error page of its own.
async function fetchStatus(id) {
  const giveUp = new AbortController();
  const timer = setTimeout(() => giveUp.abort(), STATUS_TIMEOUT);
  try {
    const response = await fetch(`/status/${id}`, { signal: giveUp.signal });
    const { state } = await response.json();
    const isLive = state === "waiting" || state === "sending";
    if (response.status === 200 && (isLive || state in ENDINGS)) {
      return state;
    }
    if (response.status === 404 && state === "unknown") {
      return state;
    }
  } catch {
    // No connection, too slow, or not JSON.
  } finally {
    clearTimeout(timer);
  }
  return "no answer";
}

function showProgress(transfer) {
  const { file, loaded, samples } = transfer;

  // Some of what has left the page is still on its way, so do not claim 100%
  // before the server confirms the delivery.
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

// showLiveState shows a transfer that is waiting or sending.
function showLiveState(transfer, state) {
  if (state !== transfer.state) {
    transfer.state = state;
    transfer.samples = [];
  }

  // Not before "waiting": until then, the link leads to "this link has expired".
  // And not after it, because then the link is used up.
  byId("share").hidden = state !== "waiting";
  byId("progress").hidden = state !== "sending";
  if (state === "waiting") {
    showState("Waiting for the other person to open the link and press Download.");
  } else {
    showState("Sending");
    if (transfer.samples.length === 0) {
      showProgress(transfer);
    }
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
    tick(current);
  }
});
