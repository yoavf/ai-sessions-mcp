package adapters

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// CodexAdapter implements SessionAdapter for OpenAI Codex CLI sessions.
// Codex stores sessions as JSONL files in ~/.codex/sessions and ~/.codex/archived_sessions
// Files are named rollout-*.jsonl, or rollout-*.jsonl.zst once compressed, and
// contain structured log entries.
type CodexAdapter struct {
	homeDir string

	// headers and scans are apart so that finding a session does not have to
	// wait for a scan in progress.
	headers scanCache[codexHeader]
	scans   scanCache[codexScan]
}

// NewCodexAdapter creates a new Codex CLI session adapter.
func NewCodexAdapter() (*CodexAdapter, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("failed to get home directory: %w", err)
	}
	cacheDir := filepath.Join(homeDir, ".cache", "ai-sessions")
	return &CodexAdapter{
		homeDir: homeDir,
		headers: scanCache[codexHeader]{path: filepath.Join(cacheDir, "codex-headers.gob")},
		scans:   scanCache[codexScan]{path: filepath.Join(cacheDir, "codex-sessions.gob")},
	}, nil
}

// Name returns the adapter name.
func (c *CodexAdapter) Name() string {
	return "codex"
}

// codexEntry represents a single entry in a Codex rollout JSONL file.
type codexEntry struct {
	Type      string                 `json:"type"`
	Timestamp string                 `json:"timestamp,omitempty"`
	Payload   map[string]interface{} `json:"payload,omitempty"`
}

// parseCodexTimestamp parses timestamps produced by Codex rollout files.
func parseCodexTimestamp(ts string) (time.Time, error) {
	if ts == "" {
		return time.Time{}, fmt.Errorf("empty timestamp")
	}

	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
	}

	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, ts); err == nil {
			return parsed, nil
		}
	}

	return time.Time{}, fmt.Errorf("unsupported timestamp format: %s", ts)
}

// ListSessions returns all Codex sessions for the given project.
// If projectPath is empty, returns sessions from ALL projects.
func (c *CodexAdapter) ListSessions(projectPath string, limit int) ([]Session, error) {
	return c.ListSessionsContext(context.Background(), projectPath, limit)
}

// ListSessionsContext implements ContextLister. What was read before the
// request is cancelled is remembered, so trying again continues from there.
func (c *CodexAdapter) ListSessionsContext(ctx context.Context, projectPath string, limit int) ([]Session, error) {
	defer c.saveScans()
	if projectPath != "" {
		// Get absolute path and resolve symlinks
		absolute, err := filepath.Abs(projectPath)
		if err != nil {
			return nil, fmt.Errorf("failed to get absolute path: %w", err)
		}
		projectPath = absolute
		if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
			projectPath = resolved
		}
	}

	sessions := []Session{}
	for _, file := range c.currentRollouts(ctx, c.rolloutFiles()) {
		info, err := c.scanSession(ctx, file)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil || info.CWD == "" || projectPath != "" && !info.CWDMatches(projectPath) {
			continue
		}

		session := Session{
			ID:               info.ID,
			Source:           "codex",
			ProjectPath:      info.CWD,
			FirstMessage:     info.FirstUserMessage,
			UserMessageCount: info.UserMessageCount,
			FilePath:         file,
		}

		// Parse timestamp
		tsStr := info.FirstMessageTimestamp
		if tsStr == "" {
			tsStr = info.SessionMetaTimestamp
		}
		if ts, err := parseCodexTimestamp(tsStr); err == nil {
			session.Timestamp = ts
		}

		sessions = append(sessions, session)
	}

	// Sort by timestamp (newest first)
	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].Timestamp.After(sessions[j].Timestamp)
	})

	// Apply limit
	if limit > 0 && len(sessions) > limit {
		sessions = sessions[:limit]
	}

	return sessions, nil
}

// scanSession extracts the information of the session whose newest rollout is
// given, combining all of its parts.
func (c *CodexAdapter) scanSession(ctx context.Context, current string) (*sessionInfo, error) {
	parts, _ := c.sessionParts(ctx, current)
	var session sessionInfo
	for _, part := range parts {
		info, err := c.scanRollout(ctx, part)
		if err != nil {
			if part.path != current {
				continue // Still list the session; reading it reports the error
			}
			return nil, err
		}
		if session.ID == "" {
			session = info
			continue
		}
		session.UserMessageCount += info.UserMessageCount
		if session.CWD == "" {
			session.CWD = info.CWD
		}
		if session.FirstUserMessage == "" {
			session.FirstUserMessage = info.FirstUserMessage
			session.FirstMessageTimestamp = info.FirstMessageTimestamp
		}
	}
	session.CWD = resolveCWD(session.CWD)
	return &session, nil
}

