package adapters

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

// ReadMark says how far a session was read. It is meant to be stored, and only
// the adapter that made it can tell what is in it.
type ReadMark []byte

// ErrCannotResume means that a session is no longer the one a mark was made
// for with something added, so that it has to be read from the start.
var ErrCannotResume = errors.New("session cannot be read from the given mark")

// MessageResumer is implemented by adapters that can read only the messages
// added to a session since an earlier read.
type MessageResumer interface {
	// VisitMessagesFrom visits the messages that follow mark, or all of them if
	// it is empty. It returns ErrCannotResume before visiting any message.
	//
	// The mark it returns follows the last message visited, also when visit
	// returned an error. It is empty if the session cannot be resumed there.
	VisitMessagesFrom(session Session, mark ReadMark, visit func(Message) error) (ReadMark, error)
}

// fileMark is a position in a file that is only ever appended to.
type fileMark struct {
	Offset int64
	Prefix []byte // identifies what comes before, see prefixHash
}

func newFileMark(file *os.File, offset int64) (fileMark, error) {
	prefix, err := prefixHash(file, offset)
	return fileMark{Offset: offset, Prefix: prefix[:]}, err
}

// matches reports whether the file still starts with what was read before.
func (m fileMark) matches(file *os.File, stat os.FileInfo) bool {
	if m.Offset < 0 || stat.Size() < m.Offset {
		return false
	}
	prefix, err := prefixHash(file, m.Offset)
	return err == nil && bytes.Equal(prefix[:], m.Prefix)
}

// encodeMark turns an adapter's mark into the form that is stored.
func encodeMark(mark any) ReadMark {
	data, err := json.Marshal(mark)
	if err != nil {
		return nil // Read it all again next time
	}
	return data
}

// visitRecords visits the messages in the remaining records. Afterwards the
// reader's offset follows the last complete record. It reports false if a
// message was found beyond that, on a line that may not be finished.
func visitRecords(reader *jsonlReader, parse func(jsonlRecord) (Message, bool), visit func(Message) error) (resumable bool, err error) {
	for {
		record, err := reader.next()
		if errors.Is(err, io.EOF) {
			return true, nil
		}
		if err != nil {
			return false, fmt.Errorf("error reading session file: %w", err)
		}
		if !record.complete {
			reader.offset -= record.size
		}
		message, ok := parse(record)
		if !ok {
			continue
		}
		if err := visit(message); err != nil || !record.complete {
			return record.complete, err
		}
	}
}
