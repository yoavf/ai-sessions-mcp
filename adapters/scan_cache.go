package adapters

import (
	"context"
	"crypto/sha256"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

// Sessions add up to gigabytes, but few of them change between two listings.
// scanCache remembers what each file contained, so that listing again reads
// only what is new. It is also saved to disk, because every client starts its
// own server and the command line tool runs once per listing.
type scanCache[T savedScan] struct {
	// path is where scans are saved. Empty keeps them in memory only.
	path string

	load    sync.Once
	mu      sync.Mutex // guards files
	files   map[string]*scannedFile[T]
	changed atomic.Bool
	saving  sync.Mutex
}

// savedScan is what was found in one file. It is never modified once stored.
type savedScan interface {
	// version must increase when the fields or their meaning change.
	version() int
}

// scannedFile holds the last scan of one file.
type scannedFile[T savedScan] struct {
	// busy holds a token while scanning, so overlapping requests share one pass
	// over a file without waiting for each other's other files.
	busy chan struct{}
	scan atomic.Pointer[T]
}

func newScannedFile[T savedScan]() *scannedFile[T] {
	return &scannedFile[T]{busy: make(chan struct{}, 1)}
}

// lock waits for other scans of the file, unless the request is cancelled.
func (f *scannedFile[T]) lock(ctx context.Context) error {
	select {
	case f.busy <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *scannedFile[T]) unlock() { <-f.busy }

// savedScans is the file format. It is gob rather than JSON because a shortened
// first message can end in the middle of a character, which JSON would change.
type savedScans[T savedScan] struct {
	Version int
	Scans   map[string]T
}

// file returns the entry for a session file, creating it if needed.
func (c *scanCache[T]) file(filePath string) *scannedFile[T] {
	c.load.Do(c.read)
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.files[filePath]
	if entry == nil {
		entry = newScannedFile[T]()
		c.files[filePath] = entry
	}
	return entry
}

// store remembers the scan of a file, which must be locked.
func (c *scanCache[T]) store(entry *scannedFile[T], scan *T) {
	entry.scan.Store(scan)
	c.changed.Store(true)
}

// read loads the saved scans. Without them, or if they cannot be used, every
// file is simply read again.
func (c *scanCache[T]) read() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.files = make(map[string]*scannedFile[T])
	if c.path == "" {
		return
	}
	file, err := os.Open(c.path)
	if err != nil {
		return
	}
	defer file.Close()
	var saved savedScans[T]
	var current T
	if err := gob.NewDecoder(file).Decode(&saved); err != nil || saved.Version != current.version() {
		return
	}
	for path, scan := range saved.Scans {
		entry := newScannedFile[T]()
		entry.scan.Store(&scan)
		c.files[path] = entry
	}
}

// save writes the scans to disk if any changed since the last time. Several
// processes may do this at once. The last one wins, which is safe because each
// scan is checked against its file before it is used.
func (c *scanCache[T]) save() {
	if c.path == "" {
		return
	}
	c.saving.Lock()
	defer c.saving.Unlock()
	if !c.changed.Swap(false) {
		return
	}
	if err := c.write(); err != nil {
		log.Printf("Warning: could not save session metadata: %v", err)
	}
}

func (c *scanCache[T]) write() error {
	var current T
	saved := savedScans[T]{Version: current.version(), Scans: make(map[string]T)}
	c.mu.Lock()
	for path, entry := range c.files {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			delete(c.files, path)
		} else if scan := entry.scan.Load(); scan != nil {
			saved.Scans[path] = *scan
		}
	}
	c.mu.Unlock()

	dir := filepath.Dir(c.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// Only the user can read a file made by CreateTemp. Renaming it into place
	// means that no process ever sees a half-written file.
	file, err := os.CreateTemp(dir, filepath.Base(c.path)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := errors.Join(gob.NewEncoder(file).Encode(saved), file.Close()); err != nil {
		return fmt.Errorf("failed to write %s: %w", file.Name(), err)
	}
	return os.Rename(file.Name(), c.path)
}

// prefixHash identifies the first size bytes of a file by their start and end.
// Any edit that changes the length moves the end, so it is noticed too.
func prefixHash(file *os.File, size int64) ([sha256.Size]byte, error) {
	const sample = 4 << 10
	hash := sha256.New()
	head := io.NewSectionReader(file, 0, min(size, sample))
	tail := io.NewSectionReader(file, max(0, size-sample), min(size, sample))
	if _, err := io.Copy(hash, io.MultiReader(head, tail)); err != nil {
		return [sha256.Size]byte{}, err
	}
	return [sha256.Size]byte(hash.Sum(nil)), nil
}
