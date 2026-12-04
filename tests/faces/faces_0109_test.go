package tests

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/dirstral/dir2mcp/internal/faces"
	"github.com/dirstral/dir2mcp/internal/shots"
)

// Spec 0.109.0 (SPEC §8.14.3 to §8.14.6): the pure rules of face detection.
// The keyframe times, the request hash, the parse rules, the normalized form
// and the per-shot values are deterministic, so the same stored response,
// shots and parse rules always give the same values.

var twoShots = []shots.Shot{{Index: 0, StartMS: 0, EndMS: 4000}, {Index: 1, StartMS: 4000, EndMS: 10000}}

func TestFaces0109_KeyframeTimesAreTheShotKeyframes(t *testing.T) {
	// G = 60 s: one keyframe at the middle of each shot.
	if got := faces.KeyframeTimes(twoShots, faces.GapMS(60)); !reflect.DeepEqual(got, []int{2000, 7000}) {
		t.Fatalf("KeyframeTimes(60 s) = %v, want [2000 7000]", got)
	}
	// G = 2 s: [0,4000) has k=2 at 1000 and 3000; [4000,10000) has k=3.
	if got := faces.KeyframeTimes(twoShots, faces.GapMS(2)); !reflect.DeepEqual(got, []int{1000, 3000, 5000, 7000, 9000}) {
		t.Fatalf("KeyframeTimes(2 s) = %v", got)
	}
	if got := faces.KeyframeTimes(nil, 1000); got == nil || len(got) != 0 {
		t.Fatalf("KeyframeTimes(no shots) = %#v, want an empty list", got)
	}
}

// TestFaces0109_RequestHashTextByteForByte pins the text of SPEC §8.14.6.
func TestFaces0109_RequestHashTextByteForByte(t *testing.T) {
	const want = `{"image_height":720,"shots_ms":[[0,4000],[4000,10000]],"times_ms":[2000,7000]}`
	if got := faces.RequestHashText(720, twoShots, []int{2000, 7000}); got != want {
		t.Fatalf("RequestHashText =\n%s\nwant\n%s", got, want)
	}
	sum := sha256.Sum256([]byte(want))
	if got := faces.RequestHash(720, twoShots, []int{2000, 7000}); got != hex.EncodeToString(sum[:]) {
		t.Fatalf("RequestHash = %s, want the lowercase hex SHA-256 of the text", got)
	}
	const empty = `{"image_height":64,"shots_ms":[],"times_ms":[]}`
	if got := faces.RequestHashText(64, nil, nil); got != empty {
		t.Fatalf("RequestHashText with no shots = %s, want %s", got, empty)
	}
	base := faces.RequestHash(720, twoShots, []int{2000, 7000})
	moved := []shots.Shot{{StartMS: 0, EndMS: 4001}, {StartMS: 4001, EndMS: 10000}}
	for name, other := range map[string]string{
		"image_height":   faces.RequestHash(480, twoShots, []int{2000, 7000}),
		"a keyframe":     faces.RequestHash(720, twoShots, []int{2000, 7001}),
		"a shot moved":   faces.RequestHash(720, moved, []int{2000, 7000}),
		"one more shot":  faces.RequestHash(720, append(append([]shots.Shot{}, twoShots...), shots.Shot{StartMS: 10000, EndMS: 12000}), []int{2000, 7000}),
		"one more frame": faces.RequestHash(720, twoShots, []int{2000, 7000, 9000}),
	} {
		if other == base {
			t.Fatalf("a change of %s must change the request hash", name)
		}
	}
}

// response builds a response body with frames.
func response(frames ...string) []byte {
	return []byte(`{"engine": {"name": "fake-faces", "version": "2.1"}, "frames": [` + strings.Join(frames, ",") + `]}`)
}

const fiveLandmarks = `[[0.15, 0.2], [0.25, 0.2], [0.2, 0.25], [0.16, 0.3], [0.24, 0.3]]`

