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
	"time"

	"github.com/dirstral/dir2mcp/internal/onscreen"
	"github.com/dirstral/dir2mcp/internal/shots"
)

// Spec 0.106.0 (SPEC §8.12.3 to §8.12.5): the pure rules of shot on-screen
// text. The sample times, the request hash, the parse rules and the rules
// that turn lines into shot text are deterministic, so the same response and
// configuration always give the same chunks.

func TestOnscreen0106_SampleTimesUseTheKeyframeFormula(t *testing.T) {
	list := []shots.Shot{{Index: 0, StartMS: 0, EndMS: 4000}, {Index: 1, StartMS: 4000, EndMS: 10000}, {Index: 2, StartMS: 10000, EndMS: 10001}}
	// G = 2000: [0,4000) has k=2 at 1000 and 3000; [4000,10000) has k=3 at
	// 5000, 7000 and 9000; the 1 ms shot has one frame clamped to 10000.
	got := onscreen.SampleTimes(list, 2.0)
	want := []int{1000, 3000, 5000, 7000, 9000, 10000}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SampleTimes(2.0) = %v, want %v", got, want)
	}
	// G = round(interval_s * 1000): 1.2345 s is 1235 ms; [0,4000) has
	// k = ceil(4000/1235) = 4 frames at 500, 1500, 2500 and 3500.
	if got := onscreen.SampleTimes(list[:1], 1.2345); !reflect.DeepEqual(got, []int{500, 1500, 2500, 3500}) {
		t.Fatalf("SampleTimes(1.2345) = %v", got)
	}
	if got := onscreen.IntervalMS(1.2345); got != 1235 {
		t.Fatalf("IntervalMS(1.2345) = %d, want 1235", got)
	}
}

func TestOnscreen0106_RequestHash(t *testing.T) {
	sum := sha256.Sum256([]byte(`{"image_height":720,"times_ms":[1000,3000,5000]}`))
	want := hex.EncodeToString(sum[:])
	if got := onscreen.RequestHash(720, []int{1000, 3000, 5000}); got != want {
		t.Fatalf("RequestHash = %s, want %s", got, want)
	}
	empty := sha256.Sum256([]byte(`{"image_height":64,"times_ms":[]}`))
	if got := onscreen.RequestHash(64, nil); got != hex.EncodeToString(empty[:]) {
		t.Fatalf("RequestHash with no times = %s", got)
	}
	if onscreen.RequestHash(720, []int{1000}) == onscreen.RequestHash(480, []int{1000}) {
		t.Fatal("a change of image_height must change the request hash")
	}
}

// body builds a response body with engine e and frames.
func body(t *testing.T, frames ...string) []byte {
	t.Helper()
	return []byte(`{"engine": {"name": "paddle", "version": "3.0"}, "frames": [` + strings.Join(frames, ",") + `]}`)
}

