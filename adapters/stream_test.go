package adapters

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
)

func TestJSONLReader(t *testing.T) {
	big := strings.Repeat("b", maxRecordBytes)
	input := "one\n" + "skip" + big + "\n" + "\n" + "keep" + big + "\n" + strings.Repeat("c", 300<<10) + "\n" + "last"
	reader := newJSONLReader(strings.NewReader(input), func(head []byte) bool {
		if len(head) > recordHeadBytes {
			t.Fatalf("head is %d bytes", len(head))
		}
		return !bytes.HasPrefix(head, []byte("skip"))
	})

	want := []struct {
		size               int
		tooLarge, complete bool
	}{
		{4, false, true},
		{1, false, true},
		{maxRecordBytes + 5, true, true},
		{300<<10 + 1, false, true},
		{4, false, false},
	}
	for i, w := range want {
		record, err := reader.next()
		if err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
		if record.size != int64(w.size) || record.tooLarge != w.tooLarge || record.complete != w.complete {
			t.Errorf("record %d: size=%d tooLarge=%v complete=%v, want %+v", i, record.size, record.tooLarge, record.complete, w)
		}
		if !record.tooLarge && len(record.data) != w.size {
			t.Errorf("record %d has %d bytes of data, want %d", i, len(record.data), w.size)
		}
	}
	if _, err := reader.next(); err != io.EOF {
		t.Fatalf("expected EOF, got %v", err)
	}
	if reader.offset != int64(len(input)) {
		t.Errorf("offset = %d, want %d", reader.offset, len(input))
	}
}

func TestReaderContainsAcrossReads(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"", false},
		{`xx"type":"user"yy`, true},
		{`"type":"use`, false},
		{`"type":"us"type":"user"`, true},
	} {
		got, err := readerContains(iotest.OneByteReader(strings.NewReader(tc.text)), []byte(`"type":"user"`))
		if err != nil || got != tc.want {
			t.Errorf("readerContains(%q) = %v, %v; want %v", tc.text, got, err, tc.want)
		}
	}
}

func TestParseRecordHead(t *testing.T) {
	for _, tc := range []struct {
		head string
		want recordHead
	}{
		{`{"timestamp":"t","type":"response_item","payload":{"type":"message","role":"user","content":[{"te`,
			recordHead{Type: "response_item", Timestamp: "t", NestedType: "message", NestedRole: "user"}},
		{`{"payload":{"id":{"a":[1,2]},"role":"user","type":"message"},"type":"response_item"}`,
			recordHead{Type: "response_item", NestedType: "message", NestedRole: "user"}},
		{`{"payload":{"content":"cut off here`, recordHead{}},
		{`{"payload":null,"type":"compacted"}`, recordHead{}},
		{`not json`, recordHead{}},
	} {
		if got := parseRecordHead([]byte(tc.head), "payload"); got != tc.want {
			t.Errorf("parseRecordHead(%q) = %+v, want %+v", tc.head, got, tc.want)
		}
	}
}

func TestCollectPageLimitsPageBytes(t *testing.T) {
	half := strings.Repeat("h", maxPageBytes/2+1)
	all := []Message{{Role: "user", Content: half}, {Role: "assistant", Content: half}, {Role: "user", Content: "small"}}

	page, err := collectPage(0, 10, visitSlice(all))
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 3 || page[0].Truncated || !page[1].Truncated || page[2].Content != "small" {
		t.Fatalf("unexpected page: %d messages", len(page))
	}
	if page[1].Role != "assistant" || !strings.Contains(page[1].Content, "smaller page_size") {
		t.Errorf("notice does not explain itself: %q", page[1].Content)
	}
	// The omitted message can still be reached on a page of its own.
	page, err = collectPage(1, 1, visitSlice(all))
	if err != nil || len(page) != 1 || page[0].Content != half {
		t.Fatalf("message not reachable alone: %d messages, %v", len(page), err)
	}
	page, err = collectPage(5, 10, visitSlice(all))
	if err != nil || page == nil || len(page) != 0 {
		t.Fatalf("page past the end = %v, %v; want empty and not nil", page, err)
	}
}

