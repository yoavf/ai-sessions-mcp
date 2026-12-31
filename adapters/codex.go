package adapters

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// CodexAdapter implements SessionAdapter for OpenAI Codex CLI sessions.
// Codex stores sessions as JSONL files in ~/.codex/sessions and ~/.codex/archived_sessions
// Files are named rollout-*.jsonl, or rollout-*.jsonl.zst once compressed, and
// contain structured log entries.
type CodexAdapter struct {
	homeDir string

	// scans remembers how far each rollout has been read, by its uncompressed
	// name. Rollouts are only ever appended to, so listing sessions again
	// reads just the new part.
	// scanMu is held while scanning, so overlapping requests share one pass.
	scanMu sync.Mutex
	scans  map[string]*codexScan
}

// codexScan is the metadata found in the first offset bytes of a rollout.
type codexScan struct {
	info   sessionInfo
	offset int64
	stat   os.FileInfo
	// latest also covers a last line that was still incomplete.
	latest sessionInfo
}

// NewCodexAdapter creates a new Codex CLI session adapter.
func NewCodexAdapter() (*CodexAdapter, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("failed to get home directory: %w", err)
	}
	return &CodexAdapter{homeDir: homeDir}, nil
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

// sessionInfo holds parsed information about a Codex session.
type sessionInfo struct {
	ID                    string
	CWD                   string
	FirstUserMessage      string
	FirstMessageTimestamp string
	SessionMetaTimestamp  string
	FilePath              string
	UserMessageCount      int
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
	codexHome := filepath.Join(c.homeDir, ".codex")
	sessionDirs := []string{
		filepath.Join(codexHome, "sessions"),
		filepath.Join(codexHome, "archived_sessions"),
	}

	// If no project path specified, list sessions from ALL projects
	if projectPath == "" {
		return c.listAllSessions(sessionDirs, limit)
	}

	// Get absolute path and resolve symlinks
	projectPath, err := filepath.Abs(projectPath)
	if err != nil {
		return nil, fmt.Errorf("failed to get absolute path: %w", err)
	}
	projectPath, err = filepath.EvalSymlinks(projectPath)
	if err != nil {
		projectPath, _ = filepath.Abs(projectPath) // Fallback if symlink resolution fails
	}

	// Find all rollout files
	var allFiles []string
	for _, dir := range sessionDirs {
		files, err := c.findRolloutFiles(dir)
		if err != nil {
			continue // Skip directories that don't exist
		}
		allFiles = append(allFiles, files...)
	}

	if len(allFiles) == 0 {
		return []Session{}, nil
	}

	// Parse each file and filter by project path
	var sessions []Session
	for _, file := range allFiles {
		info, err := c.scanRolloutFile(file)
		if err != nil || !info.CWDMatches(projectPath) {
			continue
		}

		session := Session{
			ID:               info.ID,
			Source:           "codex",
			ProjectPath:      projectPath,
			FirstMessage:     info.FirstUserMessage,
			UserMessageCount: info.UserMessageCount,
			FilePath:         info.FilePath,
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

// listAllSessions lists sessions from all projects.
func (c *CodexAdapter) listAllSessions(sessionDirs []string, limit int) ([]Session, error) {
	var allFiles []string
	for _, dir := range sessionDirs {
		files, err := c.findRolloutFiles(dir)
		if err != nil {
			continue
		}
		allFiles = append(allFiles, files...)
	}

	if len(allFiles) == 0 {
		return []Session{}, nil
	}

	var allSessions []Session
	for _, file := range allFiles {
		info, err := c.scanRolloutFile(file)
		if err != nil || info.CWD == "" {
			continue
		}

		session := Session{
			ID:               info.ID,
			Source:           "codex",
			ProjectPath:      info.CWD,
			FirstMessage:     info.FirstUserMessage,
			UserMessageCount: info.UserMessageCount,
			FilePath:         info.FilePath,
		}

		// Parse timestamp
		tsStr := info.FirstMessageTimestamp
		if tsStr == "" {
			tsStr = info.SessionMetaTimestamp
		}
		if ts, err := parseCodexTimestamp(tsStr); err == nil {
			session.Timestamp = ts
		}

		allSessions = append(allSessions, session)
	}

	// Sort by timestamp (newest first)
	sort.Slice(allSessions, func(i, j int) bool {
		return allSessions[i].Timestamp.After(allSessions[j].Timestamp)
	})

	return allSessions, nil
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

// wantCodexMetadata selects the records that describe a session: its metadata,
// and the user messages that are counted.
func wantCodexMetadata(head []byte) bool {
	h := parseRecordHead(head, "payload")
	return h.Type == "session_meta" || h.Type == "turn_context" ||
		isCodexMessage(h) && (h.NestedRole == "" || h.NestedRole == "user")
}

// scanRolloutFile reads a Codex rollout file to extract session information,
// resuming from the previous scan if the file has only grown since.
func (c *CodexAdapter) scanRolloutFile(filePath string) (*sessionInfo, error) {
	c.scanMu.Lock()
	defer c.scanMu.Unlock()

	key := plainRolloutPath(filePath)
	scan := c.scans[key]
	if scan != nil {
		stat, err := os.Stat(filePath)
		if err != nil {
			return nil, fmt.Errorf("failed to read rollout file: %w", err)
		}
		if !os.SameFile(stat, scan.stat) || stat.Size() < scan.stat.Size() {
			scan = nil // Replaced or rewritten: start over
		} else if stat.Size() == scan.stat.Size() && stat.ModTime().Equal(scan.stat.ModTime()) {
			info := scan.latest
			info.FilePath = filePath // It may have switched form while being opened
			return &info, nil
		} else if isCompressed(filePath) {
			scan = nil // Compressed files are never appended to
		}
	}
	if scan == nil {
		scan = &codexScan{info: sessionInfo{FilePath: filePath}}
	}

	content, stat, err := openRollout(filePath, scan.offset)
	if err != nil {
		return nil, fmt.Errorf("failed to read rollout file: %w", err)
	}
	defer content.Close()

	next := codexScan{info: scan.info, stat: stat}
	next.latest = next.info
	reader := newJSONLReader(content, wantCodexMetadata)
	for {
		record, err := reader.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("error scanning rollout file: %w", err)
		}
		if !record.complete {
			// Read this line again next time, when it may be finished.
			reader.offset -= record.size
			next.latest = next.info
			c.applyRecord(&next.latest, record)
			break
		}
		c.applyRecord(&next.info, record)
		next.latest = next.info
	}
	next.offset = scan.offset + reader.offset

	if c.scans == nil {
		c.scans = make(map[string]*codexScan)
	}
	c.scans[key] = &next
	info := next.latest
	return &info, nil
}

// applyRecord updates session information from one rollout record.
func (c *CodexAdapter) applyRecord(info *sessionInfo, record jsonlRecord) {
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

// setCWD records the first working directory seen, resolved to its real path.
func (info *sessionInfo) setCWD(payload map[string]interface{}) {
	cwd, ok := payload["cwd"].(string)
	if !ok || info.CWD != "" {
		return
	}
	if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
		info.CWD = resolved
	} else {
		info.CWD = filepath.Clean(cwd)
	}
}

// rolloutID returns a rollout's session ID, normally from its first line.
func rolloutID(filePath string) (string, error) {
	content, _, err := openRollout(filePath, 0)
	if err != nil {
		return "", err
	}
	defer content.Close()

	reader := newJSONLReader(content, func(head []byte) bool {
		h := parseRecordHead(head, "payload")
		return h.Type == "" || h.Type == "session_meta"
	})
	for {
		record, err := reader.next()
		if err != nil {
			return "", err
		}
		var entry codexEntry
		if record.tooLarge || json.Unmarshal(record.data, &entry) != nil || entry.Type != "session_meta" {
			continue
		}
		if id, ok := entry.Payload["id"].(string); ok && id != "" {
			return id, nil
		}
	}
}

// CWDMatches checks if the session's CWD matches the target path.
func (info *sessionInfo) CWDMatches(targetPath string) bool {
	if info.CWD == "" {
		return false
	}
	return info.CWD == targetPath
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
	// Find the session file by scanning all rollout files
	codexHome := filepath.Join(c.homeDir, ".codex")
	sessionDirs := []string{
		filepath.Join(codexHome, "sessions"),
		filepath.Join(codexHome, "archived_sessions"),
	}

	var sessionFile string
	for _, dir := range sessionDirs {
		files, err := c.findRolloutFiles(dir)
		if err != nil {
			continue
		}

		for _, file := range files {
			if id, err := rolloutID(file); err == nil && id == sessionID {
				sessionFile = file
				break
			}
		}

		if sessionFile != "" {
			break
		}
	}

	if sessionFile == "" {
		return nil, fmt.Errorf("session not found: %s", sessionID)
	}

	return collectPage(page, pageSize, func(visit func(Message) error) error {
		return c.visitRollout(sessionFile, visit)
	})
}

// VisitMessages implements MessageVisitor.
func (c *CodexAdapter) VisitMessages(session Session, visit func(Message) error) error {
	return c.visitRollout(session.FilePath, visit)
}

// visitRollout reads the messages of a Codex rollout file one at a time.
func (c *CodexAdapter) visitRollout(filePath string, visit func(Message) error) error {
	content, _, err := openRollout(filePath, 0)
	if err != nil {
		return fmt.Errorf("failed to open rollout file: %w", err)
	}
	defer content.Close()

	reader := newJSONLReader(content, func(head []byte) bool {
		return isCodexMessage(parseRecordHead(head, "payload"))
	})
	for {
		record, err := reader.next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("error reading rollout file: %w", err)
		}
		message, ok := c.parseMessage(record)
		if !ok {
			continue
		}
		if err := visit(message); err != nil {
			return err
		}
	}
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
			return c.visitRollout(session.FilePath, visit)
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
