package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yoavf/ai-sessions-mcp/adapters"
	"github.com/yoavf/ai-sessions-mcp/search"
)

func writeTestFile(t *testing.T, path string, lines ...any) {
	t.Helper()
	var data strings.Builder
	for _, line := range lines {
		encoded, err := json.Marshal(line)
		if err != nil {
			t.Fatal(err)
		}
		data.Write(encoded)
		data.WriteByte('\n')
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// sessionWriters record one session about "needle" for each source, as the
// tool itself would when started in the given directory.
var sessionWriters = map[string]func(t *testing.T, home, cwd string){
	"claude": func(t *testing.T, home, cwd string) {
		writeTestFile(t, filepath.Join(home, ".claude", "projects", strings.ReplaceAll(cwd, "/", "-"), "claude-1.jsonl"),
			map[string]any{"type": "user", "sessionId": "claude-1", "cwd": cwd, "timestamp": "2026-01-01T00:00:00Z",
				"message": map[string]any{"role": "user", "content": "needle"}})
	},
	"codex": func(t *testing.T, home, cwd string) {
		writeTestFile(t, filepath.Join(home, ".codex", "sessions", "rollout-1.jsonl"),
			map[string]any{"type": "session_meta", "payload": map[string]any{"id": "codex-1", "cwd": cwd, "timestamp": "2026-01-01T00:00:00Z"}},
			map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "user",
				"content": []any{map[string]any{"type": "input_text", "text": "needle"}}}})
	},
	"copilot": func(t *testing.T, home, cwd string) {
		writeTestFile(t, filepath.Join(home, ".copilot", "session-state", "copilot-1", "events.jsonl"),
			map[string]any{"type": "session.start", "timestamp": "2026-01-01T00:00:00Z",
				"data": map[string]any{"sessionId": "copilot-1", "context": map[string]any{"cwd": cwd}}},
			map[string]any{"type": "user.message", "timestamp": "2026-01-01T00:00:01Z", "data": map[string]any{"content": "needle"}})
	},
	"gemini": func(t *testing.T, home, cwd string) {
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(cwd)))
		writeTestFile(t, filepath.Join(home, ".gemini", "tmp", hash, "chats", "session-1.json"),
			map[string]any{"sessionId": "gemini-1", "projectHash": hash, "startTime": "2026-01-01T00:00:00Z",
				"messages": []any{map[string]any{"type": "user", "timestamp": "2026-01-01T00:00:00Z", "content": "needle"}}})
	},
	"mistral": func(t *testing.T, home, cwd string) {
		writeTestFile(t, filepath.Join(home, ".vibe", "logs", "session", "session_1.json"),
			map[string]any{
				"metadata": map[string]any{"session_id": "mistral-1", "start_time": "2026-01-01T00:00:00Z",
					"environment": map[string]any{"working_directory": cwd}},
				"messages": []any{map[string]any{"role": "user", "content": "needle"}}})
	},
	"opencode": func(t *testing.T, home, cwd string) {
		dir := filepath.Join(home, ".local", "share", "opencode")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", filepath.Join(dir, "opencode.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for _, statement := range []string{
			"CREATE TABLE project (id TEXT, worktree TEXT)",
			"CREATE TABLE session (id TEXT, project_id TEXT, directory TEXT, title TEXT, time_created INTEGER)",
			"CREATE TABLE message (id TEXT, session_id TEXT, time_created INTEGER, data TEXT)",
			"CREATE TABLE part (id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT)",
		} {
			if _, err := db.Exec(statement); err != nil {
				t.Fatal(err)
			}
		}
		// Two sessions, because all of them share the database as their file.
		for _, id := range []string{"opencode-1", "opencode-2"} {
			for _, insert := range []struct {
				query string
				args  []any
			}{
				{"INSERT INTO session VALUES (?, '', ?, '', 1)", []any{id, cwd}},
				{"INSERT INTO message VALUES (?, ?, 1, '{\"role\":\"user\"}')", []any{"m-" + id, id}},
				{"INSERT INTO part VALUES (?, ?, ?, 1, '{\"type\":\"text\",\"text\":\"needle\"}')", []any{"p-" + id, "m-" + id, id}},
			} {
				if _, err := db.Exec(insert.query, insert.args...); err != nil {
					t.Fatal(err)
				}
			}
		}
	},
}

func newTestAdapter(t *testing.T, source string) adapters.SessionAdapter {
	t.Helper()
	var adapter adapters.SessionAdapter
	var err error
	switch source {
	case "claude":
		adapter, err = adapters.NewClaudeAdapter()
	case "codex":
		adapter, err = adapters.NewCodexAdapter()
	case "copilot":
		adapter, err = adapters.NewCopilotAdapter()
	case "gemini":
		adapter, err = adapters.NewGeminiAdapter()
	case "mistral":
		adapter, err = adapters.NewMistralAdapter()
	case "opencode":
		adapter, err = adapters.NewOpencodeAdapter()
	}
	if err != nil {
		t.Fatal(err)
	}
	return adapter
}

// searchTool calls search_sessions as a client would and returns the IDs found.
func searchTool(t *testing.T, adapter adapters.SessionAdapter, cache *search.Cache, source, projectPath string) []string {
	t.Helper()
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test"}, nil)
	addSearchSessionsTool(server, map[string]adapters.SessionAdapter{source: adapter}, cache)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "search_sessions",
		Arguments: map[string]any{"query": "needle", "project_path": projectPath}})
	if err != nil || result.IsError {
		t.Fatalf("search_sessions failed: %v, %+v", err, result)
	}
	var found struct {
		Matches []struct {
			Session adapters.Session `json:"session"`
		} `json:"matches"`
	}
	if err := json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &found); err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, match := range found.Matches {
		ids = append(ids, match.Session.ID)
	}
	return ids
}

func TestSearchFindsProjectThroughSymlink(t *testing.T) {
	for source, write := range sessionWriters {
		for _, recordedAs := range []string{"real", "link"} {
			t.Run(source+" recorded as "+recordedAs, func(t *testing.T) {
				root, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				home := filepath.Join(root, "home")
				t.Setenv("HOME", home)
				t.Setenv("USERPROFILE", home)
				for _, dir := range []string{home, filepath.Join(root, "real"), filepath.Join(root, "other")} {
					if err := os.Mkdir(dir, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				real, link := filepath.Join(root, "real"), filepath.Join(root, "link")
				if err := os.Symlink(real, link); err != nil {
					t.Skipf("symlinks are not available: %v", err)
				}
				write(t, home, filepath.Join(root, recordedAs))
				want := 1
				if source == "opencode" {
					want = 2
				}

				adapter := newTestAdapter(t, source)
				cache := newTestCache(t)
				// The link comes first: it always leads to the real path, while
				// a link can only be found from the real path once indexed.
				for _, path := range []string{link, real, link + "/"} {
					if ids := searchTool(t, adapter, cache, source, path); len(ids) != want {
						t.Errorf("project_path %q found %v, want %d sessions", path, ids, want)
					}
				}
				if ids := searchTool(t, adapter, cache, source, filepath.Join(root, "other")); len(ids) != 0 {
					t.Errorf("an unrelated project found %v", ids)
				}
			})
		}
	}
}