func TestCodexPagesCoverTheSession(t *testing.T) {
	home := t.TempDir()
	path := writeCodexRollout(t, home, "a", codexRollout{id: "s", project: home, turns: 7, compacted: 3, compactedLen: 100})
	adapter := &CodexAdapter{homeDir: home}

	var all, paged []Message
	if err := adapter.VisitMessages(Session{FilePath: path}, func(m Message) error { all = append(all, m); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(all) != 14 {
		t.Fatalf("expected 14 messages, got %d", len(all))
	}
	for page := 0; ; page++ {
		messages, err := adapter.GetSession("s", page, 3)
		if err != nil {
			t.Fatal(err)
		}
		if len(messages) == 0 {
			break
		}
		paged = append(paged, messages...)
	}
	if !reflect.DeepEqual(all, paged) {
		t.Error("pages do not add up to the whole session")
	}
	if len(adapter.scans.files) != 0 {
		t.Error("GetSession read a whole rollout to find the session ID")
	}
}

func TestCodexOversizedRecords(t *testing.T) {
	home := t.TempDir()
	// The oversized snapshot used to hide the whole session.
	path := writeCodexRollout(t, home, "a", codexRollout{id: "s", project: home, turns: 1, compacted: 1, compactedLen: maxRecordBytes + 1})
	appendFile(t, path, codexMessageLine("user", "input_text", strings.Repeat("u", maxRecordBytes)))
	appendFile(t, path, codexMessageLine("assistant", "output_text", "after"))

	adapter := &CodexAdapter{homeDir: home}
	sessions, err := adapter.ListSessions("", 0)
	if err != nil || len(sessions) != 1 || sessions[0].ID != "s" {
		t.Fatalf("unexpected sessions: %+v, %v", sessions, err)
	}
	messages, err := adapter.GetSession("s", 0, 10)
	if err != nil || len(messages) != 4 {
		t.Fatalf("expected 4 messages, got %d, %v", len(messages), err)
	}
	notice := messages[2]
	if !notice.Truncated || notice.Role != "user" || notice.Timestamp.IsZero() || !strings.Contains(notice.Content, "10.0 MB message omitted") {
		t.Errorf("unexpected notice: %+v", notice)
	}
	if messages[3].Content != "after" || messages[3].Truncated {
		t.Errorf("unexpected message after the notice: %+v", messages[3])
	}
}

func TestCodexScanFollowsAppendsAndReplacement(t *testing.T) {
	home := t.TempDir()
	path := writeCodexRollout(t, home, "a", codexRollout{id: "s", project: home, turns: 2})
	adapter := &CodexAdapter{homeDir: home}
	check := func(step, first string, count int) {
		t.Helper()
		sessions, err := adapter.ListSessions("", 0)
		if err != nil || len(sessions) != 1 {
			t.Fatalf("%s: unexpected sessions: %+v, %v", step, sessions, err)
		}
		fresh, _ := (&CodexAdapter{homeDir: home}).ListSessions("", 0)
		if !reflect.DeepEqual(sessions, fresh) {
			t.Errorf("%s: resumed scan %+v differs from a fresh one %+v", step, sessions, fresh)
		}
		if sessions[0].FirstMessage != first || sessions[0].UserMessageCount != count {
			t.Errorf("%s: got %q and %d messages, want %q and %d", step, sessions[0].FirstMessage, sessions[0].UserMessageCount, first, count)
		}
	}
	check("start", "question 0", 2)
	check("unchanged", "question 0", 2)

	line := codexMessageLine("user", "input_text", "added")
	appendFile(t, path, line)
	check("appended", "question 0", 3)

	appendFile(t, path, line[:40])
	check("half a line", "question 0", 3)
	appendFile(t, path, strings.TrimSuffix(line[40:], "\n"))
	check("line without newline", "question 0", 4)
	appendFile(t, path, "\n")
	check("line finished", "question 0", 4)

	// A longer replacement must not be mistaken for an append.
	replacement := writeCodexRollout(t, t.TempDir(), "b", codexRollout{id: "s", project: home, turns: 9, replyLen: 500})
	data, err := os.ReadFile(replacement)
	if err != nil {
		t.Fatal(err)
	}
	next := path + ".new"
	if err := os.WriteFile(next, bytes.ReplaceAll(data, []byte("question"), []byte("replaced")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
	check("replaced", "replaced 0", 9)

	if err := os.Truncate(path, int64(bytes.IndexByte(data, '\n')+1)); err != nil {
		t.Fatal(err)
	}
	check("truncated", "", 0)
}

func TestClaudeOversizedMessageIsReported(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	big := strings.Repeat("x", maxRecordBytes)
	lines := `{"type":"progress","data":"` + big + `"}` + "\n" +
		`{"isSidechain":true,"type":"user","message":{"role":"user","content":"` + big + `"}}` + "\n" +
		`{"isSidechain":false,"type":"user","message":{"role":"user","content":"` + big + `"}}` + "\n" +
		`{"type":"assistant","message":{"role":"assistant","content":"after"}}` + "\n"
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	var got []string
	err := (&ClaudeAdapter{}).VisitMessages(Session{FilePath: path}, func(m Message) error {
		got = append(got, fmt.Sprintf("%s %v", m.Role, m.Truncated))
		return nil
	})
	if want := []string{"user true", "assistant false"}; err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, %v; want %v", got, err, want)
	}
}

func TestWholeDocumentSessionsAboveLimitAreReported(t *testing.T) {
	defer func(limit int64) { maxDocumentBytes = limit }(maxDocumentBytes)
	maxDocumentBytes = 1 << 10
	filler := strings.Repeat("x", 2<<10)
	home := t.TempDir()

	for path, content := range map[string]string{
		".gemini/tmp/hash/chats/session-a.json":     `{"sessionId":"doc","startTime":"2026-08-15T12:00:00Z","messages":[{"role":"user","content":"` + filler + `"}]}`,
		".gemini/tmp/hash/chats/session-b.jsonl":    `{"sessionId":"lines","startTime":"2026-08-15T12:00:00Z"}` + "\n" + `{"id":"1","type":"user","content":"` + filler + `"}` + "\n",
		".vibe/logs/session/session_mistral-1.json": `{"metadata":{"session_id":"vibe","start_time":"2026-08-15T12:00:00Z","environment":{"working_directory":"/work"}},"messages":[{"role":"user","content":"` + filler + `"}]}`,
	} {
		path = filepath.Join(home, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		adapter SessionAdapter
		project string
		ids     []string
	}{
		{&GeminiAdapter{homeDir: home, projectCache: map[string]string{}}, "", []string{"lines", "doc"}},
		{&MistralAdapter{homeDir: home}, "/work", []string{"vibe"}},
	} {
		sessions, err := tc.adapter.ListSessions(tc.project, 0)
		if err != nil || len(sessions) != len(tc.ids) {
			t.Fatalf("%s: unexpected sessions: %+v, %v", tc.adapter.Name(), sessions, err)
		}
		for _, session := range sessions {
			if !strings.Contains(session.FirstMessage, "too large to read") || session.Timestamp.Year() != 2026 {
				t.Errorf("%s: session does not say it is too large: %+v", tc.adapter.Name(), session)
			}
		}
		for _, id := range tc.ids {
			var tooLarge *fileTooLargeError
			if _, err := tc.adapter.GetSession(id, 0, 10); !errors.As(err, &tooLarge) {
				t.Errorf("%s: GetSession(%q) error = %v, want file too large", tc.adapter.Name(), id, err)
			}
		}
	}
}

func TestOpencodeOversizedDataIsReported(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".local", "share", "opencode")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	big := `{"type":"tool","output":"` + strings.Repeat("x", maxRecordBytes) + `"}`
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`CREATE TABLE session (id TEXT PRIMARY KEY)`, nil},
		{`CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, data TEXT)`, nil},
		{`CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, time_created INTEGER, data TEXT)`, nil},
		{`INSERT INTO session VALUES ('s')`, nil},
		{`INSERT INTO message VALUES ('m1', 's', 1, '{"role":"assistant"}'), ('m2', 's', 2, ?), ('m3', 's', 3, '{"role":"user"}')`, []any{big}},
		{`INSERT INTO part VALUES ('p1', 'm1', 1, ?), ('p2', 'm1', 2, '{"type":"text","text":"answer"}'), ('p3', 'm3', 3, '{"type":"text","text":"question"}')`, []any{big}},
	} {
		if _, err := db.Exec(statement.sql, statement.args...); err != nil {
			t.Fatal(err)
		}
	}

	messages, err := (&OpencodeAdapter{homeDir: home}).GetSession("s", 0, 10)
	if err != nil || len(messages) != 3 {
		t.Fatalf("expected 3 messages, got %d, %v", len(messages), err)
	}
	if messages[0].Content != "answer" || messages[0].Metadata["omitted_parts"] == nil {
		t.Errorf("omitted part not reported: %+v", messages[0])
	}
	if !messages[1].Truncated {
		t.Error("omitted message not reported")
	}
	if messages[2].Content != "question" || messages[2].Metadata["omitted_parts"] != nil {
		t.Errorf("unexpected message: %+v", messages[2])
	}
}
