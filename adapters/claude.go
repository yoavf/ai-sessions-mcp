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
	"time"
)

// ClaudeAdapter implements SessionAdapter for Claude Code CLI sessions.
// Claude Code stores sessions as JSONL files in ~/.claude/projects/[PROJECT_DIR]/
// where PROJECT_DIR is derived from the actual project path.
type ClaudeAdapter struct {
	homeDir string
}

// NewClaudeAdapter creates a new Claude Code session adapter.
// It automatically determines the user's home directory.
func NewClaudeAdapter() (*ClaudeAdapter, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("failed to get home directory: %w", err)
	}
	return &ClaudeAdapter{homeDir: homeDir}, nil
}

// Name returns the adapter name.
func (c *ClaudeAdapter) Name() string {
	return "claude"
}

// claudeMessage represents a single message entry in a Claude Code JSONL file.
type claudeMessage struct {
	Type        string                 `json:"type"`
	Summary     string                 `json:"summary,omitempty"`
	Role        string                 `json:"role,omitempty"`
	Content     interface{}            `json:"content,omitempty"`
	Message     *claudeNestedMessage   `json:"message,omitempty"` // Nested message format
	CWD         string                 `json:"cwd,omitempty"`
	LeafUUID    string                 `json:"leafUuid,omitempty"`
	IsSidechain bool                   `json:"isSidechain,omitempty"` // Skip sidechain messages
	Metadata    map[string]interface{} `json:"-"`                     // Capture any extra fields
}

// claudeNestedMessage represents the nested message structure in newer Claude Code format
type claudeNestedMessage struct {
	Role    string      `json:"role"`
	Content interface{} `json:"content"`
}

// projectDirName converts an absolute project path to Claude's directory naming format.
// Claude uses the path with slashes converted to hyphens.
func projectDirName(projectPath string) string {
	// Clean the path and replace slashes with hyphens
	cleaned := filepath.Clean(projectPath)
	return strings.ReplaceAll(cleaned, "/", "-")
}

// ListSessions returns all Claude Code sessions for the given project.
// If projectPath is empty, returns sessions from ALL projects.
func (c *ClaudeAdapter) ListSessions(projectPath string, limit int) ([]Session, error) {
	claudeProjectsDir := filepath.Join(c.homeDir, ".claude", "projects")

	// If no project path specified, list sessions from ALL projects
	if projectPath == "" {
		return c.listAllSessions(claudeProjectsDir, limit)
	}

	// Get absolute path
	projectPath, err := filepath.Abs(projectPath)
	if err != nil {
		return nil, fmt.Errorf("failed to get absolute path: %w", err)
	}

	// Convert to Claude's directory naming format
	dirName := projectDirName(projectPath)
	sessionsDir := filepath.Join(claudeProjectsDir, dirName)

	// Check if directory exists
	if _, err := os.Stat(sessionsDir); os.IsNotExist(err) {
		return []Session{}, nil // No sessions for this project
	}

	// Read all .jsonl files
	files, err := filepath.Glob(filepath.Join(sessionsDir, "*.jsonl"))
	if err != nil {
		return nil, fmt.Errorf("failed to list session files: %w", err)
	}

	return newestSessions(files, limit, func(filePath string) (Session, error) {
		return c.parseSessionMetadata(filePath, projectPath)
	}), nil
}

// newestSessions parses session files, newest first, until it has limit
// sessions. Session files can be very large, so the ones beyond the limit are
// not read. A limit of 0 means no limit.
func newestSessions(files []string, limit int, parse func(filePath string) (Session, error)) []Session {
	type sessionFile struct {
		path    string
		modTime time.Time
	}
	candidates := make([]sessionFile, 0, len(files))
	for _, path := range files {
		stat, err := os.Stat(path)
		if err != nil {
			continue
		}
		candidates = append(candidates, sessionFile{path, stat.ModTime()})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].modTime.After(candidates[j].modTime)
	})

	sessions := []Session{}
	for _, candidate := range candidates {
		if limit > 0 && len(sessions) == limit {
			break
		}
		session, err := parse(candidate.path)
		if err != nil {
			continue // Skip files we can't parse
		}
		sessions = append(sessions, session)
	}

	// A session may have been written to since its file was checked
	sort.SliceStable(sessions, func(i, j int) bool {
		return sessions[i].Timestamp.After(sessions[j].Timestamp)
	})
	return sessions
}