// TestFaces0109_NormalizedFormHoldsOnlyTheDefinedMembers covers the hard
// privacy line of SPEC §8.14: a member that a backend adds, for example an
// embedding, an identity, a cluster or an inferred age, gender or emotion, is
// never stored.
func TestFaces0109_NormalizedFormHoldsOnlyTheDefinedMembers(t *testing.T) {
	body := []byte(`{"engine": {"name": "fake-faces", "version": "2.1", "model": "detector-x", "identity_db": "people"},
	  "people": [{"id": "p1"}], "clusters": [[0, 1]],
	  "frames": [{"t_ms": 2000, "width": 1280, "height": 720, "scene": "studio", "faces": [
	    {"box": [0.1, 0.1, 0.3, 0.4], "score": 0.9, "landmarks": ` + fiveLandmarks + `,
	     "embedding": [0.12, -0.5, 0.33], "identity": "Jane Roe", "person_id": "p1", "cluster": 3,
	     "age": 31, "gender": "f", "emotion": "happy", "attributes": {"glasses": true}}]}]}`)
	resp, err := faces.Normalize(body, []int{2000, 7000})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	stored, err := resp.JSON()
	if err != nil {
		t.Fatalf("JSON: %v", err)
	}
	const want = `{"engine":{"name":"fake-faces","version":"2.1"},"frames":[{"t_ms":2000,"width":1280,"height":720,` +
		`"faces":[{"box":[0.1,0.1,0.3,0.4],"score":0.9,"landmarks":[[0.15,0.2],[0.25,0.2],[0.2,0.25],[0.16,0.3],[0.24,0.3]]}]}]}`
	if string(stored) != want {
		t.Fatalf("stored form =\n%s\nwant\n%s", stored, want)
	}
	for _, banned := range []string{"embedding", "identity", "person", "cluster", "age", "gender", "emotion", "attributes", "model", "people", "scene", "Jane"} {
		if strings.Contains(string(stored), banned) {
			t.Fatalf("the stored form holds %q: %s", banned, stored)
		}
	}
	// The stored form reads back to the same form: the parse rules run on
	// every rebuild.
	again, err := faces.Normalize(stored, []int{2000, 7000})
	if err != nil || !reflect.DeepEqual(again, resp) {
		t.Fatalf("Normalize(stored) = %+v, %v; want %+v", again, err, resp)
	}
}

// TestFaces0109_FrameRule covers the frame rule of SPEC §8.14.4.
func TestFaces0109_FrameRule(t *testing.T) {
	face := `{"box": [0.1, 0.1, 0.3, 0.4], "score": 0.9}`
	body := response(
		`{"t_ms": 3000, "width": 1280, "height": 720, "faces": [`+face+`]}`, // not requested
		`{"t_ms": 2000.5, "width": 1280, "height": 720, "faces": []}`,       // not an integer
		`{"t_ms": "1000", "width": 1280, "height": 720, "faces": []}`,       // a string
		`{"t_ms": 1000, "width": 0, "height": 720, "faces": [`+face+`]}`,    // width below 1
		`{"t_ms": 1000, "width": 1280, "height": 7.5, "faces": []}`,         // height not an integer
		`{"t_ms": 1000, "width": 1280, "height": 720, "faces": {}}`,         // faces not an array
		`{"t_ms": 1e3, "width": 640, "height": 360, "faces": [`+face+`]}`,   // the first valid 1000
		`{"t_ms": 1000, "width": 1280, "height": 720, "faces": []}`,         // a second 1000
		`{"t_ms": 500, "width": 1280, "height": 720, "faces": []}`,
	)
	resp, err := faces.Normalize(body, []int{500, 1000, 2000})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if resp.Engine != (faces.Engine{Name: "fake-faces", Version: "2.1"}) {
		t.Fatalf("engine = %+v", resp.Engine)
	}
	want := []faces.Frame{
		{TMS: 500, Width: 1280, Height: 720, Faces: []faces.Face{}},
		{TMS: 1000, Width: 640, Height: 360, Faces: []faces.Face{{Box: [4]float64{0.1, 0.1, 0.3, 0.4}, Score: 0.9}}},
	}
	if !reflect.DeepEqual(resp.Frames, want) {
		t.Fatalf("frames = %+v, want %+v", resp.Frames, want)
	}
}

