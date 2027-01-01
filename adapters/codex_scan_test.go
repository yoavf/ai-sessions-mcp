package adapters

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// newCachedCodex returns an adapter that saves its scans in home, as one made
// by NewCodexAdapter does. A second one behaves like a restarted server.
func newCachedCodex(home string) *CodexAdapter {
	dir := filepath.Join(home, ".cache", "ai-sessions")
	return &CodexAdapter{
		homeDir: home,
		headers: scanCache[codexHeader]{path: filepath.Join(dir, "codex-headers.gob")},
		scans:   scanCache[codexScan]{path: filepath.Join(dir, "codex-sessions.gob")},
	}
}

func listCodex(t *testing.T, adapter *CodexAdapter) []Session {
	t.Helper()
	sessions, err := adapter.ListSessions("", 0)
	if err != nil {
		t.Fatal(err)
	}
	return sessions
}

func codexUserLine(text string) string { return codexMessageLine("user", "input_text", text) }

// replaceFile swaps in a new file, as a program that rewrites a session does.
func replaceFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path+".new", []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

func TestCodexCachedListingMatchesUncached(t *testing.T) {
	f := newRolloutFixture(t)
	running := newCachedCodex(f.home)
	check := func(step string, count int, firstMessage string) {
		t.Helper()
		want := listCodex(t, &CodexAdapter{homeDir: f.home})
		if len(want) != 1 || want[0].UserMessageCount != count || !strings.HasPrefix(want[0].FirstMessage, firstMessage) {
			t.Fatalf("%s: unexpected uncached listing: %+v", step, want)
		}
		// Restarted first, so that it resumes from the previous step.
		if got := listCodex(t, newCachedCodex(f.home)); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: restarted server lists %+v, want %+v", step, got, want)
		}
		if got := listCodex(t, running); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: running server lists %+v, want %+v", step, got, want)
		}
	}

	// The first message is cut in the middle of its last character.
	long := strings.Repeat("a", 199) + "é and more"
	path := f.write("2026-12-16T21-16-29-"+sessionA, sessionA, "", long, "two")
	check("start", 2, "aaa")
	check("unchanged", 2, "aaa")
	appendFile(t, path, codexUserLine("three"))
	check("appended", 3, "aaa")

	line := codexUserLine("four")
	appendFile(t, path, line[:40])
	check("half a line", 3, "aaa")
	appendFile(t, path, strings.TrimSuffix(line[40:], "\n"))
	check("line without newline", 4, "aaa")
	appendFile(t, path, "\n")
	check("line finished", 4, "aaa")

	path = compressRollout(t, path)
	check("compressed", 4, "aaa")
	path = uncompressRollout(t, path)
	appendFile(t, path, codexUserLine("five"))
	check("uncompressed and appended", 5, "aaa")

	// The part of the first file that still counts gets shorter.
	reverted := f.write("2026-12-20T07-48-12-"+sessionA+"_"+revertA1, sessionA, f.before(path, sessionA, "three"), "again")
	check("reverted", 3, "aaa")
	appendFile(t, reverted, codexUserLine("more"))
	check("reverted and appended", 4, "aaa")
	if err := os.Remove(reverted); err != nil {
		t.Fatal(err)
	}
	check("revert deleted", 5, "aaa")

	meta := `{"type":"session_meta","payload":{"id":"other","timestamp":"2026-12-20T10:00:00Z","cwd":` + quoteJSON(f.home) + `}}` + "\n"
	replaceFile(t, path, meta+strings.Repeat(codexUserLine("replaced"), 40))
	check("replaced by a longer file", 40, "replaced")
	replaceFile(t, path, meta+strings.Repeat(codexUserLine("replacer"), 40))
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	check("replaced by a file of the same size", 40, "replacer")
	if err := os.Truncate(path, int64(len(meta)+3*len(codexUserLine("replacer")))); err != nil {
		t.Fatal(err)
	}
	check("truncated", 3, "replacer")

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for name, adapter := range map[string]*CodexAdapter{"running": running, "restarted": newCachedCodex(f.home)} {
		if got := listCodex(t, adapter); len(got) != 0 {
			t.Errorf("deleted: %s server still lists %+v", name, got)
		}
	}
	f.write("other", "other", "", "other")
	listCodex(t, running)
	reloaded := newCachedCodex(f.home)
	reloaded.scans.file("")
	reloaded.headers.file("")
	if reloaded.scans.files[path] != nil || reloaded.headers.files[path] != nil {
		t.Error("the deleted session was not dropped from the saved scans")
	}
}

// A project that is linked elsewhere later must not keep its old path.
func TestCodexCachedListingResolvesProjectAgain(t *testing.T) {
	f := newRolloutFixture(t)
	project := filepath.Join(f.home, "project")
	path := f.write("one", "one", "", "question")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	replaceFile(t, path, strings.Replace(string(data), `"cwd":`+quoteJSON(f.home), `"cwd":`+quoteJSON(project), 1))
	running := newCachedCodex(f.home)
	if got := listCodex(t, running); len(got) != 1 || got[0].ProjectPath != project {
		t.Fatalf("unexpected sessions: %+v", got)
	}

	target, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, project); err != nil {
		t.Fatal(err)
	}
	for name, adapter := range map[string]*CodexAdapter{"running": running, "restarted": newCachedCodex(f.home)} {
		if got := listCodex(t, adapter); len(got) != 1 || got[0].ProjectPath != target {
			t.Errorf("%s server lists %+v, want project %s", name, got, target)
		}
	}
}