// listAllSessions lists sessions from all projects.
func (c *ClaudeAdapter) listAllSessions(claudeProjectsDir string, limit int) ([]Session, error) {
	// Check if projects directory exists
	if _, err := os.Stat(claudeProjectsDir); os.IsNotExist(err) {
		return []Session{}, nil
	}

	// Read all project directories
	projectDirs, err := os.ReadDir(claudeProjectsDir)
	if err != nil {
		return nil, fmt.Errorf("failed to read projects directory: %w", err)
	}

	var allFiles []string
	for _, dir := range projectDirs {
		if !dir.IsDir() {
			continue
		}
		files, err := filepath.Glob(filepath.Join(claudeProjectsDir, dir.Name(), "*.jsonl"))
		if err != nil {
			continue
		}
		allFiles = append(allFiles, files...)
	}

	return newestSessions(allFiles, limit, func(filePath string) (Session, error) {
		return c.parseSessionMetadata(filePath, filepath.Dir(filePath))
	}), nil
}

// parseSessionMetadata extracts metadata from a Claude Code session file.
// It streams the whole file to get the summary, the first user message and the
// number of user messages. Records over maxRecordBytes are left out of these;
// GetSession reports them as omitted messages.
func (c *ClaudeAdapter) parseSessionMetadata(filePath, projectPath string) (Session, error) {
	file, content, stat, err := openSnapshot(filePath, 0)
	if err != nil {
		return Session{}, fmt.Errorf("failed to read session file: %w", err)
	}
	defer file.Close()

	var session Session
	session.ID = strings.TrimSuffix(filepath.Base(filePath), ".jsonl")
	session.Source = "claude"
	session.ProjectPath = projectPath
	session.FilePath = filePath

	session.Timestamp = stat.ModTime()

	// Fast check: does this file contain ANY user messages?
	// We look for `"type":"user"` which appears in user message entries.
	// This is much faster than JSON parsing and allows us to skip empty sessions early.
	hasUserMessages, err := readerContains(content, []byte(`"type":"user"`))
	if err != nil {
		return Session{}, fmt.Errorf("failed to read session file: %w", err)
	}
	if !hasUserMessages {
		session.FirstMessage = "(Empty session)"
		session.UserMessageCount = 0
		return session, nil
	}

	// File has user messages - do full JSON parse to get exact count and first message
	foundFirstMessage := false
	userMessageCount := 0
	projectPathFromLog := ""
	reader := newJSONLReader(io.NewSectionReader(file, 0, stat.Size()), func(head []byte) bool {
		if projectPathFromLog == "" {
			return true // Any type of record can hold the project path
		}
		h := parseRecordHead(head, "message")
		return h.Type == "" || h.Type == "summary" || (h.Type == "user" && !h.Sidechain)
	})

	// Read through the file to find summary and first user message
	for {
		record, err := reader.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Session{}, fmt.Errorf("error reading session file: %w", err)
		}
		if record.tooLarge {
			continue
		}
		var msg claudeMessage
		if err := json.Unmarshal(record.data, &msg); err != nil {
			continue // Skip malformed lines
		}

		// Capture summary if available
		if msg.Type == "summary" && msg.Summary != "" {
			session.Summary = msg.Summary
		}

		if projectPathFromLog == "" && msg.CWD != "" {
			projectPathFromLog = filepath.Clean(msg.CWD)
		}

		// Capture first user message (skip system messages and sidechain messages)
		if msg.Type == "user" {
			// Skip sidechain messages (like "Warmup")
			if msg.IsSidechain {
				continue
			}

			// Handle both old and new message formats
			content := msg.Content
			if msg.Message != nil {
				content = msg.Message.Content
			}

			// Extract the text and check if it's a system message to skip
			firstLine := extractFirstLineFromClaudeContent(content)
			trimmed := strings.TrimSpace(firstLine)

			// Skip empty messages
			if trimmed == "" {
				continue
			}

			// Skip caveat messages, slash commands, and other system messages
			if strings.HasPrefix(trimmed, "Caveat:") ||
				strings.HasPrefix(trimmed, "<command-name>") ||
				strings.HasPrefix(trimmed, "<bash-input>") ||
				strings.HasPrefix(trimmed, "<local-command-stdout>") ||
				(strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]")) {
				// Skip and continue looking for the next user message
				continue
			}

			userMessageCount++

			if !foundFirstMessage {
				session.FirstMessage = firstLine
				foundFirstMessage = true
			}
		}
	}

	// If no valid first message was found, use a placeholder
	if session.FirstMessage == "" {
		session.FirstMessage = "(Empty session)"
	}

	if projectPathFromLog != "" {
		session.ProjectPath = projectPathFromLog
	}

	session.UserMessageCount = userMessageCount

	return session, nil
}