// TestFaces0109_FaceRules covers the score range, box and landmark rules of
// the stored form (SPEC §8.14.4).
func TestFaces0109_FaceRules(t *testing.T) {
	body := response(`{"t_ms": 2000, "width": 1280, "height": 720, "faces": [
	  {"box": [0.1, 0.1, 0.3, 0.4], "score": 1.5},
	  {"box": [0.1, 0.1, 0.3, 0.4], "score": -0.1},
	  {"box": [0.1, 0.1, 0.3, 0.4], "score": "0.9"},
	  {"box": [0.1, 0.1, 0.3, 0.4]},
	  {"box": [0.3, 0.1, 0.3, 0.4], "score": 0.9},
	  {"box": [0.1, 0.4, 0.3, 0.2], "score": 0.9},
	  {"box": [0.1, 0.1, 0.3, 1.2], "score": 0.9},
	  {"box": [0.1, 0.1, 0.3], "score": 0.9},
	  {"box": [0.1, 0.1, 0.3, "0.4"], "score": 0.9},
	  {"box": [0.0, 0.0, 1.0, 1.0], "score": 0, "landmarks": [[0.1, 0.2]]},
	  {"box": [0.2, 0.2, 0.4, 0.5], "score": 1, "landmarks": [[0.1, 0.2], [0.1, 0.2], [0.1, 0.2], [0.1, 0.2], [0.1, 1.2]]},
	  {"box": [0.5, 0.5, 0.6, 0.7], "score": 0.7, "landmarks": ` + fiveLandmarks + `}
	]}`)
	resp, err := faces.Normalize(body, []int{2000})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	want := []faces.Face{
		{Box: [4]float64{0, 0, 1, 1}, Score: 0},
		{Box: [4]float64{0.2, 0.2, 0.4, 0.5}, Score: 1},
		{Box: [4]float64{0.5, 0.5, 0.6, 0.7}, Score: 0.7,
			Landmarks: [][2]float64{{0.15, 0.2}, {0.25, 0.2}, {0.2, 0.25}, {0.16, 0.3}, {0.24, 0.3}}},
	}
	if len(resp.Frames) != 1 || !reflect.DeepEqual(resp.Frames[0].Faces, want) {
		t.Fatalf("faces = %+v, want %+v", resp.Frames, want)
	}
}

func TestFaces0109_UndecodableBodies(t *testing.T) {
	for name, body := range map[string]string{
		"not json":        `not json`,
		"an array":        `[]`,
		"no engine":       `{"frames": []}`,
		"engine a string": `{"engine": "x", "frames": []}`,
		"no version":      `{"engine": {"name": "x"}, "frames": []}`,
		"empty name":      `{"engine": {"name": " ", "version": "1"}, "frames": []}`,
		"no frames":       `{"engine": {"name": "x", "version": "1"}}`,
		"frames object":   `{"engine": {"name": "x", "version": "1"}, "frames": {}}`,
	} {
		if _, err := faces.Normalize([]byte(body), []int{1000}); err == nil {
			t.Fatalf("%s: Normalize accepted %s", name, body)
		}
	}
}