func TestOnscreen0106_ParseDropsBadFramesAndLines(t *testing.T) {
	times := []int{1000, 3000, 5000}
	b := body(t,
		// A time that the request does not hold is dropped.
		`{"t_ms": 2000, "lines": [{"text": "UNASKED", "box": [0.1,0.1,0.2,0.2], "score": 0.9}]}`,
		// The first of two frames with the same t_ms applies.
		`{"t_ms": 3000, "lines": [{"text": "  First   frame\tline ", "box": [0.1,0.8,0.9,0.9], "score": 0.9, "role": "  lower_third "}]}`,
		`{"t_ms": 3000, "lines": [{"text": "SECOND COPY", "box": [0.1,0.1,0.2,0.2], "score": 0.9}]}`,
		// lines that is not an array drops the frame.
		`{"t_ms": 5000, "lines": "none"}`,
		// t_ms 1000.0 is the integer 1000. Each bad line is dropped.
		`{"t_ms": 1000.0, "lines": [
			{"text": "A", "box": [0.1,0.1,0.2,0.2], "score": 0.9},
			{"text": "low score", "box": [0.1,0.1,0.2,0.2], "score": 0.59},
			{"text": "score text", "box": [0.1,0.1,0.2,0.2], "score": "0.9"},
			{"text": "score high", "box": [0.1,0.1,0.2,0.2], "score": 1.5},
			{"text": "no score", "box": [0.1,0.1,0.2,0.2]},
			{"text": "x1 not less", "box": [0.2,0.1,0.2,0.2], "score": 0.9},
			{"text": "y1 not less", "box": [0.1,0.3,0.2,0.2], "score": 0.9},
			{"text": "outside", "box": [0.1,0.1,1.2,0.2], "score": 0.9},
			{"text": "three numbers", "box": [0.1,0.1,0.2], "score": 0.9},
			{"text": "string box", "box": [0.1,"0.1",0.2,0.2], "score": 0.9},
			{"text": 42, "box": [0.1,0.1,0.2,0.2], "score": 0.9},
			"not an object",
			{"text": "Ок", "box": [0.0,0.0,1.0,1.0], "score": 0.6, "role": 7, "extra": true}
		]}`)
	engine, frames, err := onscreen.Parse(b, times, 0.6)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if engine != (onscreen.Engine{Name: "paddle", Version: "3.0"}) {
		t.Fatalf("engine = %+v", engine)
	}
	want := []onscreen.Frame{
		// Two code points is long enough; a role that is not a string is no
		// role; a score equal to min_score is kept; a member that is not
		// known is ignored.
		{TMS: 1000, Lines: []onscreen.Line{{Text: "Ок", Box: onscreen.Box{X1: 0, Y1: 0, X2: 1, Y2: 1}}}},
		{TMS: 3000, Lines: []onscreen.Line{{Text: "First frame line", Box: onscreen.Box{X1: 0.1, Y1: 0.8, X2: 0.9, Y2: 0.9}, Role: "lower_third"}}},
	}
	if !reflect.DeepEqual(frames, want) {
		t.Fatalf("frames = %+v,\nwant %+v", frames, want)
	}
}

func TestOnscreen0106_BodiesThatDoNotDecode(t *testing.T) {
	for name, raw := range map[string]string{
		"not json":          `not json`,
		"an array":          `[]`,
		"null":              `null`,
		"no engine":         `{"frames": []}`,
		"empty name":        `{"engine": {"name": "", "version": "1"}, "frames": []}`,
		"number version":    `{"engine": {"name": "p", "version": 1}, "frames": []}`,
		"no frames":         `{"engine": {"name": "p", "version": "1"}}`,
		"frames not array":  `{"engine": {"name": "p", "version": "1"}, "frames": {}}`,
		"frames null":       `{"engine": {"name": "p", "version": "1"}, "frames": null}`,
		"engine not object": `{"engine": "p", "frames": []}`,
	} {
		if _, _, err := onscreen.Parse([]byte(raw), []int{1000}, 0.6); err == nil {
			t.Fatalf("%s: Parse accepted a body that does not decode", name)
		}
	}
	if _, frames, err := onscreen.Parse([]byte(`{"engine": {"name": "p", "version": "1"}, "frames": []}`), []int{1000}, 0.6); err != nil || len(frames) != 0 {
		t.Fatalf("an empty frames array is a valid body with no text: frames=%v err=%v", frames, err)
	}
}

func TestOnscreen0106_IoU(t *testing.T) {
	a := onscreen.Box{X1: 0, Y1: 0, X2: 0.2, Y2: 0.1}
	if got := onscreen.IoU(a, a); got != 1 {
		t.Fatalf("IoU of a box with itself = %v, want 1", got)
	}
	// Half overlap in x: I = 0.1*0.1 = 0.01, union = 0.02+0.02-0.01 = 0.03.
	b := onscreen.Box{X1: 0.1, Y1: 0, X2: 0.3, Y2: 0.1}
	if got := onscreen.IoU(a, b); got < 0.3333 || got > 0.3334 {
		t.Fatalf("IoU = %v, want 1/3", got)
	}
	if got := onscreen.IoU(a, onscreen.Box{X1: 0.5, Y1: 0.5, X2: 0.6, Y2: 0.6}); got != 0 {
		t.Fatalf("IoU of disjoint boxes = %v, want 0", got)
	}
}

// frame builds a kept frame at tms with lines of text at boxes.
func frame(tms int, lines ...onscreen.Line) onscreen.Frame {
	return onscreen.Frame{TMS: tms, Lines: lines}
}

