package adapters

import (
	"crypto/sha256"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
)

// Claude sessions add up to gigabytes, but few of them change between two
// listings. claudeScans remembers what each file contained, so that listing
// again reads only what is new. It is also saved to disk, because every client
// starts its own server and the command line tool runs once per listing.
type claudeScans struct {
	// path is where scans are saved. Empty keeps them in memory only.
	path string

	load    sync.Once
	mu      sync.Mutex // guards files
	files   map[string]*claudeFile
	changed atomic.Bool
	saving  sync.Mutex
}

// claudeFile holds the last scan of one session file.
type claudeFile struct {
	// mu is held while scanning, so overlapping requests share one pass over
	// a file without waiting for each other's other files.
	mu   sync.Mutex
	scan atomic.Pointer[claudeScan]
}

// claudeScan is the metadata found in a session file. It is never modified once
// stored. Increase claudeScansVersion when its fields or their meaning change.
type claudeScan struct {
	Size    int64
	ModTime int64 // in nanoseconds

	// Info covers the first Offset bytes, which are all complete lines.
	Info   claudeInfo
	Offset int64
	// Prefix identifies those bytes, to tell an append from a replacement.
	Prefix [sha256.Size]byte
	// Latest also covers a last line that was still incomplete.
	Latest claudeInfo
}

// claudeInfo is what a listing shows about a session. It stays empty for a
// session without user messages.
type claudeInfo struct {
	Summary          string
	FirstMessage     string
	ProjectPath      string
	UserMessageCount int
}

const claudeScansVersion = 1

// savedClaudeScans is the file format. It is gob rather than JSON because a
// shortened first message can end in the middle of a character, which JSON
// would change.
type savedClaudeScans struct {
	Version int
	Scans   map[string]claudeScan
}

// get returns the metadata of a session file and the file's modification time,
// reading only what was added since the previous scan.
func (c *claudeScans) get(filePath string) (claudeInfo, os.FileInfo, error) {
	entry := c.file(filePath)
	entry.mu.Lock()
	defer entry.mu.Unlock()

	previous := entry.scan.Load()
	if previous != nil {
		stat, err := os.Stat(filePath)
		if err != nil {
			return claudeInfo{}, nil, err
		}
		if stat.Size() == previous.Size && stat.ModTime().UnixNano() == previous.ModTime {
			return previous.Latest, stat, nil
		}
	}

	file, _, stat, err := openSnapshot(filePath, 0)
	if err != nil {
		return claudeInfo{}, nil, err
	}
	defer file.Close()

	next, err := scanClaudeFile(file, stat, previous)
	if err != nil {
		return claudeInfo{}, nil, err
	}
	entry.scan.Store(next)
	c.changed.Store(true)
	return next.Latest, stat, nil
}

// file returns the entry for a session file, creating it if needed.
func (c *claudeScans) file(filePath string) *claudeFile {
	c.load.Do(c.read)
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.files[filePath]
	if entry == nil {
		entry = &claudeFile{}
		c.files[filePath] = entry
	}
	return entry
}

// scanClaudeFile reads a session file up to the size in stat, continuing from
// the previous scan if the file has only been appended to.
func scanClaudeFile(file *os.File, stat os.FileInfo, previous *claudeScan) (*claudeScan, error) {
	next := &claudeScan{Size: stat.Size(), ModTime: stat.ModTime().UnixNano()}
	if previous != nil && next.Size > previous.Size {
		prefix, err := prefixHash(file, previous.Offset)
		if err != nil {
			return nil, err
		}
		if prefix == previous.Prefix {
			next.Info, next.Offset = previous.Info, previous.Offset
		}
	}

	if next.Offset == 0 {
		// Fast check: does this file contain ANY user messages? This is much
		// faster than JSON parsing and allows us to skip empty sessions early.
		found, err := readerContains(io.NewSectionReader(file, 0, next.Size), []byte(`"type":"user"`))
		if err != nil {
			return nil, err
		}
		if !found {
			next.Prefix, err = prefixHash(file, 0)
			return next, err
		}
	}

	reader := newJSONLReader(io.NewSectionReader(file, next.Offset, next.Size-next.Offset), func(head []byte) bool {
		if next.Info.ProjectPath == "" {
			return true // Any type of record can hold the project path
		}
		h := parseRecordHead(head, "message")
		return h.Type == "" || h.Type == "summary" || (h.Type == "user" && !h.Sidechain)
	})
	next.Latest = next.Info
	for {
		record, err := reader.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if !record.complete {
			// Read this line again next time, when it may be finished.
			reader.offset -= record.size
			next.Latest.applyRecord(record)
			break
		}
		next.Info.applyRecord(record)
		next.Latest = next.Info
	}
	next.Offset += reader.offset

	var err error
	next.Prefix, err = prefixHash(file, next.Offset)
	return next, err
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

// applyRecord updates session information from one transcript record.
func (info *claudeInfo) applyRecord(record jsonlRecord) {
	if record.tooLarge {
		return // GetSession reports the omitted message
	}
	var msg claudeMessage
	if err := json.Unmarshal(record.data, &msg); err != nil {
		return // Skip malformed lines
	}

	if msg.Type == "summary" && msg.Summary != "" {
		info.Summary = msg.Summary
	}
	if info.ProjectPath == "" && msg.CWD != "" {
		info.ProjectPath = filepath.Clean(msg.CWD)
	}

	// Count user messages, but not sidechain messages (like "Warmup")
	if msg.Type != "user" || msg.IsSidechain {
		return
	}

	// Handle both old and new message formats
	content := msg.Content
	if msg.Message != nil {
		content = msg.Message.Content
	}

	// Skip empty messages, caveat messages, slash commands, and other system messages
	firstLine := extractFirstLineFromClaudeContent(content)
	trimmed := strings.TrimSpace(firstLine)
	if trimmed == "" ||
		strings.HasPrefix(trimmed, "Caveat:") ||
		strings.HasPrefix(trimmed, "<command-name>") ||
		strings.HasPrefix(trimmed, "<bash-input>") ||
		strings.HasPrefix(trimmed, "<local-command-stdout>") ||
		(strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]")) {
		return
	}

	info.UserMessageCount++
	if info.FirstMessage == "" {
		// Cloned so the remembered line does not keep the whole message alive.
		info.FirstMessage = strings.Clone(firstLine)
	}
}

// read loads the saved scans. Without them, or if they cannot be used, every
// file is simply read again.
func (c *claudeScans) read() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.files = make(map[string]*claudeFile)
	if c.path == "" {
		return
	}
	file, err := os.Open(c.path)
	if err != nil {
		return
	}
	defer file.Close()
	var saved savedClaudeScans
	if err := gob.NewDecoder(file).Decode(&saved); err != nil || saved.Version != claudeScansVersion {
		return
	}
	for path, scan := range saved.Scans {
		entry := &claudeFile{}
		entry.scan.Store(&scan)
		c.files[path] = entry
	}
}

// save writes the scans to disk if any changed since the last time. Several
// processes may do this at once. The last one wins, which is safe because each
// scan is checked against its file before it is used.
func (c *claudeScans) save() {
	if c.path == "" {
		return
	}
	c.saving.Lock()
	defer c.saving.Unlock()
	if !c.changed.Swap(false) {
		return
	}
	if err := c.write(); err != nil {
		log.Printf("Warning: could not save Claude session metadata: %v", err)
	}
}

func (c *claudeScans) write() error {
	saved := savedClaudeScans{Version: claudeScansVersion, Scans: make(map[string]claudeScan)}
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