// stripSystemXMLTags removes system XML tags from the beginning of a message.
// These tags contain metadata that shouldn't be displayed as the first message.
func stripSystemXMLTags(text string) string {
	// List of system XML tags to strip from the beginning
	// (matches SYSTEM_XML_TAGS from claude-transcripts/src/components/TranscriptViewer.tsx)
	systemTags := []string{
		"ide_opened_file",
		"ide_selection",
		"ide_diagnostics",
		"post-tool-use-hook",
		"system-reminder",
		"user-prompt-submit-hook",
		"local-command-stdout",
	}

	for {
		trimmed := strings.TrimSpace(text)
		removed := false

		for _, tag := range systemTags {
			openTag := "<" + tag + ">"
			closeTag := "</" + tag + ">"

			if strings.HasPrefix(trimmed, openTag) {
				closeIdx := strings.Index(trimmed, closeTag)
				if closeIdx != -1 {
					trimmed = strings.TrimSpace(trimmed[closeIdx+len(closeTag):])
					removed = true
					break // Restart scanning with updated text
				}
			}
		}

		text = trimmed
		if !removed {
			break
		}
	}

	return text
}

// extractFirstLineFromClaudeContent extracts the first non-empty line from Claude content.
// It handles various content types (string, structured blocks, etc.) and strips system XML tags.
func extractFirstLineFromClaudeContent(content interface{}) string {
	switch v := content.(type) {
	case string:
		lines := strings.Split(v, "\n")
		for _, line := range lines {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" {
				// Strip system XML tags from the beginning
				trimmed = stripSystemXMLTags(trimmed)
				trimmed = strings.TrimSpace(trimmed)

				// If empty after stripping tags, continue to next line
				if trimmed == "" {
					continue
				}

				// Limit to 200 characters
				if len(trimmed) > 200 {
					return trimmed[:200] + "..."
				}
				return trimmed
			}
		}
	case []interface{}:
		// Claude sometimes uses structured content blocks
		for _, item := range v {
			if m, ok := item.(map[string]interface{}); ok {
				if text, ok := m["text"].(string); ok {
					return extractFirstLineFromClaudeContent(text)
				}
			}
		}
	case map[string]interface{}:
		if text, ok := v["text"].(string); ok {
			return extractFirstLineFromClaudeContent(text)
		}
	}
	return ""
}

// GetSession retrieves the full content of a Claude Code session with pagination.
func (c *ClaudeAdapter) GetSession(sessionID string, page, pageSize int) ([]Message, error) {
	// Find the session file
	// We need to search all project directories since we only have the session ID
	claudeDir := filepath.Join(c.homeDir, ".claude", "projects")
	projectDirs, err := os.ReadDir(claudeDir)
	if err != nil {
		return nil, fmt.Errorf("failed to read Claude projects directory: %w", err)
	}

	var sessionFile string
	for _, dir := range projectDirs {
		if !dir.IsDir() {
			continue
		}
		candidate := filepath.Join(claudeDir, dir.Name(), sessionID+".jsonl")
		if _, err := os.Stat(candidate); err == nil {
			sessionFile = candidate
			break
		}
	}

	if sessionFile == "" {
		return nil, fmt.Errorf("session not found: %s", sessionID)
	}

	return collectPage(page, pageSize, func(visit func(Message) error) error {
		return c.visitTranscript(sessionFile, visit)
	})
}

