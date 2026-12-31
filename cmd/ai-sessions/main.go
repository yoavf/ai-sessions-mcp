// Package main implements an MCP (Model Context Protocol) server that provides
// access to AI assistant CLI sessions from various tools.
//
// This server allows AI assistants to search, list, and read previous coding sessions
// from Claude Code, Gemini CLI, OpenAI Codex, opencode, Mistral Vibe, and GitHub Copilot CLI.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yoavf/ai-sessions-mcp/adapters"
	"github.com/yoavf/ai-sessions-mcp/search"
)

var version = "dev"

func main() {
	// Check if running in CLI mode (has command arguments)
	if len(os.Args) > 1 {
		handleCLI()
		return
	}

	// Otherwise, run as MCP server
	// Create the MCP server with metadata
	opts := &mcp.ServerOptions{
		Instructions: "This server provides access to AI assistant CLI sessions from Claude Code, Gemini CLI, OpenAI Codex, opencode, Mistral Vibe, and GitHub Copilot CLI. Use the tools to search, list, and read previous coding sessions.",
	}

	server := mcp.NewServer(&mcp.Implementation{
		Name:    "ai-sessions",
		Version: version,
	}, opts)

	// Initialize adapters
	adaptersMap := make(map[string]adapters.SessionAdapter)
	if claudeAdapter, err := adapters.NewClaudeAdapter(); err == nil {
		adaptersMap["claude"] = claudeAdapter
	}
	if geminiAdapter, err := adapters.NewGeminiAdapter(); err == nil {
		adaptersMap["gemini"] = geminiAdapter
	}
	if codexAdapter, err := adapters.NewCodexAdapter(); err == nil {
		adaptersMap["codex"] = codexAdapter
	}
	if opencodeAdapter, err := adapters.NewOpencodeAdapter(); err == nil {
		adaptersMap["opencode"] = opencodeAdapter
	}
	if mistralAdapter, err := adapters.NewMistralAdapter(); err == nil {
		adaptersMap["mistral"] = mistralAdapter
	}
	if copilotAdapter, err := adapters.NewCopilotAdapter(); err == nil {
		adaptersMap["copilot"] = copilotAdapter
	}

	// Initialize search cache
	homeDir, err := os.UserHomeDir()
	if err != nil {
		log.Fatalf("Failed to get home directory: %v", err)
	}
	cachePath := filepath.Join(homeDir, ".cache", "ai-sessions", "search.db")
	searchCache, err := search.NewCache(cachePath)
	if err != nil {
		log.Fatalf("Failed to initialize search cache: %v", err)
	}
	defer searchCache.Close()

	// Add tools with strongly-typed argument structures
	addListAvailableSourcesTool(server, adaptersMap)
	addListSessionsTool(server, adaptersMap)
	addSearchSessionsTool(server, adaptersMap, searchCache)
	addGetSessionTool(server, adaptersMap)

	// Run the server over stdio
	if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		log.Fatalf("Server error: %v", err)
	}
}

// Tool 1: list_available_sources
type listAvailableSourcesArgs struct{}

func addListAvailableSourcesTool(server *mcp.Server, adaptersMap map[string]adapters.SessionAdapter) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_available_sources",
		Description: "List which AI CLI sources have sessions available (claude, gemini, codex, opencode, mistral, copilot)",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, args listAvailableSourcesArgs) (*mcp.CallToolResult, any, error) {
		available := make([]map[string]interface{}, 0, len(adaptersMap))
		for name, adapter := range adaptersMap {
			available = append(available, map[string]interface{}{
				"source":    name,
				"full_name": adapter.Name(),
			})
		}

		result := map[string]interface{}{
			"available_sources": available,
			"count":             len(available),
		}

		resultJSON, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			return nil, nil, fmt.Errorf("failed to marshal result: %w", err)
		}

		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: string(resultJSON)},
			},
		}, nil, nil
	})
}

// Tool 2: list_sessions
type listSessionsArgs struct {
	Source      string `json:"source,omitempty" jsonschema:"Filter by source name (claude, gemini, codex, opencode, mistral, copilot). Leave empty for all sources."`
	ProjectPath string `json:"project_path,omitempty" jsonschema:"Filter by project directory path. Leave empty for current directory."`
	Limit       int    `json:"limit,omitempty" jsonschema:"Maximum number of sessions to return"`
}

