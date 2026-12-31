package adapters

import (
	"bytes"
	"encoding/gob"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func claudeUserLine(text string) string {
	return `{"type":"user","cwd":"/work/project","message":{"role":"user","content":` + quoteJSON(text) + `}}` + "\n"
}

// newCachedClaude returns an adapter that saves its scans in home, as one made
// by NewClaudeAdapter does. A second one behaves like a restarted server.
func newCachedClaude(home string) *ClaudeAdapter {
	return &ClaudeAdapter{homeDir: home, scans: claudeScans{path: filepath.Join(home, ".cache", "ai-sessions", "claude-sessions.gob")}}
}

func writeClaudeSession(t *testing.T, home, name, content string) string {
	t.Helper()
	dir := filepath.Join(home, ".claude", "projects", "-project")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name+".jsonl")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func listClaude(t *testing.T, adapter *ClaudeAdapter) []Session {
	t.Helper()
	sessions, err := adapter.ListSessions("", 0)
	if err != nil {
		t.Fatal(err)
	}
	return sessions
}

func TestClaudeCachedListingMatchesUncached(t *testing.T) {
	home := t.TempDir()
	// The first message is cut in the middle of its last character.
	first := strings.Repeat("a", 199) + "é and more"
	path := writeClaudeSession(t, home, "s", claudeUserLine(first)+claudeUserLine("second"))
	running := newCachedClaude(home)
	check := func(step string, count int, firstMessage, summary string) {
		t.Helper()
		want := listClaude(t, &ClaudeAdapter{homeDir: home})
		if len(want) != 1 || want[0].UserMessageCount != count || !strings.HasPrefix(want[0].FirstMessage, firstMessage) || want[0].Summary != summary {
			t.Fatalf("%s: unexpected uncached listing: %+v", step, want)
		}
		// Restarted first, so that it resumes from the previous step.
		if got := listClaude(t, newCachedClaude(home)); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: restarted server lists %+v, want %+v", step, got, want)
		}
		if got := listClaude(t, running); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: running server lists %+v, want %+v", step, got, want)
		}
	}
	rewrite := func(content string) {
		t.Helper()
		if err := os.WriteFile(path+".new", []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".new", path); err != nil {
			t.Fatal(err)
		}
	}

	check("start", 2, "aaa", "")
	check("unchanged", 2, "aaa", "")
	appendFile(t, path, claudeUserLine("third")+`{"type":"summary","summary":"one"}`+"\n")
	check("appended", 3, "aaa", "one")

	line := claudeUserLine("fourth")
	appendFile(t, path, line[:40])
	check("half a line", 3, "aaa", "one")
	appendFile(t, path, strings.TrimSuffix(line[40:], "\n"))
	check("line without newline", 4, "aaa", "one")
	appendFile(t, path, "\n"+`{"type":"summary","summary":"two"}`+"\n")
	check("line finished", 4, "aaa", "two")

	rewrite(strings.Repeat(claudeUserLine("replaced"), 40))
	check("replaced by a longer file", 40, "replaced", "")
	rewrite(strings.Repeat(claudeUserLine("replacer"), 40))
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	check("replaced by a file of the same size", 40, "replacer", "")
	if err := os.Truncate(path, int64(3*len(claudeUserLine("replacer")))); err != nil {
		t.Fatal(err)
	}
	check("truncated", 3, "replacer", "")

	noUser := `{"type":"summary","cwd":"/work/other","summary":"early"}` + "\n"
	rewrite(noUser)
	check("no user messages", 0, "(Empty session)", "")
	appendFile(t, path, claudeUserLine("late"))
	check("first user message", 1, "late", "early")

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for name, adapter := range map[string]*ClaudeAdapter{"running": running, "restarted": newCachedClaude(home)} {
		if got := listClaude(t, adapter); len(got) != 0 {
			t.Errorf("deleted: %s server still lists %+v", name, got)
		}
	}
	writeClaudeSession(t, home, "other", claudeUserLine("other"))
	listClaude(t, running)
	reloaded := newCachedClaude(home)
	reloaded.scans.file("")
	if _, kept := reloaded.scans.files[path]; kept {
		t.Error("the deleted session was not dropped from the saved scans")
	}
}

