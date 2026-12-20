"use strict";

// The page prepares a ZIP if needed, then starts the upload and asks the
// server once a second how the transfer is doing.
//
// There are two ways to upload, chosen by the server (see Options in
// relay/options.go):
//   - On a home network the file goes up as it is, in one request
//     (uploadWhole). Everybody on the Wi-Fi is trusted.
//   - On a public server the browser encrypts the file first and sends it in
//     parts (uploadEncrypted), so the server never sees what is inside.

// The server writes these two settings into the page, on the <body> tag.
const ENCRYPT = document.body.dataset.encrypt === "true";
const LINK_BASE = document.body.dataset.linkBase || "";

const TICK = 1000; // milliseconds
const STATUS_TIMEOUT = 5000; // milliseconds to wait for an answer about the status
const SPEED_SAMPLES = 6; // one per second, so the speed covers the last 5 seconds
const MAX_RETRY_DELAY = 15000;
const PART_SIZE = 256 * hopperCrypt.wireRecordSize; // about 16 MiB, aligned to record ends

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
  413: "This download is larger than Hopper allows. Choose fewer or smaller files.",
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

function startTransfer(selection, blob = null) {
  if (ENCRYPT && !globalThis.crypto?.subtle) {
    showPickProblem("Sending encrypted files needs HTTPS or localhost and a browser with Web Crypto.");
    return;
  }
  const transfer = {
    id: hopperCrypt.randomToken(),
    resumeKey: hopperCrypt.randomToken(), // for the server to recognize this sender
    linkKey: ENCRYPT ? hopperCrypt.randomToken() : "", // shared only with the receiver
    selection,
    blob: selection.isZip ? blob : selection.entries[0].file,
    preparation: new AbortController(),
    state: "connecting",
    loaded: 0, // position in the download, reported by Hopper
    samples: [], // recent values of loaded, to work out the speed
    asking: false, // true while a status request is on its way
    wakeLock: null, // keeps the screen on, see keepScreenOn
    xhr: null,
    preparingPart: false,
    nextPart: null,
    uploadPosition: 0,
    ready: false, // true once the upload has started
    problem: "",
    attempt: 0, // increased for each new PUT, including retries
    retryDelay: TICK,
    retryAt: 0,
    timer: 0,
  };
  current = transfer;
  latest = { selection, blob: transfer.blob };

  showTransfer(transfer);
  keepScreenOn(transfer);
  if (transfer.blob) {
    beginUpload(transfer);
  } else {
    prepareUpload(transfer);
  }
}

async function prepareUpload(transfer) {
  const { selection, preparation } = transfer;
  showState("Preparing files… 0%");
  try {
    const blob = await hopperZip.makeZip(selection.entries, {
      signal: preparation.signal,
      onProgress(read, total) {
        const percent = Math.min(99, Math.floor(100 * read / total));
        showState(`Preparing files… ${percent}%`);
      },
    });
    if (current === transfer) {
      transfer.blob = blob;
      latest.blob = blob;
      showState("Connecting");
      beginUpload(transfer);
    }
  } catch (error) {
    const message = error instanceof DOMException
      ? "Hopper could not read the selected files. Check that they are still available and try again."
      : error.message;
    endTransfer(transfer, message, false);
  }
}

async function beginUpload(transfer) {
  if (!ENCRYPT) {
    transfer.size = transfer.blob.size;
    transfer.ready = true;
    uploadWhole(transfer);
    transfer.timer = setInterval(() => askStatus(transfer), TICK);
    return;
  }
  try {
    const keys = await hopperCrypt.deriveKeys(transfer.linkKey);
    const { blob, selection } = transfer;
    transfer.size = hopperCrypt.ciphertextSize(blob.size);
    transfer.dataKey = keys.data;
    transfer.meta = await hopperCrypt.sealMetadata(keys.meta, {
      name: selection.name,
      size: blob.size,
      type: selection.isZip ? "application/zip" : blob.type,
    });
    if (current !== transfer) {
      return;
    }
    transfer.ready = true;
    uploadEncrypted(transfer, 0);
    transfer.timer = setInterval(() => askStatus(transfer), TICK);
  } catch (error) {
    endTransfer(transfer, error.message, false);
  }
}

