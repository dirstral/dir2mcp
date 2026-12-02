// Package captions holds the pure rules of shot captions (SPEC §8.11): the
// default prompt, the choice of keyframe images for one request, the caption
// identity and the rules that read a vision answer. It does no I/O, so the
// rules are deterministic and testable without a model or a video.
package captions

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/dirstral/dir2mcp/internal/provider"
)

// DefaultPrompt is the prompt of SPEC §8.11.3. It is domain-neutral and names
// no person. An unset media.captions.prompt selects it.
const DefaultPrompt = `Describe one shot of a video. When there are several images, they are frames
of the same shot: describe the shot as a whole. Describe only what is visible.
Return only one JSON object with these keys:
"caption": three to five English sentences: the setting, who and what is
visible, what happens, the framing, and any on-screen text or graphics;
"shot_type": one of "close-up", "medium", "wide", "no-person";
"people_count": the number of people visible, as an integer;
"on_screen_text": true when the frames show text or graphics, else false.`

// EffectivePrompt returns the prompt that a request sends: the configured
// prompt unchanged, or DefaultPrompt when the key is unset (nil).
func EffectivePrompt(configured *string) string {
	if configured == nil {
		return DefaultPrompt
	}
	return *configured
}

// SelectKeyframes picks the keyframe times of one request (SPEC §8.11.3).
// With k keyframes and M = maxImages: when k <= M every keyframe is used;
// otherwise the keyframe with index floor((j + 0.5) * k / M) for j from 0 to
// M - 1. The result keeps time order. A maxImages below 1 counts as 1.
func SelectKeyframes(keyframes []int, maxImages int) []int {
	m := max(maxImages, 1)
	k := len(keyframes)
	if k <= m {
		return append([]int(nil), keyframes...)
	}
	out := make([]int, 0, m)
	for j := range m {
		// Integer form of floor((j + 0.5) * k / M): floor((2j + 1) * k / 2M).
		out = append(out, keyframes[(2*j+1)*k/(2*m)])
	}
	return out
}

// Identity is the caption identity of SPEC §8.11.5. Every field is known from
// the configuration, so the daemon compares it when it plans the step.
type Identity struct {
	// Vision is provider.VisionIdentity: the profile, the normalized base_url
	// and the vision model.
	Vision string `json:"vision"`
	// PromptSHA256 is the SHA-256 of the prompt, in lowercase hex.
	PromptSHA256    string  `json:"prompt_sha256"`
	ImageHeight     int     `json:"image_height"`
	MaxImages       int     `json:"max_images"`
	MaxKeyframeGapS float64 `json:"max_keyframe_gap_s"`
}

// NewIdentity builds the caption identity from the vision profile and the
// caption and shot settings.
func NewIdentity(p provider.Profile, prompt string, imageHeight, maxImages int, maxKeyframeGapS float64) Identity {
	return Identity{
		Vision:          provider.VisionIdentity(p),
		PromptSHA256:    PromptSHA256(prompt),
		ImageHeight:     imageHeight,
		MaxImages:       maxImages,
		MaxKeyframeGapS: maxKeyframeGapS,
	}
}

// PromptSHA256 returns the SHA-256 of the prompt in lowercase hex.
func PromptSHA256(prompt string) string {
	sum := sha256.Sum256([]byte(prompt))
	return hex.EncodeToString(sum[:])
}

// JSON is the canonical encoding of the identity: the fields in a fixed
// order, so equal identities give equal bytes.
func (id Identity) JSON() string {
	raw, err := json.Marshal(id)
	if err != nil {
		// The struct holds only strings and numbers; json.Marshal fails only
		// for a NaN or an infinite float, which config validation rejects.
		return fmt.Sprintf(`{"vision":%q}`, id.Vision)
	}
	return string(raw)
}

// Hash is the SHA-256 of the canonical JSON in lowercase hex. It keys the
// stored answers (SPEC §5.8).
func (id Identity) Hash() string {
	sum := sha256.Sum256([]byte(id.JSON()))
	return hex.EncodeToString(sum[:])
}

// Caption is one parsed answer (SPEC §8.11.3).
type Caption struct {
	Text       string
	Entities   []string
	Attributes map[string]string
	// Structured reports whether the answer held a JSON object with a string
	// member "caption".
	Structured bool
}

