package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/yoavf/ai-sessions-mcp/adapters"
	"github.com/yoavf/ai-sessions-mcp/search"
)

// indexFixture is a home folder with sessions and an index that is kept up to
// date while they change.
type indexFixture struct {
	t       *testing.T
	home    string
	adapter adapters.SessionAdapter
	cache   *search.Cache
	dbPath  string
	clock   time.Time
}

func newIndexFixture(t *testing.T, source string) *indexFixture {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	f := &indexFixture{t: t, home: home, dbPath: filepath.Join(home, "index.db"), clock: time.Now().Add(-time.Hour)}
	if source == "codex" {
		f.adapter, err = adapters.NewCodexAdapter()
	} else {
		f.adapter, err = adapters.NewClaudeAdapter()
	}
	if err != nil {
		t.Fatal(err)
	}
	f.cache = f.open(f.dbPath)
	return f
}

func (f *indexFixture) open(path string) *search.Cache {
	f.t.Helper()
	cache, err := search.NewCache(path)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { cache.Close() })
	return cache
}

// write replaces a file, or appends to it. The index compares whole seconds, so
// each change happens a minute after the one before.
func (f *indexFixture) write(path, content string, appending bool) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if appending {
		flags = os.O_APPEND | os.O_WRONLY
	}
	file, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := file.WriteString(content); err != nil {
		f.t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		f.t.Fatal(err)
	}
	f.touch(path)
}

func (f *indexFixture) touch(path string) {
	f.t.Helper()
	f.clock = f.clock.Add(time.Minute)
	if err := os.Chtimes(path, f.clock, f.clock); err != nil {
		f.t.Fatal(err)
	}
}

func (f *indexFixture) index(cache *search.Cache) {
	f.t.Helper()
	if err := indexSessions(context.Background(), map[string]adapters.SessionAdapter{"it": f.adapter}, cache, "", ""); err != nil {
		f.t.Fatal(err)
	}
}

// indexDump is everything in an index that search results are made of.
type indexDump struct {
	Sessions, Terms, Stats []string
}

func dumpIndex(t *testing.T, path string) indexDump {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	query := func(columns string) []string {
		rows, err := db.Query("SELECT json_array(" + columns + " ORDER BY 1")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var all []string
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				t.Fatal(err)
			}
			all = append(all, row)
		}
		return all
	}
	return indexDump{
		Sessions: query("id, project_path, file_path, first_message, summary, timestamp, file_mtime, doc_length, content, content_truncated, content_full) FROM sessions"),
		Terms:    query("term, session_id, term_frequency) FROM term_index"),
		Stats:    query("key, value) FROM search_stats"),
	}
}

// check updates the index and compares it with one made from nothing. The text
// of the only session is compared too, unless wantText is empty.
func (f *indexFixture) check(step, wantText string) {
	f.t.Helper()
	f.index(f.cache)
	freshPath := filepath.Join(f.t.TempDir(), "fresh.db")
	f.index(f.open(freshPath))
	got, want := dumpIndex(f.t, f.dbPath), dumpIndex(f.t, freshPath)
	if !reflect.DeepEqual(got, want) {
		f.t.Errorf("%s: the updated index differs from a new one:\n%.2000v\nwant\n%.2000v", step, got, want)
	}
	if wantText == "" {
		return
	}
	if text, _ := json.Marshal(wantText); len(want.Sessions) != 1 || !strings.Contains(want.Sessions[0], string(text)) {
		f.t.Errorf("%s: expected one session with text %q, got %.2000v", step, wantText, want.Sessions)
	}
}

const (
	testSession = "01a28048-df03-7af0-8640-cfd5d5c3d91e"
	testRevert  = "01a291fe-4f6a-74f1-9776-095ea2dd1cf3"
)

func (f *indexFixture) codexPath(name string) string {
	return filepath.Join(f.home, ".codex", "sessions", "rollout-"+name+".jsonl")
}