// uploadWhole sends the file unencrypted in one request. To resume, it sends
// the rest of the file from offset, the first byte Hopper has not received.
function uploadWhole(transfer, offset) {
  const { blob, selection } = transfer;
  const params = new URLSearchParams({ name: selection.name });
  if (offset !== undefined) {
    params.set("offset", offset);
  }
  const xhr = new XMLHttpRequest();
  transfer.xhr = xhr;
  transfer.problem = "";
  transfer.uploadPosition = offset ?? 0;
  xhr.open("PUT", `/send/${transfer.id}?${params}`);
  xhr.setRequestHeader("Hopper-Resume-Key", transfer.resumeKey);
  xhr.setRequestHeader("Hopper-Upload-Attempt", ++transfer.attempt);
  xhr.onload = xhr.onerror = () => finishUpload(transfer, xhr, transfer.size);
  // A File or ZIP Blob can be sliced at the resume offset without reading
  // the whole file into memory.
  xhr.send(offset === undefined ? blob : blob.slice(offset));
}

// ---- The encrypted upload, for a public server ----

function preparePart(transfer, start) {
  const end = Math.min(start + PART_SIZE - start % PART_SIZE, transfer.size);
  const abort = new AbortController();
  // Save errors for the caller of takePart, including for work done ahead.
  const result = hopperCrypt.encryptRange(transfer.blob, transfer.dataKey, start, end, abort.signal)
    .then(bytes => ({ bytes }), error => ({ error }));
  return { start, end, abort, result };
}

async function takePart(transfer, start) {
  let part = transfer.nextPart;
  if (part && part.start !== start) {
    part.abort.abort();
    await part.result;
    part = null;
  }
  if (current !== transfer) {
    return null;
  }
  part ??= preparePart(transfer, start);
  transfer.nextPart = part;
  const { bytes, error } = await part.result;
  transfer.nextPart = null;
  if (current !== transfer) {
    return null;
  }
  if (error) {
    throw error;
  }
  return { end: part.end, bytes };
}

async function uploadEncrypted(transfer, start) {
  transfer.preparingPart = true;
  try {
    const part = await takePart(transfer, start);
    if (part) {
      sendPart(transfer, start, part);
    }
  } catch {
    endTransfer(transfer, "Hopper could not read or encrypt the selected files. Check that they are still available and try again.", false);
  } finally {
    transfer.preparingPart = false;
  }
}

function sendPart(transfer, start, { end, bytes }) {
  const xhr = new XMLHttpRequest();
  transfer.xhr = xhr;
  transfer.problem = "";
  transfer.uploadPosition = start;
  xhr.open("PUT", `/send/${transfer.id}`);
  xhr.setRequestHeader("Hopper-Resume-Key", transfer.resumeKey);
  xhr.setRequestHeader("Hopper-Upload-Attempt", ++transfer.attempt);
  xhr.setRequestHeader("Hopper-Meta", transfer.meta);
  xhr.setRequestHeader("Content-Range", `bytes ${start}-${end - 1}/${transfer.size}`);
  xhr.upload.onprogress = ({ loaded }) => {
    if (current === transfer && transfer.xhr === xhr) {
      transfer.uploadPosition = start + loaded;
      if (transfer.state === "sending") {
        renderProgress(transfer);
      }
    }
  };
  xhr.onload = xhr.onerror = () => finishUpload(transfer, xhr, end);
  xhr.send(bytes);
  if (end < transfer.size) {
    transfer.nextPart = preparePart(transfer, end);
  }
}

