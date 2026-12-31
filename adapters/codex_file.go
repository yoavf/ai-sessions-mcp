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
// switched it since path was found. The returned info describes the file on
// disk. The offset, like the content, is that of the uncompressed rollout.
func openRollout(path string, offset int64) (io.ReadCloser, os.FileInfo, error) {
	content, info, err := openRolloutFile(path, offset)
	if errors.Is(err, fs.ErrNotExist) {
		other := plainRolloutPath(path)
		if other == path {
			other += compressedSuffix
		}
		if content, info, otherErr := openRolloutFile(other, offset); !errors.Is(otherErr, fs.ErrNotExist) {
			return content, info, otherErr
		}
	}
	return content, info, err
}

func openRolloutFile(path string, offset int64) (io.ReadCloser, os.FileInfo, error) {
	if !isCompressed(path) {
		file, content, info, err := openSnapshot(path, offset)
		if err != nil {
			return nil, nil, err
		}
		return &rolloutContent{Reader: content, close: func() { file.Close() }}, info, nil
	}

	file, content, info, err := openSnapshot(path, 0)
	if err != nil {
		return nil, nil, err
	}
	// One goroutine and small buffers: many files are opened for a single line.
	decoder, err := zstd.NewReader(content, zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderLowmem(true), zstd.WithDecoderMaxWindow(maxZstdWindow))
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	rollout := &rolloutContent{Reader: decoder, close: func() { decoder.Close(); file.Close() }}
	if _, err := io.CopyN(io.Discard, decoder, offset); err != nil {
		rollout.Close()
		return nil, nil, fmt.Errorf("failed to skip to offset %d: %w", offset, err)
	}
	return rollout, info, nil
}

// rolloutContent is the uncompressed content of an open rollout.
type rolloutContent struct {
	io.Reader
	close func()
}

func (r *rolloutContent) Close() error {
	r.close()
	return nil
}

// ReadSessionFile returns the text of a session file, uncompressed. It reports
// false, and reads no further, if that is larger than limit bytes.
func ReadSessionFile(path string, limit int64) (data []byte, ok bool, err error) {
	content, _, err := openRolloutFile(path, 0)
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