func TestClaudeListingReadsOnlyWhatChanged(t *testing.T) {
	home := t.TempDir()
	content := claudeUserLine(strings.Repeat("start", 2000)) + claudeUserLine("middle") + claudeUserLine(strings.Repeat("end", 2000))
	path := writeClaudeSession(t, home, "s", content)
	stat, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	running := newCachedClaude(home)
	listClaude(t, running)

	// Break a line without a trace. Reading it again would lower the count.
	broken := strings.Replace(content, `{"type":"user","cwd":"/work/project","message":{"role":"user","content":"middle"`,
		`["type":"user","cwd":"/work/project","message":{"role":"user","content":"middle"`, 1)
	if err := os.WriteFile(path, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, stat.ModTime(), stat.ModTime()); err != nil {
		t.Fatal(err)
	}
	if got := listClaude(t, &ClaudeAdapter{homeDir: home}); got[0].UserMessageCount != 2 {
		t.Fatalf("expected an uncached listing to see the broken line, got %+v", got)
	}
	check := func(step string, want int) {
		t.Helper()
		for name, adapter := range map[string]*ClaudeAdapter{"running": running, "restarted": newCachedClaude(home)} {
			if got := listClaude(t, adapter); got[0].UserMessageCount != want {
				t.Errorf("%s: %s server read the start of the file again: %d user messages, want %d", step, name, got[0].UserMessageCount, want)
			}
		}
	}
	check("unchanged", 3)
	appendFile(t, path, claudeUserLine("added"))
	check("appended", 4)
}

func TestClaudeUnusableSavedScansAreIgnored(t *testing.T) {
	var otherVersion bytes.Buffer
	home := t.TempDir()
	path := writeClaudeSession(t, home, "s", claudeUserLine("question"))
	stat, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := gob.NewEncoder(&otherVersion).Encode(savedClaudeScans{
		Version: claudeScansVersion + 1,
		Scans:   map[string]claudeScan{path: {Size: stat.Size(), ModTime: stat.ModTime().UnixNano(), Latest: claudeInfo{FirstMessage: "stale"}}},
	}); err != nil {
		t.Fatal(err)
	}
	for name, saved := range map[string][]byte{"empty": nil, "damaged": []byte("not a gob file"), "cut short": otherVersion.Bytes()[:40], "other version": otherVersion.Bytes()} {
		t.Run(name, func(t *testing.T) {
			adapter := newCachedClaude(home)
			if err := os.MkdirAll(filepath.Dir(adapter.scans.path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(adapter.scans.path, saved, 0o600); err != nil {
				t.Fatal(err)
			}
			if got := listClaude(t, adapter); len(got) != 1 || got[0].FirstMessage != "question" {
				t.Errorf("unexpected sessions: %+v", got)
			}
			reloaded := newCachedClaude(home)
			reloaded.scans.file("")
			if len(reloaded.scans.files) != 2 { // The session and the "" asked for here
				t.Errorf("the saved scans were not replaced: %d entries", len(reloaded.scans.files))
			}
		})
	}
}

func TestClaudeSavedScansArePrivate(t *testing.T) {
	home := t.TempDir()
	writeClaudeSession(t, home, "s", claudeUserLine("question"))
	adapter := newCachedClaude(home)
	listClaude(t, adapter)
	entries, err := os.ReadDir(filepath.Dir(adapter.scans.path))
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected only the saved scans, got %v, %v", entries, err)
	}
	info, err := entries[0].Info()
	if err != nil || info.Mode().Perm()&0o077 != 0 {
		t.Errorf("other users can read the saved scans: %v, %v", info.Mode(), err)
	}
}

func TestClaudeConcurrentListings(t *testing.T) {
	home := t.TempDir()
	const files, appends = 8, 20
	paths := make([]string, files)
	for i := range paths {
		paths[i] = writeClaudeSession(t, home, string(rune('a'+i)), claudeUserLine("question"))
	}
	shared, other := newCachedClaude(home), newCachedClaude(home) // Two servers
	var wg sync.WaitGroup
	for _, path := range paths {
		wg.Go(func() {
			for range appends {
				appendFile(t, path, claudeUserLine("more"))
			}
		})
	}
	for i := range 6 {
		adapter := shared
		if i >= 4 {
			adapter = other
		}
		wg.Go(func() {
			for n := range 10 {
				limit := n % 3
				sessions, err := adapter.ListSessions("", limit)
				if want := map[int]int{0: files, 1: 1, 2: 2}[limit]; err != nil || len(sessions) != want {
					t.Errorf("limit %d returned %d sessions, %v", limit, len(sessions), err)
				}
			}
		})
	}
	wg.Wait()
	for _, adapter := range []*ClaudeAdapter{shared, other, newCachedClaude(home)} {
		sessions := listClaude(t, adapter)
		if len(sessions) != files {
			t.Fatalf("got %d sessions", len(sessions))
		}
		for _, session := range sessions {
			if session.UserMessageCount != appends+1 {
				t.Errorf("session %s has %d user messages, want %d", session.ID, session.UserMessageCount, appends+1)
			}
		}
	}
}
