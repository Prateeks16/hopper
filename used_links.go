package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const compactAfter = 10_000

type usedLink struct {
	state   string
	expires time.Time
}

// The relay's lock covers both the map and the file so an append cannot race
// a rewrite. The file belongs to one Hopper process.
type usedLinkFile struct {
	path      string
	entries   map[[sha256.Size]byte]usedLink
	lines     int
	compactAt int
	dirty     bool // an append failed, so the next write should save the whole map
	closed    bool // shutdown has written its final entries
}

// Hash the ID so the file never contains a working link.
func linkHash(id string) [sha256.Size]byte {
	return sha256.Sum256([]byte(id))
}

func (f *usedLinkFile) state(id string) string {
	if f == nil {
		return ""
	}
	return f.entries[linkHash(id)].state
}

// loadUsedLinks runs before any requests can arrive. Open with append access
// up front so a bad state path fails at startup.
func (rl *relay) loadUsedLinks(path string) error {
	if path == "" {
		return nil
	}
	info, err := os.Lstat(path)
	if err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("state file %q must be a regular file", path)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	store := &usedLinkFile{path: path, entries: make(map[[sha256.Size]byte]usedLink)}
	if err := errors.Join(store.read(file), file.Close()); err != nil {
		return fmt.Errorf("read state file %q: %w", path, err)
	}
	if err := store.rewrite(); err != nil {
		return fmt.Errorf("rewrite state file %q: %w", path, err)
	}

	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.usedLinks = store
	for hash, entry := range store.entries {
		rl.forgetUsedLink(hash, entry)
	}
	return nil
}

func (f *usedLinkFile) read(file io.Reader) error {
	reader := bufio.NewReader(file)
	now := time.Now()
	for line := 1; ; line++ {
		data, more, err := reader.ReadLine()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		hash, entry, valid := parseUsedLink(string(data))
		if more || !valid {
			log.Printf("used links: skipping corrupt line %d in %q", line, f.path)
			// ReadLine gives long lines in pieces. Skip the rest without
			// loading a potentially huge line into memory.
			for more {
				_, more, err = reader.ReadLine()
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return err
				}
			}
		} else if entry.expires.After(now) {
			f.entries[hash] = entry
		}
	}
}

func parseUsedLink(line string) (hash [sha256.Size]byte, entry usedLink, valid bool) {
	parts := strings.Fields(line)
	if len(parts) != 3 || len(parts[0]) != hex.EncodedLen(len(hash)) {
		return hash, entry, false
	}
	if _, err := hex.Decode(hash[:], []byte(parts[0])); err != nil {
		return hash, entry, false
	}
	switch parts[1] {
	case stateDelivered, stateFailed, stateCancelled, stateExpired, stateStopped:
		expires, err := time.Parse(time.RFC3339Nano, parts[2])
		return hash, usedLink{parts[1], expires}, err == nil
	}
	return hash, entry, false
}

func writeUsedLink(w io.Writer, hash [sha256.Size]byte, entry usedLink) error {
	_, err := fmt.Fprintf(w, "%x %s %s\n", hash, entry.state, entry.expires.UTC().Format(time.RFC3339Nano))
	return err
}

func (f *usedLinkFile) append(hash [sha256.Size]byte, entry usedLink) error {
	// Appending adds one line at the end without rewriting older outcomes.
	file, err := os.OpenFile(f.path, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	return errors.Join(writeUsedLink(file, hash, entry), file.Close())
}

func (f *usedLinkFile) rewrite() error {
	// Write beside the existing file so we can rename the completed copy
	// into place. A stop halfway through the write leaves the old file intact.
	temp, err := os.CreateTemp(filepath.Dir(f.path), ".hopper-used-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	lines, err := f.writeLive(temp)
	if err = errors.Join(err, temp.Close()); err != nil {
		return err
	}
	if err := os.Rename(temp.Name(), f.path); err != nil {
		return err
	}
	f.lines = lines
	// Allow room for new lines if most of the file is still live.
	f.compactAt = max(compactAfter, lines+compactAfter/2)
	f.dirty = false
	return nil
}

func (f *usedLinkFile) writeLive(file *os.File) (int, error) {
	writer := bufio.NewWriter(file)
	lines := 0
	now := time.Now()
	for hash, entry := range f.entries {
		if entry.expires.After(now) {
			if err := writeUsedLink(writer, hash, entry); err != nil {
				return lines, err
			}
			lines++
		}
	}
	if err := writer.Flush(); err != nil {
		return lines, err
	}
	return lines, file.Sync()
}

// saveUsedLink runs with the relay lock held. The outcome stays in memory
// even if the disk write fails, and a later rewrite can recover it.
func (rl *relay) saveUsedLink(id, state string) {
	f := rl.usedLinks
	if f.closed {
		return
	}
	hash := linkHash(id)
	entry := usedLink{state, time.Now().Add(rl.keepOutcome)}
	f.entries[hash] = entry
	rl.forgetUsedLink(hash, entry)
	if !f.dirty {
		if err := f.append(hash, entry); err != nil {
			log.Printf("used links: append to %q: %v", f.path, err)
			f.dirty = true
			return
		}
		f.lines++
	}
	if f.dirty || f.lines >= f.compactAt {
		if err := f.rewrite(); err != nil {
			log.Printf("used links: rewrite %q: %v", f.path, err)
		}
	}
}

func (rl *relay) forgetUsedLink(hash [sha256.Size]byte, entry usedLink) {
	time.AfterFunc(time.Until(entry.expires), func() {
		rl.mu.Lock()
		defer rl.mu.Unlock()
		if rl.usedLinks.entries[hash] == entry {
			delete(rl.usedLinks.entries, hash)
		}
	})
}

func (rl *relay) saveStoppedTransfers() {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if rl.usedLinks == nil {
		return
	}
	// A paused transfer can have no HTTP requests for Shutdown to wait for.
	// Save those and any transfers that ran out of shutdown grace.
	for id := range rl.records {
		rl.saveUsedLink(id, stateStopped)
	}
	rl.usedLinks.closed = true
}
