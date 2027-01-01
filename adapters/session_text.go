package adapters

import (
	"bytes"
	"context"
	"io"
	"strings"
)

// SessionText is the text of a session, as one file.
type SessionText struct {
	Data []byte
	// Files is the number of files it was put together from.
	Files int
	// Incomplete says that an earlier file of the session could not be found.
	Incomplete bool
}

// ReadSessionText returns the text of the session in the given file,
// uncompressed. If the file continues a Codex session that was reverted to an
// earlier turn, the text starts with what still applies of the earlier files.
// It reports false if the text is larger than limit bytes.
func ReadSessionText(path string, limit int64) (text SessionText, ok bool, err error) {
	parts, complete := []rolloutPart{{path: path, end: wholeRollout}}, true
	if strings.HasPrefix(rolloutName(path), "rollout-") {
		codex, err := NewCodexAdapter()
		if err != nil {
			return SessionText{}, false, err
		}
		parts, complete = codex.sessionParts(context.Background(), path)
	}

	text = SessionText{Files: len(parts), Incomplete: !complete}
	for i, part := range parts {
		data, err := part.read(limit)
		if err != nil {
			return SessionText{}, false, err
		}
		if int64(len(data)) > limit {
			return SessionText{}, false, nil
		}
		if i > 0 {
			data = withoutSessionMeta(data)
			if last := len(text.Data) - 1; last >= 0 && text.Data[last] != '\n' {
				text.Data = append(text.Data, '\n')
			}
		}
		text.Data = append(text.Data, data...)
		if int64(len(text.Data)) > limit {
			return SessionText{}, false, nil
		}
	}
	return text, true, nil
}

// read returns the text of the part, cut off after one more byte than limit.
func (p rolloutPart) read(limit int64) ([]byte, error) {
	content, err := p.open(0)
	if err != nil {
		return nil, err
	}
	defer content.Close()
	return io.ReadAll(io.LimitReader(content, limit+1))
}

// withoutSessionMeta removes the metadata a rollout starts with. It describes
// the whole session, so only that of its first rollout is kept.
func withoutSessionMeta(data []byte) []byte {
	first, rest, _ := bytes.Cut(data, []byte("\n"))
	if parseRecordHead(first, "payload").Type == "session_meta" {
		return rest
	}
	return data
}