// findRolloutFiles recursively finds all rollouts in a directory, compressed or
// not. A rollout present in both forms is about to lose one of them, and is
// returned once.
func (c *CodexAdapter) findRolloutFiles(root string) ([]string, error) {
	if _, err := os.Stat(root); os.IsNotExist(err) {
		return nil, err
	}

	var files []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // Skip inaccessible files
		}
		if info.IsDir() || !strings.HasPrefix(info.Name(), "rollout-") || !strings.HasSuffix(plainRolloutPath(info.Name()), ".jsonl") {
			return nil
		}
		if isCompressed(path) {
			if _, err := os.Stat(plainRolloutPath(path)); err == nil {
				return nil
			}
		}
		files = append(files, path)
		return nil
	})

	return files, err
}

// isCodexMessage reports whether a record is, or may be, a message. Most of a
// long rollout is tool output and "compacted" context snapshots, which can be
// very large.
func isCodexMessage(h recordHead) bool {
	return (h.Type == "" || h.Type == "response_item") &&
		(h.NestedType == "" || h.NestedType == "message")
}

// extractUserText extracts text from Codex content blocks.
func (c *CodexAdapter) extractUserText(content []interface{}) string {
	var parts []string
	for _, item := range content {
		if m, ok := item.(map[string]interface{}); ok {
			if itemType, ok := m["type"].(string); ok && itemType == "input_text" {
				if text, ok := m["text"].(string); ok {
					parts = append(parts, text)
				}
			}
		}
	}
	return strings.Join(parts, "")
}

// isSessionPrefix checks whether a user-role message is composed entirely of
// provider-local context envelopes.
func (c *CodexAdapter) isSessionPrefix(text string) bool {
	trimmed := strings.TrimSpace(text)
	return trimmed != "" && c.stripSessionPrefixes(trimmed) == ""
}

// stripSessionPrefixes removes provider-local XML envelopes from the start of
// a user-role message. Current Codex versions may concatenate several
// input_text blocks, such as recommended_plugins and environment_context, into
// one message. Returning any remainder preserves a real prompt that happens to
// share the same message record.
func (c *CodexAdapter) stripSessionPrefixes(text string) string {
	remaining := strings.TrimSpace(text)
	for remaining != "" {
		openingEnd := strings.IndexByte(remaining, '>')
		if openingEnd < 2 || remaining[0] != '<' || remaining[1] == '/' {
			break
		}

		opening := strings.TrimSpace(remaining[1:openingEnd])
		selfClosing := strings.HasSuffix(opening, "/")
		opening = strings.TrimSpace(strings.TrimSuffix(opening, "/"))
		nameEnd := strings.IndexAny(opening, " \t\r\n")
		if nameEnd >= 0 {
			opening = opening[:nameEnd]
		}
		if !isCodexContextEnvelope(opening) {
			break
		}

		if selfClosing {
			remaining = strings.TrimSpace(remaining[openingEnd+1:])
			continue
		}

		closingTag := "</" + strings.ToLower(opening) + ">"
		afterOpening := remaining[openingEnd+1:]
		closingStart := strings.Index(strings.ToLower(afterOpening), closingTag)
		if closingStart < 0 {
			break
		}
		remaining = strings.TrimSpace(afterOpening[closingStart+len(closingTag):])
	}
	return remaining
}

func isCodexContextEnvelope(name string) bool {
	normalized := strings.ReplaceAll(strings.ToLower(name), "-", "_")
	switch normalized {
	case "app_context",
		"bash_input",
		"bash_stderr",
		"bash_stdout",
		"codex_delegation",
		"collaboration_mode",
		"command_args",
		"command_message",
		"command_name",
		"environment_context",
		"in_app_browser_context",
		"local_command_caveat",
		"local_command_stderr",
		"local_command_stdout",
		"permissions",
		"realtime_delegation",
		"recommended_plugins",
		"skill",
		"system_reminder",
		"task_notification",
		"turn_aborted",
		"user_instructions":
		return true
	default:
		return false
	}
}

// extractFirstLine extracts the first non-empty line from text.
func (c *CodexAdapter) extractFirstLine(text string) string {
	lines := strings.Split(text, "\n")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			if len(trimmed) > 200 {
				return trimmed[:200] + "..."
			}
			return trimmed
		}
	}
	return ""
}

// GetSession retrieves the full content of a Codex session with pagination.
func (c *CodexAdapter) GetSession(sessionID string, page, pageSize int) ([]Message, error) {
	ctx := context.Background()
	defer c.saveScans()
	files := c.currentRollouts(ctx, c.rolloutFiles())
	i := slices.IndexFunc(files, func(file string) bool {
		header, err := c.readHeader(ctx, file)
		return err == nil && header.ID == sessionID
	})
	if i < 0 {
		return nil, fmt.Errorf("session not found: %s", sessionID)
	}

	return collectPage(page, pageSize, func(visit func(Message) error) error {
		_, err := c.visitSession(files[i], nil, visit)
		return err
	})
}

// VisitMessages implements MessageVisitor.
func (c *CodexAdapter) VisitMessages(session Session, visit func(Message) error) error {
	_, err := c.visitSession(session.FilePath, nil, visit)
	return err
}

// VisitMessagesFrom implements MessageResumer.
func (c *CodexAdapter) VisitMessagesFrom(session Session, mark ReadMark, visit func(Message) error) (ReadMark, error) {
	return c.visitSession(session.FilePath, mark, visit)
}

