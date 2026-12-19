"use strict";

// The browser gets one function. The block and header helpers are also
// available to the Node tests.
var qrMatrix = (() => {
  // Level M. Larger versions split the message into blocks so damage in
  // one part of the image is spread across several error-correction blocks.
  const versions = [
    { data: [16], checks: 10, centers: [] },
    { data: [28], checks: 16, centers: [6, 18] },
    { data: [44], checks: 26, centers: [6, 22] },
    { data: [32, 32], checks: 18, centers: [6, 26] },
    { data: [43, 43], checks: 24, centers: [6, 30] },
    { data: [27, 27, 27, 27], checks: 16, centers: [6, 34] },
    { data: [31, 31, 31, 31], checks: 18, centers: [6, 22, 38] },
    { data: [38, 38, 39, 39], checks: 22, centers: [6, 24, 42] },
    { data: [36, 36, 36, 37, 37], checks: 22, centers: [6, 26, 46] },
    { data: [43, 43, 43, 43, 44], checks: 26, centers: [6, 28, 50] },
  ];

  const bit = (number, index) => Boolean((number >>> index) & 1);

  function encode(text) {
    const bytes = new TextEncoder().encode(text);
    const utf8 = bytes.some((byte) => byte >= 128);
    for (const [index, spec] of versions.entries()) {
      const version = index + 1;
      const countBits = version < 10 ? 8 : 16;
      const capacity = spec.data.reduce((total, size) => total + size, 0);
      const needed = (utf8 ? 12 : 0) + 4 + countBits + bytes.length * 8;
      if (needed <= capacity * 8) {
        const data = dataCodewords(bytes, utf8, countBits, capacity);
        return bestMatrix(version, spec.centers, interleave(data, spec));
      }
    }
    throw new RangeError("The link is too long for a QR code.");
  }

  // Write the mode, byte count and message bits. Fill the remaining room
  // with a terminator, zero bits up to a byte boundary, and pad bytes.
  function dataCodewords(bytes, utf8, countBits, capacity) {
    const bits = [];
    function add(number, width) {
      for (let i = width - 1; i >= 0; i--) {
        bits.push(Number(bit(number, i)));
      }
    }
    if (utf8) {
      add(0b0111, 4); // ECI tells the reader which character set to use.
      add(26, 8);     // UTF-8
    }
    add(0b0100, 4); // byte mode
    add(bytes.length, countBits);
    for (const byte of bytes) {
      add(byte, 8);
    }
    add(0, Math.min(4, capacity * 8 - bits.length));
    add(0, (8 - bits.length % 8) % 8);

    const data = [];
    for (let i = 0; i < bits.length; i += 8) {
      data.push(parseInt(bits.slice(i, i + 8).join(""), 2));
    }
    for (let padding = 0; data.length < capacity; padding++) {
      data.push(padding % 2 === 0 ? 0xec : 0x11);
    }
    return data;
  }

  // In QR's byte arithmetic, XOR adds and 0x11d reduces a product to a byte.
  function multiply(a, b) {
    let product = 0;
    while (b !== 0) {
      if (b & 1) {
        product ^= a;
      }
      b >>>= 1;
      a <<= 1;
      if (a & 0x100) {
        a ^= 0x11d;
      }
    }
    return product;
  }

  // Reed–Solomon adds check bytes. Build the divisor, divide the data with
  // room for the checks, and keep the remainder. A reader uses those check
  // bytes to fix modules that were read incorrectly.
  function reedSolomon(data, checks) {
    let divisor = [1];
    let root = 1;
    for (let i = 0; i < checks; i++) {
      const next = [...divisor, 0];
      for (const [j, coefficient] of divisor.entries()) {
        next[j + 1] ^= multiply(coefficient, root);
      }
      divisor = next;
      root = multiply(root, 2);
    }
    const work = new Uint8Array(data.length + checks);
    work.set(data);
    for (let i = 0; i < data.length; i++) {
      const leading = work[i];
      for (const [j, coefficient] of divisor.entries()) {
        work[i + j] ^= multiply(coefficient, leading);
      }
    }
    return work.slice(data.length);
  }

  // Take one byte from each block in turn, first the data, then the checks.
  function interleave(data, spec) {
    let start = 0;
    const blocks = spec.data.map((length) => {
      const block = data.slice(start, start + length);
      start += length;
      return block;
    });
    const checks = blocks.map((block) => reedSolomon(block, spec.checks));
    const result = [];
    for (const group of [blocks, checks]) {
      for (let i = 0; i < Math.max(...group.map((block) => block.length)); i++) {
        for (const block of group) {
          if (i < block.length) {
            result.push(block[i]);
          }
        }
      }
    }
    return result;
  }

  // BCH adds redundancy to the small format and version headers, so the
  // reader can recover those separately from the message bytes.
  function withBCH(value, width, divisor) {
    const shifted = value << width;
    let remainder = shifted;
    for (let i = 31 - Math.clz32(shifted); i >= width; i--) {
      if (bit(remainder, i)) {
        remainder ^= divisor << (i - width);
      }
    }
    return shifted | remainder;
  }

  function formatBits(level, mask) {
    const levelBits = { L: 1, M: 0, Q: 3, H: 2 };
    return withBCH((levelBits[level] << 3) | mask, 10, 0x537) ^ 0x5412;
  }

  function versionBits(version) {
    return withBCH(version, 12, 0x1f25);
  }

  // Mark the fixed modules first. The two timing lines help readers count
  // the grid, the three corner squares orient it, and the smaller alignment
  // squares help a reader straighten a tilted or curved image.
  function fixedModules(version, centers) {
    const size = 17 + 4 * version;
    const matrix = Array.from({ length: size }, () => Array(size).fill(null));
    for (let i = 8; i < size - 8; i++) {
      matrix[6][i] = matrix[i][6] = i % 2 === 0;
    }
    for (const [x, y] of [[3, 3], [size - 4, 3], [3, size - 4]]) {
      square(matrix, x, y, 4, (ring) => ring !== 2 && ring !== 4);
    }
    const last = centers.at(-1);
    for (const y of centers) {
      for (const x of centers) {
        if ((x === 6 && (y === 6 || y === last)) || (x === last && y === 6)) {
          continue; // this alignment square would cover a finder
        }
        square(matrix, x, y, 2, (ring) => ring !== 1);
      }
    }
    if (version >= 7) {
      const bits = versionBits(version);
      for (let i = 0; i < 18; i++) {
        const x = size - 11 + i % 3;
        const y = Math.floor(i / 3);
        matrix[y][x] = matrix[x][y] = bit(bits, i);
      }
    }
    return matrix;
  }

  function square(matrix, x, y, radius, color) {
    for (let dy = -radius; dy <= radius; dy++) {
      for (let dx = -radius; dx <= radius; dx++) {
        if (matrix[y + dy]?.[x + dx] !== undefined) {
          matrix[y + dy][x + dx] = color(Math.max(Math.abs(dx), Math.abs(dy)));
        }
      }
    }
  }

  function drawFormat(matrix, mask) {
    const size = matrix.length;
    const bits = formatBits("M", mask);
    for (let i = 0; i <= 5; i++) {
      matrix[i][8] = bit(bits, i);
    }
    matrix[7][8] = bit(bits, 6);
    matrix[8][8] = bit(bits, 7);
    matrix[8][7] = bit(bits, 8);
    for (let i = 9; i < 15; i++) {
      matrix[8][14 - i] = bit(bits, i);
    }
    for (let i = 0; i < 8; i++) {
      matrix[8][size - 1 - i] = bit(bits, i);
    }
    for (let i = 8; i < 15; i++) {
      matrix[size - 15 + i][8] = bit(bits, i);
    }
    matrix[size - 8][8] = true;
  }

  // A mask flips some message modules to break up patterns that make the
  // grid hard to scan. These are the eight rules a QR reader understands.
  const masks = [
    (x, y) => (x + y) % 2 === 0,
    (_x, y) => y % 2 === 0,
    (x, _y) => x % 3 === 0,
    (x, y) => (x + y) % 3 === 0,
    (x, y) => (Math.floor(y / 2) + Math.floor(x / 3)) % 2 === 0,
    (x, y) => (x * y) % 2 + (x * y) % 3 === 0,
    (x, y) => ((x * y) % 2 + (x * y) % 3) % 2 === 0,
    (x, y) => ((x + y) % 2 + (x * y) % 3) % 2 === 0,
  ];

  // Start at bottom right, zigzag up and down in pairs of columns, and
  // write only in empty modules. Any leftover modules start as zero bits.
  function placeData(matrix, codewords, mask) {
    const size = matrix.length;
    let index = 0;
    let up = true;
    for (let right = size - 1; right > 0; right -= 2) {
      if (right === 6) {
        right--; // skip the vertical timing line
      }
      for (let step = 0; step < size; step++) {
        const y = up ? size - 1 - step : step;
        for (let x = right; x >= right - 1; x--) {
          if (matrix[y][x] === null) {
            const dark = bit(codewords[Math.floor(index / 8)] ?? 0, 7 - index % 8);
            matrix[y][x] = dark !== mask(x, y);
            index++;
          }
        }
      }
      up = !up;
    }
  }

  function linePenalty(line) {
    const runs = [];
    let score = 0;
    for (let start = 0; start < line.length;) {
      let end = start + 1;
      while (end < line.length && line[end] === line[start]) {
        end++;
      }
      const length = end - start;
      if (length >= 5) {
        score += length - 2;
      }
      runs.push({ dark: line[start], length });
      start = end;
    }
    // A dark-light-dark-light-dark run with the finder's ratio can fool
    // a scanner when there is white space beside it, including the quiet zone.
    for (let i = 0; i + 4 < runs.length; i++) {
      const unit = runs[i].length;
      if (!runs[i].dark || runs[i + 1].length !== unit || runs[i + 2].length !== 3 * unit ||
          runs[i + 3].length !== unit || runs[i + 4].length !== unit) {
        continue;
      }
      const before = i < 2 ? 4 : runs[i - 1].length;
      const after = i + 6 >= runs.length ? 4 : runs[i + 5].length;
      if (before >= 4 || after >= 4) {
        score += 40;
      }
    }
    return score;
  }

  function penalty(matrix) {
    let score = 0;
    let dark = 0;
    for (const [y, row] of matrix.entries()) {
      score += linePenalty(row) + linePenalty(matrix.map((other) => other[y]));
      for (const [x, module] of row.entries()) {
        dark += Number(module);
        if (y > 0 && x > 0 && module === row[x - 1] &&
            module === matrix[y - 1][x] && module === matrix[y - 1][x - 1]) {
          score += 3; // same-color 2 by 2 square
        }
      }
    }
    const total = matrix.length ** 2;
    const imbalance = Math.abs(dark / total - 0.5);
    return score + 10 * Math.floor(imbalance / 0.05);
  }

  function bestMatrix(version, centers, codewords) {
    const fixed = fixedModules(version, centers);
    let best;
    let bestScore = Infinity;
    for (const [index, mask] of masks.entries()) {
      const matrix = fixed.map((row) => row.slice());
      drawFormat(matrix, index);
      placeData(matrix, codewords, mask);
      const score = penalty(matrix);
      if (score < bestScore) {
        best = matrix;
        bestScore = score;
      }
    }
    return best;
  }

  if (typeof module !== "undefined") {
    module.exports = { qrMatrix: encode, formatBits, versionBits, reedSolomon };
  }
  return encode;
})();