// TestFaces0109_KeepRules covers min_score, min_face_px and
// max_faces_per_frame (SPEC §8.14.4), which the stored form does not apply.
func TestFaces0109_KeepRules(t *testing.T) {
	resp, err := faces.Normalize(response(`{"t_ms": 2000, "width": 1280, "height": 720, "faces": [
	  {"box": [0.10, 0.1, 0.20, 0.3], "score": 0.59},
	  {"box": [0.30, 0.1, 0.31, 0.3], "score": 0.99},
	  {"box": [0.40, 0.1, 0.60, 0.13], "score": 0.99},
	  {"box": [0.00, 0.0, 0.10, 0.2], "score": 0.70},
	  {"box": [0.20, 0.2, 0.30, 0.4], "score": 0.90},
	  {"box": [0.50, 0.5, 0.60, 0.7], "score": 0.90},
	  {"box": [0.70, 0.7, 0.80, 0.9], "score": 0.80}
	]}`, `{"t_ms": 7000, "width": 1280, "height": 720, "faces": [{"box": [0.1, 0.1, 0.2, 0.3], "score": 0.3}]}`), []int{2000, 7000})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if n := len(resp.Frames[0].Faces); n != 7 {
		t.Fatalf("the stored form keeps every face in range, got %d", n)
	}
	kept := faces.Keep(resp, faces.Rules{MinScore: 0.6, MinFacePX: 24, MaxFacesPerFrame: 2})
	// 0.59 is below min_score; the 0.01-wide box is 12.8 px wide and the
	// 0.03-high box is 21.6 px high, both below 24 px. Of the four left, the
	// two highest scores stay: the two 0.9 faces, in response order.
	want := []faces.Face{
		{Box: [4]float64{0.2, 0.2, 0.3, 0.4}, Score: 0.9},
		{Box: [4]float64{0.5, 0.5, 0.6, 0.7}, Score: 0.9},
	}
	if !reflect.DeepEqual(kept[2000], want) {
		t.Fatalf("kept at 2000 = %+v, want %+v", kept[2000], want)
	}
	if got, ok := kept[7000]; !ok || len(got) != 0 {
		t.Fatalf("kept at 7000 = %+v (present %v), want an empty list", got, ok)
	}
	// A shorter side exactly at min_face_px stays: 0.1 * 240 = 24 px.
	edge, _ := faces.Normalize(response(`{"t_ms": 2000, "width": 640, "height": 240, "faces": [{"box": [0.1, 0.1, 0.5, 0.2], "score": 0.6}]}`), []int{2000})
	if got := faces.Keep(edge, faces.Rules{MinScore: 0.6, MinFacePX: 24, MaxFacesPerFrame: 32}); len(got[2000]) != 1 {
		t.Fatalf("a face at min_score and min_face_px must stay: %+v", got)
	}
}

