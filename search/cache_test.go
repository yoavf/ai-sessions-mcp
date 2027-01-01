package search

import (
	"maps"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yoavf/ai-sessions-mcp/adapters"
)

func newTempCache(t *testing.T) *Cache {
	t.Helper()
	cachePath := filepath.Join(t.TempDir(), "cache.db")
	cache, err := NewCache(cachePath)
	if err != nil {
		t.Fatalf("NewCache failed: %v", err)
	}
	t.Cleanup(func() {
		_ = cache.Close()
	})
	return cache
}

func TestTokenizeAndTermFrequency(t *testing.T) {
	tokens := Tokenize("Hello, HELLO! numbers123 stay; x y z.")
	want := []string{"hello", "hello", "numbers123", "stay"}
	if len(tokens) != len(want) {
		t.Fatalf("Tokenize produced %v, want %v", tokens, want)
	}
	for i, token := range tokens {
		if token != want[i] {
			t.Fatalf("Tokenize[%d]=%q want %q", i, token, want[i])
		}
	}

	freqs := TermFrequency(tokens)
	if freq := freqs["hello"]; freq != 2 {
		t.Fatalf("TermFrequency for hello=%d want 2", freq)
	}
	if _, ok := freqs["x"]; ok {
		t.Fatal("Tokenize should skip single letter tokens")
	}
}

func TestBM25Score(t *testing.T) {
	scorer := NewBM25Scorer(100, 10)
	termFreqs := map[string]int{"gopher": 2}
	docFreqs := map[string]int{"gopher": 1}
	score := scorer.Score([]string{"gopher"}, termFreqs, 120, docFreqs)

	// Recalculate expected score inline for clarity
	idf := math.Log((10 - 1 + 0.5) / (1 + 0.5))
	tfNorm := (2 * (k1 + 1)) / (2 + k1*(1-b+b*120/100))
	want := idf * tfNorm

	if math.Abs(score-want) > 1e-9 {
		t.Fatalf("BM25 score=%f want %f", score, want)
	}
	if score <= 0 {
		t.Fatal("BM25 score should be positive")
	}
}

func TestGetSnippet(t *testing.T) {
	content := "This is the beginning of the document. Important keyword appears here followed by more context."
	snippet := GetSnippet(content, []string{"keyword"}, 40)
	if !strings.Contains(snippet, "keyword") {
		t.Fatalf("snippet missing keyword: %q", snippet)
	}
	if !strings.HasPrefix(snippet, "...") || !strings.HasSuffix(snippet, "...") {
		t.Fatalf("snippet should use ellipsis when trimming, got %q", snippet)
	}
}

func TestCacheIndexSearchAndNeedsReindex(t *testing.T) {
	cache := newTempCache(t)
	tempDir := t.TempDir()
	filePath := filepath.Join(tempDir, "session.jsonl")
	if err := os.WriteFile(filePath, []byte("test"), 0o644); err != nil {
		t.Fatalf("write session file: %v", err)
	}

	session := adapters.Session{
		ID:           "sess-123",
		Source:       "codex",
		ProjectPath:  "/workspace",
		FirstMessage: "Initial intro",
		Summary:      "Summary info",
		Timestamp:    time.Now(),
		FilePath:     filePath,
	}

	content := "Initial intro explains context. Keyword appears in the detailed content block to verify search."
	if err := cache.IndexSession(session, content); err != nil {
		t.Fatalf("IndexSession failed: %v", err)
	}

	needs, err := cache.NeedsReindex(session.ID, filePath)
	if err != nil {
		t.Fatalf("NeedsReindex failed: %v", err)
	}
	if needs {
		t.Fatal("session should not need reindex immediately after indexing")
	}

	results, err := cache.Search("keyword", "codex", "/workspace", 5)
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("Search returned %d results, want 1", len(results))
	}
	if !strings.Contains(strings.ToLower(results[0].Snippet), "keyword") {
		t.Fatalf("snippet missing keyword: %q", results[0].Snippet)
	}

	// Ensure source/project filters apply
	results, err = cache.Search("keyword", "other", "/workspace", 5)
	if err != nil {
		t.Fatalf("Search with source filter failed: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("expected no results with mismatched source, got %d", len(results))
	}

	// Update file mtime to trigger reindex requirement
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(filePath, future, future); err != nil {
		t.Fatalf("Chtimes failed: %v", err)
	}

	needs, err = cache.NeedsReindex(session.ID, filePath)
	if err != nil {
		t.Fatalf("NeedsReindex (after touch) failed: %v", err)
	}
	if !needs {
		t.Fatal("expected NeedsReindex to return true after file mtime change")
	}
}