function finishUpload(transfer, xhr, end) {
  if (current !== transfer || transfer.xhr !== xhr) {
    return;
  }
  transfer.xhr = null;
  if (xhr.status === 200) {
    if (end === transfer.size) {
      endTransfer(transfer, ENDINGS.delivered, true);
    } else {
      uploadEncrypted(transfer, end);
    }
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
    if (delivered) {
      latest = null;
    }
    showEnding(message, delivered);
  }
}

function stopTransfer(transfer) {
  current = null;
  transfer.preparation.abort();
  transfer.nextPart?.abort.abort();
  clearInterval(transfer.timer);
  transfer.xhr?.abort();
  transfer.wakeLock?.release();
}

// ---- Checking progress and reconnecting ----

async function askStatus(transfer) {
  if (!transfer.ready || transfer.asking) {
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
  if ((canReplace || waitingFor === "sender") && !transfer.xhr && !transfer.preparingPart &&
      Number.isSafeInteger(nextByte) && nextByte >= 0 && nextByte < transfer.size &&
      performance.now() >= transfer.retryAt) {
    if (ENCRYPT) {
      uploadEncrypted(transfer, nextByte);
    } else {
      uploadWhole(transfer, nextByte);
    }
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

function renderProgress(transfer) {
  const { blob, loaded, size, uploadPosition, state } = transfer;
  const wire = state === "sending" ? Math.max(loaded, uploadPosition) : loaded;
  if (size === 0) {
    return;
  }
  const fullRecords = Math.floor(wire / hopperCrypt.wireRecordSize);
  const partialRecord = Math.min(hopperCrypt.recordSize, wire % hopperCrypt.wireRecordSize);
  // Encrypted records are 16 bytes longer than the file's own bytes.
  const sent = ENCRYPT ? Math.min(blob.size, fullRecords * hopperCrypt.recordSize + partialRecord) : Math.min(blob.size, wire);
  const percent = Math.min(99, Math.floor(wire / size * 100));
  byId("bar").value = percent;
  byId("amount").textContent = `${percent}% (${formatSize(sent)} of ${formatSize(blob.size)})`;
}

function showProgress(transfer) {
  renderProgress(transfer);
  const { loaded, samples } = transfer;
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
    showState("The other person's download was interrupted. Waiting for their browser to reconnect.");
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
  latest = null;
  byId("file-input").value = ""; // so that the same file can be chosen again
  byId("folder-input").value = "";
  byId("pick-problem").hidden = true;
  byId("transfer").hidden = true;
  byId("pick").hidden = false;
}

// shareOrigin is the start of the link to share. A laptop often opens Hopper
// as http://localhost:8080, which on a phone would mean the phone itself. The
// server then gives the laptop's Wi-Fi address instead (LINK_BASE).
function shareOrigin() {
  const local = ["localhost", "127.0.0.1", "[::1]"].includes(location.hostname);
  return local && LINK_BASE ? LINK_BASE : location.origin;
}

function showTransfer(transfer) {
  const { name, size, entries, isZip } = transfer.selection;
  // textContent shows the name as plain text, even if it looks like HTML.
  byId("file-name").textContent = name;
  const count = entries.length;
  byId("file-size").textContent = `${count} ${count === 1 ? "file" : "files"} · ${formatSize(size)}`;
  // Browsers keep the part after # in the address bar and never send it in
  // an HTTP request. Only people who get the full link can open the file.
  byId("link").value = ENCRYPT
    ? `${shareOrigin()}/r/${transfer.id}#${transfer.linkKey}`
    : `${shareOrigin()}/r/${transfer.id}`;
  byId("copy").textContent = "Copy link";
  drawShareQR(byId("link").value);
  showState("Connecting");

  byId("pick").hidden = true;
  byId("transfer").hidden = false;
  byId("share").hidden = !isZip;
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

// ---- Choosing files ----

const folderInput = byId("folder-input");
const chooseFolder = byId("choose-folder");
chooseFolder.hidden = !("webkitdirectory" in folderInput);
chooseFolder.addEventListener("click", () => folderInput.click());
byId("choose-files").addEventListener("click", () => byId("file-input").click());

let readingDrop = false;

function checkFileCount(count) {
  if (count > hopperZip.maxFiles) {
    throw new Error(`Choose at most ${hopperZip.maxFiles.toLocaleString("en-US")} files per transfer.`);
  }
}

function startSelection(entries, hasFolder, folderName) {
  if (entries.length === 0) {
    showPickProblem("Choose at least one file or a folder that contains files.");
    return;
  }
  const isZip = hasFolder || entries.length > 1;
  const name = isZip ? hopperZip.archiveName(folderName) : entries[0].file.name;
  const size = entries.reduce((sum, { file }) => sum + file.size, 0);
  startTransfer({ entries, isZip, name, size });
}

function pickFiles(event, hasFolder) {
  const { files } = event.target;
  if (files.length === 0 || readingDrop) {
    return;
  }
  try {
    checkFileCount(files.length);
    const entries = Array.from(files, file => ({ file, path: file.webkitRelativePath || file.name }));
    const folderName = hasFolder ? entries[0].file.webkitRelativePath.split("/")[0] : "";
    event.target.value = "";
    startSelection(entries, hasFolder, folderName);
  } catch (error) {
    event.target.value = "";
    showPickProblem(error.message);
  }
}

byId("file-input").addEventListener("change", event => pickFiles(event, false));
folderInput.addEventListener("change", event => pickFiles(event, true));

async function readDroppedEntry(entry, prefix, entries) {
  const path = prefix + entry.name;
  if (entry.isFile) {
    checkFileCount(entries.length + 1);
    const file = await new Promise((resolve, reject) => entry.file(resolve, reject));
    entries.push({ file, path });
    return;
  }
  if (entry.isDirectory) {
    const reader = entry.createReader();
    // Chromium can return only the first 100 entries in one batch.
    for (;;) {
      const batch = await new Promise((resolve, reject) => reader.readEntries(resolve, reject));
      if (batch.length === 0) {
        break;
      }
      for (const child of batch) {
        await readDroppedEntry(child, path + "/", entries);
      }
    }
  }
}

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
window.addEventListener("drop", async (event) => {
  event.preventDefault();
  byId("drop-zone").classList.remove("dragging");
  const { files, items } = event.dataTransfer;
  if (byId("pick").hidden || readingDrop) {
    return;
  }
  // Access to the drop data ends when this event handler first awaits.
  const dropped = Array.from(items).filter(item => item.kind === "file").map(item => {
    const entry = item.webkitGetAsEntry?.();
    return entry ? { entry } : { file: item.getAsFile() };
  });
  try {
    if (!dropped.some(item => item.entry)) {
      checkFileCount(files.length);
      const entries = Array.from(files, file => ({ file, path: file.name }));
      if (entries.length) {
        startSelection(entries, false);
      }
      return;
    }

    readingDrop = true;
    byId("pick-problem").hidden = true;
    byId("drop-hint").textContent = "Reading the selection…";
    const entries = [];
    for (const { entry, file } of dropped) {
      if (entry) {
        await readDroppedEntry(entry, "", entries);
      } else if (file) {
        checkFileCount(entries.length + 1);
        entries.push({ file, path: file.name });
      }
    }
    const hasFolder = dropped.some(({ entry }) => entry?.isDirectory);
    const folderName = dropped.length === 1 && hasFolder ? dropped[0].entry.name : "";
    startSelection(entries, hasFolder, folderName);
  } catch (error) {
    showPickProblem(error instanceof DOMException ? "Hopper could not read the dropped files." : error.message);
  } finally {
    readingDrop = false;
    byId("drop-hint").textContent = "or drop files or folders here";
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

byId("again").addEventListener("click", () => startTransfer(latest.selection, latest.blob));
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
