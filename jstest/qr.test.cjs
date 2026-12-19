"use strict";

const assert = require("node:assert/strict");
const { test } = require("node:test");
const { qrMatrix, formatBits, versionBits, reedSolomon } = require("../web/static/qr.js");

function binaryRemainder(value, divisor) {
  const width = divisor.toString(2).length;
  while (value !== 0 && value.toString(2).length >= width) {
    value ^= divisor << (value.toString(2).length - width);
  }
  return value;
}

test("every format word has the right level, mask and BCH check bits", () => {
  for (const [level, prefix] of [["L", 0b01], ["M", 0b00], ["Q", 0b11], ["H", 0b10]]) {
    for (let mask = 0; mask < 8; mask++) {
      const code = formatBits(level, mask);
      assert.ok(Number.isInteger(code) && code >= 0 && code < 2 ** 15);
      const word = code ^ 0b101010000010010;
      assert.equal(word >>> 10, prefix * 8 + mask);
      assert.equal(binaryRemainder(word, 0b10100110111), 0, `${level} mask ${mask}`);
    }
  }
});

// Use a carryless product followed by a separate modulus for the test.
function fieldProduct(a, b) {
  let result = 0;
  for (let n = 0; n < 8; n++) {
    if ((a >>> n) & 1) {
      result ^= b << n;
    }
  }
  return binaryRemainder(result, 0x11d);
}

test("Reed–Solomon matches a published block and the full block divides evenly", () => {
  // Version 1-M example from https://www.thonky.com/qr-code-tutorial/error-correction-coding
  const data = [32, 91, 11, 120, 209, 114, 220, 77, 67, 64, 236, 17, 236, 17, 236, 17];
  const checks = [...reedSolomon(data, 10)];
  assert.deepEqual(checks, [196, 35, 39, 119, 235, 215, 231, 226, 93, 23]);

  // Published generator coefficients as powers of 2, highest degree first.
  const powers = [0, 251, 67, 46, 61, 118, 70, 64, 94, 32, 45];
  const exp = [1];
  while (exp.length < 255) {
    exp.push(fieldProduct(exp.at(-1), 2));
  }
  const divisor = powers.map((power) => exp[power]);
  const dividend = [...data, ...checks];
  while (dividend.length >= divisor.length) {
    const leading = dividend.shift();
    for (let i = 1; i < divisor.length; i++) {
      dividend[i - 1] ^= fieldProduct(leading, divisor[i]);
    }
  }
  assert.deepEqual(dividend, Array(10).fill(0));
});

function squareAt(matrix, x, y, rows) {
  for (const [offset, row] of rows.entries()) {
    assert.equal(matrix[y + offset].slice(x, x + row.length).map(Number).join(""), row);
  }
}

function readBits(bits) {
  return bits.reduce((value, dark, i) => value + Number(dark) * 2 ** i, 0);
}

for (const [version, length, centers] of [
  [1, 14, []],
  [2, 15, [6, 18]],
  [7, 107, [6, 22, 38]],
  [10, 181, [6, 28, 50]],
]) {
  test(`version ${version} has the fixed patterns and matching format copies`, () => {
    const matrix = qrMatrix("a".repeat(length));
    const size = 17 + 4 * version;
    assert.equal(matrix.length, size);
    assert.ok(matrix.every((row) => row.length === size && row.every((bit) => typeof bit === "boolean")));

    const finder = ["1111111", "1000001", "1011101", "1011101", "1011101", "1000001", "1111111"];
    squareAt(matrix, 0, 0, finder);
    squareAt(matrix, size - 7, 0, finder);
    squareAt(matrix, 0, size - 7, finder);
    assert.ok(matrix[7].slice(0, 8).every((bit) => bit === false));
    for (let i = 8; i < size - 8; i++) {
      // An alignment pattern with a center on the timing line takes precedence.
      if (centers.slice(1, -1).some((center) => Math.abs(center - i) <= 2)) {
        continue;
      }
      assert.equal(matrix[6][i], i % 2 === 0);
      assert.equal(matrix[i][6], i % 2 === 0);
    }
    const last = centers.at(-1);
    const alignment = ["11111", "10001", "10101", "10001", "11111"];
    for (const y of centers) {
      for (const x of centers) {
        if ((x === 6 && (y === 6 || y === last)) || (x === last && y === 6)) {
          continue;
        }
        squareAt(matrix, x - 2, y - 2, alignment);
      }
    }

    assert.equal(matrix[size - 8][8], true);
    const topLeft = readBits([
      ...[0, 1, 2, 3, 4, 5, 7, 8].map((y) => matrix[y][8]),
      ...[7, 5, 4, 3, 2, 1, 0].map((x) => matrix[8][x]),
    ]);
    const farCorners = readBits([
      ...matrix[8].slice(-8).reverse(),
      ...matrix.slice(-7).map((row) => row[8]),
    ]);
    const formatWord = topLeft ^ 0x5412;
    assert.equal(topLeft, farCorners);
    assert.equal(formatWord >>> 13, 0, "error correction level M");
    assert.equal(binaryRemainder(formatWord, 0x537), 0);
  });
}

