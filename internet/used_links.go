package internet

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
	"sync"
	"time"

	"hopper/relay"
)

const (
	// keepUsed is how long a used link stays refused. It matches the hour the
	// relay keeps outcomes in memory.
	keepUsed = time.Hour

	compactAfter = 10_000
)

type usedLink struct {
	state   string
	expires time.Time
}

// UsedLinks remembers which link IDs were used, in a file, so that a restart
// does not reopen them. It is the relay's Outcomes plug-in (see relay.Options):
// the relay calls Save when a transfer ends and Lookup for an ID it does not
// know. The file holds a hash of each ID, never the ID itself, so it cannot be
// used to open a link.
type UsedLinks struct {
	// The mutex covers both the map and the file, so that an append cannot
	// race a rewrite. The file belongs to one Hopper process.
	mu        sync.Mutex
	path      string
	keep      time.Duration
	entries   map[[sha256.Size]byte]usedLink
	lines     int
	compactAt int
	dirty     bool // an append failed, so the next write should save the whole map
}

// Hash the ID so the file never contains a working link.
func linkHash(id string) [sha256.Size]byte {
	return sha256.Sum256([]byte(id))
}

// OpenUsedLinks reads the file at path, keeps the lines that have not expired
// and writes them back. It opens the file for appending first, so a wrong path
// fails loudly at startup instead of at the first finished transfer.
func OpenUsedLinks(path string) (*UsedLinks, error) {
	info, err := os.Lstat(path)
	if err == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("state file %q must be a regular file", path)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	f := &UsedLinks{path: path, keep: keepUsed, entries: make(map[[sha256.Size]byte]usedLink)}
	if err := errors.Join(f.read(file), file.Close()); err != nil {
		return nil, fmt.Errorf("read state file %q: %w", path, err)
	}
	if err := f.rewrite(); err != nil {
		return nil, fmt.Errorf("rewrite state file %q: %w", path, err)
	}
	for hash, entry := range f.entries {
		f.forget(hash, entry)
	}
	return f, nil
}

// Lookup returns the saved final state of an ID, or "" if there is none.
func (f *UsedLinks) Lookup(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.entries[linkHash(id)].state
}

// Save records that a transfer ended. The outcome stays in memory even if the
// disk write fails, and a later rewrite can recover it.
func (f *UsedLinks) Save(id, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	hash := linkHash(id)
	entry := usedLink{state, time.Now().Add(f.keep)}
	f.entries[hash] = entry
	f.forget(hash, entry)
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

// forget sets an alarm that drops an entry when it expires.
func (f *UsedLinks) forget(hash [sha256.Size]byte, entry usedLink) {
	time.AfterFunc(time.Until(entry.expires), func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.entries[hash] == entry {
			delete(f.entries, hash)
		}
	})
}

func (f *UsedLinks) read(file io.Reader) error {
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
	if !relay.IsFinalState(parts[1]) {
		return hash, entry, false
	}
	expires, err := time.Parse(time.RFC3339Nano, parts[2])
	return hash, usedLink{parts[1], expires}, err == nil
}

func writeUsedLink(w io.Writer, hash [sha256.Size]byte, entry usedLink) error {
	_, err := fmt.Fprintf(w, "%x %s %s\n", hash, entry.state, entry.expires.UTC().Format(time.RFC3339Nano))
	return err
}

func (f *UsedLinks) append(hash [sha256.Size]byte, entry usedLink) error {
	// Appending adds one line at the end without rewriting older outcomes.
	file, err := os.OpenFile(f.path, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	return errors.Join(writeUsedLink(file, hash, entry), file.Close())
}

func (f *UsedLinks) rewrite() error {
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

func (f *UsedLinks) writeLive(file *os.File) (int, error) {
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
