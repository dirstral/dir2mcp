package faces

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/dirstral/dir2mcp/internal/jsonval"
)

// Face is one face of a frame in the normalized form (SPEC §8.14.4). Box is
// [x1, y1, x2, y2] as fractions of the frame width and height, with (0, 0) at
// the top left corner. Landmarks is nil when the backend sent none or sent
// landmarks that break the landmark rule.
//
// The struct is the whole stored form of a face: it has no member for an
// embedding, an identity, a cluster or an inferred attribute (SPEC §8.14).
type Face struct {
	Box       [4]float64   `json:"box"`
	Score     float64      `json:"score"`
	Landmarks [][2]float64 `json:"landmarks,omitempty"`
}

// Frame is one kept frame in the normalized form: a requested time, the size
// of the decoded frame in pixels, and its faces in the order of the response.
type Frame struct {
	TMS    int    `json:"t_ms"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Faces  []Face `json:"faces"`
}

// Response is the normalized form of a response (SPEC §8.14.4): the engine,
// and the frames and faces that are left after the frame rule, the score
// range rule, the box rule and the landmark rule, with only the members
// t_ms, width, height, box, score and landmarks. The frames are in time
// order.
type Response struct {
	Engine Engine  `json:"engine"`
	Frames []Frame `json:"frames"`
}

// JSON renders the normalized form as it is stored in media_faces.response.
func (r Response) JSON() ([]byte, error) {
	if r.Frames == nil {
		r.Frames = []Frame{}
	}
	return json.Marshal(r)
}

// errUndecodable is the cause of a body that does not decode (SPEC §8.14.4).
var errUndecodable = errors.New("faces: response does not decode")

// decodeEnvelope applies the first parse rule of SPEC §8.14.4: the body is a
// JSON object with an engine that has a non-empty string name and a
// non-empty string version, and with a frames array. Anything else is a body
// that does not decode. The error never repeats the body.
func decodeEnvelope(body []byte) (Engine, []json.RawMessage, error) {
	top, ok := jsonval.Object(body)
	if !ok {
		return Engine{}, nil, fmt.Errorf("%w: the body is not a JSON object", errUndecodable)
	}
	engine, ok := jsonval.Object(top["engine"])
	if !ok {
		return Engine{}, nil, fmt.Errorf("%w: no engine object", errUndecodable)
	}
	name, nameOK := jsonval.String(engine["name"])
	version, versionOK := jsonval.String(engine["version"])
	name, version = strings.TrimSpace(name), strings.TrimSpace(version)
	if !nameOK || !versionOK || name == "" || version == "" {
		return Engine{}, nil, fmt.Errorf("%w: the engine has no name and version", errUndecodable)
	}
	frames, ok := jsonval.Array(top["frames"])
	if !ok {
		return Engine{}, nil, fmt.Errorf("%w: no frames array", errUndecodable)
	}
	return Engine{Name: name, Version: version}, frames, nil
}

// Normalize applies the parse rules of SPEC §8.14.4 that make the stored
// form: the envelope rule, the frame rule, the score range rule, the box rule
// and the landmark rule. times are the requested keyframe times. The
// min_score, min_face_px and max_faces_per_frame rules are not applied (see
// Keep). A member that the rules do not name is dropped.
//
// The daemon applies the rules each time that it builds the per-shot values
// from a stored response, not only when the response arrives, so a stored
// form is read back through Normalize too.
func Normalize(body []byte, times []int) (Response, error) {
	engine, rawFrames, err := decodeEnvelope(body)
	if err != nil {
		return Response{}, err
	}
	requested := make(map[int]bool, len(times))
	for _, t := range times {
		requested[t] = true
	}
	seen := make(map[int]bool, len(rawFrames))
	frames := make([]Frame, 0, len(rawFrames))
	for _, raw := range rawFrames {
		frame, ok := parseFrame(raw)
		// A frame whose t_ms the request does not hold is dropped, and of
		// two frames with the same t_ms the first one applies.
		if !ok || !requested[frame.TMS] || seen[frame.TMS] {
			continue
		}
		seen[frame.TMS] = true
		frames = append(frames, frame)
	}
	sort.SliceStable(frames, func(i, j int) bool { return frames[i].TMS < frames[j].TMS })
	return Response{Engine: engine, Frames: frames}, nil
}

// parseFrame reads one frame. ok is false when the frame is not an object,
// its t_ms is not an integer, width or height is not an integer of at least
// 1, or faces is not an array.
func parseFrame(raw json.RawMessage) (Frame, bool) {
	fields, ok := jsonval.Object(raw)
	if !ok {
		return Frame{}, false
	}
	tms, ok := jsonval.Int(fields["t_ms"])
	if !ok {
		return Frame{}, false
	}
	width, wOK := jsonval.Int(fields["width"])
	height, hOK := jsonval.Int(fields["height"])
	if !wOK || !hOK || width < 1 || height < 1 {
		return Frame{}, false
	}
	rawFaces, ok := jsonval.Array(fields["faces"])
	if !ok {
		return Frame{}, false
	}
	frame := Frame{TMS: tms, Width: width, Height: height, Faces: []Face{}}
	for _, rawFace := range rawFaces {
		if face, keep := parseFace(rawFace); keep {
			frame.Faces = append(frame.Faces, face)
		}
	}
	return frame, true
}

// parseFace reads one face and applies the score range rule and the box rule
// of SPEC §8.14.4: the score is a finite number in [0, 1], and the box is
// four finite numbers in [0, 1] with x1 < x2 and y1 < y2. Landmarks that
// break the landmark rule are dropped, and the face stays.
func parseFace(raw json.RawMessage) (Face, bool) {
	fields, ok := jsonval.Object(raw)
	if !ok {
		return Face{}, false
	}
	score, ok := jsonval.Number(fields["score"])
	if !ok || score < 0 || score > 1 {
		return Face{}, false
	}
	box, ok := unitNumbers(fields["box"], 4)
	if !ok || box[0] >= box[2] || box[1] >= box[3] {
		return Face{}, false
	}
	face := Face{Box: [4]float64{box[0], box[1], box[2], box[3]}, Score: score}
	face.Landmarks = parseLandmarks(fields["landmarks"])
	return face, true
}

// parseLandmarks reads the optional landmarks: exactly five arrays of two
// finite numbers in [0, 1]. Any other value gives nil.
func parseLandmarks(raw json.RawMessage) [][2]float64 {
	points, ok := jsonval.Array(raw)
	if !ok || len(points) != 5 {
		return nil
	}
	out := make([][2]float64, 0, 5)
	for _, p := range points {
		xy, ok := unitNumbers(p, 2)
		if !ok {
			return nil
		}
		out = append(out, [2]float64{xy[0], xy[1]})
	}
	return out
}

// unitNumbers reads an array of exactly n finite numbers in [0, 1].
func unitNumbers(raw json.RawMessage, n int) ([]float64, bool) {
	items, ok := jsonval.Array(raw)
	if !ok || len(items) != n {
		return nil, false
	}
	out := make([]float64, n)
	for i, item := range items {
		v, ok := jsonval.Number(item)
		if !ok || v < 0 || v > 1 {
			return nil, false
		}
		out[i] = v
	}
	return out, true
}

// Keep applies the parse rules that the stored form does not apply (SPEC
// §8.14.4): it drops a face with a score below rules.MinScore or with a
// shorter side in pixels, min((x2 - x1) * width, (y2 - y1) * height), below
// rules.MinFacePX, and keeps at most rules.MaxFacesPerFrame faces on a
// frame: the faces with the highest scores, and for equal scores the faces
// that come first in the response. It returns the kept faces of each frame
// by time. A frame whose faces are all dropped maps to an empty list.
func Keep(resp Response, rules Rules) map[int][]Face {
	out := make(map[int][]Face, len(resp.Frames))
	for _, frame := range resp.Frames {
		kept := make([]Face, 0, len(frame.Faces))
		for _, face := range frame.Faces {
			if face.Score < rules.MinScore {
				continue
			}
			w := (face.Box[2] - face.Box[0]) * float64(frame.Width)
			h := (face.Box[3] - face.Box[1]) * float64(frame.Height)
			if math.Min(w, h) < float64(rules.MinFacePX) {
				continue
			}
			kept = append(kept, face)
		}
		if rules.MaxFacesPerFrame >= 0 && len(kept) > rules.MaxFacesPerFrame {
			sort.SliceStable(kept, func(i, j int) bool { return kept[i].Score > kept[j].Score })
			kept = kept[:rules.MaxFacesPerFrame]
		}
		out[frame.TMS] = kept
	}
	return out
}