// reservedAttributePrefix is the key prefix SPEC §9.10 reserves for core
// semantics. A caption answer never sets it.
const reservedAttributePrefix = "dir2mcp:"

// ParseAnswer reads a vision answer with the rules of SPEC §8.11.3. ok is
// false when the answer gives no chunk: it is empty, or it is structured with
// an empty caption. The rules are deterministic: the same answer always gives
// the same caption.
func ParseAnswer(answer string) (Caption, bool) {
	trimmed := strings.TrimSpace(answer)
	if trimmed == "" {
		return Caption{}, false
	}
	if c, structured := parseStructured(trimmed); structured {
		return c, c.Text != ""
	}
	return Caption{Text: trimmed}, true
}

// parseStructured applies rule 2 of SPEC §8.11.3. It reports false when the
// answer is not a JSON object with a string member "caption".
func parseStructured(answer string) (Caption, bool) {
	members, ok := decodeObject(answer)
	if !ok {
		first, last := strings.Index(answer, "{"), strings.LastIndex(answer, "}")
		if first < 0 || last <= first {
			return Caption{}, false
		}
		if members, ok = decodeObject(answer[first : last+1]); !ok {
			return Caption{}, false
		}
	}
	var text string
	if raw, found := members["caption"]; !found || json.Unmarshal(raw, &text) != nil || !isJSONString(raw) {
		return Caption{}, false
	}
	c := Caption{Text: strings.TrimSpace(text), Structured: true}
	keys := make([]string, 0, len(members))
	for key := range members {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		addMember(&c, key, members[key])
	}
	return c, true
}

// addMember adds one member other than "caption" to the caption: "entities"
// as the span's entities, a scalar as an attribute, and nothing for any other
// value.
func addMember(c *Caption, key string, raw json.RawMessage) {
	switch {
	case key == "caption":
		return
	case key == "entities":
		c.Entities = parseEntities(raw)
		return
	case strings.HasPrefix(key, reservedAttributePrefix):
		return
	}
	value, ok := scalarValue(raw)
	if !ok || value == "" {
		return
	}
	if c.Attributes == nil {
		c.Attributes = map[string]string{}
	}
	c.Attributes[key] = value
}

// parseEntities reads an "entities" member: an array of strings gives the
// trimmed values, with empty values removed and the first of each repeated
// value kept. Any other value gives no entities.
func parseEntities(raw json.RawMessage) []string {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil || !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) {
		return nil
	}
	values := make([]string, 0, len(items))
	for _, item := range items {
		var v string
		if !isJSONString(item) || json.Unmarshal(item, &v) != nil {
			// An array that is not of strings gives nothing.
			return nil
		}
		values = append(values, v)
	}
	return normalizeEntities(values)
}

// normalizeEntities trims each value, drops empty values and keeps the first
// of each repeated value, in answer order.
func normalizeEntities(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// scalarValue renders a string, number or boolean member as an attribute
// value: a string trimmed, a number as it is written in the answer (so 3 and
// 3.0 stay different), a boolean as true or false. Any other value reports
// false.
func scalarValue(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", false
	}
	switch trimmed[0] {
	case '"':
		var s string
		if json.Unmarshal(trimmed, &s) != nil {
			return "", false
		}
		return strings.TrimSpace(s), true
	case 't', 'f':
		var b bool
		if json.Unmarshal(trimmed, &b) != nil {
			return "", false
		}
		return fmt.Sprint(b), true
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		var n json.Number
		if json.Unmarshal(trimmed, &n) != nil {
			return "", false
		}
		return string(trimmed), true
	default:
		return "", false
	}
}

// isJSONString reports whether raw encodes a JSON string.
func isJSONString(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '"'
}

// decodeObject decodes text as exactly one JSON object and returns its
// members as raw values, so numbers keep the form the answer wrote. A JSON
// object with a repeated key keeps the last value, as encoding/json does.
func decodeObject(text string) (map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var members map[string]json.RawMessage
	if err := dec.Decode(&members); err != nil || members == nil {
		return nil, false
	}
	// Any content after the object means the text is not one object.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return members, true
}
