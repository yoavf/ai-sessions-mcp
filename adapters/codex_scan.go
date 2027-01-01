package adapters

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// sessionInfo holds parsed information about a Codex session.
type sessionInfo struct {
	ID                    string
	CWD                   string // as recorded, until scanSession resolves it
	FirstUserMessage      string
	FirstMessageTimestamp string
	SessionMetaTimestamp  string
	UserMessageCount      int
}

// codexScan is the metadata found in a rollout, or in its first End bytes.
type codexScan struct {
	Size    int64 // of the file on disk, which may be compressed
	ModTime int64 // in nanoseconds
	End     int64

	// Info covers the first Offset bytes, which are all complete lines.
	Info   sessionInfo
	Offset int64
	// Prefix identifies those bytes, to tell an append from a replacement. It
	// is not set for a compressed file, as those are never appended to.
	Prefix [sha256.Size]byte
	// Latest also covers a last line that was still incomplete.
	Latest sessionInfo
}

func (codexScan) version() int { return 1 }

// codexHeader is the header of a rollout, with no ID if it has none.
type codexHeader struct {
	Size    int64
	ModTime int64 // in nanoseconds
	Header  rolloutHeader
}

func (codexHeader) version() int { return 1 }

var errNoHeader = errors.New("rollout has no session metadata")

// saveScans writes to disk what was learned about the rollouts.
func (c *CodexAdapter) saveScans() {
	c.headers.save()
	c.scans.save()
}

// fileUnchanged reports whether a file still has the given size and time.
func fileUnchanged(path string, size, modTime int64) bool {
	stat, err := os.Stat(path)
	return err == nil && stat.Size() == size && stat.ModTime().UnixNano() == modTime
}

// readHeader returns a rollout's metadata, normally from its first line.
func (c *CodexAdapter) readHeader(ctx context.Context, path string) (rolloutHeader, error) {
	entry := c.headers.file(path)
	if err := entry.lock(ctx); err != nil {
		return rolloutHeader{}, err
	}
	defer entry.unlock()

	saved := entry.scan.Load()
	if saved == nil || !fileUnchanged(path, saved.Size, saved.ModTime) {
		var err error
		if saved, err = scanHeader(ctx, path); err != nil {
			return rolloutHeader{}, err
		}
		c.headers.store(entry, saved)
	}
	if saved.Header.ID == "" {
		return rolloutHeader{}, errNoHeader
	}
	return saved.Header, nil
}

func scanHeader(ctx context.Context, path string) (*codexHeader, error) {
	content, err := openRollout(path, 0)
	if err != nil {
		return nil, err
	}
	defer content.Close()
	found := &codexHeader{Size: content.info.Size(), ModTime: content.info.ModTime().UnixNano()}
	reader := newJSONLReader(contextReader{ctx, content}, func(head []byte) bool {
		h := parseRecordHead(head, "payload")
		return h.Type == "" || h.Type == "session_meta"
	})
	for {
		record, err := reader.next()
		if errors.Is(err, io.EOF) {
			return found, nil
		}
		if err != nil {
			return nil, err
		}
		var line struct {
			Type    string        `json:"type"`
			Payload rolloutHeader `json:"payload"`
		}
		if record.tooLarge || json.Unmarshal(record.data, &line) != nil || line.Type != "session_meta" || line.Payload.ID == "" {
			continue
		}
		found.Header = line.Payload
		return found, nil
	}
}

// wantCodexMetadata selects the records that describe a session: its metadata,
// and the user messages that are counted.
func wantCodexMetadata(head []byte) bool {
	h := parseRecordHead(head, "payload")
	return h.Type == "session_meta" || h.Type == "turn_context" ||
		isCodexMessage(h) && (h.NestedRole == "" || h.NestedRole == "user")
}

