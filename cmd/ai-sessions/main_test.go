package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yoavf/ai-sessions-mcp/adapters"
	"github.com/yoavf/ai-sessions-mcp/search"
)

func TestMCPServerProcess(t *testing.T) {
	if os.Getenv("AI_SESSIONS_MCP_TEST_PROCESS") != "1" {
		return
	}
	os.Args = []string{os.Args[0]}
	main()
	os.Exit(0)
}

func TestVersionProcess(t *testing.T) {
	if os.Getenv("AI_SESSIONS_VERSION_TEST_PROCESS") != "1" {
		return
	}
	os.Args = []string{os.Args[0], "--version"}
	main()
	os.Exit(0)
}

func TestVersionUsesBuildVersion(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestVersionProcess$")
	cmd.Env = append(os.Environ(), "AI_SESSIONS_VERSION_TEST_PROCESS=1")
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("version command failed: %v", err)
	}
	if got, want := string(output), "aisessions version dev\n"; got != want {
		t.Fatalf("version output = %q, want %q", got, want)
	}
}

func overrideEnv(environ []string, overrides ...string) []string {
	overrideKeys := make(map[string]struct{}, len(overrides))
	for _, entry := range overrides {
		key, _, _ := strings.Cut(entry, "=")
		overrideKeys[strings.ToUpper(key)] = struct{}{}
	}

	result := make([]string, 0, len(environ)+len(overrides))
	for _, entry := range environ {
		key, _, _ := strings.Cut(entry, "=")
		if _, overridden := overrideKeys[strings.ToUpper(key)]; !overridden {
			result = append(result, entry)
		}
	}
	return append(result, overrides...)
}

func TestOverrideEnvReplacesExistingValuesCaseInsensitively(t *testing.T) {
	got := overrideEnv(
		[]string{"HOME=/real-home", "Path=/bin", "home=/duplicate-home"},
		"HOME=/test-home",
		"USERPROFILE=/test-home",
	)
	want := []string{"Path=/bin", "HOME=/test-home", "USERPROFILE=/test-home"}
	if !slices.Equal(got, want) {
		t.Fatalf("overrideEnv() = %q, want %q", got, want)
	}
}

func TestMCPStdioServerListsAndCallsReadOnlyTools(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	testHome := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestMCPServerProcess$")
	cmd.Env = overrideEnv(os.Environ(),
		"AI_SESSIONS_MCP_TEST_PROCESS=1",
		"HOME="+testHome,
		"USERPROFILE="+testHome,
	)

	client := mcp.NewClient(&mcp.Implementation{
		Name:    "ai-sessions-test-client",
		Version: "1.0.0",
	}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("failed to connect over stdio: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	toolsResult, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("failed to list tools: %v", err)
	}

	wantTools := map[string]bool{
		"list_available_sources": false,
		"list_sessions":          false,
		"search_sessions":        false,
		"get_session":            false,
	}
	for _, tool := range toolsResult.Tools {
		if _, ok := wantTools[tool.Name]; !ok {
			t.Fatalf("unexpected tool %q", tool.Name)
		}
		wantTools[tool.Name] = true
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("tool %q must advertise readOnlyHint", tool.Name)
		}
	}
	for name, found := range wantTools {
		if !found {
			t.Errorf("missing tool %q", name)
		}
	}

	callResult, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "list_available_sources",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("failed to call list_available_sources: %v", err)
	}
	if callResult.IsError {
		t.Fatal("list_available_sources returned an MCP error")
	}
	if len(callResult.Content) != 1 {
		t.Fatalf("expected one content block, got %d", len(callResult.Content))
	}
	textContent, ok := callResult.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected text content, got %T", callResult.Content[0])
	}
	var payload struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal([]byte(textContent.Text), &payload); err != nil {
		t.Fatalf("invalid JSON tool result: %v", err)
	}
	if payload.Count != 6 {
		t.Fatalf("expected 6 available sources, got %d", payload.Count)
	}
	cachePath := filepath.Join(testHome, ".cache", "ai-sessions", "search.db")
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("server did not create its cache under the isolated test home: %v", err)
	}
}

type stubAdapter struct {
	sessions  []adapters.Session
	messages  map[string][]adapters.Message
	listErr   error
	listCalls int
	getCalls  map[string]int
}

func newStubAdapter(sessions []adapters.Session, messages map[string][]adapters.Message) *stubAdapter {
	if messages == nil {
		messages = make(map[string][]adapters.Message)
	}
	return &stubAdapter{
		sessions: sessions,
		messages: messages,
		getCalls: make(map[string]int),
	}
}

func (s *stubAdapter) Name() string {
	return "stub"
}

func (s *stubAdapter) ListSessions(projectPath string, limit int) ([]adapters.Session, error) {
	s.listCalls++
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.sessions, nil
}