func TestCodexListingReadsOnlyWhatChanged(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		f := newRolloutFixture(t)
		path := f.write("one", "one", "", strings.Repeat("start", 2000), "middle", strings.Repeat("end", 2000))
		original, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if compressed {
			path = compressRollout(t, path)
		}
		stat, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		running := newCachedCodex(f.home)
		if got := listCodex(t, running); len(got) != 1 || got[0].UserMessageCount != 3 {
			t.Fatalf("unexpected sessions: %+v", got)
		}
		check := func(step string, want int) {
			t.Helper()
			for name, adapter := range map[string]*CodexAdapter{"running": running, "restarted": newCachedCodex(f.home)} {
				if got := listCodex(t, adapter); len(got) != 1 || got[0].UserMessageCount != want {
					t.Errorf("%s: %s server read the file again: %+v, want %d user messages", step, name, got, want)
				}
			}
		}

		// Damage the file without a trace, so that reading it again shows.
		damaged := bytes.Repeat([]byte{'x'}, int(stat.Size()))
		if !compressed {
			middle := strings.TrimSuffix(codexUserLine("middle"), "\n")
			damaged = bytes.Replace(original, []byte(middle), []byte(strings.Repeat("x", len(middle))), 1)
		}
		if err := os.WriteFile(path, damaged, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, stat.ModTime(), stat.ModTime()); err != nil {
			t.Fatal(err)
		}
		if got := listCodex(t, &CodexAdapter{homeDir: f.home}); len(got) == 1 && got[0].UserMessageCount == 3 {
			t.Fatalf("expected an uncached listing to see the damage, got %+v", got)
		}
		check("unchanged", 3)
		if !compressed {
			appendFile(t, path, codexUserLine("added"))
			check("appended", 4)
		}
	}
}

func TestCodexUnusableSavedScansAreIgnored(t *testing.T) {
	f := newRolloutFixture(t)
	path := f.write("one", "one", "", "question")
	listCodex(t, newCachedCodex(f.home))
	encode := func(saved any) []byte {
		var data bytes.Buffer
		if err := gob.NewEncoder(&data).Encode(saved); err != nil {
			t.Fatal(err)
		}
		return data.Bytes()
	}
	stat, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	size, modTime := stat.Size(), stat.ModTime().UnixNano()
	scans := encode(savedScans[codexScan]{Version: codexScan{}.version() + 1, Scans: map[string]codexScan{
		path: {Size: size, ModTime: modTime, End: wholeRollout, Latest: sessionInfo{ID: "stale", CWD: "/stale"}}}})
	headers := encode(savedScans[codexHeader]{Version: codexHeader{}.version() + 1, Scans: map[string]codexHeader{
		path: {Size: size, ModTime: modTime, Header: rolloutHeader{ID: "stale"}}}})

	for name, saved := range map[string][2][]byte{
		"empty": {}, "damaged": {[]byte("not gob"), []byte("not gob")},
		"cut short": {scans[:40], headers[:40]}, "other version": {scans, headers},
	} {
		t.Run(name, func(t *testing.T) {
			adapter := newCachedCodex(f.home)
			for i, path := range []string{adapter.scans.path, adapter.headers.path} {
				if err := os.WriteFile(path, saved[i], 0o600); err != nil {
					t.Fatal(err)
				}
			}
			f.require(adapter, "one", path, "question")
			reloaded := newCachedCodex(f.home)
			reloaded.scans.file("")
			reloaded.headers.file("")
			if len(reloaded.scans.files) != 2 || len(reloaded.headers.files) != 2 { // The rollout and the "" asked for here
				t.Errorf("the saved scans were not replaced: %d scans, %d headers", len(reloaded.scans.files), len(reloaded.headers.files))
			}
		})
	}

	entries, err := os.ReadDir(filepath.Join(f.home, ".cache", "ai-sessions"))
	if err != nil || len(entries) != 2 {
		t.Fatalf("expected only the two saved files, got %v, %v", entries, err)
	}
	for _, entry := range entries {
		if info, err := entry.Info(); err != nil || info.Mode().Perm()&0o077 != 0 {
			t.Errorf("other users can read %s: %v, %v", entry.Name(), info.Mode(), err)
		}
	}
}

// cancelAfter is a context that is cancelled once it was checked a number of
// times. Every read of a rollout checks it.
type cancelAfter struct {
	context.Context
	cancel context.CancelFunc
	checks int
}

func newCancelAfter(checks int) *cancelAfter {
	ctx, cancel := context.WithCancel(context.Background())
	return &cancelAfter{ctx, cancel, checks}
}

