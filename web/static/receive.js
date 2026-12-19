"use strict";

const byId = (id) => document.getElementById(id);

// ---- Plain links (sent with curl): the server names the file ----

// A double click would ask for the file twice: the second
// request makes the browser drop the first, and then finds the file already
// taken. So let the first click through and ignore the rest.
const plainButton = document.querySelector("a#download");
let started = false;

plainButton?.addEventListener("click", (event) => {
  if (started) {
    event.preventDefault();
    return;
  }
  started = true;
  plainButton.textContent = "Download started";
  plainButton.classList.add("used");
});

// Coming back with the Back button can show this page as it was left. Load it
// again, so that it tells the truth about the link.
window.addEventListener("pageshow", (event) => {
  if (event.persisted) {
    location.reload();
  }
});

// ---- Encrypted links (sent from the web page) ----
//
// The server only has encrypted bytes. The key is the part of the address
// after #, which browsers never send to any server. This page uses it to read
// the file details, and then to decrypt the download as it arrives.

// Without a service worker the page must hold the whole file in memory before
// saving it. Phones run out of memory first; 1 GB is about what a recent phone
// browser can hold for one page without being stopped.
const MEMORY_LIMIT = 1000 * 1000 * 1000;
const START_TIMEOUT = 5000; // milliseconds for the service worker to answer
const PING_EVERY = 10000; // milliseconds between messages that keep it running

const encryptedCard = byId("encrypted");
if (encryptedCard) {
  openEncryptedLink(encryptedCard);
  // Pasting the full link over one without its key changes only the part
  // after #, and browsers do not reload the page for that. Reload, so the
  // page reads the new key.
  window.addEventListener("hashchange", () => location.reload());
}

async function openEncryptedLink(card) {
  const note = byId("note");
  if (!globalThis.crypto?.subtle) {
    showProblem(note, "This page needs a secure (https) connection to decrypt the file.");
    return;
  }
  let keys, details;
  try {
    keys = await hopperCrypt.deriveKeys(location.hash.slice(1));
    details = await hopperCrypt.openMetadata(keys.meta, card.dataset.meta);
  } catch {
    // A missing or cut-off key, or details that fail their check.
    showProblem(note, "This link is incomplete. Ask the sender to copy it again.");
    return;
  }

  // The name came from the sender, so it is cleaned before it is shown or
  // used as a file name.
  const name = hopperDownload.safeName(details.name);
  byId("file-name").textContent = name;
  byId("file-size").textContent = formatSize(details.size);
  document.title = `${name} - Hopper`;
  byId("details").hidden = false;
  note.textContent = "End-to-end encrypted: only people with this link can open the file.";

  const button = byId("download");
  button.addEventListener("click", () => {
    button.disabled = true; // one click, one download
    button.textContent = "Download started";
    download({ id: card.dataset.id, key: keys.data, name, size: details.size, type: details.type });
  }, { once: true });
}

async function download(job) {
  const view = progressView(job.size);
  window.addEventListener("beforeunload", (event) => {
    if (!view.finished) {
      event.preventDefault(); // closing the tab would stop the download
    }
  });
  let viaWorker = false;
  try {
    viaWorker = await downloadWithWorker(job, view);
  } catch {
    // No service worker here (some private windows, old browsers): fall back.
  }
  if (!viaWorker) {
    await downloadInMemory(job, view);
  }
}

// downloadWithWorker hands the download to web/static/sw.js and opens its
// address in a hidden frame, so the browser saves the stream to disk. It returns
// false if the worker never started the download, so the caller can fall back.
async function downloadWithWorker(job, view) {
  if (!("serviceWorker" in navigator)) {
    return false;
  }
  const registration = await navigator.serviceWorker.register("/static/sw.js", { scope: "/dl/" });
  const worker = await activeWorker(registration);

  // A MessageChannel is a private pipe between this page and the worker. The
  // key goes through it as a CryptoKey object; it never appears in an address.
  const token = hopperCrypt.randomToken();
  const channel = new MessageChannel();
  const messages = listen(channel.port1);
  const ready = messages.next("ready", START_TIMEOUT);
  worker.postMessage({ type: "download", token, id: job.id, key: job.key, name: job.name, size: job.size }, [channel.port2]);
  await ready;

  const frame = document.createElement("iframe");
  frame.hidden = true;
  frame.src = `/dl/${token}`;
  const begun = messages.next("started", START_TIMEOUT);
  document.body.append(frame);
  try {
    await begun;
  } catch {
    // The frame reached the server instead of the worker (for example after
    // a reload that bypassed the worker). Cancel and let the caller fall back.
    worker.postMessage({ type: "forget", token });
    frame.remove();
    return false;
  }

  view.state("Downloading. Keep this tab open until it finishes.");
  // A browser stops an idle service worker after about 30 seconds, even in
  // the middle of a stream. Every message counts as activity.
  const ping = setInterval(() => worker.postMessage({ type: "ping" }), PING_EVERY);
  messages.onEach((message) => {
    if (message.type === "progress") {
      view.progress(message.bytes);
    } else if (message.type === "state") {
      view.state(message.text === "Downloading" ? "Downloading. Keep this tab open until it finishes." : message.text);
    } else if (message.type === "end") {
      clearInterval(ping);
      if (message.error) {
        view.fail(message.error);
      } else {
        view.done();
      }
    }
  });
  return true;
}

