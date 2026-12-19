"use strict";

// Tests for web/static/download.js: the receiver's side of an encrypted
// transfer. A fake fetch stands in for the server, so the tests can cut the
// connection, alter bytes or end the stream early.
const assert = require("node:assert/strict");
const test = require("node:test");
globalThis.hopperCrypt = require("../web/static/crypt.js");
const download = require("../web/static/download.js");
const { recordSize, wireRecordSize } = hopperCrypt;

const ETAG = `"${"ab".repeat(16)}"`;

async function encrypted(size) {
  const keys = await hopperCrypt.deriveKeys(hopperCrypt.randomToken());
  const plain = Uint8Array.from({ length: size }, (_, i) => (i * 7) % 256);
  const wire = await hopperCrypt.encryptRange(new Blob([plain]), keys.data, 0, hopperCrypt.ciphertextSize(size));
  return { key: keys.data, plain, wire };
}

// body sends bytes, then either ends or fails, like a dropped connection.
// (error() would also drop bytes still queued, so it waits for the next pull.)
function body(bytes, fail) {
  let sent = false;
  return new ReadableStream({
    pull(controller) {
      if (!sent) {
        sent = true;
        controller.enqueue(bytes);
      } else if (fail) {
        controller.error(new TypeError("network error"));
      } else {
        controller.close();
      }
    },
  });
}

// fakeServer answers /d/ like Hopper: the first request gets the start of the
// file and then drops; a Range request gets the rest. /status answers state.
function fakeServer(wire, { cutAt, clean = false, state = "sending", tamper } = {}) {
  const seen = [];
  globalThis.fetch = async (url, options = {}) => {
    const headers = options.headers ?? {};
    seen.push({ url, range: headers.Range, ifRange: headers["If-Range"] });
    if (url.startsWith("/status/")) {
      return new Response(JSON.stringify({ state }), { status: 200 });
    }
    const bytes = Uint8Array.from(wire);
    if (tamper !== undefined) {
      bytes[tamper] ^= 1;
    }
    if (!headers.Range) {
      const end = cutAt ?? bytes.length;
      return new Response(body(bytes.subarray(0, end), !clean && end < bytes.length), {
        status: 200,
        headers: { ETag: ETAG, "Content-Length": String(bytes.length) },
      });
    }
    const start = Number(/^bytes=(\d+)-$/.exec(headers.Range)[1]);
    return new Response(body(bytes.subarray(start), false), {
      status: 206,
      headers: {
        ETag: ETAG,
        "Content-Length": String(bytes.length - start),
        "Content-Range": `bytes ${start}-${bytes.length - 1}/${bytes.length}`,
      },
    });
  };
  return seen;
}

async function receive(key, size) {
  let ended;
  const stream = download.decryptedStream({
    id: "abc", key, size,
    onProgress: () => {}, onState: () => {}, onEnd: (error) => (ended = error ?? null),
  });
  const bytes = new Uint8Array(await new Response(stream).arrayBuffer());
  return { bytes, ended };
}

test("a dropped download reconnects with Range from the last whole record", async () => {
  const size = 3 * recordSize + 100;
  const { key, plain, wire } = await encrypted(size);
  // Cut in the middle of the second record: only the first one is verified.
  const seen = fakeServer(wire, { cutAt: wireRecordSize + 500 });
  const { bytes, ended } = await receive(key, size);
  assert.deepEqual(bytes, plain);
  assert.equal(ended, null);
  const ranged = seen.filter((request) => request.range);
  assert.equal(ranged.length, 1);
  assert.equal(ranged[0].range, `bytes=${wireRecordSize}-`);
  assert.equal(ranged[0].ifRange, ETAG);
});

test("an altered byte fails the download instead of saving it", async () => {
  const size = 2 * recordSize + 10;
  const { key, wire } = await encrypted(size);
  fakeServer(wire, { tamper: wireRecordSize + 3 });
  await assert.rejects(receive(key, size), /could not verify/);
});

test("a stream cut short at a record boundary never looks complete", async () => {
  const size = 2 * recordSize + 10;
  const { key, wire } = await encrypted(size);
  // The connection ends cleanly after one record, and the transfer is over.
  fakeServer(wire, { cutAt: wireRecordSize, clean: true, state: "failed" });
  await assert.rejects(receive(key, size), /ended before the whole file arrived/);
});

test("extra bytes after the last record are refused", async () => {
  const size = 100;
  const { key, wire } = await encrypted(size);
  const longer = new Uint8Array(wire.length + 1);
  longer.set(wire);
  fakeServer(longer);
  globalThis.fetch = ((inner) => async (url, options) => {
    const response = await inner(url, options);
    // Report the length the receiver expects, so only the extra byte is wrong.
    return new Response(response.body, { status: response.status, headers: { ETag: ETAG, "Content-Length": String(wire.length) } });
  })(globalThis.fetch);
  await assert.rejects(receive(key, size), /could not verify/);
});

test("file names from the sender are made safe to save", () => {
  assert.equal(download.safeName("../../secrets/evil.txt"), "evil.txt");
  assert.equal(download.safeName("C:\\Windows\\win.ini"), "win.ini");
  assert.equal(download.safeName("CON.txt"), "_CON.txt");
  assert.equal(download.safeName("invoice\u202Etxt.exe"), "invoicetxt.exe");
  assert.equal(download.safeName("..."), "download");
  assert.equal(download.safeName("東京 shoot.zip"), "東京 shoot.zip");
  assert.equal(download.disposition("東京.zip"), `attachment; filename="__.zip"; filename*=UTF-8''%E6%9D%B1%E4%BA%AC.zip`);
});
