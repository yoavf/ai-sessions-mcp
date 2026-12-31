package adapters

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// CopilotAdapter implements SessionAdapter for GitHub Copilot CLI sessions.
// Copilot CLI stores sessions as JSONL files in ~/.copilot/session-state/
type CopilotAdapter struct {
	homeDir string
}

// NewCopilotAdapter creates a new GitHub Copilot CLI session adapter.
func NewCopilotAdapter() (*CopilotAdapter, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("failed to get home directory: %w", err)
	}
	return &CopilotAdapter{
		homeDir: homeDir,
	}, nil
}

// Name returns the adapter name.
func (c *CopilotAdapter) Name() string {
	return "copilot"
}

// copilotEvent represents a single event line in a Copilot JSONL session file.
type copilotEvent struct {
	Type      string          `json:"type"`
	Data      json.RawMessage `json:"data"`
	ID        string          `json:"id"`
	Timestamp string          `json:"timestamp"`
	ParentID  *string         `json:"parentId"`
}

// copilotSessionStart represents the data for a session.start event.
type copilotSessionStart struct {
	SessionID      string `json:"sessionId"`
	Version        int    `json:"version"`
	Producer       string `json:"producer"`
	CopilotVersion string `json:"copilotVersion"`
	StartTime      string `json:"startTime"`
	Context        struct {
		CWD     string `json:"cwd"`
		GitRoot string `json:"gitRoot"`
	} `json:"context"`
}

// copilotSessionInfo represents the data for a session.info event.
type copilotSessionInfo struct {
	InfoType string `json:"infoType"`
	Message  string `json:"message"`
}

// copilotModelChange represents the data for a session.model_change event.
type copilotModelChange struct {
	PreviousModel string `json:"previousModel,omitempty"`
	NewModel      string `json:"newModel"`
}

// copilotUserMessage represents the data for a user.message event.
type copilotUserMessage struct {
	Content     string        `json:"content"`
	Attachments []interface{} `json:"attachments,omitempty"`
}

// copilotAssistantMessage represents the data for an assistant.message event.
type copilotAssistantMessage struct {
	MessageID    string               `json:"messageId"`
	Content      string               `json:"content"`
	ToolRequests []copilotToolRequest `json:"toolRequests,omitempty"`
}

// copilotToolRequest represents a tool request in an assistant message.
type copilotToolRequest struct {
	ToolCallID string          `json:"toolCallId"`
	Name       string          `json:"name"`
	Arguments  json.RawMessage `json:"arguments"`
}