var (
	logoBox  = onscreen.Box{X1: 0.85, Y1: 0.02, X2: 0.98, Y2: 0.08}
	lowerBox = onscreen.Box{X1: 0.1, Y1: 0.8, X2: 0.7, Y2: 0.88}
	topBox   = onscreen.Box{X1: 0.1, Y1: 0.1, X2: 0.4, Y2: 0.15}
)

func TestOnscreen0106_PersistentText(t *testing.T) {
	logo := onscreen.Line{Text: "NEWS 24", Box: logoBox}
	frames := []onscreen.Frame{
		frame(1000, logo), frame(3000, logo), frame(5000, logo, onscreen.Line{Text: "Jane Roe", Box: lowerBox}), frame(7000),
	}
	// N = 4 and share = 0.75: a count of 3 reaches 3.0 exactly.
	if got := onscreen.PersistentTexts(frames, 4, 0.75); !got["NEWS 24"] || got["Jane Roe"] {
		t.Fatalf("PersistentTexts(share 0.75) = %v, want only NEWS 24", got)
	}
	// share 0.76 needs 3.04, so 3 frames do not reach it: no rounding.
	if got := onscreen.PersistentTexts(frames, 4, 0.76); got["NEWS 24"] {
		t.Fatal("a count of 3 of 4 frames must not reach share 0.76")
	}
	// Fewer than 3 sample times: nothing is persistent.
	if got := onscreen.PersistentTexts(frames[:2], 2, 0.5); len(got) != 0 {
		t.Fatalf("N=2 gave persistent texts %v", got)
	}
	// The same text at another place does not support a candidate: the
	// support counts frames whose box has an IoU greater than 0.5.
	moved := []onscreen.Frame{
		frame(1000, logo), frame(3000, onscreen.Line{Text: "NEWS 24", Box: lowerBox}),
		frame(5000, onscreen.Line{Text: "NEWS 24", Box: topBox}), frame(7000),
	}
	if got := onscreen.PersistentTexts(moved, 4, 0.5); got["NEWS 24"] {
		t.Fatal("a text at three places has a count of 1, not 3")
	}
	// Two lines of the text in one frame count that frame once.
	twice := []onscreen.Frame{frame(1000, logo, logo), frame(3000), frame(5000), frame(7000)}
	if got := onscreen.PersistentTexts(twice, 4, 0.5); got["NEWS 24"] {
		t.Fatal("two lines in one frame must count as one frame")
	}
}

// assertShotZeroChunk checks the first shot chunk of
// TestOnscreen0106_ChunksGroupByTextInReadingOrder. "Jane Roe" keeps its
// first box (y1 0.8) and the first role of its lines; case counts, so
// "jane roe" is its own group; the order is by y1, then x1, then text.
func assertShotZeroChunk(t *testing.T, c onscreen.Chunk) {
	t.Helper()
	if got, want := c.Text(), "BREAKING\nJane Roe\njane roe"; got != want {
		t.Fatalf("shot 0 text = %q, want %q", got, want)
	}
	if c.StartMS != 0 || c.EndMS != 4000 || c.Groups[1].Role != "lower_third" {
		t.Fatalf("shot 0 chunk = %+v", c)
	}
	if _, ok := c.Role(); ok {
		t.Fatal("shot 0 has mixed roles: its chunk must have no role")
	}
}

