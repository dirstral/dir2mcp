package onscreen

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// MinTextRunes is the shortest normalized line text that is kept, in Unicode
// code points (SPEC §8.12.4). An empty text is one case of a shorter text.
const MinTextRunes = 2

// Box is the box of a line as fractions of the frame width and height, with
// (0, 0) at the top left corner (SPEC §8.12.4).
type Box struct {
	X1, Y1, X2, Y2 float64
}

// Line is one kept line of a frame: its normalized text, its box and its
// role, which is empty when the line has none.
type Line struct {
	Text string
	Box  Box
	Role string
}

// Frame is one kept frame: a requested time and its kept lines, in the order
// of the response.
type Frame struct {
	TMS   int
	Lines []Line
}

// errUndecodable is the cause of a body that does not decode (SPEC §8.12.4).
var errUndecodable = errors.New("onscreen_text: response does not decode")

// decodeEnvelope applies the first parse rule of SPEC §8.12.4: the body is a
// JSON object with an engine that has a non-empty string name and a
// non-empty string version, and with a frames array. Anything else is a body
// that does not decode. The error never repeats the body.
func decodeEnvelope(body []byte) (Engine, []json.RawMessage, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil || top == nil {
		return Engine{}, nil, fmt.Errorf("%w: the body is not a JSON object", errUndecodable)
	}
	var engine map[string]json.RawMessage
	if err := json.Unmarshal(top["engine"], &engine); err != nil || engine == nil {
		return Engine{}, nil, fmt.Errorf("%w: no engine object", errUndecodable)
	}
	name, nameOK := jsonString(engine["name"])
	version, versionOK := jsonString(engine["version"])
	name, version = strings.TrimSpace(name), strings.TrimSpace(version)
	if !nameOK || !versionOK || name == "" || version == "" {
		return Engine{}, nil, fmt.Errorf("%w: the engine has no name and version", errUndecodable)
	}
	frames, ok := jsonArray(top["frames"])
	if !ok {
		return Engine{}, nil, fmt.Errorf("%w: no frames array", errUndecodable)
	}
	return Engine{Name: name, Version: version}, frames, nil
}

// Parse applies the parse rules of SPEC §8.12.4 to a body. times are the
// requested sample times, and minScore is media.onscreen_text.min_score. The
// kept frames are returned in time order, each with its kept lines in the
// order of the response. A sample time with no kept frame is a sampled frame
// with no lines; the caller counts the sample times itself.
//
// The rules run each time the representation is built from a stored
// response, not only when the response arrives (§8.12.4).
func Parse(body []byte, times []int, minScore float64) (Engine, []Frame, error) {
	engine, rawFrames, err := decodeEnvelope(body)
	if err != nil {
		return Engine{}, nil, err
	}
	requested := make(map[int]bool, len(times))
	for _, t := range times {
		requested[t] = true
	}
	seen := make(map[int]bool, len(rawFrames))
	frames := make([]Frame, 0, len(rawFrames))
	for _, raw := range rawFrames {
		frame, ok := parseFrame(raw, minScore)
		// A frame whose t_ms the request does not hold is dropped, and of
		// two frames with the same t_ms the first one applies.
		if !ok || !requested[frame.TMS] || seen[frame.TMS] {
			continue
		}
		seen[frame.TMS] = true
		frames = append(frames, frame)
	}
	sort.SliceStable(frames, func(i, j int) bool { return frames[i].TMS < frames[j].TMS })
	return engine, frames, nil
}

// parseFrame reads one frame. ok is false when the frame is not an object,
// its t_ms is not an integer, or its lines is not an array.
func parseFrame(raw json.RawMessage, minScore float64) (Frame, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return Frame{}, false
	}
	tms, ok := jsonInt(fields["t_ms"])
	if !ok {
		return Frame{}, false
	}
	rawLines, ok := jsonArray(fields["lines"])
	if !ok {
		return Frame{}, false
	}
	frame := Frame{TMS: tms}
	for _, rawLine := range rawLines {
		if line, keep := parseLine(rawLine, minScore); keep {
			frame.Lines = append(frame.Lines, line)
		}
	}
	return frame, true
}

