// Package jsonval reads single JSON values of an untrusted backend response
// with strict type rules. A served backend (on-screen text, SPEC §8.12.4;
// faces, §8.14.4) is untrusted input: each reader accepts exactly one JSON
// type and reports ok=false for an absent member, null or any other type, so
// a parse rule never reads a string as a number or a number as an array.
package jsonval

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// String reads a JSON string. ok is false for an absent member, null or
// another type.
func String(raw json.RawMessage) (string, bool) {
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

// Number reads a finite JSON number. ok is false for an absent member, null,
// a string or another type.
func Number(raw json.RawMessage) (float64, bool) {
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

// Int reads a JSON number whose exact value is an integer that fits an int,
// so 1000, 1000.0 and 1e3 are the same value. The check runs on the decimal
// text, not on a float64: 1000.00000000000001 is not 1000, although a float64
// rounds it to 1000. ok is false for any other value.
func Int(raw json.RawMessage) (int, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return 0, false
	}
	var num json.Number
	if err := json.Unmarshal(raw, &num); err != nil {
		return 0, false
	}
	return ExactInt(num.String())
}

// ExactInt reads the text of a valid JSON number as an exact integer that
// fits an int. The cost is linear in the length of the text: the exponent
// is compared with the number of digits before any expansion, so a value
// such as 1e1000000 is refused without building it.
func ExactInt(s string) (int, bool) {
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
		// the int range or below 1, so it is not a valid integer.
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

// Array reads a JSON array into its items. ok is false for an absent member,
// null or another type.
func Array(raw json.RawMessage) ([]json.RawMessage, bool) {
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

// Object reads a JSON object into its members. ok is false for an absent
// member, null or another type.
func Object(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return nil, false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, false
	}
	return fields, true
}
