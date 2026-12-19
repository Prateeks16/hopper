"use strict";

const assert = require("node:assert/strict");
const test = require("node:test");
const crypt = require("../web/static/crypt.js");
const { recordSize, wireRecordSize } = crypt;

test("ciphertext length includes one tag per record, even for an empty file", () => {
  for (const [size, expected] of [
    [0, 16], [1, 17], [recordSize, wireRecordSize], [recordSize + 1, wireRecordSize + 17],
    [2 ** 42, 2 ** 42 + 2 ** 30],
  ]) {
    assert.equal(crypt.ciphertextSize(size), expected);
  }
  assert.throws(() => crypt.ciphertextSize(Number.MAX_SAFE_INTEGER), RangeError);
});

async function sample(size = 2 * recordSize + 33) {
  const keys = await crypt.deriveKeys(crypt.randomToken());
  const bytes = Uint8Array.from({ length: size }, (_, i) => i % 251);
  const source = new Blob([bytes]);
  const encrypted = await crypt.encryptRange(source, keys.data, 0, crypt.ciphertextSize(size));
  return { keys, source, encrypted, bytes };
}

async function openFile(key, size, wire) {
  if (wire.length !== crypt.ciphertextSize(size)) {
    throw new Error("Truncated ciphertext");
  }
  const result = new Uint8Array(size);
  for (let index = 0; index < crypt.recordCount(size); index++) {
    const start = index * wireRecordSize;
    const record = await crypt.openRecord(key, size, index, wire.subarray(start, start + wireRecordSize));
    result.set(record, index * recordSize);
  }
  return result;
}

test("random-access encryption recreates arbitrary wire ranges", async () => {
  const { keys, source, encrypted, bytes } = await sample();
  for (const [start, end] of [
    [0, 1], [3, 7], [0, encrypted.length], [wireRecordSize - 11, wireRecordSize + 56],
    [wireRecordSize, encrypted.length], [encrypted.length - 1, encrypted.length],
    [encrypted.length, encrypted.length],
  ]) {
    assert.deepEqual(await crypt.encryptRange(source, keys.data, start, end), encrypted.slice(start, end));
  }
  assert.deepEqual(await openFile(keys.data, source.size, encrypted), bytes);
});

test("record authentication rejects a flipped byte, swapped records and a wrong key", async () => {
  const { keys, source, encrypted } = await sample();
  const changed = encrypted.slice();
  changed[34] ^= 1;
  await assert.rejects(openFile(keys.data, source.size, changed));
  const swapped = encrypted.slice();
  swapped.set(encrypted.subarray(wireRecordSize, 2 * wireRecordSize));
  swapped.set(encrypted.subarray(0, wireRecordSize), wireRecordSize);
  await assert.rejects(openFile(keys.data, source.size, swapped));
  const wrong = await crypt.deriveKeys(crypt.randomToken());
  await assert.rejects(openFile(wrong.data, source.size, encrypted));
});

test("dropping the last record fails even if the prefix is presented as a shorter file", async () => {
  const { keys, source, encrypted } = await sample();
  const prefix = encrypted.subarray(0, 2 * wireRecordSize);
  await assert.rejects(openFile(keys.data, source.size, prefix), /Truncated ciphertext/);
  await assert.rejects(openFile(keys.data, 2 * recordSize, prefix));
  const empty = await sample(0);
  assert.deepEqual(await openFile(empty.keys.data, 0, empty.encrypted), empty.bytes);
  const full = await sample(recordSize);
  assert.deepEqual(await openFile(full.keys.data, recordSize, full.encrypted), full.bytes);
});

test("HKDF separates metadata and data keys", async () => {
  const { keys, source, encrypted } = await sample();
  const details = { name: "test 🧪.zip", size: source.size, type: "application/zip" };
  const meta = await crypt.sealMetadata(keys.meta, details);
  assert.deepEqual(await crypt.openMetadata(keys.meta, meta), details);
  assert.notEqual(await crypt.sealMetadata(keys.meta, details), meta);
  await assert.rejects(crypt.openMetadata(keys.data, meta));
  await assert.rejects(openFile(keys.meta, source.size, encrypted));
  await assert.rejects(crypt.sealMetadata(keys.meta, { ...details, name: "x".repeat(1024) }), /too long/);
});