func TestNeedsReindexFollowsMovedFile(t *testing.T) {
	cache := newTempCache(t)
	dir := t.TempDir()
	plain, moved, copied := filepath.Join(dir, "a.jsonl"), filepath.Join(dir, "a.jsonl.zst"), filepath.Join(dir, "b.jsonl")
	modified := time.Now().Add(-time.Hour)
	for _, path := range []string{plain, copied} {
		if err := os.WriteFile(path, []byte("test"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, modified, modified); err != nil {
			t.Fatal(err)
		}
	}
	session := adapters.Session{ID: "sess", Source: "codex", Timestamp: time.Now(), FilePath: plain}
	if err := cache.IndexSession(session, "keyword"); err != nil {
		t.Fatal(err)
	}
	check := func(path, want string) {
		t.Helper()
		if needs, err := cache.NeedsReindex("sess", path); err != nil || needs {
			t.Fatalf("NeedsReindex(%q) = %v, %v; want false", path, needs, err)
		}
		results, err := cache.Search("keyword", "", "", 0)
		if err != nil || len(results) != 1 || results[0].Session.FilePath != want {
			t.Fatalf("unexpected results: %+v, %v; want file %q", results, err, want)
		}
	}

	check(copied, plain) // The indexed file is still there
	if err := os.Rename(plain, moved); err != nil {
		t.Fatal(err)
	}
	check(moved, moved)
}

func TestSplitCodexSessionsAreReindexedOnce(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "cache.db")
	cache, err := NewCache(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"whole": filepath.Join(dir, "rollout-1-whole.jsonl"),
		"split": filepath.Join(dir, "rollout-1-split_2.jsonl"),
	}
	index := func(id string) {
		t.Helper()
		if err := cache.IndexSession(adapters.Session{ID: id, Source: "codex", Timestamp: time.Now(), FilePath: files[id]}, "keyword"); err != nil {
			t.Fatal(err)
		}
	}
	check := func(id string, want bool) {
		t.Helper()
		if needs, err := cache.NeedsReindex(id, files[id]); err != nil || needs != want {
			t.Errorf("NeedsReindex(%q) = %v, %v; want %v", id, needs, err, want)
		}
	}
	reopen := func() {
		t.Helper()
		if err := cache.Close(); err != nil {
			t.Fatal(err)
		}
		if cache, err = NewCache(dbPath); err != nil {
			t.Fatal(err)
		}
	}
	for id, path := range files {
		if err := os.WriteFile(path, []byte("test"), 0o644); err != nil {
			t.Fatal(err)
		}
		index(id)
	}
	// As left by a version that did not join split sessions.
	if _, err := cache.db.Exec("PRAGMA user_version = 0"); err != nil {
		t.Fatal(err)
	}

	reopen()
	defer func() { cache.Close() }()
	check("whole", false)
	check("split", true)
	index("split")
	reopen()
	check("split", false)
}

func TestCountTermsMatchesTokenize(t *testing.T) {
	for _, text := range []string{
		"", "a", "Hello, HELLO! numbers123 stay; x y z.", "ΑΒΓ İstanbul naïve ÀÉ é 日本語 x日", "bad\xffutf8 \xf0 end", "trailing",
	} {
		tokens := Tokenize(text)
		freqs, total := countTerms(text)
		if total != len(tokens) || !maps.Equal(freqs, TermFrequency(tokens)) {
			t.Errorf("countTerms(%q) = %v, %d; tokens are %q", text, freqs, total, tokens)
		}
	}
}

