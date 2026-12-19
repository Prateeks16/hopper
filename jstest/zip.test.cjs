"use strict";

const assert = require("node:assert/strict");
const test = require("node:test");
const {
  archiveName, crc32, dosDate, uniquePaths, makeZip, localHeader, centralHeader, endRecords,
} = require("../web/static/zip.js");

test("CRC-32 matches known values and can continue from an earlier slice", () => {
  const text = Buffer.from("123456789");
  assert.equal(crc32(Buffer.alloc(0)), 0);
  assert.equal(crc32(text), 0xcbf43926);
  assert.equal(crc32(Buffer.from("The quick brown fox jumps over the lazy dog")), 0x414fa339);
  for (let split = 0; split <= text.length; split++) {
    assert.equal(crc32(text.subarray(split), crc32(text.subarray(0, split))), 0xcbf43926);
  }
});

test("archive paths are relative, safe, unique and still support Unicode", () => {
  assert.deepEqual(uniquePaths([
    "/.././a//b.txt", "C:\\..\\a\\b.txt", "/a/b.txt", "A/b.TXT",
    "../東京/é🎞.mov", "a/\x00bad:\x7fname?.txt", "C:../NUL.txt", " . / .. / ",
    "a/b.txt/nested", "a/b.txt/another", "a/b.txt (2)/collision",
    "a/b (2).txt", "a/b.txt",
  ]), [
    "a/b.txt", "a/b (2).txt", "a/b (3).txt", "a/b (4).TXT",
    "東京/é🎞.mov", "a/bad_name_.txt", "_NUL.txt", "file",
    "a/b.txt (2)/nested", "a/b.txt (2)/another", "a/b.txt (2) (2)/collision",
    "a/b (2) (2).txt", "a/b (5).txt",
  ]);
  assert.deepEqual(uniquePaths(["folder/x", "folder", ".env", ".env"]), [
    "folder/x", "folder (2)", ".env", ".env (2)",
  ]);
  assert.equal(archiveName("東京"), "東京.zip");
  assert.equal(archiveName(".."), "Hopper files.zip");
  assert.equal(archiveName(), "Hopper files.zip");
});

test("a small archive has stored data, UTF-8 headers, offsets and a central directory", async () => {
  const lastModified = new Date(2026, 11, 19, 12, 34, 57).getTime();
  const file = new File(["123456789"], "café.txt", { lastModified });
  const entries = [
    { path: "nested/café.txt", file },
    { path: "empty", file: new Blob() },
  ];
  const zip = await makeZip(entries);
  const bytes = Buffer.from(await zip.arrayBuffer());
  assert.equal(zip.type, "application/zip");
  assert.equal(zip.size, bytes.length);

  const name = Buffer.from(entries[0].path);
  assert.equal(bytes.readUInt32LE(0), 0x04034b50);
  assert.equal(bytes.readUInt16LE(4), 20);
  assert.equal(bytes.readUInt16LE(6), 1 << 11); // UTF-8, no data descriptor
  assert.equal(bytes.readUInt16LE(8), 0); // store
  assert.equal(bytes.readUInt16LE(10), (12 << 11) | (34 << 5) | 28);
  assert.equal(bytes.readUInt16LE(12), (46 << 9) | (12 << 5) | 19);
  assert.equal(bytes.readUInt32LE(14), 0xcbf43926);
  assert.equal(bytes.readUInt32LE(18), file.size);
  assert.equal(bytes.readUInt32LE(22), file.size);
  assert.equal(bytes.readUInt16LE(26), name.length);
  assert.equal(bytes.readUInt16LE(28), 0);
  assert.deepEqual(bytes.subarray(30, 30 + name.length), name);
  const start = 30 + name.length;
  assert.equal(bytes.toString("utf8", start, start + file.size), "123456789");

  const end = bytes.subarray(-22);
  assert.equal(end.readUInt32LE(), 0x06054b50);
  assert.equal(end.readUInt16LE(10), 2);
  const central = end.readUInt32LE(16);
  const first = bytes.subarray(central, central + 46 + name.length);
  const second = bytes.subarray(central + first.length, -22);
  assert.equal(first.readUInt32LE(), 0x02014b50);
  assert.equal(first.readUInt16LE(8), 1 << 11);
  assert.equal(first.readUInt32LE(16), 0xcbf43926);
  assert.equal(first.readUInt32LE(42), 0);
  assert.deepEqual(first.subarray(46), name);
  assert.equal(second.readUInt32LE(), 0x02014b50);
  assert.equal(second.readUInt32LE(42), start + file.size);
  assert.equal(second.readUInt32LE(24), 0);
  assert.equal(second.readUInt32LE(16), 0);
  assert.equal(first.length + second.length, end.readUInt32LE(12));

  const again = await makeZip(entries);
  assert.deepEqual(Buffer.from(await again.arrayBuffer()), bytes);
  for (const [from, to] of [[start - 2, start + 3], [start + 2, central + 7], [central + 1, zip.size]]) {
    assert.deepEqual(Buffer.from(await zip.slice(from, to).arrayBuffer()), bytes.subarray(from, to));
  }
});

