package adapters

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// claudeScans remembers what each Claude session file contained.
type claudeScans = scanCache[claudeScan]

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

func (claudeScan) version() int { return claudeScansVersion }

type savedClaudeScans = savedScans[claudeScan]

// scanSession returns the metadata of a session file and the file's modification
// time, reading only what was added since the previous scan.
func (c *ClaudeAdapter) scanSession(filePath string) (claudeInfo, os.FileInfo, error) {
	entry := c.scans.file(filePath)
	if err := entry.lock(context.Background()); err != nil {
		return claudeInfo{}, nil, err
	}
	defer entry.unlock()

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
	c.scans.store(entry, next)
	return next.Latest, stat, nil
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
