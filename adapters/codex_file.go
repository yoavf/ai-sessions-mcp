package adapters

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// Codex compresses rollouts that have not changed for a week to .jsonl.zst, and
// turns them back into plain .jsonl files when the session is resumed. Either
// way the content and the modification time stay the same.
const compressedSuffix = ".zst"

// maxZstdWindow bounds the memory a compressed file can ask for. Codex uses 2 MB.
const maxZstdWindow = 32 << 20

// plainRolloutPath returns the name a rollout has when it is not compressed,
// which identifies it whichever form it is in.
func plainRolloutPath(path string) string {
	return strings.TrimSuffix(path, compressedSuffix)
}

func isCompressed(path string) bool {
	return strings.HasSuffix(path, compressedSuffix)
}

// openRollout opens a rollout in whichever form it is in now, as Codex may have
// switched it since path was found. The offset, like the content, is that of
// the uncompressed rollout.
func openRollout(path string, offset int64) (*rolloutContent, error) {
	content, err := openRolloutFile(path, offset)
	if errors.Is(err, fs.ErrNotExist) {
		other := plainRolloutPath(path)
		if other == path {
			other += compressedSuffix
		}
		if content, otherErr := openRolloutFile(other, offset); !errors.Is(otherErr, fs.ErrNotExist) {
			return content, otherErr
		}
	}
	return content, err
}

func openRolloutFile(path string, offset int64) (*rolloutContent, error) {
	if !isCompressed(path) {
		file, content, info, err := openSnapshot(path, offset)
		if err != nil {
			return nil, err
		}
		return &rolloutContent{Reader: content, info: info, plain: file, close: func() { file.Close() }}, nil
	}

	file, content, info, err := openSnapshot(path, 0)
	if err != nil {
		return nil, err
	}
	// One goroutine and small buffers: many files are opened for a single line.
	decoder, err := zstd.NewReader(content, zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderLowmem(true), zstd.WithDecoderMaxWindow(maxZstdWindow))
	if err != nil {
		file.Close()
		return nil, err
	}
	rollout := &rolloutContent{Reader: decoder, info: info, close: func() { decoder.Close(); file.Close() }}
	if _, err := io.CopyN(io.Discard, decoder, offset); err != nil {
		rollout.Close()
		return nil, fmt.Errorf("failed to skip to offset %d: %w", offset, err)
	}
	return rollout, nil
}

// rolloutContent is the uncompressed content of an open rollout.
type rolloutContent struct {
	io.Reader
	info  os.FileInfo // the file on disk, whichever form it is in
	plain *os.File    // nil if the file is compressed
	close func()
}

func (r *rolloutContent) Close() error {
	r.close()
	return nil
}

// ReadSessionFile returns the text of a session file, uncompressed. It reports
// false, and reads no further, if that is larger than limit bytes.
func ReadSessionFile(path string, limit int64) (data []byte, ok bool, err error) {
	content, err := openRolloutFile(path, 0)
	if err != nil {
		return nil, false, err
	}
	defer content.Close()
	data, err = io.ReadAll(io.LimitReader(content, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > limit {
		return nil, false, nil
	}
	return data, true, nil
}