func (s *stubAdapter) GetSession(sessionID string, page, pageSize int) ([]adapters.Message, error) {
	s.getCalls[sessionID]++
	if msgs, ok := s.messages[sessionID]; ok {
		return msgs, nil
	}
	return nil, fmt.Errorf("unknown session %s", sessionID)
}

func (s *stubAdapter) SearchSessions(projectPath, query string, limit int) ([]adapters.Session, error) {
	return nil, nil
}

func newTestCache(t *testing.T) *search.Cache {
	t.Helper()
	cachePath := filepath.Join(t.TempDir(), "cache.db")
	cache, err := search.NewCache(cachePath)
	if err != nil {
		t.Fatalf("failed to create cache: %v", err)
	}
	t.Cleanup(func() {
		_ = cache.Close()
	})
	return cache
}

func TestIndexSessionsIndexesAndSkipsUpToDateSessions(t *testing.T) {
	cache := newTestCache(t)

	sessionFile := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(sessionFile, []byte("dummy"), 0o644); err != nil {
		t.Fatalf("failed to create session file: %v", err)
	}

	session := adapters.Session{
		ID:           "sess-1",
		Source:       "stub",
		ProjectPath:  "/project",
		FirstMessage: "Initial question",
		Summary:      "Helpful summary",
		Timestamp:    time.Now(),
		FilePath:     sessionFile,
	}

	messages := map[string][]adapters.Message{
		"sess-1": {
			{Role: "user", Content: "unique keyword appears here", Timestamp: time.Now()},
			{Role: "assistant", Content: "assistant reply", Timestamp: time.Now()},
		},
	}

	adapter := newStubAdapter([]adapters.Session{session}, messages)

	adaptersMap := map[string]adapters.SessionAdapter{"stub": adapter}

	if err := indexSessions(context.Background(), adaptersMap, cache, "", ""); err != nil {
		t.Fatalf("indexSessions returned error: %v", err)
	}

	if got := adapter.getCalls["sess-1"]; got != 1 {
		t.Fatalf("expected 1 GetSession call after initial index, got %d", got)
	}

	results, err := cache.Search("unique keyword", "", "", 10)
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 search result, got %d", len(results))
	}
	if results[0].Session.ID != "sess-1" {
		t.Fatalf("expected search result for sess-1, got %s", results[0].Session.ID)
	}

	if err := indexSessions(context.Background(), adaptersMap, cache, "", ""); err != nil {
		t.Fatalf("indexSessions (second run) returned error: %v", err)
	}
	if got := adapter.getCalls["sess-1"]; got != 1 {
		t.Fatalf("expected GetSession call count to remain 1, got %d", got)
	}

	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(sessionFile, future, future); err != nil {
		t.Fatalf("failed to update file mtime: %v", err)
	}

	if err := indexSessions(context.Background(), adaptersMap, cache, "", ""); err != nil {
		t.Fatalf("indexSessions (after mtime change) returned error: %v", err)
	}
	if got := adapter.getCalls["sess-1"]; got != 2 {
		t.Fatalf("expected GetSession call count to be 2 after reindex, got %d", got)
	}
}

func TestIndexSessionsSkipsUnknownSource(t *testing.T) {
	cache := newTestCache(t)

	adapter := newStubAdapter(nil, nil)
	adaptersMap := map[string]adapters.SessionAdapter{"stub": adapter}

	if err := indexSessions(context.Background(), adaptersMap, cache, "other", ""); err != nil {
		t.Fatalf("indexSessions returned error: %v", err)
	}

	if adapter.listCalls != 0 {
		t.Fatalf("expected ListSessions not to be called, got %d", adapter.listCalls)
	}
	if len(adapter.getCalls) != 0 {
		t.Fatalf("expected GetSession not to be called, got %d calls", len(adapter.getCalls))
	}
}

// visitingAdapter streams messages, and records how many calls overlap.
type visitingAdapter struct {
	*stubAdapter
	running, maxRunning atomic.Int32
	visited             atomic.Int32
}

func (v *visitingAdapter) ListSessions(projectPath string, limit int) ([]adapters.Session, error) {
	running := v.running.Add(1)
	defer v.running.Add(-1)
	if running > v.maxRunning.Load() {
		v.maxRunning.Store(running)
	}
	time.Sleep(5 * time.Millisecond)
	return v.sessions, nil
}

func (v *visitingAdapter) VisitMessages(session adapters.Session, visit func(adapters.Message) error) error {
	for _, message := range v.messages[session.ID] {
		v.visited.Add(1)
		if err := visit(message); err != nil {
			return err
		}
	}
	return nil
}

func newVisitingAdapter(t *testing.T, messages ...adapters.Message) *visitingAdapter {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte("dummy"), 0o644); err != nil {
		t.Fatal(err)
	}
	session := adapters.Session{ID: "s", Source: "stub", FirstMessage: "first", Summary: "summary", Timestamp: time.Now(), FilePath: path}
	return &visitingAdapter{stubAdapter: newStubAdapter([]adapters.Session{session}, map[string][]adapters.Message{"s": messages})}
}