func TestCacheUpgradesOlderDatabaseAndMarksPartialSessions(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "cache.db")
	filePath := filepath.Join(dir, "session.jsonl")
	if err := os.WriteFile(filePath, []byte("test"), 0o644); err != nil {
		t.Fatal(err)
	}

	// A database as created by version 1.7.0, with one indexed session.
	cache, err := NewCache(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	session := adapters.Session{ID: "old", Source: "codex", Timestamp: time.Now(), FilePath: filePath}
	if err := cache.IndexSession(session, "keyword from before"); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.db.Exec("ALTER TABLE sessions DROP COLUMN content_truncated; PRAGMA user_version = 0"); err != nil {
		t.Fatal(err)
	}
	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}

	cache, err = NewCache(dbPath)
	if err != nil {
		t.Fatalf("failed to open older database: %v", err)
	}
	defer cache.Close()
	session.ID = "large"
	if err := cache.IndexText(session, IndexedText{Content: "keyword from now", Partial: true}); err != nil {
		t.Fatal(err)
	}

	results, err := cache.Search("keyword", "", "", 0)
	if err != nil || len(results) != 2 {
		t.Fatalf("unexpected results: %+v, %v", results, err)
	}
	for _, result := range results {
		if want := result.Session.ID == "large"; result.Partial != want {
			t.Errorf("session %q: Partial = %v, want %v", result.Session.ID, result.Partial, want)
		}
	}
}

func TestCacheUpgradeStartsOver(t *testing.T) {
	dir := t.TempDir()
	dbPath, filePath := filepath.Join(dir, "cache.db"), filepath.Join(dir, "session.jsonl")
	if err := os.WriteFile(filePath, []byte("test"), 0o644); err != nil {
		t.Fatal(err)
	}
	session := adapters.Session{ID: "s", Source: "codex", FirstMessage: "first", Timestamp: time.Now(), FilePath: filePath}
	open := func() *Cache {
		t.Helper()
		cache, err := NewCache(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		return cache
	}
	requireIndexed := func(cache *Cache, session adapters.Session, want bool) IndexedText {
		t.Helper()
		text, ok, err := cache.Indexed(session)
		if err != nil || ok != want {
			t.Fatalf("Indexed = %v, %v; want %v", ok, err, want)
		}
		return text
	}

	// A database as created before sessions could be extended.
	cache := open()
	if err := cache.IndexSession(session, "first keyword"); err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"read_mark", "content_full"} {
		if _, err := cache.db.Exec("ALTER TABLE sessions DROP COLUMN " + column); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cache.db.Exec("PRAGMA user_version = 1"); err != nil {
		t.Fatal(err)
	}
	cache.Close()
	cache = open()
	defer cache.Close()
	requireIndexed(cache, session, false)
	if results, err := cache.Search("keyword", "", "", 0); err != nil || len(results) != 1 {
		t.Fatalf("the upgrade lost the index: %+v, %v", results, err)
	}

	text := IndexedText{Content: "first keyword", Partial: true, Mark: adapters.ReadMark("mark")}
	if err := cache.IndexText(session, text); err != nil {
		t.Fatal(err)
	}
	if got := requireIndexed(cache, session, true); got.Content != text.Content || !got.Partial || got.Full || string(got.Mark) != "mark" {
		t.Errorf("got %+v, want %+v", got, text)
	}
	other := session
	other.FirstMessage = "another"
	requireIndexed(cache, other, false)
	if err := cache.ExtendText(session, text, IndexedText{Content: "something else"}); err == nil {
		t.Error("text that does not extend the indexed one was accepted")
	}

	// An older server replaces the row without knowing the new columns.
	if _, err := cache.db.Exec(`INSERT OR REPLACE INTO sessions (id, source, project_path, file_path, first_message, summary, timestamp, last_indexed, file_mtime, content)
		VALUES ('s', 'codex', '', ?, 'first', '', 0, 0, 0, 'first')`, filePath); err != nil {
		t.Fatal(err)
	}
	requireIndexed(cache, session, false)
}
