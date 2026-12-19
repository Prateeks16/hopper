"use strict";

const hopperCrypt = (() => {
  const recordSize = 64 * 1024;
  const tagSize = 16;
  const wireRecordSize = recordSize + tagSize;
  const nonceSize = 12;
  const metaLimit = 1024;
  const utf8 = new TextEncoder();

  function base64url(bytes) {
    return btoa(String.fromCharCode(...bytes)).replaceAll("+", "-").replaceAll("/", "_").replace(/=+$/, "");
  }

  function decodeBase64url(text) {
    if (!/^[A-Za-z0-9_-]+$/.test(text)) {
      throw new Error("Invalid base64url");
    }
    const bytes = Uint8Array.from(atob(text.replaceAll("-", "+").replaceAll("_", "/")), c => c.charCodeAt(0));
    if (base64url(bytes) !== text) {
      throw new Error("Invalid base64url");
    }
    return bytes;
  }

  function randomToken() {
    return base64url(crypto.getRandomValues(new Uint8Array(16)));
  }

  async function deriveKeys(linkKey) {
    if (linkKey.length !== 22) {
      throw new Error("Invalid link key");
    }
    const secret = await crypto.subtle.importKey("raw", decodeBase64url(linkKey), "HKDF", false, ["deriveKey"]);
    // HKDF makes separate keys from one shared secret. The labels keep the two
    // jobs separate. The salt can be empty because the link key is random and
    // used for just one transfer.
    const derive = label => crypto.subtle.deriveKey({
      name: "HKDF",
      hash: "SHA-256",
      salt: new Uint8Array(0),
      info: utf8.encode(`hopper v1 ${label}`),
    }, secret, { name: "AES-GCM", length: 256 }, false, ["encrypt", "decrypt"]);
    const [meta, data] = await Promise.all([derive("meta"), derive("data")]);
    return { meta, data };
  }

  // AES-GCM adds a 16-byte tag. Opening a record checks the tag before
  // returning any plaintext, so a damaged or altered record is rejected.
  const gcm = iv => ({ name: "AES-GCM", iv, tagLength: 128 });

  async function sealMetadata(key, details) {
    const plaintext = utf8.encode(JSON.stringify(details));
    if (plaintext.length + nonceSize + tagSize > metaLimit * 3 / 4) {
      throw new Error("File details are too long. Shorten the file or folder name and try again.");
    }
    const nonce = crypto.getRandomValues(new Uint8Array(nonceSize));
    const encrypted = await crypto.subtle.encrypt(gcm(nonce), key, plaintext);
    const envelope = new Uint8Array(nonce.length + encrypted.byteLength);
    envelope.set(nonce);
    envelope.set(new Uint8Array(encrypted), nonce.length);
    return base64url(envelope);
  }

  async function openMetadata(key, envelope) {
    if (envelope.length > metaLimit) {
      throw new Error("Invalid encrypted file details");
    }
    const bytes = decodeBase64url(envelope);
    const plaintext = await crypto.subtle.decrypt(gcm(bytes.subarray(0, nonceSize)), key, bytes.subarray(nonceSize));
    const details = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(plaintext));
    if (!details || typeof details.name !== "string" || typeof details.type !== "string") {
      throw new Error("Invalid encrypted file details");
    }
    ciphertextSize(details.size);
    return details;
  }

  function recordCount(size) {
    return Math.max(1, Math.ceil(size / recordSize));
  }

  function ciphertextSize(size) {
    const total = size + recordCount(size) * tagSize;
    if (!Number.isSafeInteger(size) || size < 0 || !Number.isSafeInteger(total)) {
      throw new RangeError("Unsupported file size");
    }
    return total;
  }

  // plain:  [64 KiB record 0]      ... [last record, 0 to 64 KiB]
  // wire:   [ciphertext 0 | tag]    ... [last ciphertext | tag]
  // tag:    16 bytes, checked before each record's plaintext is used
  // nonce:  [8 bytes big-endian index | 4 bytes big-endian last flag]
  // flag:   0 on earlier records, 1 on the last (including an empty file)
  // empty:  one last record with no ciphertext bytes and one 16-byte tag
  function recordNonce(index, last) {
    // Each index uses a different nonce under this transfer's key. A retry
    // may recreate the same record from the same source bytes only. Changing
    // a record would reuse the nonce for different plaintext. The last flag
    // authenticates where the file ends, so a prefix cannot pass as whole.
    const nonce = new DataView(new ArrayBuffer(nonceSize));
    nonce.setBigUint64(0, BigInt(index));
    nonce.setUint32(8, last ? 1 : 0);
    return nonce;
  }

  function wireBytesInRecord(size, index) {
    return Math.min(recordSize, size - index * recordSize) + tagSize;
  }

  async function encryptRange(source, key, start, end, signal) {
    if (!Number.isSafeInteger(start) || !Number.isSafeInteger(end) ||
        start < 0 || end < start || end > ciphertextSize(source.size)) {
      throw new RangeError("Invalid ciphertext range");
    }
    const output = new Uint8Array(end - start);
    if (start === end) {
      return output;
    }
    const first = Math.floor(start / wireRecordSize);
    const last = Math.floor((end - 1) / wireRecordSize);
    const plaintext = new Uint8Array(await source.slice(first * recordSize, (last + 1) * recordSize).arrayBuffer());
    for (let index = first; index <= last; index++) {
      signal?.throwIfAborted();
      const from = (index - first) * recordSize;
      const record = plaintext.subarray(from, from + recordSize);
      const final = index === recordCount(source.size) - 1;
      const sealed = new Uint8Array(await crypto.subtle.encrypt(gcm(recordNonce(index, final)), key, record));
      const position = index * wireRecordSize;
      output.set(sealed.subarray(Math.max(0, start - position), end - position), Math.max(0, position - start));
    }
    return output;
  }

  async function openRecord(key, size, index, bytes) {
    const count = recordCount(size);
    if (!Number.isSafeInteger(index) || index < 0 || index >= count || bytes.length !== wireBytesInRecord(size, index)) {
      throw new Error("Incomplete encrypted record");
    }
    return new Uint8Array(await crypto.subtle.decrypt(gcm(recordNonce(index, index === count - 1)), key, bytes));
  }

  return { randomToken, deriveKeys, sealMetadata, openMetadata, recordCount, ciphertextSize,
    recordSize, wireRecordSize, wireBytesInRecord, encryptRange, openRecord };
})();

if (typeof module !== "undefined") {
  module.exports = hopperCrypt;
}