// parseLine reads one line and applies the drop rules of SPEC §8.12.4: a
// normalized text shorter than MinTextRunes, a score that is not a number,
// is outside [0, 1] or is below minScore, or a box that is not four finite
// numbers in [0, 1] with x1 < x2 and y1 < y2. A member that the rules do not
// name is ignored.
func parseLine(raw json.RawMessage, minScore float64) (Line, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return Line{}, false
	}
	text, _ := jsonString(fields["text"])
	text = NormalizeText(text)
	if utf8.RuneCountInString(text) < MinTextRunes {
		return Line{}, false
	}
	score, ok := jsonNumber(fields["score"])
	if !ok || score < 0 || score > 1 || score < minScore {
		return Line{}, false
	}
	box, ok := parseBox(fields["box"])
	if !ok {
		return Line{}, false
	}
	role, _ := jsonString(fields["role"])
	return Line{Text: text, Box: box, Role: strings.TrimSpace(role)}, true
}

// parseBox reads [x1, y1, x2, y2] and checks the box rules of SPEC §8.12.4.
func parseBox(raw json.RawMessage) (Box, bool) {
	items, ok := jsonArray(raw)
	if !ok || len(items) != 4 {
		return Box{}, false
	}
	var v [4]float64
	for i, item := range items {
		n, ok := jsonNumber(item)
		if !ok || n < 0 || n > 1 {
			return Box{}, false
		}
		v[i] = n
	}
	b := Box{X1: v[0], Y1: v[1], X2: v[2], Y2: v[3]}
	if b.X1 >= b.X2 || b.Y1 >= b.Y2 {
		return Box{}, false
	}
	return b, true
}

// NormalizeText removes the surrounding white space of a line text and
// replaces each run of white space inside it with one space. It keeps the
// case (SPEC §8.12.4).
func NormalizeText(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// jsonString reads a JSON string. ok is false for an absent member, null or
// another type.
func jsonString(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// jsonNumber reads a finite JSON number. ok is false for an absent member,
// null, a string or another type.
func jsonNumber(raw json.RawMessage) (float64, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return 0, false
	}
	var n float64
	if err := json.Unmarshal(raw, &n); err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, false
	}
	return n, true
}

// jsonInt reads a JSON number whose exact value is an integer that fits an
// int, so 1000, 1000.0 and 1e3 are the same time. The check runs on the
// decimal text, not on a float64: 1000.00000000000001 is not 1000, although
// a float64 rounds it to 1000. ok is false for any other value.
func jsonInt(raw json.RawMessage) (int, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return 0, false
	}
	var num json.Number
	if err := json.Unmarshal(raw, &num); err != nil {
		return 0, false
	}
	return exactInt(num.String())
}

// exactInt reads the text of a valid JSON number as an exact integer that
// fits an int. The cost is linear in the length of the text: the exponent
// is compared with the number of digits before any expansion, so a value
// such as 1e1000000 is refused without building it.
func exactInt(s string) (int, bool) {
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	}
	mant, expText := s, ""
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		mant, expText = s[:i], s[i+1:]
	}
	intPart, frac := mant, ""
	if i := strings.IndexByte(mant, '.'); i >= 0 {
		intPart, frac = mant[:i], mant[i+1:]
	}
	// The value is digits * 10^(exp - len(frac)).
	digits := strings.TrimLeft(intPart+frac, "0")
	if digits == "" {
		return 0, true // zero, whatever the exponent
	}
	var exp int64
	if expText != "" {
		e, err := strconv.ParseInt(expText, 10, 64)
		// A nonzero value with an exponent beyond ±2^62 is either far above
		// the int range or below 1, so it is not a valid time.
		if err != nil || e > 1<<62 || e < -(1<<62) {
			return 0, false
		}
		exp = e
	}
	significant := strings.TrimRight(digits, "0")
	// The value is significant * 10^scale, and significant has no trailing
	// zero, so a negative scale leaves a fraction.
	scale := exp - int64(len(frac)) + int64(len(digits)-len(significant))
	if scale < 0 {
		return 0, false
	}
	// An int64 has at most 19 digits.
	if int64(len(significant))+scale > 19 {
		return 0, false
	}
	n, err := strconv.ParseInt(sign+significant+strings.Repeat("0", int(scale)), 10, 64)
	if err != nil || n > math.MaxInt || n < math.MinInt {
		return 0, false
	}
	return int(n), true
}

// jsonArray reads a JSON array into its items. ok is false for an absent
// member, null or another type.
func jsonArray(raw json.RawMessage) ([]json.RawMessage, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '[' {
		return nil, false
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, false
	}
	return items, true
}