// scanRollout reads part of a Codex rollout to extract session information,
// resuming from the previous scan if the file has only grown since.
func (c *CodexAdapter) scanRollout(ctx context.Context, part rolloutPart) (sessionInfo, error) {
	entry := c.scans.file(part.path)
	if err := entry.lock(ctx); err != nil {
		return sessionInfo{}, err
	}
	defer entry.unlock()

	previous := entry.scan.Load()
	if previous != nil && previous.End != part.end {
		previous = nil
	}
	if previous != nil && fileUnchanged(part.path, previous.Size, previous.ModTime) {
		return previous.Latest, nil
	}

	content, next, err := resumeRollout(part, previous)
	if err != nil {
		return sessionInfo{}, fmt.Errorf("failed to read rollout file: %w", err)
	}
	defer content.Close()

	resumed := next.Offset
	reader := newJSONLReader(contextReader{ctx, content}, wantCodexMetadata)
	for {
		record, err := reader.next()
		if errors.Is(err, io.EOF) {
			next.Latest = next.Info
			break
		}
		if err != nil {
			if ctx.Err() == nil || content.plain == nil {
				return sessionInfo{}, fmt.Errorf("error scanning rollout file: %w", err)
			}
			// Cancelled. Keep what was read as the scan of a shorter file, so
			// that even the longest rollout gets finished by trying again.
			next.Offset = resumed + reader.offset
			next.Size, next.ModTime = next.Offset, -1
			if next.Prefix, err = prefixHash(content.plain, next.Offset); err == nil {
				c.scans.store(entry, next)
			}
			return sessionInfo{}, ctx.Err()
		}
		if !record.complete {
			// Read this line again next time, when it may be finished.
			reader.offset -= record.size
			next.Latest = next.Info
			next.Latest.applyRecord(record)
			break
		}
		next.Info.applyRecord(record)
	}
	next.Offset = resumed + reader.offset
	if content.plain != nil {
		if next.Prefix, err = prefixHash(content.plain, next.Offset); err != nil {
			return sessionInfo{}, fmt.Errorf("failed to read rollout file: %w", err)
		}
	}
	c.scans.store(entry, next)
	return next.Latest, nil
}

// resumeRollout opens part of a rollout where the previous scan stopped, or at
// the start if the file is not a longer version of the one scanned then. The
// scan it returns is to be completed with what follows.
func resumeRollout(part rolloutPart, previous *codexScan) (*rolloutContent, *codexScan, error) {
	newScan := func(content *rolloutContent) *codexScan {
		return &codexScan{Size: content.info.Size(), ModTime: content.info.ModTime().UnixNano(), End: part.end}
	}
	if previous != nil && previous.Offset > 0 && !isCompressed(part.path) {
		content, err := part.open(previous.Offset)
		if err == nil {
			if content.plain != nil && content.info.Size() > previous.Size {
				if prefix, err := prefixHash(content.plain, previous.Offset); err == nil && prefix == previous.Prefix {
					next := newScan(content)
					next.Info, next.Offset = previous.Info, previous.Offset
					return content, next, nil
				}
			}
			content.Close()
		}
	}
	content, err := part.open(0)
	if err != nil {
		return nil, nil, err
	}
	return content, newScan(content), nil
}

// applyRecord updates session information from one rollout record.
func (info *sessionInfo) applyRecord(record jsonlRecord) {
	if record.tooLarge {
		return // GetSession reports the omitted message
	}
	var entry codexEntry
	if err := json.Unmarshal(record.data, &entry); err != nil {
		return // Skip malformed lines
	}

	switch entry.Type {
	case "session_meta":
		info.setCWD(entry.Payload)
		if id, ok := entry.Payload["id"].(string); ok && info.ID == "" {
			info.ID = id
		}
		if ts, ok := entry.Payload["timestamp"].(string); ok && info.SessionMetaTimestamp == "" {
			info.SessionMetaTimestamp = ts
		}

	case "turn_context":
		info.setCWD(entry.Payload)

	case "response_item":
		if entry.Payload["type"] != "message" || entry.Payload["role"] != "user" {
			return
		}
		content, ok := entry.Payload["content"].([]interface{})
		if !ok {
			return
		}
		var c CodexAdapter
		text := c.stripSessionPrefixes(c.extractUserText(content))
		if text == "" {
			return
		}

		info.UserMessageCount++
		if info.FirstUserMessage == "" {
			// Cloned so the cached line does not keep the whole message alive.
			info.FirstUserMessage = strings.Clone(c.extractFirstLine(text))
			info.FirstMessageTimestamp = entry.Timestamp
			if info.FirstMessageTimestamp == "" {
				info.FirstMessageTimestamp = info.SessionMetaTimestamp
			}
		}
	}
}

// setCWD records the first working directory seen.
func (info *sessionInfo) setCWD(payload map[string]interface{}) {
	if cwd, ok := payload["cwd"].(string); ok && info.CWD == "" {
		info.CWD = cwd
	}
}

// resolveCWD returns the real path of a recorded working directory. It is not
// part of the saved scan, as directories can be moved or linked elsewhere.
func resolveCWD(cwd string) string {
	if cwd == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
		return resolved
	}
	return filepath.Clean(cwd)
}

// CWDMatches checks if the session's CWD matches the target path.
func (info *sessionInfo) CWDMatches(targetPath string) bool {
	if info.CWD == "" {
		return false
	}
	return info.CWD == targetPath
}
