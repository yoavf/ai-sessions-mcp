package adapters

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// rolloutFixture writes the rollouts of sessions that were reverted or forked.
type rolloutFixture struct {
	t    *testing.T
	home string
	dir  string
}

func newRolloutFixture(t *testing.T) rolloutFixture {
	home := t.TempDir()
	dir := filepath.Join(home, ".codex", "sessions", "2026", "12", "20")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return rolloutFixture{t, home, dir}
}

// write creates a rollout with one user message per prompt. name is what
// follows "rollout-" and meta is added to the session metadata.
func (f rolloutFixture) write(name, sessionID, meta string, prompts ...string) string {
	f.t.Helper()
	text := fmt.Sprintf(`{"timestamp":"2026-12-20T10:00:00Z","type":"session_meta","payload":{"id":%q,"timestamp":"2026-12-20T10:00:00Z","cwd":%s%s}}`+"\n",
		sessionID, quoteJSON(f.home), meta)
	for _, prompt := range prompts {
		text += codexMessageLine("user", "input_text", prompt)
	}
	path := filepath.Join(f.dir, "rollout-"+name+".jsonl")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		f.t.Fatal(err)
	}
	return path
}

// before returns the metadata of a rollout that continues from another one,
// just before the given prompt.
func (f rolloutFixture) before(path, rolloutID, prompt string) string {
	f.t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	end := strings.Index(string(data), codexMessageLine("user", "input_text", prompt))
	if end < 0 {
		f.t.Fatalf("%q is not in %s", prompt, path)
	}
	return fmt.Sprintf(`,"history_base":{"thread_id":%q,"end_ordinal_exclusive":1,"end_byte_offset":%d}`, rolloutID, end)
}

