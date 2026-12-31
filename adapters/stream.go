package adapters

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// Session logs are written by other programs and have no size limit: a single
// Codex rollout can reach many gigabytes, with individual lines of tens of
// megabytes. Everything here exists so that reading one costs memory
// proportional to a record or a page, never to the file.
const (
	// maxRecordBytes is the largest JSONL record that is parsed.
	maxRecordBytes = 10 << 20
	// recordHeadBytes is how much of a record is inspected to classify it.
	recordHeadBytes = 4 << 10
	// maxPageBytes bounds the message data returned by one GetSession call.
	maxPageBytes = 16 << 20
)

// maxDocumentBytes is the largest whole-document JSON session that is loaded.
// Those formats cannot be read a message at a time. A variable so tests can
// lower it.
var maxDocumentBytes int64 = 128 << 20

var errStopVisit = errors.New("stop visiting messages")

// MessageVisitor is implemented by adapters that can read a session one message
// at a time, without holding all of it in memory. Returning an error from visit
// stops the read and is passed back to the caller.
type MessageVisitor interface {
	VisitMessages(session Session, visit func(Message) error) error
}

// jsonlReader reads JSONL records of any length using a bounded buffer.
type jsonlReader struct {
	r *bufio.Reader
	// wanted looks at the start of a record and reports whether the record
	// is worth reading. Unwanted records are skipped without being buffered.
	wanted func(head []byte) bool
	buf    []byte
	offset int64 // file position just after the last record consumed
}

// jsonlRecord is valid until the next call to next.
type jsonlRecord struct {
	data     []byte // the record, or only its start when tooLarge is set
	size     int64
	tooLarge bool
	// complete is false for a last line with no newline, which a live
	// session may still be writing.
	complete bool
}

func newJSONLReader(r io.Reader, wanted func(head []byte) bool) *jsonlReader {
	return &jsonlReader{r: bufio.NewReaderSize(r, 256<<10), wanted: wanted}
}

// next returns the next wanted record, or io.EOF.
func (j *jsonlReader) next() (jsonlRecord, error) {
	for {
		var record jsonlRecord
		keep := false
		j.buf = j.buf[:0]
		for {
			// The first fragment is a whole line or a full buffer, so it
			// always holds the complete head.
			fragment, err := j.r.ReadSlice('\n')
			if err != nil && err != bufio.ErrBufferFull && err != io.EOF {
				return jsonlRecord{}, err
			}
			if record.size == 0 {
				if len(fragment) == 0 {
					return jsonlRecord{}, io.EOF
				}
				keep = j.wanted(fragment[:min(len(fragment), recordHeadBytes)])
			}
			record.size += int64(len(fragment))
			if keep && !record.tooLarge {
				if record.size > maxRecordBytes {
					record.tooLarge = true
					j.buf = append(j.buf, fragment...)[:recordHeadBytes]
				} else {
					j.buf = append(j.buf, fragment...)
				}
			}
			if err == bufio.ErrBufferFull {
				continue
			}
			record.complete = err == nil
			break
		}
		j.offset += record.size
		if keep {
			record.data = j.buf
			return record, nil
		}
	}
}

// readerContains reports whether r contains needle, reading in chunks.
func readerContains(r io.Reader, needle []byte) (bool, error) {
	buf := make([]byte, 256<<10)
	kept := 0
	for {
		n, err := r.Read(buf[kept:])
		filled := kept + n
		if bytes.Contains(buf[:filled], needle) {
			return true, nil
		}
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		// Carry the tail over, in case needle spans two reads.
		kept = min(filled, len(needle)-1)
		copy(buf, buf[filled-kept:filled])
	}
}

// openSnapshot opens a file for reading from offset up to its current size, so
// that reading a session that is still being written to always ends.
func openSnapshot(path string, offset int64) (*os.File, io.Reader, os.FileInfo, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, nil, err
	}
	stat, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, nil, err
	}
	return file, io.NewSectionReader(file, offset, max(0, stat.Size()-offset)), stat, nil
}

// recordHead holds what can be learned from the start of a JSONL record. A
// field is empty when it is absent or lies beyond the inspected bytes.
type recordHead struct {
	Type       string
	Timestamp  string
	Sidechain  bool
	NestedType string
	NestedRole string
}

// parseRecordHead reads the leading fields of a record that may be cut short.
// nested names the object field that holds the message.
func parseRecordHead(head []byte, nested string) recordHead {
	var h recordHead
	dec := json.NewDecoder(bytes.NewReader(head))
	_ = visitObject(dec, func(key string) error {
		switch key {
		case "type":
			return dec.Decode(&h.Type)
		case "timestamp":
			return dec.Decode(&h.Timestamp)
		case "isSidechain":
			return dec.Decode(&h.Sidechain)
		case nested:
			return visitObject(dec, func(key string) error {
				switch key {
				case "type":
					return dec.Decode(&h.NestedType)
				case "role":
					return dec.Decode(&h.NestedRole)
				}
				return skipValue(dec)
			})
		}
		return skipValue(dec)
	})
	return h
}

// visitObject calls field for each key of the next JSON object. The callback
// must consume the value.
func visitObject(dec *json.Decoder, field func(key string) error) error {
	token, err := dec.Token()
	if err != nil {
		return err
	}
	if token != json.Delim('{') {
		return fmt.Errorf("expected a JSON object, got %v", token)
	}
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return err
		}
		key, _ := token.(string)
		if err := field(key); err != nil {
			return err
		}
	}
	_, err = dec.Token()
	return err
}

