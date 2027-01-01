package adapters

import (
	"bytes"
	"encoding/json"
	"strings"
)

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
//
// It runs on every line of every session that is read, where json.Decoder takes
// longer than reading the file. It finds the same fields in valid JSON, but does
// not check the values it skips.
func parseRecordHead(head []byte, nested string) recordHead {
	var h recordHead
	s := headScanner{data: head}
	s.object(func(key []byte) bool {
		switch string(key) {
		case "type":
			return s.decode(&h.Type)
		case "timestamp":
			return s.decode(&h.Timestamp)
		case "isSidechain":
			return s.decode(&h.Sidechain)
		case nested:
			return s.object(func(key []byte) bool {
				switch string(key) {
				case "type":
					return s.decode(&h.NestedType)
				case "role":
					return s.decode(&h.NestedRole)
				}
				return s.value() != nil
			})
		}
		return s.value() != nil
	})
	return h
}

// headScanner steps through JSON that may end anywhere. Its methods report
// false, or return nil, when they cannot go on.
type headScanner struct {
	data []byte
	pos  int
}

// next skips white space and returns the byte that follows, or 0 at the end.
func (s *headScanner) next() byte {
	for ; s.pos < len(s.data); s.pos++ {
		switch c := s.data[s.pos]; c {
		case ' ', '\t', '\r', '\n':
		default:
			return c
		}
	}
	return 0
}

// object calls field for each key of the next value, which must be an object.
// The callback must consume the value that belongs to the key.
func (s *headScanner) object(field func(key []byte) bool) bool {
	if s.next() != '{' {
		return false
	}
	s.pos++
	if s.next() == '}' {
		s.pos++
		return true
	}
	for {
		if s.next() != '"' {
			return false
		}
		quoted := s.string()
		if quoted == nil || s.next() != ':' {
			return false
		}
		s.pos++
		key := quoted[1 : len(quoted)-1]
		if !isPlainText(key) {
			var unquoted string
			if json.Unmarshal(quoted, &unquoted) != nil {
				return false
			}
			key = []byte(unquoted)
		}
		if !field(key) {
			return false
		}
		switch s.next() {
		case ',':
			s.pos++
		case '}':
			s.pos++
			return true
		default:
			return false
		}
	}
}

// decode stores the next value in target, a *string or *bool.
func (s *headScanner) decode(target any) bool {
	value := s.value()
	if value == nil {
		return false
	}
	if text, ok := target.(*string); ok && value[0] == '"' && isPlainText(value[1:len(value)-1]) {
		*text = string(value[1 : len(value)-1])
		return true
	}
	return json.Unmarshal(value, target) == nil
}

// value consumes the next value and returns its text.
func (s *headScanner) value() []byte {
	c := s.next()
	start := s.pos
	switch c {
	case '"':
		return s.string()
	case '{', '[':
		for depth := 0; s.pos < len(s.data); {
			switch s.data[s.pos] {
			case '"':
				if s.string() == nil {
					return nil
				}
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
			s.pos++
			if depth == 0 {
				return s.data[start:s.pos]
			}
		}
		return nil
	}
	for s.pos < len(s.data) && strings.IndexByte(" \t\r\n,:]}", s.data[s.pos]) < 0 {
		s.pos++
	}
	if s.pos == start {
		return nil
	}
	return s.data[start:s.pos]
}

// string consumes the string that starts here and returns it with its quotes.
func (s *headScanner) string() []byte {
	start := s.pos
	for end := start + 1; ; end++ {
		i := bytes.IndexByte(s.data[end:], '"')
		if i < 0 {
			s.pos = len(s.data)
			return nil
		}
		end += i
		// The quote is part of the text after an odd number of backslashes.
		escapes := 0
		for s.data[end-1-escapes] == '\\' {
			escapes++
		}
		if escapes%2 == 0 {
			s.pos = end + 1
			return s.data[start:s.pos]
		}
	}
}

// isPlainText reports whether the inside of a JSON string stands for itself.
func isPlainText(text []byte) bool {
	for _, c := range text {
		if c < ' ' || c >= 0x80 || c == '\\' {
			return false
		}
	}
	return true
}