test("versions 7 through 10 carry both correct version BCH words", () => {
  const lengths = [107, 123, 153, 181];
  assert.equal(versionBits(7), 0b000111110010010100);
  for (const [i, length] of lengths.entries()) {
    const version = i + 7;
    const matrix = qrMatrix("a".repeat(length));
    const size = matrix.length;
    const topRight = matrix.slice(0, 6).flatMap((row) => row.slice(size - 11, size - 8));
    const bottomLeft = matrix[0].slice(0, 6).flatMap((_, x) =>
      matrix.slice(size - 11, size - 8).map((row) => row[x]));
    const word = readBits(topRight);
    assert.equal(word, readBits(bottomLeft));
    assert.equal(word >>> 12, version);
    assert.equal(binaryRemainder(word, 0x1f25), 0);
  }
});

test("version 1 matches the published 'Twas brillig symbol", () => {
  // The published symbol uses level M and mask 3. Read the 26 bytes in
  // its version 1 layout and compare with the source's unmasked diagram.
  // https://en.wikiversity.org/wiki/Reed%E2%80%93Solomon_codes_for_coders#Message_data
  const matrix = qrMatrix("'Twas brillig");
  assert.equal(matrix.length, 21);
  const format = readBits([...matrix[8].slice(-8).reverse(), ...matrix.slice(-7).map((row) => row[8])]);
  assert.equal(format, 0b101101101001011);

  const bits = [];
  for (const [pair, right] of [20, 18, 16, 14, 12, 10, 8, 5, 3, 1].entries()) {
    for (let i = 0; i < 21; i++) {
      const y = pair % 2 === 0 ? 20 - i : i;
      for (const x of [right, right - 1]) {
        const corner = (y <= 8 && (x <= 8 || x >= 13)) || (y >= 13 && x <= 8);
        if (!corner && y !== 6) {
          bits.push(Number(matrix[y][x] !== ((x + y) % 3 === 0)));
        }
      }
    }
  }
  assert.equal(bits.length, 208);
  const codewords = [];
  for (let i = 0; i < bits.length; i += 8) {
    codewords.push(parseInt(bits.slice(i, i + 8).join(""), 2).toString(16).padStart(2, "0"));
  }
  assert.equal(codewords.join(" "),
    "40 d2 75 47 76 17 32 06 27 26 96 c6 c6 96 70 ec bc 2a 90 13 6b af ef fd 4b e0");
});

test("the smallest supported version is chosen using UTF-8 byte length", () => {
  const asciiLimits = [14, 26, 42, 62, 84, 106, 122, 152, 180, 213];
  let minimum = 0;
  for (const [i, limit] of asciiLimits.entries()) {
    const size = 21 + i * 4;
    assert.equal(qrMatrix("a".repeat(minimum)).length, size);
    assert.equal(qrMatrix("a".repeat(limit)).length, size);
    minimum = limit + 1;
  }
  assert.equal(qrMatrix("é".repeat(6)).length, 21);
  assert.equal(qrMatrix("é".repeat(7)).length, 25);
  assert.equal(qrMatrix("é".repeat(106)).length, 57);
  assert.throws(() => qrMatrix("a".repeat(214)), /too long for a QR code/);
  assert.throws(() => qrMatrix("é".repeat(107)), /too long for a QR code/);
});
