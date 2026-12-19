"use strict";

const hopperZip = (() => {
  const maxFiles = 10_000;
  const chunkSize = 8 * 1024 * 1024;
  const max16 = 0xffff;
  const max32 = 0xffffffff;
  const utf8 = 1 << 11;
  const encoder = new TextEncoder();

  const crcTables = [new Uint32Array(256)];
  for (let byte = 0; byte < 256; byte++) {
    let crc = byte;
    for (let bit = 0; bit < 8; bit++) {
      crc = (crc >>> 1) ^ (crc & 1 ? 0xedb88320 : 0);
    }
    crcTables[0][byte] = crc;
  }
  for (let i = 1; i < 8; i++) {
    crcTables.push(crcTables[i - 1].map(crc => (crc >>> 8) ^ crcTables[0][crc & 255]));
  }

  // Pass the result back as previous to continue with the next slice.
  function crc32(bytes, previous = 0) {
    const [t0, t1, t2, t3, t4, t5, t6, t7] = crcTables;
    const words = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
    let crc = previous ^ max32;
    let i = 0;

    // Each table accounts for one byte at its position in an eight-byte group.
    for (; i + 8 <= bytes.length; i += 8) {
      const first = words.getUint32(i, true) ^ crc;
      const second = words.getUint32(i + 4, true);
      crc = t7[first & 255] ^ t6[(first >>> 8) & 255] ^ t5[(first >>> 16) & 255] ^ t4[first >>> 24]
          ^ t3[second & 255] ^ t2[(second >>> 8) & 255] ^ t1[(second >>> 16) & 255] ^ t0[second >>> 24];
    }
    for (; i < bytes.length; i++) {
      crc = (crc >>> 8) ^ t0[(crc ^ bytes[i]) & 255];
    }
    return (crc ^ max32) >>> 0;
  }

  function cleanPart(part) {
    const name = part
      .replace(/^[a-z]:/i, "")
      .replace(/[\p{Cc}]/gu, "")
      .replace(/[<>:"|?*\ud800-\udfff]/gu, "_")
      .trim()
      .replace(/[. ]+$/, "");
    // Windows reserves these device names even when they have an extension.
    return /^(con|prn|aux|nul|com[1-9¹²³]|lpt[1-9¹²³]) *(\.|$)/i.test(name) ? "_" + name : name;
  }

  function archiveName(folder) {
    const name = folder && cleanPart(folder.replace(/[\\/]/g, "_"));
    return (name || "Hopper files") + ".zip";
  }

  function uniquePaths(paths) {
    const folders = new Map();
    const used = new Set();
    const nextSuffix = new Map();

    function claim(prefix, name, isFile) {
      // Treat names that differ only in case as collisions for Windows.
      let path = prefix + name;
      const dot = isFile ? name.lastIndexOf(".") : -1;
      const stem = dot > 0 ? name.slice(0, dot) : name;
      const extension = dot > 0 ? name.slice(dot) : "";
      const key = (prefix + stem + "\0" + extension).toLowerCase();
      let suffix = nextSuffix.get(key) ?? 2;
      while (used.has(path.toLowerCase())) {
        path = `${prefix}${stem} (${suffix++})${extension}`;
      }
      nextSuffix.set(key, suffix);
      used.add(path.toLowerCase());
      return path;
    }

    return paths.map(path => {
      const parts = path.split(/[\\/]/).map(cleanPart).filter(Boolean);
      const file = parts.pop() ?? "file";
      let prefix = "";
      for (const folder of parts) {
        const key = (prefix + folder).toLowerCase();
        if (!folders.has(key)) {
          folders.set(key, claim(prefix, folder, false) + "/");
        }
        prefix = folders.get(key);
      }
      return claim(prefix, file, true);
    });
  }

  // ZIP stores a date and time in two 16-bit fields, with two-second precision.
  // ZIP readers interpret these fields as local time.
  function dosDate(lastModified) {
    const earliest = new Date(1980, 0, 1).getTime();
    const latest = new Date(2107, 11, 31, 23, 59, 58).getTime();
    const time = new Date(Math.max(earliest, Math.min(latest, lastModified ?? earliest)));
    const date = ((time.getFullYear() - 1980) << 9) | ((time.getMonth() + 1) << 5) | time.getDate();
    const clock = (time.getHours() << 11) | (time.getMinutes() << 5) | (time.getSeconds() >> 1);
    return (date << 16) | clock;
  }

  function zip64Size(size) {
    // 0xffffffff is reserved as the marker for a ZIP64 field.
    return size >= max32;
  }

  function extraSize(values) {
    return values.length ? 4 + 8 * values.length : 0;
  }

  function writeZip64Extra(header, at, values) {
    if (values.length) {
      header.setUint16(at, 1, true); // ZIP64 extra field ID
      header.setUint16(at + 2, 8 * values.length, true);
      for (const [i, value] of values.entries()) {
        header.setBigUint64(at + 4 + 8 * i, BigInt(value), true);
      }
    }
  }

  function localHeader({ name, size, date, crc, offset }) {
    // The two sizes are equal because the file is stored without compression.
    const values = zip64Size(size) ? [size, size] : [];
    const extra = extraSize(values);
    const bytes = new Uint8Array(30 + name.length + extra);
    const header = new DataView(bytes.buffer);
    header.setUint32(0, 0x04034b50, true);
    header.setUint16(4, extra || zip64Size(offset) ? 45 : 20, true);
    header.setUint16(6, utf8, true);
    header.setUint32(10, date, true);
    header.setUint32(14, crc, true);
    header.setUint32(18, Math.min(size, max32), true);
    header.setUint32(22, Math.min(size, max32), true);
    header.setUint16(26, name.length, true);
    header.setUint16(28, extra, true);
    bytes.set(name, 30);
    writeZip64Extra(header, 30 + name.length, values);
    return bytes;
  }

  function centralHeader({ name, size, date, crc, offset }) {
    const values = zip64Size(size) ? [size, size] : [];
    if (zip64Size(offset)) {
      values.push(offset);
    }
    const extra = extraSize(values);
    const bytes = new Uint8Array(46 + name.length + extra);
    const header = new DataView(bytes.buffer);
    const version = extra ? 45 : 20;
    header.setUint32(0, 0x02014b50, true);
    header.setUint16(4, version, true);
    header.setUint16(6, version, true);
    header.setUint16(8, utf8, true);
    header.setUint32(12, date, true);
    header.setUint32(16, crc, true);
    header.setUint32(20, Math.min(size, max32), true);
    header.setUint32(24, Math.min(size, max32), true);
    header.setUint16(28, name.length, true);
    header.setUint16(30, extra, true);
    header.setUint32(42, Math.min(offset, max32), true);
    bytes.set(name, 46);
    writeZip64Extra(header, 46 + name.length, values);
    return bytes;
  }

  function zip64EndRecords(count, size, offset) {
    const bytes = new Uint8Array(56 + 20);
    const end = new DataView(bytes.buffer, 0, 56);
    end.setUint32(0, 0x06064b50, true);
    end.setBigUint64(4, 44n, true); // size of this record after the signature and size fields
    end.setUint16(12, 45, true);
    end.setUint16(14, 45, true);
    end.setBigUint64(24, BigInt(count), true);
    end.setBigUint64(32, BigInt(count), true);
    end.setBigUint64(40, BigInt(size), true);
    end.setBigUint64(48, BigInt(offset), true);

    const locator = new DataView(bytes.buffer, 56);
    locator.setUint32(0, 0x07064b50, true);
    locator.setBigUint64(8, BigInt(offset + size), true);
    locator.setUint32(16, 1, true); // one disk
    return bytes;
  }

  function endRecords(count, size, offset) {
    const bytes = new Uint8Array(22);
    const end = new DataView(bytes.buffer);
    end.setUint32(0, 0x06054b50, true);
    end.setUint16(8, Math.min(count, max16), true);
    end.setUint16(10, Math.min(count, max16), true);
    end.setUint32(12, Math.min(size, max32), true);
    end.setUint32(16, Math.min(offset, max32), true);
    return count >= max16 || zip64Size(size) || zip64Size(offset)
      ? [zip64EndRecords(count, size, offset), bytes]
      : [bytes];
  }

  // [local header][file] ... [central directory][ZIP64 end + locator?][end]
  // Each local header needs its CRC before its file. Reading one slice at a
  // time bounds memory during that pass. The final Blob joins the small headers
  // and the original file references, and can be sliced at any byte for resume.
  async function makeZip(entries, { onProgress = () => {}, signal } = {}) {
    if (entries.length === 0 || entries.length > maxFiles) {
      throw new Error(`Choose between 1 and ${maxFiles.toLocaleString("en-US")} files for a ZIP.`);
    }
    const names = uniquePaths(entries.map(entry => entry.path)).map(path => encoder.encode(path));
    if (names.some(name => name.length > max16)) {
      throw new Error("A file path is too long for a ZIP. Choose a folder closer to the files.");
    }
    const total = entries.reduce((sum, { file }) => sum + file.size, 0);
    const parts = [];
    const directory = [];
    let offset = 0;
    let directorySize = 0;
    let read = 0;

    signal?.throwIfAborted();
    for (const [i, { file }] of entries.entries()) {
      let crc = 0;
      for (let start = 0; start < file.size; start += chunkSize) {
        signal?.throwIfAborted();
        const buffer = await file.slice(start, start + chunkSize).arrayBuffer();
        signal?.throwIfAborted();
        crc = crc32(new Uint8Array(buffer), crc);
        read += buffer.byteLength;
        onProgress(read, total);
      }
      const entry = { name: names[i], size: file.size, date: dosDate(file.lastModified), crc, offset };
      const local = localHeader(entry);
      const central = centralHeader(entry);
      parts.push(local, file);
      directory.push(central);
      offset += local.length + file.size;
      directorySize += central.length;
    }

    signal?.throwIfAborted();
    const end = endRecords(entries.length, directorySize, offset);
    return new Blob([...parts, ...directory, ...end], { type: "application/zip" });
  }

  if (typeof module !== "undefined" && module.exports) {
    module.exports = { makeZip, archiveName, uniquePaths, crc32, dosDate, localHeader, centralHeader, endRecords };
  }
  return { makeZip, maxFiles, archiveName };
})();
