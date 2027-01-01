package adapters

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// compressRollout replaces a rollout by its compressed form, keeping the
// modification time as Codex does.
func compressRollout(tb testing.TB, path string) string {
	tb.Helper()
	return convertRollout(tb, path, path+compressedSuffix, func(out io.Writer, in io.Reader) error {
		encoder, err := zstd.NewWriter(out, zstd.WithWindowSize(2<<20))
		if err != nil {
			return err
		}
		if _, err := io.Copy(encoder, in); err != nil {
			return err
		}
		return encoder.Close()
	})
}

func uncompressRollout(tb testing.TB, path string) string {
	tb.Helper()
	return convertRollout(tb, path, plainRolloutPath(path), func(out io.Writer, in io.Reader) error {
		decoder, err := zstd.NewReader(in)
		if err != nil {
			return err
		}
		defer decoder.Close()
		_, err = io.Copy(out, decoder)
		return err
	})
}

func convertRollout(tb testing.TB, from, to string, convert func(io.Writer, io.Reader) error) string {
	tb.Helper()
	in, err := os.Open(from)
	if err != nil {
		tb.Fatal(err)
	}
	defer in.Close()
	stat, err := in.Stat()
	if err != nil {
		tb.Fatal(err)
	}
	out, err := os.Create(to)
	if err != nil {
		tb.Fatal(err)
	}
	if err := convert(out, in); err != nil {
		tb.Fatal(err)
	}
	if err := out.Close(); err != nil {
		tb.Fatal(err)
	}
	if err := os.Chtimes(to, stat.ModTime(), stat.ModTime()); err != nil {
		tb.Fatal(err)
	}
	if err := os.Remove(from); err != nil {
		tb.Fatal(err)
	}
	return to
}

func requireCodexSession(t *testing.T, c *CodexAdapter, path string, turns int) {
	t.Helper()
	sessions, err := c.ListSessions("", 0)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("expected one session, got %+v, %v", sessions, err)
	}
	if s := sessions[0]; s.ID != "one" || s.FirstMessage != "question 0" || s.UserMessageCount != turns || s.FilePath != path {
		t.Fatalf("unexpected session: %+v, want %d turns in %s", s, turns, path)
	}
	messages, err := c.GetSession("one", 0, 100)
	if err != nil || len(messages) != 2*turns || messages[0].Content != "question 0" {
		t.Fatalf("unexpected messages: %+v, %v", messages, err)
	}
}

func TestCodexReadsCompressedRollouts(t *testing.T) {
	home := t.TempDir()
	path := compressRollout(t, writeCodexRollout(t, home, "one", codexRollout{id: "one", project: home, turns: 3}))
	adapter := &CodexAdapter{homeDir: home}
	requireCodexSession(t, adapter, path, 3)

	found, err := adapter.SearchSessions("", "answer 2", 0)
	if err != nil || len(found) != 1 {
		t.Fatalf("search found %+v, %v", found, err)
	}

	// A damaged file must not hide the others.
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "rollout-bad.jsonl.zst"), []byte("not zstd"), 0o644); err != nil {
		t.Fatal(err)
	}
	requireCodexSession(t, adapter, path, 3)
}

func TestCodexFollowsRolloutBetweenForms(t *testing.T) {
	home := t.TempDir()
	plain := writeCodexRollout(t, home, "one", codexRollout{id: "one", project: home, turns: 2})
	adapter := &CodexAdapter{homeDir: home} // The same one throughout, with its cached scans
	requireCodexSession(t, adapter, plain, 2)

	compressed := compressRollout(t, plain)
	requireCodexSession(t, adapter, compressed, 2)

	uncompressRollout(t, compressed)
	requireCodexSession(t, adapter, plain, 2)
	appendFile(t, plain, codexMessageLine("user", "input_text", "question 2")+codexMessageLine("assistant", "output_text", "answer 2"))
	requireCodexSession(t, adapter, plain, 3)

	// Both exist for a moment. The plain one may already have more in it.
	data, err := os.ReadFile(plain)
	if err != nil {
		t.Fatal(err)
	}
	compressRollout(t, plain)
	data = append(data, codexMessageLine("user", "input_text", "question 3")+codexMessageLine("assistant", "output_text", "answer 3")...)
	if err := os.WriteFile(plain, data, 0o644); err != nil {
		t.Fatal(err)
	}
	requireCodexSession(t, adapter, plain, 4)
}

func TestOpenRolloutFindsOtherForm(t *testing.T) {
	home := t.TempDir()
	plain := writeCodexRollout(t, home, "one", codexRollout{id: "one", project: home, turns: 2})
	want, err := os.ReadFile(plain)
	if err != nil {
		t.Fatal(err)
	}
	check := func(path string) {
		t.Helper()
		for _, offset := range []int64{0, 10} {
			content, err := openRollout(path, offset)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(content)
			content.Close()
			if err != nil || !slices.Equal(got, want[offset:]) {
				t.Errorf("reading from %d gave %d bytes, %v; want %d", offset, len(got), err, len(want)-int(offset))
			}
		}
	}
	check(plain + compressedSuffix)
	compressed := compressRollout(t, plain)
	check(plain)
	check(compressed)

	if err := os.Remove(compressed); err != nil {
		t.Fatal(err)
	}
	if _, err := openRollout(plain, 0); !os.IsNotExist(err) {
		t.Errorf("expected a missing file error, got %v", err)
	}
}

func TestReadSessionTextLimitsUncompressedSize(t *testing.T) {
	text := strings.Repeat("a", 1000)
	path := filepath.Join(t.TempDir(), "rollout-one.jsonl")
	for _, compress := range []bool{false, true} {
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		if compress {
			path = compressRollout(t, path)
		}
		if got, ok, err := ReadSessionText(path, 1000); err != nil || !ok || string(got.Data) != text {
			t.Errorf("%s: got %d bytes, %v, %v", path, len(got.Data), ok, err)
		}
		if got, ok, err := ReadSessionText(path, 999); err != nil || ok || got.Data != nil {
			t.Errorf("%s: expected the limit to apply, got %d bytes, %v, %v", path, len(got.Data), ok, err)
		}
	}
}

func TestCompressedCodexMemoryStaysBounded(t *testing.T) {
	home := t.TempDir()
	plain := writeCodexRollout(t, home, "big", codexRollout{id: "big", project: home, turns: 96, replyLen: testMB})
	stat, err := os.Stat(plain)
	if err != nil {
		t.Fatal(err)
	}
	if stat.Size() < 3*memoryLimit {
		t.Fatalf("test file is only %d bytes, too small to tell", stat.Size())
	}
	compressRollout(t, plain)
	adapter := &CodexAdapter{homeDir: home}

	peak := peakHeap(t, func() {
		sessions, err := adapter.ListSessions("", 0)
		if err != nil || len(sessions) != 1 || sessions[0].UserMessageCount != 96 {
			t.Errorf("unexpected sessions: %+v, %v", sessions, err)
		}
		messages, err := adapter.GetSession("big", 95, 2)
		if err != nil || len(messages) != 2 || messages[0].Content != "question 95" {
			t.Errorf("unexpected messages: %d, %v", len(messages), err)
		}
	})
	if peak > memoryLimit {
		t.Errorf("heap grew by %d MB reading %d MB of content, limit %d MB", peak/testMB, stat.Size()/testMB, memoryLimit/testMB)
	}
}
