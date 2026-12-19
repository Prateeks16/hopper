"use strict";

const hopperDownload = (() => {
  const retryWindow = 10 * 60 * 1000;
  const terminal = ["delivered", "failed", "cancelled", "expired", "stopped"];

  function safeName(name) {
    name = name.split(/[\\/]/).pop()
      .replace(/[<>:"|?*\p{Cc}\p{Cf}\p{Cs}]/gu, "")
      .trim().replace(/[. ]+$/, "");
    if (/^(con|prn|aux|nul|(?:com|lpt)[1-9¹²³]) *(\.|$)/i.test(name)) {
      name = "_" + name;
    }
    return name || "download";
  }

  function disposition(name) {
    name = safeName(name);
    const ascii = name.replace(/[^ -~]/gu, "_");
    const encoded = encodeURIComponent(name).replace(/['()*]/g, c => "%" + c.charCodeAt(0).toString(16));
    return `attachment; filename="${ascii}"; filename*=UTF-8''${encoded}`;
  }

  // Read only one record at a time. If fetch gives us more, keep the unused
  // bytes until the next pull. Nothing here stores the whole download.
  function readRecords(reader) {
    let left = new Uint8Array(0);
    return {
      async read(length) {
        const record = new Uint8Array(length);
        let filled = 0;
        while (filled < length) {
          if (left.length === 0) {
            const { value, done } = await reader.read();
            if (done) {
              throw new Error("Download stopped inside a record");
            }
            left = value;
          }
          const take = Math.min(length - filled, left.length);
          record.set(left.subarray(0, take), filled);
          left = left.subarray(take);
          filled += take;
        }
        return record;
      },
      async ended() {
        return left.length === 0 && (await reader.read()).done;
      },
      cancel() {
        return reader.cancel().catch(() => {});
      },
    };
  }

  function pause(ms, signal) {
    return new Promise((resolve, reject) => {
      signal.throwIfAborted();
      const stop = () => {
        clearTimeout(timer);
        reject(signal.reason);
      };
      const timer = setTimeout(() => {
        signal.removeEventListener("abort", stop);
        resolve();
      }, ms);
      signal.addEventListener("abort", stop, { once: true });
    });
  }

  async function transferEnded(id, signal) {
    const timeout = new AbortController();
    const timer = setTimeout(() => timeout.abort(), 5000);
    const stop = () => timeout.abort();
    signal.addEventListener("abort", stop, { once: true });
    try {
      signal.throwIfAborted();
      const response = await fetch(`/status/${id}`, { signal: timeout.signal, referrerPolicy: "no-referrer" });
      return response.ok && terminal.includes((await response.json()).state);
    } catch {
      return false;
    } finally {
      clearTimeout(timer);
      signal.removeEventListener("abort", stop);
    }
  }

  function decryptedStream({ id, key, size, onProgress, onState, onEnd }) {
    const total = hopperCrypt.ciphertextSize(size);
    const count = hopperCrypt.recordCount(size);
    const abort = new AbortController();
    let connection, tag, index = 0, written = 0, retrySince, attempts = 0;

    async function connect() {
      const offset = index * hopperCrypt.wireRecordSize;
      const headers = tag ? { Range: `bytes=${offset}-`, "If-Range": tag } : {};
      const response = await fetch(`/d/${id}`, {
        headers, signal: abort.signal, redirect: "error", referrerPolicy: "no-referrer",
      });
      const nextTag = response.headers.get("ETag");
      const range = response.headers.get("Content-Range");
      // A proxy may drop Content-Length (some do over HTTP/2), so only a
      // length that is present has to match. The records check the rest.
      const length = response.headers.get("Content-Length");
      const valid = response.status === (tag ? 206 : 200) &&
        (length === null || length === String(total - offset)) &&
        /^"[0-9a-f]{32}"$/.test(nextTag ?? "") &&
        (!tag || (nextTag === tag && range === `bytes ${offset}-${total - 1}/${total}`));
      if (!valid || !response.body) {
        await response.body?.cancel();
        if (response.ok) {
          throw new InvalidDownload();
        }
        throw new Error("The download is temporarily unavailable");
      }
      tag = nextTag;
      connection = readRecords(response.body.getReader());
      onState("Downloading");
    }

    async function readWireRecord() {
      for (;;) {
        abort.signal.throwIfAborted();
        try {
          if (!connection) {
            await connect();
          }
          return await connection.read(hopperCrypt.wireBytesInRecord(size, index));
        } catch (error) {
          abort.signal.throwIfAborted();
          if (error instanceof InvalidDownload) {
            throw error;
          }
          await connection?.cancel();
          connection = null;
          retrySince ??= Date.now();
          if (Date.now() - retrySince >= retryWindow || await transferEnded(id, abort.signal)) {
            throw new Error("The download ended before the whole file arrived. Ask the sender to send it again.");
          }
          // Keep the next record index unchanged. The sender recreates the
          // ciphertext from the last record boundary we verified.
          onState("Connection interrupted. Reconnecting…");
          await pause(Math.min(1000 * 2 ** Math.min(attempts++, 3), 8000), abort.signal);
        }
      }
    }

    return new ReadableStream({
      async pull(controller) {
        try {
          const wire = await readWireRecord();
          let plaintext;
          try {
            plaintext = await hopperCrypt.openRecord(key, size, index, wire);
          } catch {
            throw new InvalidDownload();
          }
          const last = ++index === count;
          if (last && !await connection.ended()) {
            throw new InvalidDownload();
          }
          retrySince = null;
          attempts = 0;
          written += plaintext.length;
          onProgress(written);
          if (plaintext.length) {
            controller.enqueue(plaintext);
          }
          if (last) {
            controller.close();
            onEnd();
          }
        } catch (error) {
          abort.abort();
          controller.error(error);
          onEnd(error.message);
        }
      },
      cancel() {
        abort.abort();
        onEnd("The download was cancelled.");
      },
    }, { highWaterMark: 0 });
  }

  class InvalidDownload extends Error {
    constructor() {
      super("Hopper could not verify the download. Ask the sender for a new link.");
    }
  }

  return { safeName, disposition, decryptedStream };
})();

if (typeof module !== "undefined") {
  module.exports = hopperDownload;
}
