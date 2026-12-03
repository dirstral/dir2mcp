// Package onscreen reads the on-screen text of a video (SPEC §8.12, spec
// 0.106.0): the text that the picture shows, such as names, captions,
// tickers, scores and logos. An OCR backend reads the frames that dir2mcp
// samples from each shot (§8.10), and the text of each shot becomes one
// chunk with the shot's time range.
//
// The package holds the parts that do not touch the index: the sample times
// (§8.12.3), the request hash (§8.12.7), the served client (§8.12.4), the
// parse rules for a response (§8.12.4) and the rules that turn lines into
// shot text (§8.12.5). The ingest service decides when to request a video,
// screens the text for secrets and persists the result.
//
// The package is domain-neutral. It sends frame times and returns the text
// that the backend read. It learns nothing from that text or from the role
// values of a backend.
package onscreen

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/dirstral/dir2mcp/internal/shots"
)

// Engine kinds (media.onscreen_text.engine).
const (
	EngineOff   = "off"
	EngineServe = "serve"
)

// IntervalMS converts media.onscreen_text.interval_s to the gap G of the
// sample formula, in milliseconds (SPEC §8.12.3): round(interval_s * 1000).
func IntervalMS(intervalS float64) int {
	if math.IsNaN(intervalS) || intervalS <= 0 {
		return 0
	}
	return int(math.Round(intervalS * 1000))
}

// SampleTimes returns the sample times of a video (SPEC §8.12.3): the
// keyframe formula of §8.10.5 with G = round(interval_s * 1000), applied to
// every shot, as integer milliseconds in increasing order. The shots do not
// overlap, so no time repeats.
func SampleTimes(list []shots.Shot, intervalS float64) []int {
	gap := IntervalMS(intervalS)
	var out []int
	for _, sh := range list {
		out = append(out, shots.Keyframes(sh, gap)...)
	}
	sort.Ints(out)
	return out
}

// RequestHash is the request hash of SPEC §8.12.7: the SHA-256, in lowercase
// hex, of the UTF-8 text {"image_height":H,"times_ms":[t0,t1,...]} with no
// white space and the integers in decimal.
func RequestHash(imageHeight int, times []int) string {
	var b strings.Builder
	b.WriteString(`{"image_height":`)
	b.WriteString(strconv.Itoa(imageHeight))
	b.WriteString(`,"times_ms":[`)
	for i, t := range times {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(t))
	}
	b.WriteString(`]}`)
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// Engine is the backend's identity from a response (SPEC §8.12.4).
type Engine struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// JSON renders the engine in its stored form. Field order is fixed by the
// struct, so equal engines give equal strings.
func (e Engine) JSON() string {
	b, err := json.Marshal(e)
	if err != nil {
		// A struct of two strings cannot fail to marshal.
		return ""
	}
	return string(b)
}

// ParseEngine reads a stored engine. A malformed value reads as the zero
// engine.
func ParseEngine(raw string) Engine {
	var e Engine
	if err := json.Unmarshal([]byte(raw), &e); err != nil {
		return Engine{}
	}
	return e
}