func addListSessionsTool(server *mcp.Server, adaptersMap map[string]adapters.SessionAdapter) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_sessions",
		Description: "List recent AI assistant sessions with optional filtering by source and project",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, args listSessionsArgs) (*mcp.CallToolResult, any, error) {
		if args.Limit == 0 {
			args.Limit = 10
		}

		var allSessions []adapters.Session

		// Determine which adapters to query
		adaptersToQuery := make(map[string]adapters.SessionAdapter)
		if args.Source != "" {
			if adapter, ok := adaptersMap[args.Source]; ok {
				adaptersToQuery[args.Source] = adapter
			} else {
				return nil, nil, fmt.Errorf("unknown source: %s", args.Source)
			}
		} else {
			adaptersToQuery = adaptersMap
		}

		// Query each adapter
		for _, adapter := range adaptersToQuery {
			sessions, err := listSessions(ctx, adapter, args.ProjectPath, args.Limit)
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			if err != nil {
				// Log error but continue with other adapters
				log.Printf("Error listing sessions for %s: %v", adapter.Name(), err)
				continue
			}
			allSessions = append(allSessions, sessions...)
		}

		// Sort by timestamp (newest first)
		sort.Slice(allSessions, func(i, j int) bool {
			return allSessions[i].Timestamp.After(allSessions[j].Timestamp)
		})

		// Apply limit
		if args.Limit > 0 && len(allSessions) > args.Limit {
			allSessions = allSessions[:args.Limit]
		}

		result := map[string]interface{}{
			"sessions": allSessions,
			"count":    len(allSessions),
		}

		resultJSON, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			return nil, nil, fmt.Errorf("failed to marshal result: %w", err)
		}

		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: string(resultJSON)},
			},
		}, nil, nil
	})
}

// Tool 3: search_sessions
type searchSessionsArgs struct {
	Query       string `json:"query" jsonschema:"Search query to find in session content"`
	Source      string `json:"source,omitempty" jsonschema:"Filter by source name (claude, gemini, codex, opencode, mistral, copilot). Leave empty for all sources."`
	ProjectPath string `json:"project_path,omitempty" jsonschema:"Filter by project directory path. Leave empty for current directory."`
	Limit       int    `json:"limit,omitempty" jsonschema:"Maximum number of matching sessions to return"`
}

func addSearchSessionsTool(server *mcp.Server, adaptersMap map[string]adapters.SessionAdapter, searchCache *search.Cache) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "search_sessions",
		Description: "Search through session content using BM25 ranking for relevance",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, args searchSessionsArgs) (*mcp.CallToolResult, any, error) {
		if args.Query == "" {
			return nil, nil, fmt.Errorf("query is required")
		}

		if args.Limit == 0 {
			args.Limit = 10
		}

		// Lazy indexing: index sessions that need it
		if err := indexSessions(ctx, adaptersMap, searchCache, args.Source, args.ProjectPath); err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			log.Printf("Warning: indexing error: %v", err)
			// Continue with search anyway - we may have some indexed data
		}

		// Perform BM25 search (snippets are extracted from cached content)
		results, err := searchCache.Search(args.Query, args.Source, args.ProjectPath, args.Limit)
		if err != nil {
			return nil, nil, fmt.Errorf("search failed: %w", err)
		}

		// Convert to session list with scores and snippets
		matches := make([]map[string]interface{}, len(results))
		for i, result := range results {
			matches[i] = map[string]interface{}{
				"session": result.Session,
				"score":   result.Score,
				"snippet": result.Snippet,
			}
			if result.Partial {
				matches[i]["partially_indexed"] = partialIndexNotice
			}
		}

		result := map[string]interface{}{
			"query":   args.Query,
			"matches": matches,
			"count":   len(matches),
		}

		resultJSON, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			return nil, nil, fmt.Errorf("failed to marshal result: %w", err)
		}

		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: string(resultJSON)},
			},
		}, nil, nil
	})
}