// TestFaces0109_RoundingHalfAwayFromZero covers the rounding of SPEC §8.14.5:
// four decimal places, a half rounded away from zero, on the exact value of
// the double.
func TestFaces0109_RoundingHalfAwayFromZero(t *testing.T) {
	for _, tc := range []struct{ in, want float64 }{
		{0.03125, 0.0313},   // 1/32 is exactly at a half: away from zero
		{-0.03125, -0.0313}, // away from zero on the negative side too
		{0.00025, 0.0003},   // the double is above the half
		{0.00035, 0.0003},   // the double is below the half: 3.4999...e-4
		{2.0 / 3, 0.6667},
		{0.5, 0.5},
		{0, 0},
		{1, 1},
		{0.99995, 1}, // the double is above the half
	} {
		if got := faces.Round4(tc.in); got != tc.want {
			t.Fatalf("Round4(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// TestFaces0109_PerShotValues covers SPEC §8.14.5 with shares that are
// exactly at a half: one face frame of 32 keyframes, and a box of area 1/32.
func TestFaces0109_PerShotValues(t *testing.T) {
	list := []shots.Shot{{Index: 0, StartMS: 0, EndMS: 32000}, {Index: 1, StartMS: 32000, EndMS: 34000}, {Index: 2, StartMS: 34000, EndMS: 37000}}
	gap := 1000
	times := faces.KeyframeTimes(list, gap)
	if len(times) != 32+2+3 {
		t.Fatalf("keyframes = %d, want 37", len(times))
	}
	body := response(
		// Shot 0: one keyframe of 32 with two faces; the larger box is
		// 0.25 * 0.125 = 1/32 of the frame.
		`{"t_ms": 500, "width": 1280, "height": 720, "faces": [
		  {"box": [0.0, 0.0, 0.25, 0.125], "score": 0.9}, {"box": [0.5, 0.5, 0.6, 0.7], "score": 0.8}]}`,
		// Shot 1: both keyframes have a face; one has three.
		`{"t_ms": 32500, "width": 1280, "height": 720, "faces": [{"box": [0.1, 0.1, 0.2, 0.3], "score": 0.9}]}`,
		`{"t_ms": 33500, "width": 1280, "height": 720, "faces": [
		  {"box": [0.1, 0.1, 0.2, 0.3], "score": 0.9}, {"box": [0.3, 0.1, 0.4, 0.3], "score": 0.9},
		  {"box": [0.5, 0.1, 0.6, 0.3], "score": 0.9}]}`,
		// Shot 2: a face below min_score only; keyframe 35500 is absent.
		`{"t_ms": 34500, "width": 1280, "height": 720, "faces": [{"box": [0.1, 0.1, 0.9, 0.9], "score": 0.1}]}`,
	)
	resp, err := faces.Normalize(body, times)
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	got := faces.Values(list, gap, faces.Keep(resp, faces.Rules{MinScore: 0.6, MinFacePX: 24, MaxFacesPerFrame: 32}))
	want := []faces.ShotValues{
		{StartMS: 0, EndMS: 32000, Frames: 32, FaceFrames: 1, FaceCount: 2, FaceFrameShare: 0.0313, LargestFaceShare: 0.0313},
		{StartMS: 32000, EndMS: 34000, Frames: 2, FaceFrames: 2, FaceCount: 3, FaceFrameShare: 1, LargestFaceShare: 0.02},
		{StartMS: 34000, EndMS: 37000, Frames: 3, FaceFrames: 0, FaceCount: 0, FaceFrameShare: 0, LargestFaceShare: 0},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("values =\n%+v\nwant\n%+v", got, want)
	}
	// face_count is at most max_faces_per_frame.
	capped := faces.Values(list, gap, faces.Keep(resp, faces.Rules{MinScore: 0.6, MinFacePX: 24, MaxFacesPerFrame: 1}))
	if capped[1].FaceCount != 1 || capped[0].LargestFaceShare != 0.0313 {
		t.Fatalf("capped values = %+v", capped)
	}
}

func TestFaces0109_RulesJSON(t *testing.T) {
	got := faces.Rules{MinScore: 0.6, MinFacePX: 24, MaxFacesPerFrame: 32}.JSON()
	if got != `{"min_score":0.6,"min_face_px":24,"max_faces_per_frame":32}` {
		t.Fatalf("rules_json = %s", got)
	}
}

// fakeServer answers POST /faces with body and records the request.
func fakeServer(t *testing.T, status int, body string, got *map[string]any, path *string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if got != nil {
			_ = json.Unmarshal(raw, got)
		}
		if path != nil {
			*path = r.URL.RequestURI()
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestFaces0109_ClientRequest(t *testing.T) {
	var req map[string]any
	var path string
	srv := fakeServer(t, http.StatusOK, string(response(`{"t_ms": 2000, "width": 1280, "height": 720, "faces": []}`)), &req, &path)
	resp, err := faces.NewClient(srv.URL+"?token=abc").Detect(context.Background(), "/media/news.mp4", []int{2000, 7000}, 720)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if path != "/faces?token=abc" {
		t.Fatalf("request URI = %q, want /faces with the base_url query", path)
	}
	want := map[string]any{"path": "/media/news.mp4", "times_ms": []any{2000.0, 7000.0}, "image_height": 720.0}
	if !reflect.DeepEqual(req, want) {
		t.Fatalf("request body = %v, want %v", req, want)
	}
	if len(resp.Frames) != 1 || resp.Engine.Name != "fake-faces" {
		t.Fatalf("response = %+v", resp)
	}
}

// TestFaces0109_ClientFailures covers the failures of SPEC §8.14.7 that the
// client sees. No error repeats the response body.
func TestFaces0109_ClientFailures(t *testing.T) {
	ctx := context.Background()
	srv := fakeServer(t, http.StatusInternalServerError, `{"error": "cannot open /secret/local/path.mp4"}`, nil, nil)
	_, err := faces.NewClient(srv.URL).Detect(ctx, "/media/news.mp4", []int{2000}, 720)
	if err == nil || !strings.Contains(err.Error(), "status 500") || strings.Contains(err.Error(), "/secret/") {
		t.Fatalf("status failure: err = %v", err)
	}
	srv = fakeServer(t, http.StatusOK, `{"engine": {"name": "x"}, "frames": [], "note": "/secret/local"}`, nil, nil)
	if _, err := faces.NewClient(srv.URL).Detect(ctx, "/media/news.mp4", []int{2000}, 720); err == nil || strings.Contains(err.Error(), "/secret/") {
		t.Fatalf("undecodable body: err = %v", err)
	}
	huge := `{"engine": {"name": "x", "version": "1"}, "frames": [], "pad": "` + strings.Repeat("a", faces.MaxResponseBytes) + `"}`
	srv = fakeServer(t, http.StatusOK, huge, nil, nil)
	if _, err := faces.NewClient(srv.URL).Detect(ctx, "/media/news.mp4", []int{2000}, 720); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("over the size bound: err = %v", err)
	}
}

// TestFaces0109_ClientRefusesRedirects covers the privacy rule of SPEC
// §8.14.8: the request never moves to the host of a Location header, and a
// 3xx is a failure.
func TestFaces0109_ClientRefusesRedirects(t *testing.T) {
	var elsewhere int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		elsewhere++
		_, _ = w.Write(response())
	}))
	defer target.Close()
	for _, code := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/faces", code)
		}))
		_, err := faces.NewClient(srv.URL).Detect(context.Background(), "/media/news.mp4", []int{1000}, 720)
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), "status") {
			t.Fatalf("redirect %d: err = %v, want a status failure", code, err)
		}
	}
	if elsewhere != 0 {
		t.Fatalf("the redirect target got %d request(s), want none", elsewhere)
	}
}