func TestSessionContentIsLimited(t *testing.T) {
	defer func(limit int) { maxIndexedBytes = limit }(maxIndexedBytes)

	adapter := newVisitingAdapter(t,
		adapters.Message{Content: "alpha"}, adapters.Message{}, adapters.Message{Content: "bêta"}, adapters.Message{Content: "gamma"})
	session := adapter.sessions[0]
	full := "first summary alpha bêta gamma"

	for _, tc := range []struct {
		limit   int
		want    string
		partial bool
	}{
		{1 << 20, full, false},
		{len(full), full, false},
		{len(full) - 1, "first summary alpha bêta gamm", true},
		{len("first summary alpha b") + 1, "first summary alpha b", true}, // Would split a character
		{3, "fir", true},
	} {
		maxIndexedBytes = tc.limit
		text, err := sessionText(context.Background(), adapter, session)
		if err != nil || text.Content != tc.want || text.Partial != tc.partial {
			t.Errorf("limit %d: got %q, %v, %v; want %q, %v", tc.limit, text.Content, text.Partial, err, tc.want, tc.partial)
		}
	}

	// Adapters that cannot stream give the same text.
	maxIndexedBytes = 1 << 20
	if text, err := sessionText(context.Background(), adapter.stubAdapter, session); err != nil || text.Partial || text.Content != full {
		t.Errorf("without streaming: got %q, %v, %v", text.Content, text.Partial, err)
	}
}

func TestSearchReportsPartiallyIndexedSession(t *testing.T) {
	adapter := newVisitingAdapter(t,
		adapters.Message{Content: "[message omitted because of size]", Truncated: true}, adapters.Message{Content: "needle"})
	cache := newTestCache(t)

	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	addSearchSessionsTool(server, map[string]adapters.SessionAdapter{"stub": adapter}, cache)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	if _, err := server.Connect(ctx, serverTransport, nil); err != nil {
		t.Fatal(err)
	}
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	search := func(query string) string {
		t.Helper()
		result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "search_sessions", Arguments: map[string]any{"query": query}})
		if err != nil || result.IsError {
			t.Fatalf("search failed: %+v, %v", result, err)
		}
		return result.Content[0].(*mcp.TextContent).Text
	}
	if text := search("needle"); !strings.Contains(text, `"partially_indexed": "Not all of this session is indexed`) {
		t.Errorf("result does not say that the index is partial: %s", text)
	}
	if text := search("omitted"); !strings.Contains(text, `"count": 0`) {
		t.Errorf("the notice itself was indexed: %s", text)
	}
}

func TestIndexSessionsRunsOneAtATime(t *testing.T) {
	adapter := newVisitingAdapter(t, adapters.Message{Content: "text"})
	cache := newTestCache(t)
	adaptersMap := map[string]adapters.SessionAdapter{"stub": adapter}

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := indexSessions(context.Background(), adaptersMap, cache, "", ""); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := adapter.maxRunning.Load(); got != 1 {
		t.Errorf("%d index runs overlapped, want 1", got)
	}
	if got := adapter.visited.Load(); got != 1 {
		t.Errorf("session was read %d times, want 1", got)
	}
}

func TestIndexSessionsStopsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	messages := make([]adapters.Message, 100)
	adapter := newVisitingAdapter(t, messages...)
	cancelling := &cancellingAdapter{visitingAdapter: adapter, cancel: cancel}
	err := indexSessions(ctx, map[string]adapters.SessionAdapter{"stub": cancelling}, newTestCache(t), "", "")
	if got := adapter.visited.Load(); got > 1 {
		t.Errorf("read %d messages after the request was cancelled (err %v)", got, err)
	}

	// A cancelled request does not wait for a run in progress.
	indexing <- struct{}{}
	defer func() { <-indexing }()
	if err := indexSessions(ctx, nil, nil, "", ""); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

// slowLister lists until the request is cancelled.
type slowLister struct{ *visitingAdapter }

func (s slowLister) ListSessionsContext(ctx context.Context, _ string, _ int) ([]adapters.Session, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestIndexSessionsStopsWhenCancelledWhileListing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	adapter := slowLister{newVisitingAdapter(t, adapters.Message{Content: "text"})}
	err := indexSessions(ctx, map[string]adapters.SessionAdapter{"stub": adapter}, newTestCache(t), "", "/project")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want context.DeadlineExceeded", err)
	}
	if got := adapter.visited.Load(); got != 0 {
		t.Errorf("read %d messages after the request was cancelled", got)
	}
}

type cancellingAdapter struct {
	*visitingAdapter
	cancel context.CancelFunc
}

func (c *cancellingAdapter) VisitMessages(session adapters.Session, visit func(adapters.Message) error) error {
	c.cancel()
	return c.visitingAdapter.VisitMessages(session, visit)
}
