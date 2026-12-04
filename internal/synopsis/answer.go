package synopsis

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/dirstral/dir2mcp/internal/editorial"
)

// Person is one person of a record. Role is "" when absent. Main is nil when
// the answer gave no boolean.
type Person struct {
	Name string
	Role string
	Main *bool
}

// Segment is one timed segment of a record: its start in milliseconds and its
// one line of text.
type Segment struct {
	StartMS int64
	Text    string
}

// Record is the record of one answer, of a merge of part answers, or of a
// document (SPEC §8.13.4, §8.13.5): the editorial record shape (SPEC
// §7.11.2).
type Record struct {
	Header      string
	Description string
	People      []Person
	Topics      []string
	Segments    []Segment
}

// Parsed is the result of reading one answer.
type Parsed struct {
	Record Record
	// Unparsed is true when the answer is not empty and holds no JSON object
	// (SPEC §8.13.4 rule 2). It still gives an empty record.
	Unparsed bool
	// Dropped counts the items of `topics`, `people` and `segments` that the
	// rules drop (`items_dropped`, SPEC §5.2).
	Dropped int
}

// ParseAnswer reads one answer with the rules of SPEC §8.13.4. The rules are
// deterministic, so the same answer always gives the same record.
func ParseAnswer(answer string) Parsed {
	s := strings.TrimSpace(answer)
	if s == "" {
		return Parsed{}
	}
	obj, ok := answerObject(s)
	if !ok {
		return Parsed{Unparsed: true}
	}
	var out Parsed
	out.Record.Header = stringMember(obj, "header")
	out.Record.Description = stringMember(obj, "description")
	out.Record.Topics, out.Dropped = readTopics(obj["topics"], out.Dropped)
	out.Record.People, out.Dropped = readPeople(obj["people"], out.Dropped)
	out.Record.Segments, out.Dropped = readSegments(obj["segments"], out.Dropped)
	return out
}

// answerObject finds the JSON object of a trimmed answer (SPEC §8.13.4 rule
// 2): the whole answer, else the text from its first `{` to its last `}`.
func answerObject(s string) (map[string]any, bool) {
	obj, ok := decodeObject(s)
	if !ok {
		first, last := strings.IndexByte(s, '{'), strings.LastIndexByte(s, '}')
		if first >= 0 && last > first {
			obj, ok = decodeObject(s[first : last+1])
		}
	}
	return obj, ok
}

// DecodedStrings returns every string of the JSON object of an answer, the
// object that ParseAnswer reads: each key and each string value at any depth,
// also in members the parser ignores, with the JSON escapes decoded. An
// answer with no JSON object gives none. The secret screen (SPEC §8.13.6)
// checks each of them, because an escape can hide a secret from the answer
// as written.
func DecodedStrings(answer string) []string {
	obj, ok := answerObject(strings.TrimSpace(answer))
	if !ok {
		return nil
	}
	var out []string
	collectStrings(obj, &out)
	return out
}

// collectStrings appends the keys and string values of a decoded JSON value.
func collectStrings(value any, out *[]string) {
	switch v := value.(type) {
	case string:
		*out = append(*out, v)
	case map[string]any:
		for key, item := range v {
			*out = append(*out, key)
			collectStrings(item, out)
		}
	case []any:
		for _, item := range v {
			collectStrings(item, out)
		}
	}
}

// decodeObject decodes exactly one JSON object, with numbers kept as written.
func decodeObject(s string) (map[string]any, bool) {
	if !utf8.ValidString(s) {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(s)))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	obj, ok := value.(map[string]any)
	return obj, ok
}

// stringMember is a string member with the surrounding white space removed,
// or "" for another value.
func stringMember(obj map[string]any, key string) string {
	s, ok := obj[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

// readTopics keeps each string item that is not empty after trimming, the
// first of each repeated topic. Other items are dropped and counted. A
// repeat is not an invalid item, so it is not counted.
func readTopics(value any, dropped int) ([]string, int) {
	items, ok := value.([]any)
	if !ok {
		return nil, dropped
	}
	var out []string
	seen := map[string]struct{}{}
	for _, item := range items {
		s, isString := item.(string)
		s = strings.TrimSpace(s)
		if !isString || s == "" {
			dropped++
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out, dropped
}

// readPeople keeps each object item with a string name that is not empty
// after trimming. Other items are dropped and counted.
func readPeople(value any, dropped int) ([]Person, int) {
	items, ok := value.([]any)
	if !ok {
		return nil, dropped
	}
	var out []Person
	for _, item := range items {
		obj, isObject := item.(map[string]any)
		if !isObject {
			dropped++
			continue
		}
		name := stringMember(obj, "name")
		if name == "" {
			dropped++
			continue
		}
		p := Person{Name: name, Role: stringMember(obj, "role")}
		if main, isBool := obj["main"].(bool); isBool {
			p.Main = &main
		}
		out = append(out, p)
	}
	return out, dropped
}

// readSegments keeps each object item with a `t` that parses by the rules of
// SPEC §7.11.2 and a string text that is not empty after trimming. Other
// items are dropped and counted.
func readSegments(value any, dropped int) ([]Segment, int) {
	items, ok := value.([]any)
	if !ok {
		return nil, dropped
	}
	var out []Segment
	for _, item := range items {
		obj, isObject := item.(map[string]any)
		if !isObject {
			dropped++
			continue
		}
		startMS, err := editorial.ParseOffset(obj["t"])
		text := stringMember(obj, "text")
		if err != nil || text == "" {
			dropped++
			continue
		}
		out = append(out, Segment{StartMS: startMS, Text: text})
	}
	return out, dropped
}

// Texts returns every text of a record that can become chunk text or an
// attribute value: the secret screen (SPEC §8.13.6) checks each of them.
func (r Record) Texts() []string {
	out := []string{r.Header, r.Description}
	out = append(out, r.Topics...)
	for _, p := range r.People {
		out = append(out, p.Name, p.Role)
	}
	for _, s := range r.Segments {
		out = append(out, s.Text)
	}
	return out
}