// maxIndexedBytes is how much text of one session is indexed for search.
// A variable so tests can lower it.
var maxIndexedBytes = 16 << 20

const partialIndexNotice = "Not all of this session is indexed. Some of its messages cannot be found by searching; use get_session to read them."

// indexing holds a token while sessions are being indexed. Clients retry calls
// that time out, and overlapping runs would repeat the same work.
var indexing = make(chan struct{}, 1)

// indexSessions lazily indexes sessions that need updating
func indexSessions(ctx context.Context, adaptersMap map[string]adapters.SessionAdapter, cache *search.Cache, source string, projectPath string) error {
	select {
	case indexing <- struct{}{}:
		defer func() { <-indexing }()
	case <-ctx.Done():
		return ctx.Err()
	}

	// Determine which adapters to index
	adaptersToQuery := make(map[string]adapters.SessionAdapter)
	if source != "" {
		if adapter, ok := adaptersMap[source]; ok {
			adaptersToQuery[source] = adapter
		}
	} else {
		adaptersToQuery = adaptersMap
	}

	// Most adapters only find sessions recorded under the exact path given
	projectPaths := []string{""}
	if projectPath != "" {
		var err error
		if projectPaths, err = cache.ProjectPaths(projectPath); err != nil {
			return err
		}
	}

	// Index sessions from each adapter
	for _, adapter := range adaptersToQuery {
		sessions := listProjectSessions(ctx, adapter, projectPaths)
		if ctx.Err() != nil {
			return ctx.Err()
		}

		for _, session := range sessions {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			// Check if session needs reindexing
			needsReindex, err := cache.NeedsReindex(session.ID, session.FilePath)
			if err != nil {
				log.Printf("Error checking if session needs reindex: %v", err)
				continue
			}

			if !needsReindex {
				continue
			}

			if err := indexSession(ctx, adapter, cache, session); err != nil {
				log.Printf("Error indexing session %s: %v", session.ID, err)
			}
		}
	}

	return nil
}

// listSessions lists an adapter's sessions, stopping early if the request is
// cancelled and the adapter can do so.
func listSessions(ctx context.Context, adapter adapters.SessionAdapter, projectPath string, limit int) ([]adapters.Session, error) {
	if lister, ok := adapter.(adapters.ContextLister); ok {
		return lister.ListSessionsContext(ctx, projectPath, limit)
	}
	return adapter.ListSessions(projectPath, limit)
}

// listProjectSessions returns all of an adapter's sessions recorded under any
// of the given names of a project, each of them once.
func listProjectSessions(ctx context.Context, adapter adapters.SessionAdapter, projectPaths []string) []adapters.Session {
	var sessions []adapters.Session
	// A file can hold many sessions, and a session can be split over files.
	type key struct{ id, file string }
	listed := make(map[key]bool)
	for _, path := range projectPaths {
		found, err := listSessions(ctx, adapter, path, 0)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			log.Printf("Error listing sessions for %s: %v", adapter.Name(), err)
			continue
		}
		for _, session := range found {
			if k := (key{session.ID, session.FilePath}); !listed[k] {
				listed[k] = true
				sessions = append(sessions, session)
			}
		}
	}
	return sessions
}

// indexSession updates the index of one session, reading only the messages that
// were added since the last time if possible.
func indexSession(ctx context.Context, adapter adapters.SessionAdapter, cache *search.Cache, session adapters.Session) error {
	if resumer, ok := adapter.(adapters.MessageResumer); ok {
		previous, ok, err := cache.Indexed(session)
		if err != nil {
			return err
		}
		if ok {
			text, err := extendedText(ctx, resumer, session, previous)
			if err == nil {
				return cache.ExtendText(session, previous, text)
			}
			if !errors.Is(err, adapters.ErrCannotResume) {
				return err
			}
		}
	}

	text, err := sessionText(ctx, adapter, session)
	if err != nil {
		return err
	}
	return cache.IndexText(session, text)
}

var errIndexFull = errors.New("index content limit reached")

// textCollector combines the text of a session for indexing, up to
// maxIndexedBytes.
type textCollector struct {
	ctx     context.Context
	content strings.Builder
	partial bool // some of the text was left out
	full    bool
}