// copilotToolExecution represents the data for tool execution events.
type copilotToolExecution struct {
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Arguments  json.RawMessage `json:"arguments"`
	Success    bool            `json:"success,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
}

// ListSessions returns all Copilot CLI sessions for the given project.
// If projectPath is empty, returns sessions from ALL projects.
func (c *CopilotAdapter) ListSessions(projectPath string, limit int) ([]Session, error) {
	sessionsDir := filepath.Join(c.homeDir, ".copilot", "session-state")

	// Check if directory exists
	if _, err := os.Stat(sessionsDir); os.IsNotExist(err) {
		return []Session{}, nil // No sessions
	}

	// Get absolute path if provided
	if projectPath != "" {
		var err error
		projectPath, err = filepath.Abs(projectPath)
		if err != nil {
			return nil, fmt.Errorf("failed to get absolute path: %w", err)
		}
	}

	files, err := c.sessionFiles(sessionsDir)
	if err != nil {
		return nil, fmt.Errorf("failed to list session files: %w", err)
	}

	sessions := make([]Session, 0, len(files))
	for _, filePath := range files {
		session, err := c.parseSessionMetadata(filePath)
		if err != nil {
			// Skip files we can't parse
			continue
		}

		// Filter by project path if specified
		if projectPath != "" && session.ProjectPath != projectPath {
			continue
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

// sessionFiles returns both current Copilot session logs and the legacy flat
// JSONL layout. Current Copilot versions store each log at
// session-state/<session-id>/events.jsonl.
func (c *CopilotAdapter) sessionFiles(sessionsDir string) ([]string, error) {
	patterns := []string{
		filepath.Join(sessionsDir, "*", "events.jsonl"),
		filepath.Join(sessionsDir, "*.jsonl"),
	}

	var files []string
	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			return nil, err
		}
		files = append(files, matches...)
	}
	return files, nil
}

// parseSessionMetadata extracts metadata from a Copilot CLI session file.
func (c *CopilotAdapter) parseSessionMetadata(filePath string) (Session, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return Session{}, fmt.Errorf("failed to open session file: %w", err)
	}
	defer file.Close()

	session := Session{
		Source:   "copilot",
		FilePath: filePath,
	}

	// Regex to extract folder path from folder_trust message
	folderTrustRegex := regexp.MustCompile(`Folder (.+) has been added to trusted folders`)

	// Common directory of the paths seen in tool calls, for project path inference
	inferredPath := ""
	userCount := 0

	scanner := bufio.NewScanner(file)
	// Increase buffer size for long lines
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 1024*1024)

	for scanner.Scan() {
		var event copilotEvent
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			continue
		}

		switch event.Type {
		case "session.start":
			var data copilotSessionStart
			if err := json.Unmarshal(event.Data, &data); err == nil {
				session.ID = data.SessionID
				if data.Context.CWD != "" {
					session.ProjectPath = data.Context.CWD
				} else if data.Context.GitRoot != "" {
					session.ProjectPath = data.Context.GitRoot
				}
				if ts, err := time.Parse(time.RFC3339Nano, data.StartTime); err == nil {
					session.Timestamp = ts
				} else if ts, err := time.Parse(time.RFC3339, data.StartTime); err == nil {
					session.Timestamp = ts
				}
			}

		case "session.info":
			var data copilotSessionInfo
			if err := json.Unmarshal(event.Data, &data); err == nil {
				if data.InfoType == "folder_trust" {
					// Extract project path from folder_trust message
					if matches := folderTrustRegex.FindStringSubmatch(data.Message); len(matches) > 1 {
						session.ProjectPath = matches[1]
					}
				}
			}

		case "user.message":
			var data copilotUserMessage
			if err := json.Unmarshal(event.Data, &data); err == nil {
				userCount++
				if session.FirstMessage == "" {
					session.FirstMessage = extractFirstLine(data.Content)
				}
			}

		case "tool.execution_start":
			// Extract file paths from tool arguments for project path inference
			var data copilotToolExecution
			if err := json.Unmarshal(event.Data, &data); err == nil {
				var args map[string]interface{}
				if err := json.Unmarshal(data.Arguments, &args); err == nil {
					if path, ok := args["path"].(string); ok && strings.HasPrefix(path, "/") {
						inferredPath = commonDirectory(inferredPath, path)
					}
				}
			}
		}
	}

	session.UserMessageCount = userCount

	// If we don't have a project path from folder_trust, infer from file paths
	if session.ProjectPath == "" {
		session.ProjectPath = inferredPath
	}

	// If we still don't have a timestamp, use file modification time
	if session.Timestamp.IsZero() {
		if stat, err := os.Stat(filePath); err == nil {
			session.Timestamp = stat.ModTime()
		}
	}

	// Extract session ID from filename if not found in content
	if session.ID == "" {
		session.ID = copilotSessionIDFromPath(filePath)
	}

	return session, nil
}

func copilotSessionIDFromPath(filePath string) string {
	if filepath.Base(filePath) == "events.jsonl" {
		return filepath.Base(filepath.Dir(filePath))
	}
	return strings.TrimSuffix(filepath.Base(filePath), ".jsonl")
}

// commonDirectory narrows common so that it also contains the file at path. An
// empty common means that no path has been seen yet.
func commonDirectory(common, path string) string {
	dir := filepath.Dir(path)
	if common == "" {
		return dir
	}
	for !strings.HasPrefix(dir, common) && common != "/" {
		common = filepath.Dir(common)
	}
	return common
}

// GetSession retrieves the full content of a Copilot CLI session with pagination.
func (c *CopilotAdapter) GetSession(sessionID string, page, pageSize int) ([]Message, error) {
	sessionsDir := filepath.Join(c.homeDir, ".copilot", "session-state")

	sessionFile := c.resolveSessionFile(sessionsDir, sessionID)
	if sessionFile == "" {
		return nil, fmt.Errorf("session not found: %s", sessionID)
	}

	return collectPage(page, pageSize, func(visit func(Message) error) error {
		return c.visitEvents(sessionFile, visit)
	})
}

// VisitMessages implements MessageVisitor.
func (c *CopilotAdapter) VisitMessages(session Session, visit func(Message) error) error {
	return c.visitEvents(session.FilePath, visit)
}

func (c *CopilotAdapter) resolveSessionFile(sessionsDir, sessionID string) string {
	candidates := []string{
		filepath.Join(sessionsDir, sessionID, "events.jsonl"),
		filepath.Join(sessionsDir, sessionID+".jsonl"),
	}
	for _, candidate := range candidates {
		if stat, err := os.Stat(candidate); err == nil && !stat.IsDir() {
			return candidate
		}
	}
	return ""
}

// visitEvents reads the messages of a Copilot CLI session file one at a time.
func (c *CopilotAdapter) visitEvents(filePath string, visit func(Message) error) error {
	file, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("failed to open session file: %w", err)
	}
	defer file.Close()

	var currentModel string

	scanner := bufio.NewScanner(file)
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 1024*1024)

	for scanner.Scan() {
		var event copilotEvent
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			continue
		}

		var timestamp time.Time
		if event.Timestamp != "" {
			if ts, err := time.Parse(time.RFC3339Nano, event.Timestamp); err == nil {
				timestamp = ts
			} else if ts, err := time.Parse(time.RFC3339, event.Timestamp); err == nil {
				timestamp = ts
			}
		}

		switch event.Type {
		case "session.model_change":
			var data copilotModelChange
			if err := json.Unmarshal(event.Data, &data); err == nil {
				currentModel = data.NewModel
			}

		case "user.message":
			var data copilotUserMessage
			if err := json.Unmarshal(event.Data, &data); err == nil {
				msg := Message{
					Role:      "user",
					Content:   data.Content,
					Timestamp: timestamp,
					Metadata:  make(map[string]interface{}),
				}
				if currentModel != "" {
					msg.Metadata["model"] = currentModel
				}
				if err := visit(msg); err != nil {
					return err
				}
			}

		case "assistant.message":
			var data copilotAssistantMessage
			if err := json.Unmarshal(event.Data, &data); err == nil {
				msg := Message{
					Role:      "assistant",
					Content:   data.Content,
					Timestamp: timestamp,
					Metadata:  make(map[string]interface{}),
				}
				if currentModel != "" {
					msg.Metadata["model"] = currentModel
				}
				// Add tool requests to metadata if present
				if len(data.ToolRequests) > 0 {
					toolCalls := make([]map[string]interface{}, len(data.ToolRequests))
					for i, tr := range data.ToolRequests {
						var args interface{}
						if err := json.Unmarshal(tr.Arguments, &args); err != nil {
							// Fallback to raw string if unmarshaling fails
							args = string(tr.Arguments)
						}
						toolCalls[i] = map[string]interface{}{
							"id":        tr.ToolCallID,
							"name":      tr.Name,
							"arguments": args,
						}
					}
					msg.Metadata["tool_calls"] = toolCalls
				}
				if err := visit(msg); err != nil {
					return err
				}
			}

		case "tool.execution_complete":
			var data copilotToolExecution
			if err := json.Unmarshal(event.Data, &data); err == nil {
				var result interface{}
				json.Unmarshal(data.Result, &result)
				msg := Message{
					Role:      "tool",
					Timestamp: timestamp,
					Metadata: map[string]interface{}{
						"tool_call_id": data.ToolCallID,
						"tool_name":    data.ToolName,
						"success":      data.Success,
						"result":       result,
					},
				}
				// Format tool result as content
				if resultStr, ok := result.(string); ok {
					msg.Content = resultStr
				} else if result != nil {
					if resultBytes, err := json.Marshal(result); err == nil {
						msg.Content = string(resultBytes)
					}
				}
				if err := visit(msg); err != nil {
					return err
				}
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("error reading session file: %w", err)
	}

	return nil
}

// SearchSessions searches Copilot CLI sessions for the given query.
// Message contents are only read for sessions of the requested project.
func (c *CopilotAdapter) SearchSessions(projectPath, query string, limit int) ([]Session, error) {
	sessionsDir := filepath.Join(c.homeDir, ".copilot", "session-state")

	if _, err := os.Stat(sessionsDir); os.IsNotExist(err) {
		return []Session{}, nil
	}

	if projectPath != "" {
		var err error
		projectPath, err = filepath.Abs(projectPath)
		if err != nil {
			return nil, fmt.Errorf("failed to get absolute path: %w", err)
		}
	}

	files, err := c.sessionFiles(sessionsDir)
	if err != nil {
		return nil, fmt.Errorf("failed to list session files: %w", err)
	}

	query = strings.ToLower(query)
	var matches []Session

	// Determine recency with a lightweight pass over each session.start event,
	// then scan full contents newest-first so a small limit bounds typical work.
	orderedFiles := orderCopilotSessionFiles(files)
	for _, candidate := range orderedFiles {
		filePath := candidate.path
		session, err := c.parseSessionMetadata(filePath)
		if err != nil {
			continue
		}

		// Filter by project path if specified
		if projectPath != "" && session.ProjectPath != projectPath {
			continue
		}

		// Search in user and assistant messages, as far as they can be read
		found, _ := anyMessageContains(query, func(visit func(Message) error) error {
			return c.visitEvents(filePath, func(message Message) error {
				if message.Role == "tool" {
					return nil
				}
				return visit(message)
			})
		})

		if found {
			matches = append(matches, session)
			if limit > 0 && len(matches) >= limit {
				break
			}
		}
	}

	// Sort by timestamp (newest first)
	sort.Slice(matches, func(i, j int) bool {
		return matches[i].Timestamp.After(matches[j].Timestamp)
	})
	if limit > 0 && len(matches) > limit {
		matches = matches[:limit]
	}

	return matches, nil
}

type copilotSessionFile struct {
	path      string
	timestamp time.Time
}

func orderCopilotSessionFiles(files []string) []copilotSessionFile {
	ordered := make([]copilotSessionFile, 0, len(files))
	for _, filePath := range files {
		ordered = append(ordered, copilotSessionFile{
			path:      filePath,
			timestamp: copilotSessionStartTimestamp(filePath),
		})
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].timestamp.After(ordered[j].timestamp)
	})
	return ordered
}

// copilotSessionStartTimestamp inspects the first event, where session.start
// appears in current Copilot logs. Legacy logs fall back to file modification
// time without an additional full-file scan.
func copilotSessionStartTimestamp(filePath string) time.Time {
	file, err := os.Open(filePath)
	if err == nil {
		defer file.Close()
		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		if scanner.Scan() {
			var event copilotEvent
			if json.Unmarshal(scanner.Bytes(), &event) == nil && event.Type == "session.start" {
				var data copilotSessionStart
				if json.Unmarshal(event.Data, &data) == nil {
					if timestamp, err := time.Parse(time.RFC3339Nano, data.StartTime); err == nil {
						return timestamp
					}
					if timestamp, err := time.Parse(time.RFC3339, data.StartTime); err == nil {
						return timestamp
					}
				}
			}
		}
	}
	if stat, err := os.Stat(filePath); err == nil {
		return stat.ModTime()
	}
	return time.Time{}
}