func TestOnscreen0106_ChunksGroupByTextInReadingOrder(t *testing.T) {
	list := []shots.Shot{{Index: 0, StartMS: 0, EndMS: 4000}, {Index: 1, StartMS: 4000, EndMS: 10000}}
	logo := onscreen.Line{Text: "NEWS 24", Box: logoBox, Role: "logo"}
	frames := []onscreen.Frame{
		frame(1000, logo,
			onscreen.Line{Text: "Jane Roe", Box: lowerBox},
			onscreen.Line{Text: "BREAKING", Box: topBox, Role: "ticker"}),
		frame(3000, logo,
			onscreen.Line{Text: "Jane Roe", Box: onscreen.Box{X1: 0.1, Y1: 0.05, X2: 0.2, Y2: 0.07}, Role: "lower_third"},
			onscreen.Line{Text: "jane roe", Box: lowerBox, Role: "lower_third"}),
		frame(5000, logo, onscreen.Line{Text: "Score 2-1", Box: topBox, Role: "score"}),
		frame(7000, logo),
		frame(9000, onscreen.Line{Text: "Score 2-1", Box: topBox, Role: "score"}),
	}
	chunks := onscreen.BuildChunks(frames, list, 5, 0.5)
	if len(chunks) != 3 {
		t.Fatalf("chunks = %+v, want two shot chunks and the persistent chunk", chunks)
	}
	assertShotZeroChunk(t, chunks[0])
	// Shot 1: one group with one role gives the role attribute.
	if chunks[1].Text() != "Score 2-1" || chunks[1].StartMS != 4000 || chunks[1].EndMS != 10000 {
		t.Fatalf("shot 1 chunk = %+v", chunks[1])
	}
	if role, ok := chunks[1].Role(); !ok || role != "score" {
		t.Fatalf("shot 1 role = %q %v, want score", role, ok)
	}
	// The persistent chunk is last and spans [0, D).
	p := chunks[2]
	if !p.Persistent || p.Text() != "NEWS 24" || p.StartMS != 0 || p.EndMS != 10000 {
		t.Fatalf("persistent chunk = %+v", p)
	}
	if role, ok := p.Role(); !ok || role != "logo" {
		t.Fatalf("persistent role = %q %v, want logo", role, ok)
	}
}

func TestOnscreen0106_RoleNeedsEveryGroup(t *testing.T) {
	c := onscreen.Chunk{Groups: []onscreen.Group{{Text: "a1", Role: "ticker"}, {Text: "b2"}}}
	if _, ok := c.Role(); ok {
		t.Fatal("a chunk with a group without a role must have no role")
	}
	c.Groups[1].Role = "ticker"
	if role, ok := c.Role(); !ok || role != "ticker" {
		t.Fatalf("role = %q %v, want ticker", role, ok)
	}
}

func TestOnscreen0106_ShotWithNoTextHasNoChunk(t *testing.T) {
	list := []shots.Shot{{Index: 0, StartMS: 0, EndMS: 4000}, {Index: 1, StartMS: 4000, EndMS: 10000}}
	frames := []onscreen.Frame{frame(1000), frame(5000, onscreen.Line{Text: "Hi there", Box: topBox})}
	chunks := onscreen.BuildChunks(frames, list, 2, 0.5)
	if len(chunks) != 1 || chunks[0].StartMS != 4000 {
		t.Fatalf("chunks = %+v, want only shot 1", chunks)
	}
	if got := onscreen.BuildChunks(nil, list, 2, 0.5); len(got) != 0 {
		t.Fatalf("no frames gave chunks %+v", got)
	}
}

func TestOnscreen0106_DropTextsNamesTheFirstFrame(t *testing.T) {
	frames := []onscreen.Frame{
		frame(1000, onscreen.Line{Text: "keep me", Box: topBox}),
		frame(3000, onscreen.Line{Text: "tok secret", Box: topBox}, onscreen.Line{Text: "keep me", Box: topBox}),
		frame(5000, onscreen.Line{Text: "tok secret", Box: lowerBox}),
	}
	kept, dropped := onscreen.DropTexts(frames, func(text string) bool { return strings.HasPrefix(text, "tok") })
	if !reflect.DeepEqual(dropped, map[string]int{"tok secret": 3000}) {
		t.Fatalf("dropped = %v, want the first frame 3000", dropped)
	}
	if len(kept) != 3 || len(kept[1].Lines) != 1 || kept[1].Lines[0].Text != "keep me" || len(kept[2].Lines) != 0 {
		t.Fatalf("kept = %+v", kept)
	}
}

func TestOnscreen0106_EndpointKeepsTheQuery(t *testing.T) {
	for in, want := range map[string]string{
		"http://host:8766":           "http://host:8766/ocr",
		"http://host:8766/":          "http://host:8766/ocr",
		"http://host:8766/api":       "http://host:8766/api/ocr",
		"http://host:8766?token=abc": "http://host:8766/ocr?token=abc",
	} {
		if got := onscreen.Endpoint(in); got != want {
			t.Fatalf("Endpoint(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOnscreen0106_ClientSendsTheRequestAndKeepsTheBody(t *testing.T) {
	const reply = `{"engine": {"name": "paddle", "version": "3.0"}, "frames": [], "extra": 1}`
	var got map[string]any
	var contentType, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, contentType = r.URL.Path, r.Header.Get("Content-Type")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		_, _ = io.WriteString(w, reply)
	}))
	defer srv.Close()
	resp, err := onscreen.NewClient(srv.URL).Read(context.Background(), "/media/news.mp4", []int{1000, 3000}, 480)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if path != "/ocr" || contentType != "application/json" {
		t.Fatalf("path %q content type %q", path, contentType)
	}
	want := map[string]any{"path": "/media/news.mp4", "times_ms": []any{1000.0, 3000.0}, "image_height": 480.0}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("request body = %v, want %v", got, want)
	}
	if string(resp.Body) != reply || resp.Engine != (onscreen.Engine{Name: "paddle", Version: "3.0"}) {
		t.Fatalf("response = %q %+v", resp.Body, resp.Engine)
	}
}

