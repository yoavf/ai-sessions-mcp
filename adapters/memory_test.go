package adapters

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testMB = 1 << 20

// peakHeap runs fn and returns the highest live-plus-garbage heap seen above
// the starting point, in bytes.
func peakHeap(tb testing.TB, fn func()) uint64 {
	tb.Helper()
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	var peak atomic.Uint64
	stop, done := make(chan struct{}), make(chan struct{})
	sample := func() {
		var now runtime.MemStats
		runtime.ReadMemStats(&now)
		if now.HeapAlloc > peak.Load() {
			peak.Store(now.HeapAlloc)
		}
	}
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				sample()
			}
		}
	}()
	fn()
	sample()
	close(stop)
	<-done
	if peak.Load() < before.HeapAlloc {
		return 0
	}
	return peak.Load() - before.HeapAlloc
}

type codexRollout struct {
	id           string
	project      string
	compacted    int // number of "compacted" records
	compactedLen int // size of each one
	turns        int // user and assistant message pairs
	replyLen     int // size of each assistant reply
}

func codexMessageLine(role, kind, text string) string {
	return fmt.Sprintf(`{"timestamp":"2026-08-15T12:00:03Z","type":"response_item","payload":{"type":"message","role":%q,"content":[{"type":%q,"text":%s}]}}`+"\n", role, kind, quoteJSON(text))
}

// writeCodexRollout generates a rollout shaped like a long Codex session: a few
// small messages among large context snapshots that are not messages.
func writeCodexRollout(tb testing.TB, homeDir, name string, r codexRollout) string {
	tb.Helper()
	dir := filepath.Join(homeDir, ".codex", "sessions", "2026", "08", "15")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		tb.Fatal(err)
	}
	path := filepath.Join(dir, "rollout-"+name+".jsonl")
	file, err := os.Create(path)
	if err != nil {
		tb.Fatal(err)
	}
	defer file.Close()
	w := bufio.NewWriterSize(file, testMB)
	fmt.Fprintf(w, `{"timestamp":"2026-08-15T12:00:00Z","type":"session_meta","payload":{"id":%q,"timestamp":"2026-08-15T12:00:00Z","cwd":%s}}`+"\n", r.id, quoteJSON(r.project))
	filler := strings.Repeat("x", r.compactedLen)
	reply := strings.Repeat("reply words ", r.replyLen/12+1)
	for i := 0; i < max(r.compacted, r.turns); i++ {
		if i < r.turns {
			w.WriteString(codexMessageLine("user", "input_text", fmt.Sprintf("question %d", i)))
			w.WriteString(codexMessageLine("assistant", "output_text", fmt.Sprintf("answer %d %s", i, reply)))
		}
		if i < r.compacted {
			fmt.Fprintf(w, `{"timestamp":"2026-08-15T12:00:04Z","type":"compacted","payload":{"message":"","replacement_history":[{"type":"message","role":"user","content":[{"type":"input_text","text":"%s"}]}]}}`+"\n", filler)
		}
	}
	if err := w.Flush(); err != nil {
		tb.Fatal(err)
	}
	return path
}

// memoryLimit is the heap growth allowed while reading generated sessions that
// are several times larger. Reading them whole takes at least their own size.
const memoryLimit = 24 * testMB

func requireBounded(t *testing.T, path string, fn func()) {
	t.Helper()
	stat, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if stat.Size() < 3*memoryLimit {
		t.Fatalf("test file is only %d bytes, too small to tell", stat.Size())
	}
	if peak := peakHeap(t, fn); peak > memoryLimit {
		t.Errorf("heap grew by %d MB reading a %d MB file, limit %d MB", peak/testMB, stat.Size()/testMB, memoryLimit/testMB)
	}
}

func TestCodexMemoryStaysBounded(t *testing.T) {
	snapshots := codexRollout{compacted: 24, compactedLen: 4 * testMB, turns: 5}
	list := func(t *testing.T, c *CodexAdapter) {
		sessions, err := c.ListSessions("", 3)
		if err != nil || len(sessions) != 1 || sessions[0].UserMessageCount != 5 || sessions[0].FirstMessage != "question 0" {
			t.Errorf("unexpected sessions: %+v, %v", sessions, err)
		}
	}
	get := func(t *testing.T, c *CodexAdapter) {
		messages, err := c.GetSession("big", 0, 2)
		if err != nil || len(messages) != 2 || messages[0].Content != "question 0" {
			t.Errorf("unexpected messages: %d, %v", len(messages), err)
		}
	}

	tests := []struct {
		name    string
		rollout codexRollout
		run     func(*testing.T, *CodexAdapter, string)
	}{
		{"list", snapshots, func(t *testing.T, c *CodexAdapter, _ string) { list(t, c) }},
		{"list with one very long line", codexRollout{compacted: 1, compactedLen: 96 * testMB, turns: 5},
			func(t *testing.T, c *CodexAdapter, _ string) { list(t, c) }},
		{"first page", codexRollout{turns: 96, replyLen: testMB}, func(t *testing.T, c *CodexAdapter, _ string) { get(t, c) }},
		{"last page", codexRollout{turns: 96, replyLen: testMB}, func(t *testing.T, c *CodexAdapter, _ string) {
			messages, err := c.GetSession("big", 95, 2)
			if err != nil || len(messages) != 2 || messages[0].Content != "question 95" {
				t.Errorf("unexpected messages: %d, %v", len(messages), err)
			}
		}},
		{"overlapping requests", snapshots, func(t *testing.T, c *CodexAdapter, _ string) {
			var wg sync.WaitGroup
			for i := 0; i < 3; i++ {
				wg.Add(2)
				go func() { defer wg.Done(); list(t, c) }()
				go func() { defer wg.Done(); get(t, c) }()
			}
			wg.Wait()
		}},
		{"while being written", snapshots, func(t *testing.T, c *CodexAdapter, path string) {
			stop, done := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(done)
				for {
					select {
					case <-stop:
						return
					default:
						appendFile(t, path, codexMessageLine("assistant", "output_text", "tick"))
					}
				}
			}()
			for i := 0; i < 5; i++ {
				list(t, c)
			}
			close(stop)
			<-done
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			tc.rollout.id, tc.rollout.project = "big", home
			path := writeCodexRollout(t, home, "big", tc.rollout)
			adapter := &CodexAdapter{homeDir: home}
			requireBounded(t, path, func() { tc.run(t, adapter, path) })
		})
	}
}

