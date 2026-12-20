package internet

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestBrowserEncryptionOpensInGo(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is required for the browser encryption compatibility test")
	}
	dir := t.TempDir()
	const recordSize = 64 << 10
	for _, tc := range []struct {
		name string
		size int
	}{{"empty", 0}, {"full record", recordSize}, {"several records", 2*recordSize + 73}} {
		t.Run(tc.name, func(t *testing.T) {
			script := `
const fs = require("node:fs");
const path = require("node:path");
const { createHash } = require("node:crypto");
const crypt = require("../web/static/crypt.js");
const [dir, size] = process.argv.slice(1);
(async () => {
  const plaintext = Uint8Array.from({ length: Number(size) }, (_, i) => i % 251);
  const linkKey = crypt.randomToken();
  const keys = await crypt.deriveKeys(linkKey);
  const wire = await crypt.encryptRange(new Blob([plaintext]), keys.data, 0, crypt.ciphertextSize(plaintext.length));
  fs.writeFileSync(path.join(dir, "wire"), wire);
  fs.writeFileSync(path.join(dir, "key"), Buffer.from(linkKey, "base64url"));
  fs.writeFileSync(path.join(dir, "sha256"), createHash("sha256").update(plaintext).digest());
})().catch(error => { console.error(error); process.exitCode = 1; });
`
			if out, err := exec.CommandContext(t.Context(), node, "-e", script, dir, fmt.Sprint(tc.size)).CombinedOutput(); err != nil {
				t.Fatalf("encrypt in Node: %v\n%s", err, out)
			}
			read := func(name string) []byte {
				b, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
			dataKey, err := hkdf.Key(sha256.New, read("key"), nil, "hopper v1 data", 32)
			if err != nil {
				t.Fatal(err)
			}
			block, err := aes.NewCipher(dataKey)
			if err != nil {
				t.Fatal(err)
			}
			gcm, err := cipher.NewGCM(block)
			if err != nil {
				t.Fatal(err)
			}
			wire := read("wire")
			count := max(1, (tc.size+recordSize-1)/recordSize)
			if len(wire) != tc.size+count*gcm.Overhead() {
				t.Fatalf("unexpected wire length %d", len(wire))
			}
			hash := sha256.New()
			for index := range count {
				var nonce [12]byte
				binary.BigEndian.PutUint64(nonce[:8], uint64(index))
				last := index == count-1
				if last {
					binary.BigEndian.PutUint32(nonce[8:], 1)
				}
				length := min(recordSize+gcm.Overhead(), len(wire))
				record, err := gcm.Open(nil, nonce[:], wire[:length], nil)
				if err != nil {
					t.Fatalf("open record %d: %v", index, err)
				}
				if last {
					binary.BigEndian.PutUint32(nonce[8:], 0)
					if _, err := gcm.Open(nil, nonce[:], wire[:length], nil); err == nil {
						t.Fatal("Go opened the last record without its last flag")
					}
				}
				hash.Write(record)
				wire = wire[length:]
			}
			if !bytes.Equal(hash.Sum(nil), read("sha256")) {
				t.Fatal("Go plaintext SHA-256 differs from the original")
			}
		})
	}
}
