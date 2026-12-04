// Package faces finds where faces are in the keyframes of the shots of a
// video (SPEC §8.14, spec 0.109.0). A served detection backend returns a box
// and a score for each face on each keyframe, and dir2mcp derives three
// values for each shot: the number of faces, the share of the keyframes that
// show a face, and the size of the largest face.
//
// The step is detection only. The package defines no member for a face
// embedding, an identity, a cluster or an inferred attribute of a person
// (for example an age, a gender or an emotion). The normalized form of a
// response holds only the members of SPEC §8.14.4, so a member that a backend
// adds is never stored.
//
// The package holds the parts that do not touch the index: the keyframe
// times and the request hash (§8.14.3, §8.14.6), the served client
// (§8.14.3), the parse rules and the normalized form (§8.14.4) and the
// per-shot values (§8.14.5). The ingest service decides when to request a
// video and persists the result.
package faces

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

// Engine kinds (media.faces.engine).
const (
	EngineOff   = "off"
	EngineServe = "serve"
)

// GapMS converts media.shots.max_keyframe_gap_s to the gap G of the keyframe
// formula (SPEC §8.10.5), in milliseconds.
func GapMS(maxKeyframeGapS float64) int {
	if math.IsNaN(maxKeyframeGapS) || maxKeyframeGapS <= 0 {
		return 0
	}
	return int(math.Round(maxKeyframeGapS * 1000))
}

// KeyframeTimes returns the keyframe times of a video (SPEC §8.14.3): the
// keyframes of all its shots (§8.10.5), as integer milliseconds in ascending
// order. The shots do not overlap, so no time repeats.
func KeyframeTimes(list []shots.Shot, gapMS int) []int {
	out := []int{}
	for _, sh := range list {
		out = append(out, shots.Keyframes(sh, gapMS)...)
	}
	sort.Ints(out)
	return out
}

// RequestHashText is the text that the request hash of SPEC §8.14.6 hashes:
// {"image_height":H,"shots_ms":[[s0,e0],[s1,e1],...],"times_ms":[t0,t1,...]}
// with no white space and the integers in decimal. shots_ms holds the time
// ranges of the shots in shot order.
func RequestHashText(imageHeight int, list []shots.Shot, times []int) string {
	var b strings.Builder
	b.WriteString(`{"image_height":`)
	b.WriteString(strconv.Itoa(imageHeight))
	b.WriteString(`,"shots_ms":[`)
	for i, sh := range list {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('[')
		b.WriteString(strconv.Itoa(sh.StartMS))
		b.WriteByte(',')
		b.WriteString(strconv.Itoa(sh.EndMS))
		b.WriteByte(']')
	}
	b.WriteString(`],"times_ms":[`)
	for i, t := range times {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(t))
	}
	b.WriteString(`]}`)
	return b.String()
}

// RequestHash is the request hash of SPEC §8.14.6: the SHA-256, in lowercase
// hex, of RequestHashText.
func RequestHash(imageHeight int, list []shots.Shot, times []int) string {
	sum := sha256.Sum256([]byte(RequestHashText(imageHeight, list, times)))
	return hex.EncodeToString(sum[:])
}

// Engine is the backend's identity from a response (SPEC §8.14.4).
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

// Rules are the parse rules that the stored form does not apply (SPEC
// §8.14.4, §8.14.6): media.faces.min_score, min_face_px and
// max_faces_per_frame. A change of one of them rebuilds the per-shot rows
// from the stored responses with no new request.
type Rules struct {
	MinScore         float64 `json:"min_score"`
	MinFacePX        int     `json:"min_face_px"`
	MaxFacesPerFrame int     `json:"max_faces_per_frame"`
}

// JSON renders the rules as the rules_json of media_faces (SPEC §5.11):
// {min_score, min_face_px, max_faces_per_frame}. Field order is fixed by the
// struct, so equal rules give equal strings.
func (r Rules) JSON() string {
	b, err := json.Marshal(r)
	if err != nil {
		// A finite float and two ints cannot fail to marshal; config
		// validation refuses a min_score that is not finite.
		return ""
	}
	return string(b)
}
