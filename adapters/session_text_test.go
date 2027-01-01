package adapters

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadSessionTextJoinsRevertedSession(t *testing.T) {
	f := newRolloutFixture(t)
	t.Setenv("HOME", f.home)
	t.Setenv("USERPROFILE", f.home)
	require := func(path string, files int, incomplete bool, want string) {
		t.Helper()
		text, ok, err := ReadSessionText(path, 1<<20)
		if err != nil || !ok || text.Files != files || text.Incomplete != incomplete {
			t.Fatalf("unexpected result for %s: %d files, incomplete=%v, %v, %v", filepath.Base(path), text.Files, text.Incomplete, ok, err)
		}
		if string(text.Data) != want {
			t.Errorf("text of %s is\n%s\nwant\n%s", filepath.Base(path), text.Data, want)
		}
	}
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	message := func(text string) string { return codexMessageLine("user", "input_text", text) }

	first := f.write("2026-12-16T21-16-29-"+sessionA, sessionA, "", "one", "undone")
	second := f.write("2026-12-20T07-48-12-"+sessionA+"_"+revertA1, sessionA, f.before(first, sessionA, "undone"), "two", "undone too")
	third := f.write("2026-12-21T09-00-00-"+sessionA+"_"+revertA2, sessionA, f.before(second, revertA1, "undone too"), "three")
	meta, _, _ := strings.Cut(read(first), "\n")
	joined := meta + "\n" + message("one") + message("two")

	require(first, 1, false, read(first)) // As it is, if it is asked for by name
	require(second, 2, false, joined+message("undone too"))
	require(third, 3, false, joined+message("three"))

	size := int64(len(joined + message("three")))
	if _, ok, err := ReadSessionText(third, size); err != nil || !ok {
		t.Errorf("a session of exactly the limit was refused: %v", err)
	}
	if text, ok, err := ReadSessionText(third, size-1); err != nil || ok || text.Data != nil {
		t.Errorf("a session over the limit was read: %v", err)
	}

	compressRollout(t, first)
	compressRollout(t, second)
	require(third, 3, false, joined+message("three"))

	if err := os.Remove(first + ".zst"); err != nil {
		t.Fatal(err)
	}
	text, ok, err := ReadSessionText(third, 1<<20)
	if err != nil || !ok || !text.Incomplete || text.Files != 2 || !strings.HasSuffix(string(text.Data), message("two")+message("three")) {
		t.Errorf("unexpected text when the first file is missing: %+v, %v, %v", text, ok, err)
	}
}

func TestReadSessionTextLeavesOtherFilesAlone(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	for name, content := range map[string]string{
		"claude.jsonl":            `{"type":"user","message":{"role":"user","content":"hello"}}`,
		"gemini.json":             "{\n  \"messages\": []\n}",
		"rollout-not-codex.jsonl": "plain text",
		"empty.jsonl":             "",
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		text, ok, err := ReadSessionText(path, 1000)
		if err != nil || !ok || text.Files != 1 || text.Incomplete || string(text.Data) != content {
			t.Errorf("%s was read as %q (%+v), %v, %v", name, text.Data, text, ok, err)
		}
	}
	if _, _, err := ReadSessionText(filepath.Join(dir, "rollout-missing.jsonl"), 1000); !os.IsNotExist(err) {
		t.Errorf("unexpected error for a missing file: %v", err)
	}
}