func (c *cancelAfter) Err() error {
	if c.checks--; c.checks < 0 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestCodexListingStopsWhenCancelledAndContinuesLater(t *testing.T) {
	home := t.TempDir()
	path := writeCodexRollout(t, home, "big", codexRollout{id: "big", project: home, compacted: 40, compactedLen: testMB, turns: 40})
	want := listCodex(t, &CodexAdapter{homeDir: home})

	adapter := newCachedCodex(home)
	if _, err := adapter.ListSessionsContext(newCancelAfter(40), "", 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	// Each read is at most 256 KB, and most checks lead to one.
	reached := adapter.scans.file(path).scan.Load()
	if reached == nil || reached.Offset < testMB || reached.Offset > 10*testMB {
		t.Fatalf("expected the scan to stop early and to be remembered, got %+v", reached)
	}
	restarted := newCachedCodex(home)
	if saved := restarted.scans.file(path).scan.Load(); saved == nil || saved.Offset != reached.Offset {
		t.Fatalf("expected the unfinished scan to be saved, got %+v", saved)
	}

	// Each attempt gets further, until the listing is complete.
	for attempt := 0; ; attempt++ {
		got, err := restarted.ListSessionsContext(newCancelAfter(40), "", 0)
		if err == nil {
			if attempt == 0 || !reflect.DeepEqual(got, want) {
				t.Errorf("after %d more attempts got %+v, want %+v", attempt, got, want)
			}
			break
		}
		if attempt == 100 {
			t.Fatal("trying again never completes the listing")
		}
	}
	if got := listCodex(t, adapter); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestCodexCancelledListingDoesNotWaitForAnother(t *testing.T) {
	home := t.TempDir()
	path := writeCodexRollout(t, home, "one", codexRollout{id: "one", project: home, turns: 1})
	adapter := newCachedCodex(home)
	entry := adapter.scans.file(path)
	if err := entry.lock(context.Background()); err != nil { // As another request scanning it
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := adapter.ListSessionsContext(ctx, "", 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want context.DeadlineExceeded", err)
	}
	// Reading a session does not need the scan.
	if messages, err := adapter.GetSession("one", 0, 10); err != nil || len(messages) != 2 {
		t.Errorf("got %d messages, %v", len(messages), err)
	}
	entry.unlock()
	if got := listCodex(t, adapter); len(got) != 1 {
		t.Errorf("unexpected sessions: %+v", got)
	}
}

func TestCodexRemembersMissingHeader(t *testing.T) {
	f := newRolloutFixture(t)
	path := f.write("one", "one", "", "question")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	header, rest, _ := strings.Cut(string(data), "\n")
	replaceFile(t, path, rest)
	ctx := context.Background()
	adapter := newCachedCodex(f.home)
	for range 2 {
		if _, err := adapter.readHeader(ctx, path); !errors.Is(err, errNoHeader) {
			t.Errorf("error = %v, want errNoHeader", err)
		}
	}
	if adapter.headers.file(path).scan.Load() == nil {
		t.Error("the whole file is read again for each request")
	}
	appendFile(t, path, header+"\n")
	if got, err := adapter.readHeader(ctx, path); err != nil || got.ID != "one" {
		t.Errorf("got %+v, %v after the header was written", got, err)
	}
}

func TestCodexConcurrentListings(t *testing.T) {
	f := newRolloutFixture(t)
	const files, appends = 6, 20
	paths := make([]string, files)
	for i := range paths {
		id := string(rune('a' + i))
		paths[i] = f.write(id, id, "", "question")
	}
	shared, other := newCachedCodex(f.home), newCachedCodex(f.home) // Two servers
	var wg sync.WaitGroup
	for _, path := range paths {
		wg.Go(func() {
			for range appends {
				appendFile(t, path, codexUserLine("more"))
			}
		})
	}
	for i := range 6 {
		adapter := shared
		if i >= 4 {
			adapter = other
		}
		wg.Go(func() {
			for range 10 {
				if i == 0 { // One client keeps giving up
					_, err := adapter.ListSessionsContext(newCancelAfter(8), "", 0)
					if err != nil && !errors.Is(err, context.Canceled) {
						t.Error(err)
					}
				} else if sessions, err := adapter.ListSessions("", 0); err != nil || len(sessions) != files {
					t.Errorf("listed %d sessions, %v", len(sessions), err)
				}
			}
		})
	}
	wg.Wait()
	for _, adapter := range []*CodexAdapter{shared, other, newCachedCodex(f.home)} {
		sessions := listCodex(t, adapter)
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

func TestContextReaderStops(t *testing.T) {
	ctx := newCancelAfter(1)
	reader := contextReader{ctx, strings.NewReader("text")}
	if n, err := reader.Read(make([]byte, 2)); n != 2 || err != nil {
		t.Errorf("first read: %d, %v", n, err)
	}
	if _, err := reader.Read(make([]byte, 2)); !errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) {
		t.Errorf("second read: %v, want context.Canceled", err)
	}
}