test("DOS timestamps clamp to the first and last supported local dates", () => {
  assert.equal(dosDate(new Date(1979, 11, 31, 23, 59, 59).getTime()) >>> 0, 0x00210000);
  assert.equal(dosDate(new Date(2108, 0, 1).getTime()) >>> 0, 0xff9fbf7d);
});

test("ZIP64 entry fields are selected at the 32-bit marker, including offset-only entries", () => {
  const limit = 0xffffffff;
  const metadata = { name: Buffer.from("x"), date: dosDate(0), crc: 0, offset: 0 };

  for (const size of [limit - 1, limit, limit + 1, limit + 2]) {
    const needs64 = size >= limit;
    const local = Buffer.from(localHeader({ ...metadata, size }));
    const central = Buffer.from(centralHeader({ ...metadata, size }));
    assert.equal(local.readUInt16LE(4), needs64 ? 45 : 20);
    assert.equal(local.readUInt32LE(18), Math.min(size, limit));
    assert.equal(local.readUInt32LE(22), Math.min(size, limit));
    assert.equal(local.readUInt16LE(28), needs64 ? 20 : 0);
    assert.equal(central.readUInt32LE(20), Math.min(size, limit));
    assert.equal(central.readUInt32LE(24), Math.min(size, limit));
    assert.equal(central.readUInt16LE(30), needs64 ? 20 : 0);
    if (needs64) {
      for (const extra of [local.subarray(31), central.subarray(47)]) {
        assert.equal(extra.readUInt16LE(), 1);
        assert.equal(extra.readUInt16LE(2), 16);
        assert.equal(extra.readBigUInt64LE(4), BigInt(size));
        assert.equal(extra.readBigUInt64LE(12), BigInt(size));
      }
    }
  }

  for (const [size, offset] of [[5, limit - 1], [5, limit], [5, limit + 1], [limit + 1, limit + 100]]) {
    const central = Buffer.from(centralHeader({ ...metadata, size, offset }));
    const local = Buffer.from(localHeader({ ...metadata, size, offset }));
    assert.equal(central.readUInt32LE(42), Math.min(offset, limit));
    assert.equal(local.readUInt16LE(28), size >= limit ? 20 : 0);
    if (offset >= limit) {
      const extra = central.subarray(47);
      assert.equal(extra.readUInt16LE(), 1);
      assert.equal(extra.readUInt16LE(2), size >= limit ? 24 : 8);
      assert.equal(extra.readBigUInt64LE(extra.length - 8), BigInt(offset));
    } else {
      assert.equal(central.readUInt16LE(30), 0);
    }
  }
});

test("ZIP64 end records store the real counts, size and directory position", () => {
  assert.equal(endRecords(0xfffe, 2, 3).length, 1);
  for (const [count, size, offset] of [
    [0xffff, 2, 3], [0x10000, 2, 3], [2, 0x100000000, 3], [2, 3, 0x100000000],
  ]) {
    const records = endRecords(count, size, offset).map(bytes => Buffer.from(bytes));
    assert.equal(records.length, 2);
    const [zip64, end] = records;
    assert.equal(zip64.readUInt32LE(), 0x06064b50);
    assert.equal(zip64.readBigUInt64LE(4), 44n);
    assert.equal(zip64.readBigUInt64LE(24), BigInt(count));
    assert.equal(zip64.readBigUInt64LE(32), BigInt(count));
    assert.equal(zip64.readBigUInt64LE(40), BigInt(size));
    assert.equal(zip64.readBigUInt64LE(48), BigInt(offset));
    assert.equal(zip64.readUInt32LE(56), 0x07064b50);
    assert.equal(zip64.readBigUInt64LE(64), BigInt(offset + size));
    assert.equal(zip64.readUInt32LE(72), 1);
    assert.equal(end.readUInt32LE(), 0x06054b50);
    assert.equal(end.readUInt16LE(10), Math.min(count, 0xffff));
    assert.equal(end.readUInt32LE(12), Math.min(size, 0xffffffff));
    assert.equal(end.readUInt32LE(16), Math.min(offset, 0xffffffff));
  }
});

test("preparation reads bounded slices, reports bytes and can be cancelled", async () => {
  const chunkSize = 8 * 1024 * 1024;
  const file = new Blob([Buffer.alloc(chunkSize + 4)]);
  const deltas = [];
  let read = 0;
  await makeZip([{ path: "big", file }], {
    onProgress(bytes, total) {
      assert.equal(total, file.size);
      deltas.push(bytes - read);
      read = bytes;
    },
  });
  assert.deepEqual(deltas, [chunkSize, 4]);

  const controller = new AbortController();
  let callbacks = 0;
  await assert.rejects(makeZip([{ path: "big", file }], {
    signal: controller.signal,
    onProgress() {
      callbacks++;
      controller.abort();
    },
  }), { name: "AbortError" });
  assert.equal(callbacks, 1);
  await assert.rejects(makeZip(Array(10_001)), /10,000 files/);
});