// TestFaces0109_TransportErrorsHoldNoURL: a transport error names no part of
// the base_url or of a Location header.
func TestFaces0109_TransportErrorsHoldNoURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://[::1%zz/faces?token=example-secret")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()
	_, err := faces.NewClient(srv.URL+"?token=abc").Detect(context.Background(), "/media/news.mp4", []int{1000}, 720)
	if err == nil {
		t.Fatal("Detect accepted a redirect with a malformed Location")
	}
	if msg := err.Error(); strings.Contains(msg, "example-secret") || strings.Contains(msg, "token=abc") {
		t.Fatalf("the error repeats URL text: %v", err)
	}
	// A refused connection names no query of the base_url.
	closed := httptest.NewServer(http.NotFoundHandler())
	base := closed.URL + "/root?token=abc"
	closed.Close()
	_, err = faces.NewClient(base).Detect(context.Background(), "/media/news.mp4", []int{1000}, 720)
	if err == nil || strings.Contains(err.Error(), "token=abc") || strings.Contains(err.Error(), "/root") {
		t.Fatalf("connection refused: err = %v, want a failure with no URL text", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := faces.NewClient(srv.URL).Detect(ctx, "/media/news.mp4", []int{1000}, 720); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled detect: err = %v, want context.Canceled", err)
	}
}