func skipValue(dec *json.Decoder) error {
	var skipped json.RawMessage
	return dec.Decode(&skipped)
}

// collectPage gathers one page of messages and stops reading once it is full.
func collectPage(page, pageSize int, visitAll func(visit func(Message) error) error) ([]Message, error) {
	start := page * pageSize
	end := start + pageSize
	messages := []Message{}
	index := 0
	var used int64

	err := visitAll(func(message Message) error {
		if index >= end {
			return errStopVisit
		}
		if index >= start {
			// The first message is always returned whole, so a page size of
			// one can reach anything a larger page leaves out.
			size := messageBytes(message)
			if used > 0 && used+size > maxPageBytes {
				message = omittedMessage(message.Role, message.Timestamp, size,
					fmt.Sprintf("this page would exceed %s; request it with a smaller page_size", formatMB(maxPageBytes)))
			} else {
				used += size
			}
			messages = append(messages, message)
		}
		index++
		if index >= end {
			return errStopVisit
		}
		return nil
	})
	if err != nil && !errors.Is(err, errStopVisit) {
		return nil, err
	}
	return messages, nil
}

// anyMessageContains reports whether any message contains lowerQuery.
func anyMessageContains(lowerQuery string, visitAll func(visit func(Message) error) error) (bool, error) {
	found := false
	err := visitAll(func(message Message) error {
		if !message.Truncated && strings.Contains(strings.ToLower(message.Content), lowerQuery) {
			found = true
			return errStopVisit
		}
		return nil
	})
	if errors.Is(err, errStopVisit) {
		err = nil
	}
	return found, err
}

// omittedMessage stands in for a message that is too large to return, so that
// the gap is visible and page numbers stay the same.
func omittedMessage(role string, timestamp time.Time, size int64, reason string) Message {
	if role == "" {
		role = "system"
	}
	return Message{
		Role:      role,
		Content:   fmt.Sprintf("[ai-sessions: %s message omitted because %s]", formatMB(size), reason),
		Timestamp: timestamp,
		Truncated: true,
	}
}

// missingHistoryMessage stands in for the start of a session whose file is gone.
func missingHistoryMessage() Message {
	return Message{
		Role:      "system",
		Content:   "[ai-sessions: the earlier part of this session could not be found]",
		Truncated: true,
	}
}

func recordTooLargeReason() string {
	return fmt.Sprintf("records over %s are not read", formatMB(maxRecordBytes))
}

func formatMB(size int64) string {
	return fmt.Sprintf("%.1f MB", float64(size)/(1<<20))
}

func messageBytes(message Message) int64 {
	return int64(len(message.Content)) + valueBytes(message.Metadata)
}

// valueBytes estimates the memory held by a decoded JSON value.
func valueBytes(value interface{}) int64 {
	const overhead = 16
	switch v := value.(type) {
	case string:
		return overhead + int64(len(v))
	case map[string]interface{}:
		size := int64(overhead)
		for key, item := range v {
			size += int64(len(key)) + valueBytes(item)
		}
		return size
	case []interface{}:
		size := int64(overhead)
		for _, item := range v {
			size += valueBytes(item)
		}
		return size
	case []map[string]interface{}:
		size := int64(overhead)
		for _, item := range v {
			size += valueBytes(item)
		}
		return size
	default:
		return overhead
	}
}

// fileTooLargeError reports a session file above the size that can be loaded.
type fileTooLargeError struct{ size, limit int64 }

func (e *fileTooLargeError) Error() string {
	return fmt.Sprintf("session file too large to read: %s, limit %s", formatMB(e.size), formatMB(e.limit))
}

// tooLargeNotice returns the first message to list for a session that is too
// large to load, or "" if err means something else.
func tooLargeNotice(err error) string {
	var tooLarge *fileTooLargeError
	if errors.As(err, &tooLarge) {
		return "[ai-sessions: " + tooLarge.Error() + "]"
	}
	return ""
}

// readFileUpTo reads a whole file, refusing one larger than limit.
func readFileUpTo(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if stat.Size() > limit {
		return nil, &fileTooLargeError{size: stat.Size(), limit: limit}
	}
	data := make([]byte, stat.Size())
	n, err := io.ReadFull(file, data)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, err
	}
	return data[:n], nil
}

// visitSlice visits messages that are already in memory.
func visitSlice(messages []Message) func(visit func(Message) error) error {
	return func(visit func(Message) error) error {
		for _, message := range messages {
			if err := visit(message); err != nil {
				return err
			}
		}
		return nil
	}
}

// documentHeadStrings reads string fields from the start of a JSON document
// that is too large to load. Paths are dot separated; arrays are not entered.
func documentHeadStrings(path string) map[string]string {
	fields := make(map[string]string)
	file, err := os.Open(path)
	if err != nil {
		return fields
	}
	defer file.Close()
	dec := json.NewDecoder(io.LimitReader(file, 64<<10))

	var walk func(prefix string) error
	walk = func(prefix string) error {
		for dec.More() {
			token, err := dec.Token()
			if err != nil {
				return err
			}
			key, _ := token.(string)
			value, err := dec.Token()
			if err != nil {
				return err
			}
			switch v := value.(type) {
			case string:
				fields[prefix+key] = v
			case json.Delim:
				if v != '{' {
					return errStopVisit
				}
				if err := walk(prefix + key + "."); err != nil {
					return err
				}
			}
		}
		_, err := dec.Token()
		return err
	}
	if token, err := dec.Token(); err == nil && token == json.Delim('{') {
		_ = walk("")
	}
	return fields
}