// VisitMessages implements MessageVisitor.
func (c *ClaudeAdapter) VisitMessages(session Session, visit func(Message) error) error {
	return c.visitTranscript(session.FilePath, visit)
}

// visitTranscript reads the messages of a Claude Code session file one at a time.
func (c *ClaudeAdapter) visitTranscript(filePath string, visit func(Message) error) error {
	file, content, _, err := openSnapshot(filePath, 0)
	if err != nil {
		return fmt.Errorf("failed to open session file: %w", err)
	}
	defer file.Close()

	reader := newJSONLReader(content, func(head []byte) bool {
		h := parseRecordHead(head, "message")
		return !h.Sidechain && (h.Type == "" || h.Type == "user" || h.Type == "assistant")
	})
	for {
		record, err := reader.next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("error reading session file: %w", err)
		}
		message, ok := parseClaudeMessage(record)
		if !ok {
			continue
		}
		if err := visit(message); err != nil {
			return err
		}
	}
}

// parseClaudeMessage converts a transcript record, reporting false if it is not
// a message to show.
func parseClaudeMessage(record jsonlRecord) (Message, bool) {
	if record.tooLarge {
		head := parseRecordHead(record.data, "message")
		role := head.NestedRole
		if role == "" {
			role = head.Type
		}
		return omittedMessage(role, time.Time{}, record.size, recordTooLargeReason()), true
	}

	var msg claudeMessage
	if err := json.Unmarshal(record.data, &msg); err != nil {
		return Message{}, false // Skip malformed lines
	}

	// Only process user and assistant messages
	if msg.Type != "user" && msg.Type != "assistant" {
		return Message{}, false
	}

	// Skip sidechain messages
	if msg.IsSidechain {
		return Message{}, false
	}

	// Handle both old and new message formats
	content := msg.Content
	role := msg.Type
	if msg.Message != nil {
		content = msg.Message.Content
		role = msg.Message.Role
	}

	message := Message{
		Role:     role,
		Content:  contentToString(content),
		Metadata: make(map[string]interface{}),
	}

	// Add any additional metadata
	if role == "assistant" {
		// Preserve structured content for tool calls, thinking blocks, etc.
		message.Metadata["raw_content"] = content
	}
	return message, true
}

// contentToString converts various content formats to a plain string.
func contentToString(content interface{}) string {
	switch v := content.(type) {
	case string:
		return v
	case []interface{}:
		var parts []string
		for _, item := range v {
			if m, ok := item.(map[string]interface{}); ok {
				if text, ok := m["text"].(string); ok {
					parts = append(parts, text)
				}
			}
		}
		return strings.Join(parts, "\n")
	case map[string]interface{}:
		if text, ok := v["text"].(string); ok {
			return text
		}
		// Fallback to JSON representation
		if b, err := json.Marshal(v); err == nil {
			return string(b)
		}
	}
	return fmt.Sprintf("%v", content)
}

// SearchSessions searches Claude Code sessions for the given query.
func (c *ClaudeAdapter) SearchSessions(projectPath, query string, limit int) ([]Session, error) {
	// First, list all sessions
	sessions, err := c.ListSessions(projectPath, 0)
	if err != nil {
		return nil, err
	}

	query = strings.ToLower(query)
	var matches []Session

	// Search through each session
	for _, session := range sessions {
		// Check if query is in summary or first message
		if strings.Contains(strings.ToLower(session.Summary), query) ||
			strings.Contains(strings.ToLower(session.FirstMessage), query) {
			matches = append(matches, session)
			continue
		}

		// Search through full session content
		found, err := anyMessageContains(query, func(visit func(Message) error) error {
			return c.visitTranscript(session.FilePath, visit)
		})
		if err != nil {
			continue
		}
		if found {
			matches = append(matches, session)
		}

		// Apply limit if we've found enough
		if limit > 0 && len(matches) >= limit {
			break
		}
	}

	return matches, nil
}
