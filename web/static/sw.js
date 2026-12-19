"use strict";

// A service worker is a script the browser runs beside our pages. It can
// answer requests for addresses in its scope with a response it makes itself.
// Hopper registers it with the scope /dl/ only, so the only requests it can
// ever see are its own download addresses; every other page and file goes to
// the server as usual.
//
// Why it exists: the browser must decrypt the file, and a file of many GB does
// not fit in memory. The worker answers /dl/{token} with a stream: it fetches
// the encrypted bytes from /d/{id}, decrypts one record at a time and passes
// the plaintext on. The browser saves that stream as a normal download, with
// the real name and its own progress bar, writing to disk as bytes arrive.
importScripts("/static/crypt.js", "/static/download.js");

const TOKEN = /^\/dl\/([A-Za-z0-9_-]{22})$/;
const JOB_LIFETIME = 60 * 1000; // a download must start within a minute

// Downloads the receive page has announced, by token. Each holds the data key
// (a CryptoKey, which the page sends by postMessage and never in an address)
// and a MessagePort for progress reports back to the page.
const jobs = new Map();

// Take over at once, instead of waiting for older tabs to close.
self.addEventListener("install", () => self.skipWaiting());
self.addEventListener("activate", (event) => event.waitUntil(self.clients.claim()));

self.addEventListener("message", (event) => {
  const job = event.data;
  if (job?.type === "download" && TOKEN.test(`/dl/${job.token}`) && event.ports[0]) {
    jobs.set(job.token, { ...job, port: event.ports[0] });
    setTimeout(() => jobs.delete(job.token), JOB_LIFETIME);
    event.ports[0].postMessage({ type: "ready" });
  } else if (job?.type === "forget") {
    jobs.delete(job.token);
  }
  // "ping" messages need no answer: receiving any event keeps this worker
  // running while a long download streams.
});

self.addEventListener("fetch", (event) => {
  const match = TOKEN.exec(new URL(event.request.url).pathname);
  if (!match) {
    return; // not ours: let the browser fetch it normally
  }
  const job = jobs.get(match[1]);
  jobs.delete(match[1]); // each token starts one download only
  if (!job) {
    event.respondWith(new Response("This download has expired. Open the Hopper link again.", {
      status: 404,
      headers: { "Content-Type": "text/plain; charset=utf-8", "Cache-Control": "no-store" },
    }));
    return;
  }

  const report = (message) => job.port.postMessage(message);
  const body = hopperDownload.decryptedStream({
    id: job.id,
    key: job.key,
    size: job.size,
    onProgress: (bytes) => report({ type: "progress", bytes }),
    onState: (text) => report({ type: "state", text }),
    onEnd: (error) => report({ type: "end", error: error ?? null }),
  });
  report({ type: "started" });
  event.respondWith(new Response(body, {
    headers: {
      "Content-Type": "application/octet-stream",
      "Content-Disposition": hopperDownload.disposition(job.name),
      "Content-Length": String(job.size),
      "Cache-Control": "no-store",
      "X-Content-Type-Options": "nosniff",
    },
  }));
});