// codexMark is a position in the newest rollout of a session.
type codexMark struct {
	History string // identifies the rollouts of the session
	fileMark
}

// visitSession reads the messages of the session whose newest rollout is given,
// one at a time and across all of its parts, or only those that follow mark.
func (c *CodexAdapter) visitSession(current string, mark ReadMark, visit func(Message) error) (ReadMark, error) {
	parts, complete := c.sessionParts(context.Background(), current)
	next := codexMark{History: historyID(parts, complete)}
	earlier, newest := parts[:len(parts)-1], parts[len(parts)-1]
	var from fileMark
	if len(mark) > 0 {
		var previous codexMark
		if json.Unmarshal(mark, &previous) != nil || previous.History != next.History {
			return nil, ErrCannotResume
		}
		from = previous.fileMark
	} else {
		if !complete {
			if err := visit(missingHistoryMessage()); err != nil {
				return nil, err
			}
		}
		for _, part := range earlier {
			if _, _, err := c.visitRollout(part, fileMark{}, visit); err != nil {
				return nil, err
			}
		}
	}

	var resumable bool
	var err error
	if next.fileMark, resumable, err = c.visitRollout(newest, from, visit); !resumable {
		return nil, err
	}
	return encodeMark(next), err
}

// visitRollout reads the messages in part of a Codex rollout one at a time,
// starting at from. It returns where it stopped, and whether it is possible to
// continue from there.
func (c *CodexAdapter) visitRollout(part rolloutPart, from fileMark, visit func(Message) error) (next fileMark, resumable bool, err error) {
	if from.Offset > 0 && isCompressed(part.path) {
		return fileMark{}, false, ErrCannotResume // Never appended to
	}
	content, err := part.open(from.Offset)
	if err != nil {
		return fileMark{}, false, fmt.Errorf("failed to open rollout file: %w", err)
	}
	defer content.Close()
	if from.Offset > 0 && (content.plain == nil || !from.matches(content.plain, content.info)) {
		return fileMark{}, false, ErrCannotResume
	}

	reader := newJSONLReader(content, func(head []byte) bool {
		return isCodexMessage(parseRecordHead(head, "payload"))
	})
	resumable, err = visitRecords(reader, c.parseMessage, visit)
	if !resumable || content.plain == nil {
		return fileMark{}, false, err
	}
	next, markErr := newFileMark(content.plain, from.Offset+reader.offset)
	return next, markErr == nil, err
}

// parseMessage converts a rollout record, reporting false if it is not a
// message to show.
func (c *CodexAdapter) parseMessage(record jsonlRecord) (Message, bool) {
	if record.tooLarge {
		head := parseRecordHead(record.data, "payload")
		timestamp, _ := parseCodexTimestamp(head.Timestamp)
		return omittedMessage(head.NestedRole, timestamp, record.size, recordTooLargeReason()), true
	}

	var entry codexEntry
	if err := json.Unmarshal(record.data, &entry); err != nil {
		return Message{}, false
	}
	if entry.Type != "response_item" || entry.Payload["type"] != "message" {
		return Message{}, false
	}
	role, ok := entry.Payload["role"].(string)
	if !ok {
		return Message{}, false
	}

	message := Message{
		Role:     role,
		Metadata: make(map[string]interface{}),
	}
	if ts, err := parseCodexTimestamp(entry.Timestamp); err == nil {
		message.Timestamp = ts
	}
	if content, ok := entry.Payload["content"].([]interface{}); ok {
		if role == "user" {
			message.Content = c.extractUserText(content)
		} else {
			// For assistant messages, extract all text parts
			message.Content = c.extractAllText(content)
			message.Metadata["raw_content"] = content
		}
	}

	// Skip session prefix messages
	if role == "user" {
		message.Content = c.stripSessionPrefixes(message.Content)
		if message.Content == "" {
			return Message{}, false
		}
	}
	return message, true
}

// extractAllText extracts all text from content blocks (for assistant messages).
func (c *CodexAdapter) extractAllText(content []interface{}) string {
	var parts []string
	for _, item := range content {
		if m, ok := item.(map[string]interface{}); ok {
			if text, ok := m["text"].(string); ok {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// SearchSessions searches Codex sessions for the given query.
func (c *CodexAdapter) SearchSessions(projectPath, query string, limit int) ([]Session, error) {
	// List all sessions first
	sessions, err := c.ListSessions(projectPath, 0)
	if err != nil {
		return nil, err
	}

	query = strings.ToLower(query)
	var matches []Session

	for _, session := range sessions {
		// Check if query is in first message
		if strings.Contains(strings.ToLower(session.FirstMessage), query) {
			matches = append(matches, session)
			continue
		}

		// Search through full session content
		found, err := anyMessageContains(query, func(visit func(Message) error) error {
			return c.VisitMessages(session, visit)
		})
		if err != nil {
			continue
		}
		if found {
			matches = append(matches, session)
		}

		// Apply limit
		if limit > 0 && len(matches) >= limit {
			break
		}
	}

	return matches, nil
}
