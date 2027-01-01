package adapters

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// decoderRecordHead is parseRecordHead written with json.Decoder.
func decoderRecordHead(head []byte, nested string) recordHead {
	var h recordHead
	dec := json.NewDecoder(bytes.NewReader(head))
	var object func(field func(key string) error) error
	object = func(field func(key string) error) error {
		if token, err := dec.Token(); err != nil || token != json.Delim('{') {
			return fmt.Errorf("no object: %v, %v", token, err)
		}
		for dec.More() {
			token, err := dec.Token()
			if err != nil {
				return err
			}
			if err := field(token.(string)); err != nil {
				return err
			}
		}
		_, err := dec.Token()
		return err
	}
	var skipped json.RawMessage
	_ = object(func(key string) error {
		switch key {
		case "type":
			return dec.Decode(&h.Type)
		case "timestamp":
			return dec.Decode(&h.Timestamp)
		case "isSidechain":
			return dec.Decode(&h.Sidechain)
		case nested:
			return object(func(key string) error {
				switch key {
				case "type":
					return dec.Decode(&h.NestedType)
				case "role":
					return dec.Decode(&h.NestedRole)
				}
				return dec.Decode(&skipped)
			})
		}
		return dec.Decode(&skipped)
	})
	return h
}

var recordHeadLines = []string{
	`{"timestamp":"2026-08-15T12:00:03Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"a \"quoted\" {brace] \\"}]}}`,
	`{"payload":{"id":null,"nested":{"type":"no","a":[1,-2.5e3,true,{"b":[]}]},"role":"assistant","type":"message"},"isSidechain":true,"type":"user"}`,
	` { "type" : "event_msg" , "n" : 12 , "payload" : { } , "timestamp" : "t" } ` + "\n",
	`{"ty\u0070e":"response\u005fitem","payload":{"r\u006fle":"us\"er","type":"é"}}`,
	`{"a":"\\\\","b":"\\\"","c":"\\\\\"","type":"after escapes"}`,
	`{"type":null,"timestamp":"after null","isSidechain":false,"payload":null,"isSidechain":true}`,
	`{"type":5,"timestamp":"after a number"}`,
	`{"type":{"type":"object"},"timestamp":"after an object"}`,
	`{"isSidechain":"text","type":"after text"}`,
	`{"type":"first","type":"second","payload":{"type":"a"},"payload":{"role":"b"}}`,
	`{"payload":"text","type":"after payload"}`,
	`{"payload":[{"type":"in an array"}],"type":"after payload"}`,
	`{}`, `[]`, `null`, `"type"`, ``, "\n",
}

func TestParseRecordHeadMatchesDecoder(t *testing.T) {
	for _, line := range recordHeadLines {
		for end := 0; end <= len(line); end++ {
			head := []byte(line[:end])
			if got, want := parseRecordHead(head, "payload"), decoderRecordHead(head, "payload"); got != want {
				t.Errorf("parseRecordHead(%q) = %+v, want %+v", head, got, want)
			}
		}
	}
}

func FuzzParseRecordHead(f *testing.F) {
	for _, line := range recordHeadLines {
		f.Add([]byte(line), len(line)/2)
	}
	f.Fuzz(func(t *testing.T, line []byte, end int) {
		head := line
		if end >= 0 && end < len(line) {
			head = line[:end]
		}
		got := parseRecordHead(head, "payload") // Must not fail on anything
		if !json.Valid(line) {
			return
		}
		if want := decoderRecordHead(head, "payload"); got != want {
			t.Errorf("parseRecordHead(%q) = %+v, want %+v", head, got, want)
		}
	})
}

func BenchmarkParseRecordHead(b *testing.B) {
	line := []byte(`{"timestamp":"2026-08-15T12:00:03Z","type":"response_item","payload":{"type":"function_call_output","output":"` + strings.Repeat(`some output\n`, 1000))[:recordHeadBytes]
	for name, parse := range map[string]func([]byte, string) recordHead{"scanner": parseRecordHead, "decoder": decoderRecordHead} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				parse(line, "payload")
			}
		})
	}
}
