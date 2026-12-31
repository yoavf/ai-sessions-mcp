package adapters

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClaudeAdapterParsesCurrentNestedMessageFormat(t *testing.T) {
	homeDir := t.TempDir()
	projectPath := filepath.Join(homeDir, "project")
	sessionDir := filepath.Join(homeDir, ".claude", "projects", projectDirName(projectPath))
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatalf("failed to create session directory: %v", err)
	}

	sessionPath := filepath.Join(sessionDir, "session-123.jsonl")
	transcript := "" +
		`{"type":"user","cwd":` + quoteJSON(projectPath) + `,"isSidechain":false,"timestamp":"2026-08-15T12:00:00Z","message":{"role":"user","content":"Current Claude question?\nMore detail"}}` + "\n" +
		`{"type":"assistant","cwd":` + quoteJSON(projectPath) + `,"isSidechain":false,"timestamp":"2026-08-15T12:00:01Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"private reasoning"},{"type":"text","text":"Current Claude answer"}]}}` + "\n" +
		`{"type":"progress","cwd":` + quoteJSON(projectPath) + `,"data":{"type":"agent_progress"}}` + "\n"
	if err := os.WriteFile(sessionPath, []byte(transcript), 0o600); err != nil {
		t.Fatalf("failed to write transcript: %v", err)
	}

	adapter := &ClaudeAdapter{homeDir: homeDir}
	sessions, err := adapter.ListSessions(projectPath, 10)
	if err != nil {
		t.Fatalf("ListSessions returned error: %v", err)
	}
	if len(sessions) != 1 {
		t.Fatalf("expected one session, got %d", len(sessions))
	}
	if sessions[0].ID != "session-123" || sessions[0].FirstMessage != "Current Claude question?" {
		t.Fatalf("unexpected session metadata: %+v", sessions[0])
	}

	messages, err := adapter.GetSession("session-123", 0, 20)
	if err != nil {
		t.Fatalf("GetSession returned error: %v", err)
	}
	if len(messages) != 2 {
		t.Fatalf("expected user and assistant messages, got %d", len(messages))
	}
	if messages[0].Role != "user" || messages[0].Content != "Current Claude question?\nMore detail" {
		t.Fatalf("unexpected user message: %+v", messages[0])
	}
	if messages[1].Role != "assistant" || messages[1].Content != "Current Claude answer" {
		t.Fatalf("unexpected assistant message: %+v", messages[1])
	}
}

// Long lines used to make the whole session disappear from listings.
func TestClaudeListsSessionsWithLongLines(t *testing.T) {
	question := `{"type":"user","cwd":"/work/project","message":{"role":"user","content":"real question"}}` + "\n"
	followUp := `{"type":"user","cwd":"/work/other","message":{"role":"user","content":"follow-up needle"}}` + "\n"
	summary := `{"type":"summary","summary":"session summary"}` + "\n"
	long := strings.Repeat("x", 100<<10)
	record := func(kind, text string) string {
		return `{"type":"` + kind + `","message":{"role":"` + kind + `","content":[{"type":"text","text":"` + text + `"}]}}` + "\n"
	}

	tests := []struct {
		name         string
		transcript   string
		firstMessage string
		userMessages int
	}{
		{"long assistant line", question + record("assistant", long) + followUp + summary, "real question", 2},
		{"long line before the project path", record("assistant", long) + question + followUp + summary, "real question", 2},
		{"long user line", question + record("user", long) + followUp + summary, "real question", 3},
		{"long first user line", record("user", `first line\n`+long) + question + followUp + summary, "first line", 3},
		{"long line with the type at the end", question +
			`{"message":{"role":"user","content":"` + long + `"},"type":"user"}` + "\n" + followUp + summary, "real question", 3},
		{"long sidechain line", question +
			`{"isSidechain":true,"type":"user","message":{"role":"user","content":"` + long + `"}}` + "\n" + followUp + summary, "real question", 2},
		{"long last line still being written", question + followUp + summary + strings.TrimSuffix(record("assistant", long), "}\n"), "real question", 2},
		{"line over the record limit", question + record("user", strings.Repeat("x", maxRecordBytes)) + followUp + summary, "real question", 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			dir := filepath.Join(home, ".claude", "projects", projectDirName("/work/project"))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "long.jsonl"), []byte(tc.transcript), 0o600); err != nil {
				t.Fatal(err)
			}
			adapter := &ClaudeAdapter{homeDir: home}

			check := func(call string, sessions []Session, err error) {
				t.Helper()
				if err != nil || len(sessions) != 1 {
					t.Fatalf("%s returned %d sessions, %v", call, len(sessions), err)
				}
				s := sessions[0]
				if s.ID != "long" || s.FirstMessage != tc.firstMessage || s.UserMessageCount != tc.userMessages ||
					s.Summary != "session summary" || s.ProjectPath != "/work/project" {
					t.Errorf("%s returned unexpected metadata: id %q, first message %.80q, %d user messages, summary %q, project %q",
						call, s.ID, s.FirstMessage, s.UserMessageCount, s.Summary, s.ProjectPath)
				}
			}
			sessions, err := adapter.ListSessions("/work/project", 0)
			check("ListSessions for the project", sessions, err)
			sessions, err = adapter.ListSessions("", 0)
			check("ListSessions for all projects", sessions, err)
			sessions, err = adapter.SearchSessions("", "needle", 0)
			check("SearchSessions", sessions, err)
		})
	}
}