func (f *indexFixture) codexMeta(extra string) string {
	cwd, _ := json.Marshal(f.home)
	return fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"timestamp":"2026-12-20T10:00:00Z","cwd":%s%s}}`+"\n", testSession, cwd, extra)
}

func codexLine(role, text string) string {
	quoted, _ := json.Marshal(text)
	return fmt.Sprintf(`{"timestamp":"2026-12-20T10:00:01Z","type":"response_item","payload":{"type":"message","role":%q,"content":[{"type":"input_text","text":%s}]}}`+"\n", role, quoted)
}

func claudeLine(role, text string) string {
	quoted, _ := json.Marshal(text)
	return fmt.Sprintf(`{"type":%q,"cwd":"/work/project","message":{"role":%q,"content":%s}}`+"\n", role, role, quoted)
}

func TestIncrementalIndexMatchesFullIndex(t *testing.T) {
	for source, line := range map[string]func(role, text string) string{"codex": codexLine, "claude": claudeLine} {
		t.Run(source, func(t *testing.T) {
			f := newIndexFixture(t, source)
			path, meta := filepath.Join(f.home, ".claude", "projects", "-p", "s.jsonl"), ""
			if source == "codex" {
				path, meta = f.codexPath("2026-12-16T21-16-29-"+testSession), f.codexMeta("")
			}
			f.write(path, meta+line("user", "one apple"), false)
			f.check("start", "one apple one apple")
			f.write(path, line("assistant", "two apples, one pear")+line("user", "three"), true)
			f.check("appended", "one apple one apple two apples, one pear three")
			f.write(path, `{"type":"other","payload":{}}`+"\n", true)
			f.check("nothing to index", "one apple one apple two apples, one pear three")

			next := line("user", "four pears")
			f.write(path, next[:50], true)
			f.check("half a line", "one apple one apple two apples, one pear three")
			f.write(path, strings.TrimSuffix(next[50:], "\n"), true)
			f.check("line without newline", "one apple one apple two apples, one pear three four pears")
			f.write(path, "\n"+line("user", "five"), true)
			f.check("line finished", "one apple one apple two apples, one pear three four pears five")

			f.write(path, line("user", strings.Repeat("x", 11<<20)), true)
			f.check("message left out", "one apple one apple two apples, one pear three four pears five")
			f.write(path, line("user", "after"), true)
			f.check("after a message left out", "one apple one apple two apples, one pear three four pears five after")

			f.write(path, meta+strings.Repeat(line("user", "replaced"), 9), false)
			f.check("replaced", strings.TrimSpace(strings.Repeat("replaced ", 10)))
			f.write(path, meta+line("user", "replaced")+line("user", "shorter"), false)
			f.check("replaced by a shorter one", "replaced replaced shorter")
			f.write(path, meta+line("user", "replaced")+line("user", "changed")+line("user", "longer"), false)
			f.check("changed and longer", "replaced replaced changed longer")

			f.write(path, meta+line("assistant", "hello"), false)
			f.index(f.cache)
			f.write(path, line("user", "first question"), true)
			f.index(f.cache)
			fresh := filepath.Join(t.TempDir(), "fresh.db")
			f.index(f.open(fresh))
			if got, want := dumpIndex(t, f.dbPath), dumpIndex(t, fresh); !reflect.DeepEqual(got, want) {
				t.Errorf("late first message: got %v, want %v", got, want)
			}
		})
	}
}

func TestIncrementalIndexOfSplitAndCompressedCodexSession(t *testing.T) {
	f := newIndexFixture(t, "codex")
	first, second := f.codexPath("2026-12-16T21-16-29-"+testSession), f.codexPath("2026-12-20T07-48-12-"+testSession+"_"+testRevert)
	kept := f.codexMeta("") + codexLine("user", "one")
	f.write(first, kept+codexLine("user", "undone"), false)
	f.check("start", "one one undone")

	meta := f.codexMeta(fmt.Sprintf(`,"history_base":{"thread_id":%q,"end_ordinal_exclusive":1,"end_byte_offset":%d}`, testSession, len(kept)))
	f.write(second, meta+codexLine("user", "two"), false)
	f.check("reverted", "one one two")
	f.write(second, codexLine("user", "three"), true)
	f.check("reverted and appended", "one one two three")

	// The earlier part goes missing, and comes back.
	if err := os.Rename(first, first+".away"); err != nil {
		t.Fatal(err)
	}
	f.write(second, codexLine("user", "four"), true)
	f.check("earlier part missing", "two two three four")
	if err := os.Rename(first+".away", first); err != nil {
		t.Fatal(err)
	}
	f.write(second, codexLine("user", "five"), true)
	f.check("earlier part found", "one one two three four five")

	// Compressed for a while, then resumed.
	data, err := os.ReadFile(second)
	if err != nil {
		t.Fatal(err)
	}
	encoder, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(second+".zst", encoder.EncodeAll(data, nil), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(second+".zst", f.clock, f.clock); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(second); err != nil {
		t.Fatal(err)
	}
	f.check("compressed", "one one two three four five")
	if err := os.Remove(second + ".zst"); err != nil {
		t.Fatal(err)
	}
	f.write(second, string(data)+codexLine("user", "six"), false)
	f.check("resumed", "one one two three four five six")
}

// The first message can stay the same when an earlier part goes missing.
func TestIncrementalIndexNoticesMissingEarlierPart(t *testing.T) {
	f := newIndexFixture(t, "codex")
	first, second := f.codexPath("2026-12-16T21-16-29-"+testSession), f.codexPath("2026-12-20T07-48-12-"+testSession+"_"+testRevert)
	early := f.codexMeta("") + codexLine("assistant", "hello")
	f.write(first, early, false)
	f.write(second, f.codexMeta(fmt.Sprintf(`,"history_base":{"thread_id":%q,"end_ordinal_exclusive":1,"end_byte_offset":%d}`, testSession, len(early)))+codexLine("user", "two"), false)
	f.check("start", "two hello two")
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	f.write(second, codexLine("user", "three"), true)
	f.check("earlier part missing", "two two three")
	f.write(first, early, false)
	f.write(second, codexLine("user", "four"), true)
	f.check("earlier part found", "two hello two three four")
}

func TestIncrementalIndexKeepsToTheLimit(t *testing.T) {
	defer func(limit int) { maxIndexedBytes = limit }(maxIndexedBytes)
	// "é" does not fit in some of these, which leaves room for a shorter text.
	for limit := 10; limit <= 22; limit++ {
		maxIndexedBytes = limit
		f := newIndexFixture(t, "codex")
		path := f.codexPath(testSession)
		f.write(path, f.codexMeta("")+codexLine("user", "abc"), false)
		f.index(f.cache)
		for i, text := range []string{"dé", "éé", "g", "h", "i"} {
			f.write(path, codexLine("user", text), true)
			f.check(fmt.Sprintf("limit %d, step %d", limit, i), "")
		}
	}
}

func TestIncrementalIndexReadsOnlyWhatWasAdded(t *testing.T) {
	for source, line := range map[string]func(role, text string) string{"codex": codexLine, "claude": claudeLine} {
		f := newIndexFixture(t, source)
		path, meta := filepath.Join(f.home, ".claude", "projects", "-p", "s.jsonl"), ""
		if source == "codex" {
			path, meta = f.codexPath(testSession), f.codexMeta("")
		}
		content := meta + line("user", "start") + line("assistant", strings.Repeat("s ", 4000)) + line("user", "middle") + line("assistant", strings.Repeat("e ", 4000))
		f.write(path, content, false)
		f.index(f.cache)

		// Reading the start again would find another word there.
		f.write(path, strings.Replace(content, "middle", "MUDDLE", 1), false)
		f.write(path, line("user", "added"), true)
		f.index(f.cache)
		for query, want := range map[string]int{"middle": 1, "muddle": 0, "added": 1} {
			if results, err := f.cache.Search(query, "", "", 0); err != nil || len(results) != want {
				t.Errorf("%s: searching for %q found %d sessions, %v; want %d", source, query, len(results), err, want)
			}
		}
	}
}

// Two servers that index the same session at once must not count text twice.
func TestIncrementalIndexSharedByProcesses(t *testing.T) {
	f := newIndexFixture(t, "codex")
	path := f.codexPath(testSession)
	f.write(path, f.codexMeta("")+codexLine("user", "start"), false)
	f.index(f.cache)
	other := f.open(f.dbPath)
	session := func() adapters.Session {
		sessions, err := f.adapter.ListSessions("", 0)
		if err != nil || len(sessions) != 1 {
			t.Fatalf("unexpected sessions: %v, %v", sessions, err)
		}
		return sessions[0]
	}
	resumer := f.adapter.(adapters.MessageResumer)
	for range 5 {
		f.write(path, codexLine("user", "more text"), true)
		current := session()
		var wg sync.WaitGroup
		read := make(chan struct{})
		var ready sync.WaitGroup
		for _, cache := range []*search.Cache{f.cache, other} {
			ready.Add(1)
			wg.Go(func() {
				previous, ok, err := cache.Indexed(current)
				if err != nil || !ok {
					t.Errorf("Indexed: %v, %v", ok, err)
				}
				ready.Done()
				<-read // Both start from the same text
				text, err := extendedText(context.Background(), resumer, current, previous)
				if err != nil {
					t.Error(err)
					return
				}
				if err := cache.ExtendText(current, previous, text); err != nil {
					t.Error(err)
				}
			})
		}
		ready.Wait()
		close(read)
		wg.Wait()
	}
	f.check("shared", "start start"+strings.Repeat(" more text", 5))
}

func TestIncrementalIndexStopsWhenCancelled(t *testing.T) {
	f := newIndexFixture(t, "codex")
	path := f.codexPath(testSession)
	f.write(path, f.codexMeta("")+codexLine("user", "start"), false)
	f.index(f.cache)
	f.write(path, codexLine("user", "more"), true)
	before := dumpIndex(t, f.dbPath)
	sessions, err := f.adapter.ListSessions("", 0)
	if err != nil || len(sessions) != 1 {
		t.Fatal(sessions, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := indexSession(ctx, f.adapter, f.cache, sessions[0]); err != context.Canceled {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if after := dumpIndex(t, f.dbPath); !reflect.DeepEqual(before, after) {
		t.Error("a cancelled request changed the index")
	}
	f.check("tried again", "start start more")
}

func TestOversizedLineBeingWrittenIsReadAgain(t *testing.T) {
	f := newIndexFixture(t, "codex")
	path := f.codexPath(testSession)
	f.write(path, f.codexMeta("")+codexLine("user", "start"), false)
	big := codexLine("user", string(bytes.Repeat([]byte("y"), 11<<20)))
	f.write(path, big[:len(big)-100], true)
	f.check("unfinished", "start start")
	f.write(path, big[len(big)-100:]+codexLine("user", "after"), true)
	f.check("finished", "start start after")
}