func (f rolloutFixture) require(c *CodexAdapter, id, path string, want ...string) {
	f.t.Helper()
	messages, err := c.GetSession(id, 0, 100)
	if err != nil {
		f.t.Fatal(err)
	}
	var got []string
	users := 0
	for _, message := range messages {
		got = append(got, message.Content)
		if message.Role == "user" {
			users++
		}
	}
	if !slices.Equal(got, want) {
		f.t.Errorf("session %s has messages %q, want %q", id, got, want)
	}

	sessions, err := c.ListSessions(f.home, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	sessions = slices.DeleteFunc(sessions, func(s Session) bool { return s.ID != id })
	if len(sessions) != 1 {
		f.t.Fatalf("session %s is listed %d times: %+v", id, len(sessions), sessions)
	}
	first := want[len(want)-users]
	if s := sessions[0]; s.FilePath != path || s.UserMessageCount != users || s.FirstMessage != first {
		f.t.Errorf("unexpected session: %+v, want %d messages from %q on in %s", s, users, first, path)
	}

	var visited []string
	if err := c.VisitMessages(sessions[0], func(m Message) error { visited = append(visited, m.Content); return nil }); err != nil {
		f.t.Fatal(err)
	}
	if !slices.Equal(visited, want) {
		f.t.Errorf("visiting %s gave %q, want %q", id, visited, want)
	}
}

const (
	sessionA = "01a28048-df03-7af0-8640-cfd5d5c3d91e"
	revertA1 = "01a291fe-4f6a-74f1-9776-095ea2dd1cf3"
	revertA2 = "01a2a000-0000-7000-8000-000000000002"
	sessionB = "01a2a8f8-f61e-7721-84b4-4967023d810d"
)

func TestCodexJoinsRevertedSession(t *testing.T) {
	f := newRolloutFixture(t)
	c := &CodexAdapter{homeDir: f.home} // Kept throughout, as a running server would

	first := f.write("2026-12-16T21-16-29-"+sessionA, sessionA, "", "one", "two", "undone")
	f.require(c, sessionA, first, "one", "two", "undone")

	second := f.write("2026-12-20T07-48-12-"+sessionA+"_"+revertA1, sessionA, f.before(first, sessionA, "undone"), "three", "four")
	f.require(c, sessionA, second, "one", "two", "three", "four")

	// Pages run across the files, and the newest one can still grow.
	messages, err := c.GetSession(sessionA, 1, 2)
	if err != nil || len(messages) != 2 || messages[0].Content != "three" || messages[1].Content != "four" {
		t.Errorf("unexpected second page: %+v, %v", messages, err)
	}
	appendFile(t, second, codexMessageLine("user", "input_text", "five"))
	f.require(c, sessionA, second, "one", "two", "three", "four", "five")

	for query, want := range map[string]int{"two": 1, "four": 1, "undone": 0} {
		if found, err := c.SearchSessions("", query, 0); err != nil || len(found) != want {
			t.Errorf("searching for %q found %+v, %v; want %d", query, found, err, want)
		}
	}

	// Reverting again continues from the second file, which has its own base.
	third := f.write("2026-12-21T09-00-00-"+sessionA+"_"+revertA2, sessionA, f.before(second, revertA1, "four"), "six")
	f.require(c, sessionA, third, "one", "two", "three", "six")

	// Offsets refer to the uncompressed text.
	compressRollout(t, first)
	compressRollout(t, second)
	f.require(c, sessionA, third, "one", "two", "three", "six")
	f.require(&CodexAdapter{homeDir: f.home}, sessionA, third, "one", "two", "three", "six")
}

func TestCodexRevertPastAnEarlierRevert(t *testing.T) {
	f := newRolloutFixture(t)
	first := f.write("2026-12-16T21-16-29-"+sessionA, sessionA, "", "one", "two")
	f.write("2026-12-20T07-48-12-"+sessionA+"_"+revertA1, sessionA, f.before(first, sessionA, "two"), "undone")
	third := f.write("2026-12-21T09-00-00-"+sessionA+"_"+revertA2, sessionA, f.before(first, sessionA, "two"), "three")
	f.require(&CodexAdapter{homeDir: f.home}, sessionA, third, "one", "three")
}

func TestCodexSaysWhenEarlierPartIsMissing(t *testing.T) {
	f := newRolloutFixture(t)
	base := fmt.Sprintf(`,"history_base":{"thread_id":%q,"end_ordinal_exclusive":9,"end_byte_offset":999}`, sessionA)
	path := f.write("2026-12-20T07-48-12-"+sessionA+"_"+revertA1, sessionA, base, "three")
	f.require(&CodexAdapter{homeDir: f.home}, sessionA, path, missingHistoryMessage().Content, "three")
}

func TestCodexIgnoresRolloutThatContinuesItself(t *testing.T) {
	f := newRolloutFixture(t)
	base := fmt.Sprintf(`,"history_base":{"thread_id":%q,"end_ordinal_exclusive":9,"end_byte_offset":999}`, revertA1)
	path := f.write("2026-12-20T07-48-12-"+sessionA+"_"+revertA1, sessionA, base, "three")
	f.require(&CodexAdapter{homeDir: f.home}, sessionA, path, missingHistoryMessage().Content, "three")
}

func TestCodexForkKeepsOnlyItsOwnMessages(t *testing.T) {
	f := newRolloutFixture(t)
	c := &CodexAdapter{homeDir: f.home}
	parent := f.write("2026-12-16T21-16-29-"+sessionA, sessionA, "", "one", "two")
	forked := fmt.Sprintf(`,"forked_from_id":%q`, sessionA)
	fork := f.write("2026-12-24T18-53-37-"+sessionB, sessionB, forked+f.before(parent, sessionA, "two"), "forked", "undone")
	f.require(c, sessionA, parent, "one", "two")
	f.require(c, sessionB, fork, "forked", "undone")

	// A fork can be reverted too, and its parent can be deleted.
	reverted := f.write("2026-12-25T10-00-00-"+sessionB+"_"+revertA2, sessionB, forked+f.before(fork, sessionB, "undone"), "again")
	f.require(c, sessionB, reverted, "forked", "again")
	if err := os.Remove(parent); err != nil {
		t.Fatal(err)
	}
	f.require(&CodexAdapter{homeDir: f.home}, sessionB, reverted, "forked", "again")
}