function activeWorker(registration) {
  if (registration.active) {
    return registration.active;
  }
  const worker = registration.installing || registration.waiting;
  return new Promise((resolve, reject) => {
    worker.addEventListener("statechange", () => {
      if (worker.state === "activated") {
        resolve(worker);
      } else if (worker.state === "redundant") {
        reject(new Error("The service worker could not start"));
      }
    });
  });
}

// listen turns a MessagePort into two things: waiting for one message of a
// type (with a time limit), and a handler for every message after that.
function listen(port) {
  const waiting = new Map();
  let each = () => {};
  port.onmessage = ({ data }) => {
    const resolve = waiting.get(data?.type);
    if (resolve) {
      waiting.delete(data.type);
      resolve(data);
    }
    each(data);
  };
  return {
    next(type, timeout) {
      return new Promise((resolve, reject) => {
        const timer = setTimeout(() => {
          waiting.delete(type);
          reject(new Error(`No ${type} message`));
        }, timeout);
        waiting.set(type, (data) => {
          clearTimeout(timer);
          resolve(data);
        });
      });
    },
    onEach(handler) {
      each = handler;
    },
  };
}

// downloadInMemory is the fallback: decrypt the whole file into a Blob, then
// save it. Only verified records reach the Blob, and the link to save it is
// made only after the last record checked out.
async function downloadInMemory(job, view) {
  if (job.size > MEMORY_LIMIT) {
    view.fail("This browser cannot decrypt a file this big. Open the link in Chrome, Edge or Firefox on a computer.");
    return;
  }
  view.state("Downloading. Keep this tab open until it finishes.");
  let failure = null;
  const stream = hopperDownload.decryptedStream({
    id: job.id,
    key: job.key,
    size: job.size,
    onProgress: (bytes) => view.progress(bytes),
    onState: (text) => view.state(text === "Downloading" ? "Downloading. Keep this tab open until it finishes." : text),
    onEnd: (error) => {
      failure = error ?? null;
    },
  });
  let blob;
  try {
    blob = await new Response(stream).blob();
  } catch {
    view.fail(failure ?? "The download failed. Ask the sender to send it again.");
    return;
  }
  const url = URL.createObjectURL(new Blob([blob], { type: job.type || "application/octet-stream" }));
  const link = document.createElement("a");
  link.href = url;
  link.download = job.name;
  link.hidden = true;
  document.body.append(link);
  link.click();
  link.remove();
  // The address stays valid while this tab is open, so a phone that asks
  // before saving can still reach the file.
  view.done();
}

function progressView(size) {
  const note = byId("note");
  const bar = byId("bar");
  const amount = byId("amount");
  byId("progress").hidden = false;
  const view = {
    finished: false,
    progress(bytes) {
      const percent = size > 0 ? Math.floor((bytes / size) * 100) : 100;
      bar.value = percent;
      amount.textContent = `${percent}% (${formatSize(bytes)} of ${formatSize(size)})`;
    },
    state(text) {
      note.textContent = text;
      note.classList.remove("problem");
    },
    done() {
      view.finished = true;
      view.progress(size);
      note.textContent = "Download complete. You'll find the file in your browser's downloads.";
      note.classList.remove("problem");
    },
    fail(text) {
      view.finished = true;
      showProblem(note, text);
    },
  };
  return view;
}

function showProblem(note, text) {
  note.textContent = text;
  note.classList.add("problem");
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
