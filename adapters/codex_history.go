package adapters

import (
	"encoding/json"
	"io"
	"math"
	"path/filepath"
	"slices"
	"strings"
)

// Reverting a Codex session to an earlier turn leaves its rollout as it is and
// continues in a new one, named rollout-<time>-<session>_<rollout>.jsonl, with
// the same session ID. The new rollout's metadata says how much of the earlier
// one still applies; whatever follows that point was undone.

// rolloutHeader is the part of a rollout's metadata that places it in a session.
type rolloutHeader struct {
	ID          string       `json:"id"`
	ForkedFrom  string       `json:"forked_from_id"`
	HistoryBase *historyBase `json:"history_base"`
}

// historyBase points to the end of the history a rollout continues from.
type historyBase struct {
	// RolloutID is called thread_id for historical reasons. It is the last ID
	// in the file name, which for a reverted session is not the session ID.
	RolloutID string `json:"thread_id"`
	EndOffset int64  `json:"end_byte_offset"`
}

// rolloutPart is the stretch of a rollout, from its start to end, that belongs
// to a session.
type rolloutPart struct {
	path string
	end  int64
}

const wholeRollout = math.MaxInt64

// open opens the part for reading from offset.
func (p rolloutPart) open(offset int64) (*rolloutContent, error) {
	content, err := openRollout(p.path, offset)
	if err != nil {
		return nil, err
	}
	content.Reader = io.LimitReader(content.Reader, max(0, p.end-offset))
	return content, nil
}

// rolloutName orders the rollouts of a session by age, as names start with the
// time of creation, and is the same for both forms of a rollout.
func rolloutName(path string) string {
	return strings.TrimSuffix(filepath.Base(plainRolloutPath(path)), ".jsonl")
}

// hasRolloutID reports whether a file name carries the given rollout ID.
func hasRolloutID(path, id string) bool {
	name := rolloutName(path)
	return id != "" && (strings.HasSuffix(name, "-"+id) || strings.HasSuffix(name, "_"+id))
}

// rolloutFiles returns all rollouts, active ones first.
func (c *CodexAdapter) rolloutFiles() []string {
	var all []string
	for _, dir := range []string{"sessions", "archived_sessions"} {
		// A directory that does not exist has no rollouts
		if files, err := c.findRolloutFiles(filepath.Join(c.homeDir, ".codex", dir)); err == nil {
			all = append(all, files...)
		}
	}
	return all
}

// currentRollouts returns the newest rollout of each session.
func (c *CodexAdapter) currentRollouts(files []string) []string {
	var current []string
	index := make(map[string]int)
	for _, file := range files {
		header, err := c.readHeader(file)
		if err != nil {
			current = append(current, file) // Nothing to group it by
			continue
		}
		i, ok := index[header.ID]
		if !ok {
			index[header.ID] = len(current)
			current = append(current, file)
		} else if rolloutName(file) > rolloutName(current[i]) {
			current[i] = file
		}
	}
	return current
}

// sessionParts returns the parts that make up the session whose newest rollout
// is given, oldest first. It reports false if an earlier part cannot be found.
// History a fork shares with the session it came from is not included.
func (c *CodexAdapter) sessionParts(current string) (parts []rolloutPart, complete bool) {
	parts = []rolloutPart{{path: current, end: wholeRollout}}
	header, err := c.readHeader(current)
	if err != nil || header.HistoryBase == nil {
		return parts, true
	}

	files := c.rolloutFiles()
	seen := []string{plainRolloutPath(current)}
	complete = true
	for base := header.HistoryBase; base != nil; {
		i := slices.IndexFunc(files, func(file string) bool { return hasRolloutID(file, base.RolloutID) })
		if i < 0 {
			complete = header.ForkedFrom != "" && base.RolloutID != header.ID
			break
		}
		earlier, err := c.readHeader(files[i])
		if err != nil || slices.Contains(seen, plainRolloutPath(files[i])) {
			complete = false
			break
		}
		if earlier.ID != header.ID {
			break
		}
		seen = append(seen, plainRolloutPath(files[i]))
		parts = append(parts, rolloutPart{path: files[i], end: base.EndOffset})
		base = earlier.HistoryBase
	}
	slices.Reverse(parts)
	return parts, complete
}

// readHeader returns a rollout's metadata, normally from its first line. It
// never changes, so it is read only once.
func (c *CodexAdapter) readHeader(path string) (rolloutHeader, error) {
	key := plainRolloutPath(path)
	c.headerMu.Lock()
	header, ok := c.headers[key]
	c.headerMu.Unlock()
	if ok {
		return header, nil
	}

	content, err := openRollout(path, 0)
	if err != nil {
		return rolloutHeader{}, err
	}
	defer content.Close()
	reader := newJSONLReader(content, func(head []byte) bool {
		h := parseRecordHead(head, "payload")
		return h.Type == "" || h.Type == "session_meta"
	})
	for {
		record, err := reader.next()
		if err != nil {
			return rolloutHeader{}, err
		}
		var entry struct {
			Type    string        `json:"type"`
			Payload rolloutHeader `json:"payload"`
		}
		if record.tooLarge || json.Unmarshal(record.data, &entry) != nil || entry.Type != "session_meta" || entry.Payload.ID == "" {
			continue
		}
		c.headerMu.Lock()
		defer c.headerMu.Unlock()
		if c.headers == nil {
			c.headers = make(map[string]rolloutHeader)
		}
		c.headers[key] = entry.Payload
		return entry.Payload, nil
	}
}