func TestOnscreen0106_ClientFailures(t *testing.T) {
	const secretPath = "/srv/private/path.mp4"
	for name, handler := range map[string]http.HandlerFunc{
		"status 500": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error": "decode failed for `+secretPath+`"}`)
		},
		"does not decode": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"engine": {"name": "p"}, "frames": [], "path": "`+secretPath+`"}`)
		},
		"over the bound": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"engine": {"name": "p", "version": "1"}, "frames": [], "pad": "`)
			_, _ = w.Write([]byte(strings.Repeat("x", onscreen.MaxResponseBytes)))
			_, _ = io.WriteString(w, `"}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(handler)
			defer srv.Close()
			_, err := onscreen.NewClient(srv.URL+"?token=abc").Read(context.Background(), "/media/news.mp4", []int{1000}, 720)
			if err == nil {
				t.Fatal("Read accepted a failing response")
			}
			if strings.Contains(err.Error(), secretPath) || strings.Contains(err.Error(), "token=abc") {
				t.Fatalf("the error repeats the body or the URL: %v", err)
			}
		})
	}
}

// TestOnscreen0106_PersistentTextAlternatingPositions covers a text that the
// backend places at three fixed positions in turn over a long video. Each
// position supports one third of the frames, so at share 0.5 the text is not
// persistent. Candidates with the same box are tried once, so this video of
// 30000 frames (about 17 hours at one frame every 2 s) needs three passes,
// not one pass for each of its lines.
func TestOnscreen0106_PersistentTextAlternatingPositions(t *testing.T) {
	boxes := []onscreen.Box{logoBox, lowerBox, topBox}
	const n = 30000
	frames := make([]onscreen.Frame, n)
	for i := range frames {
		frames[i] = frame(1000+2000*i, onscreen.Line{Text: "BREAKING", Box: boxes[i%3]})
	}
	if got := onscreen.PersistentTexts(frames, n, 0.5); got["BREAKING"] {
		t.Fatal("a text at three alternating places has a count of n/3 and must not be persistent at share 0.5")
	}
	// At share 0.3 one position (n/3 frames) reaches 0.3 * n.
	if got := onscreen.PersistentTexts(frames, n, 0.3); !got["BREAKING"] {
		t.Fatal("one of three alternating places supports n/3 frames, which reaches share 0.3")
	}
}

// TestOnscreen0106_ClientRefusesRedirects covers a backend that answers with a
// redirect. The client does not follow it: the request body names a local
// media path, so it never reaches another origin, and a 3xx is a status other
// than 200, so the read fails (SPEC §8.12.8).
func TestOnscreen0106_ClientRefusesRedirects(t *testing.T) {
	var elsewhere int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		elsewhere++
		_, _ = io.WriteString(w, `{"engine": {"name": "p", "version": "1"}, "frames": []}`)
	}))
	defer target.Close()
	for _, code := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/ocr", code)
		}))
		_, err := onscreen.NewClient(srv.URL).Read(context.Background(), "/media/news.mp4", []int{1000}, 720)
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), "status") {
			t.Fatalf("redirect %d: err = %v, want a status failure", code, err)
		}
	}
	if elsewhere != 0 {
		t.Fatalf("the redirect target got %d request(s), want none", elsewhere)
	}
}

// TestOnscreen0106_TransportErrorsHoldNoURL covers a transport error whose
// cause repeats a URL: a malformed Location header. The error names no part
// of it.
func TestOnscreen0106_TransportErrorsHoldNoURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://[::1%zz/ocr?token=example-secret")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()
	_, err := onscreen.NewClient(srv.URL+"?token=abc").Read(context.Background(), "/media/news.mp4", []int{1000}, 720)
	if err == nil {
		t.Fatal("Read accepted a redirect with a malformed Location")
	}
	if msg := err.Error(); strings.Contains(msg, "example-secret") || strings.Contains(msg, "token=abc") {
		t.Fatalf("the error repeats URL text: %v", err)
	}
	// A cancelled context stays a cancellation.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := onscreen.NewClient(srv.URL).Read(ctx, "/media/news.mp4", []int{1000}, 720); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled read: err = %v, want context.Canceled", err)
	}
}

// TestOnscreen0106_HugeExponentsAreRefusedFast: a t_ms with an exponent far
// outside the int range is refused without expanding the number, so a large
// response of such frames parses in linear time. Exact forms still work.
func TestOnscreen0106_HugeExponentsAreRefusedFast(t *testing.T) {
	line := `[{"text": "Jane Roe", "box": [0.1, 0.7, 0.6, 0.8], "score": 0.9}]`
	var b strings.Builder
	b.WriteString(`{"engine": {"name": "p", "version": "1"}, "frames": [`)
	const n = 2000
	for i := 0; i < n; i++ {
		b.WriteString(`{"t_ms": 1e1000000, "lines": []},{"t_ms": 1e-1000000, "lines": []},`)
	}
	b.WriteString(`{"t_ms": 0e-1000000, "lines": ` + line + `},`)
	b.WriteString(`{"t_ms": 10000e-1, "lines": ` + line + `},`)
	b.WriteString(`{"t_ms": 0.2e4, "lines": ` + line + `},`)
	b.WriteString(`{"t_ms": -5e0, "lines": ` + line + `},`)
	b.WriteString(`{"t_ms": 9223372036854775808, "lines": ` + line + `},`)
	b.WriteString(`{"t_ms": 3e-0, "lines": ` + line + `}]}`)
	start := time.Now()
	_, frames, err := onscreen.Parse([]byte(b.String()), []int{0, 3, 1000, 2000}, 0.6)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	// Before the fix, each 1e1000000 cost tens of milliseconds, so this
	// response took more than a minute.
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("Parse took %v, want linear time", d)
	}
	var got []int
	for _, f := range frames {
		got = append(got, f.TMS)
	}
	if !reflect.DeepEqual(got, []int{0, 3, 1000, 2000}) {
		t.Fatalf("kept times = %v, want [0 3 1000 2000]", got)
	}
	// The zero frame must be the 0e-1000000 frame with its line. If the empty
	// 1e-1000000 frames read as zero, the first of them would claim t_ms 0 and
	// the real zero frame would be dropped as a duplicate.
	if len(frames[0].Lines) != 1 || frames[0].Lines[0].Text != "Jane Roe" {
		t.Fatalf("zero frame lines = %+v, want one line \"Jane Roe\"", frames[0].Lines)
	}
}

// TestOnscreen0106_TimeMustBeAnExactInteger covers t_ms values: an integer in
// another form (1000.0, 1e3) is the same time, a value that only rounds to a
// requested time is not, and a time above the 32-bit range is valid.
func TestOnscreen0106_TimeMustBeAnExactInteger(t *testing.T) {
	line := `[{"text": "Jane Roe", "box": [0.1, 0.7, 0.6, 0.8], "score": 0.9}]`
	big := 3000000000
	body := `{"engine": {"name": "p", "version": "1"}, "frames": [` +
		`{"t_ms": 1000.00000000000001, "lines": ` + line + `},` +
		`{"t_ms": 1000.0, "lines": ` + line + `},` +
		`{"t_ms": 2e3, "lines": ` + line + `},` +
		`{"t_ms": 3000000000, "lines": ` + line + `}]}`
	_, frames, err := onscreen.Parse([]byte(body), []int{1000, 2000, big}, 0.6)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	var got []int
	for _, f := range frames {
		got = append(got, f.TMS)
	}
	// 1000.00000000000001 is dropped, so the later 1000.0 frame claims 1000.
	if !reflect.DeepEqual(got, []int{1000, 2000, big}) {
		t.Fatalf("kept times = %v, want [1000 2000 %d]", got, big)
	}
}