func (c *textCollector) add(text string) error {
	if c.full {
		return errIndexFull
	}
	if text == "" {
		return nil
	}
	if c.content.Len() > 0 {
		c.content.WriteByte(' ')
	}
	if room := max(0, maxIndexedBytes-c.content.Len()); len(text) > room {
		c.content.WriteString(strings.ToValidUTF8(text[:room], ""))
		c.partial, c.full = true, true
		return errIndexFull
	}
	c.content.WriteString(text)
	return nil
}

func (c *textCollector) visit(message adapters.Message) error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	if message.Truncated {
		c.partial = true // The notice is not part of the session
		return nil
	}
	return c.add(message.Content)
}

// result returns the text once reading has ended with err.
func (c *textCollector) result(mark adapters.ReadMark, err error) (search.IndexedText, error) {
	if err != nil && !errors.Is(err, errIndexFull) {
		return search.IndexedText{}, err
	}
	return search.IndexedText{Content: c.content.String(), Partial: c.partial, Full: c.full, Mark: mark}, nil
}

// sessionText reads the text of a whole session.
func sessionText(ctx context.Context, adapter adapters.SessionAdapter, session adapters.Session) (search.IndexedText, error) {
	text := &textCollector{ctx: ctx}
	var mark adapters.ReadMark
	err := text.add(session.FirstMessage)
	if err == nil {
		err = text.add(session.Summary)
	}
	if err == nil {
		if resumer, ok := adapter.(adapters.MessageResumer); ok {
			mark, err = resumer.VisitMessagesFrom(session, nil, text.visit)
		} else if visitor, ok := adapter.(adapters.MessageVisitor); ok {
			err = visitor.VisitMessages(session, text.visit)
		} else {
			var messages []adapters.Message
			messages, err = adapter.GetSession(session.ID, 0, 100000)
			for i := 0; err == nil && i < len(messages); i++ {
				err = text.visit(messages[i])
			}
		}
	}
	return text.result(mark, err)
}

// extendedText adds the messages that follow the indexed text of a session.
func extendedText(ctx context.Context, resumer adapters.MessageResumer, session adapters.Session, previous search.IndexedText) (search.IndexedText, error) {
	text := &textCollector{ctx: ctx, partial: previous.Partial, full: previous.Full}
	text.content.WriteString(previous.Content)
	mark, err := resumer.VisitMessagesFrom(session, previous.Mark, text.visit)
	return text.result(mark, err)
}

// Tool 4: get_session
type getSessionArgs struct {
	SessionID string `json:"session_id" jsonschema:"The session ID to retrieve"`
	Source    string `json:"source" jsonschema:"The source that created this session (claude, gemini, codex, opencode, mistral, copilot)"`
	Page      int    `json:"page,omitempty" jsonschema:"Page number for pagination (0-indexed)"`
	PageSize  int    `json:"page_size,omitempty" jsonschema:"Number of messages per page"`
}

func addGetSessionTool(server *mcp.Server, adaptersMap map[string]adapters.SessionAdapter) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_session",
		Description: "Get the full content of a session with pagination support",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, args getSessionArgs) (*mcp.CallToolResult, any, error) {
		if args.SessionID == "" {
			return nil, nil, fmt.Errorf("session_id is required")
		}
		if args.Source == "" {
			return nil, nil, fmt.Errorf("source is required")
		}

		adapter, ok := adaptersMap[args.Source]
		if !ok {
			return nil, nil, fmt.Errorf("unknown source: %s", args.Source)
		}

		if args.PageSize == 0 {
			args.PageSize = 20
		}

		messages, err := adapter.GetSession(args.SessionID, args.Page, args.PageSize)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to get session: %w", err)
		}

		result := map[string]interface{}{
			"session_id": args.SessionID,
			"source":     args.Source,
			"page":       args.Page,
			"page_size":  args.PageSize,
			"messages":   messages,
			"count":      len(messages),
		}

		resultJSON, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			return nil, nil, fmt.Errorf("failed to marshal result: %w", err)
		}

		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: string(resultJSON)},
			},
		}, nil, nil
	})
}