func TestClaudeMemoryStaysBounded(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".claude", "projects", "-project")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "big.jsonl")
	reply := strings.Repeat("reply words ", 2*testMB/12)
	writeLines(t, path, 48, func(i int) string {
		return fmt.Sprintf(`{"type":"user","cwd":"/work/project","message":{"role":"user","content":"question %d"}}`+"\n"+
			`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"%s"}]}}`+"\n", i, reply)
	})
	adapter := &ClaudeAdapter{homeDir: home}
	requireBounded(t, path, func() {
		sessions, err := adapter.ListSessions("", 0)
		if err != nil || len(sessions) != 1 || sessions[0].UserMessageCount != 48 || sessions[0].ProjectPath != "/work/project" {
			t.Errorf("unexpected sessions: %+v, %v", sessions, err)
		}
		messages, err := adapter.GetSession("big", 47, 2)
		if err != nil || len(messages) != 2 || messages[0].Content != "question 47" {
			t.Errorf("unexpected messages: %d, %v", len(messages), err)
		}
	})
}

func TestCopilotMemoryStaysBounded(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".copilot", "session-state", "big")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "events.jsonl")
	reply := strings.Repeat("reply words ", 40000)
	writeLines(t, path, 200, func(i int) string {
		return fmt.Sprintf(`{"type":"user.message","data":{"content":"question %d"}}`+"\n"+
			`{"type":"tool.execution_start","data":{"arguments":{"path":"/work/project/dir%d/file"}}}`+"\n"+
			`{"type":"assistant.message","data":{"content":"%s"}}`+"\n", i, i, reply)
	})
	adapter := &CopilotAdapter{homeDir: home}
	requireBounded(t, path, func() {
		sessions, err := adapter.SearchSessions("", "question 199", 0)
		if err != nil || len(sessions) != 1 || sessions[0].UserMessageCount != 200 || sessions[0].ProjectPath != "/work/project" {
			t.Errorf("unexpected sessions: %+v, %v", sessions, err)
		}
		messages, err := adapter.GetSession("big", 199, 2)
		if err != nil || len(messages) != 2 || messages[0].Content != "question 199" {
			t.Errorf("unexpected messages: %d, %v", len(messages), err)
		}
	})
}

// BenchmarkCodexList shows that time grows with file size while memory does not.
func BenchmarkCodexList(b *testing.B) {
	for _, snapshots := range []int{4, 16, 64} {
		b.Run(fmt.Sprintf("%dMB", snapshots*4), func(b *testing.B) {
			home := b.TempDir()
			writeCodexRollout(b, home, "big", codexRollout{id: "big", project: home, compacted: snapshots, compactedLen: 4 * testMB, turns: 5})
			var peak uint64
			for b.Loop() {
				adapter := &CodexAdapter{homeDir: home} // No earlier scan to resume
				peak = max(peak, peakHeap(b, func() {
					if _, err := adapter.ListSessions("", 0); err != nil {
						b.Fatal(err)
					}
				}))
			}
			b.ReportMetric(float64(peak)/testMB, "peak-MB")
		})
	}
}

func writeLines(tb testing.TB, path string, count int, line func(i int) string) {
	tb.Helper()
	file, err := os.Create(path)
	if err != nil {
		tb.Fatal(err)
	}
	defer file.Close()
	w := bufio.NewWriterSize(file, testMB)
	for i := 0; i < count; i++ {
		w.WriteString(line(i))
	}
	if err := w.Flush(); err != nil {
		tb.Fatal(err)
	}
}

func appendFile(tb testing.TB, path, text string) {
	tb.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		tb.Error(err)
		return
	}
	defer file.Close()
	if _, err := file.WriteString(text); err != nil {
		tb.Error(err)
	}
}
