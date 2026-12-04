package tests

import (
	"context"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dirstral/dir2mcp/internal/config"
	"github.com/dirstral/dir2mcp/internal/onscreen"
	"github.com/dirstral/dir2mcp/internal/shots"
)

// SPEC §8.13.3 (spec 0.108.0): the synopsis input holds the on-screen text of
// each shot, not the persistent chunk. Shot chunks have the span of their
// shot; the persistent chunk is last and has the span [0, D), where D is the
// end of the last shot (§8.10.4, §8.12.6). The video is 10 s, so with one cut
// at 4000 ms the shots are [0,4000) and [4000,10000), and with no cut the one
// shot is [0,10000). The sample times are 1000, 3000, 5000, 7000 and 9000.

// synopsisOnscreenInput runs one scan of a video with a sidecar transcript,
// shot detection, on-screen text from lines and the synopsis step. It returns
// the one synopsis request.
func synopsisOnscreenInput(t *testing.T, cuts []int, lines func(tms int) []ocrLine) string {
	t.Helper()
	r := newOnscreenRig(t)
	r.det.cuts = cuts
	r.ocr.set(0, lines)
	writeFile(t, filepath.Join(r.root, "news.en.vtt"),
		"WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nGood evening.\n")
	gen := &fakeChat{}
	svc := r.service(t, func(c *config.Config) { c.SynopsisEnabled = true })
	svc.SetSynopsisGenerator(gen, synopsisProfile)
	r.run(t, svc)
	if _, ok := r.rep(t); !ok {
		t.Fatal("no onscreen_text representation: the rig did not run")
	}
	if gen.count() != 1 {
		t.Fatalf("chat calls = %d, want 1\n%s", gen.count(), r.logs.String())
	}
	return gen.prompt(0)
}

// onlyShotText is a lower third in the frames 1000 and 3000: 2 of 5 frames,
// below 0.5 * 5, so it is shot text.
func onlyShotText(tms int) []ocrLine {
	if tms <= 3000 {
		return []ocrLine{{Text: "Jane Roe", Box: ocrLowerBox, Score: 0.9, Role: "lower_third"}}
	}
	return nil
}

// onlyWatermark is a logo at one place in every frame: persistent.
func onlyWatermark(int) []ocrLine {
	return []ocrLine{{Text: "NEWS 24", Box: ocrLogoBox, Score: 0.99, Role: "logo"}}
}

// watermarkAndShotText is the logo of every frame and the lower third.
func watermarkAndShotText(tms int) []ocrLine {
	return append(onlyWatermark(tms), onlyShotText(tms)...)
}

func assertOnscreenInput(t *testing.T, input string, want, notWant []string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(input, w) {
			t.Fatalf("the input has no %q:\n%s", w, input)
		}
	}
	for _, n := range notWant {
		if strings.Contains(input, n) {
			t.Fatalf("the input has %q:\n%s", n, input)
		}
	}
}

// A two-shot video with text only in its first shot has one chunk [0,4000).
// It is last and starts at 0, but it does not end at the end of the last
// shot, so it is shot text and stays in the input.
func TestSynopsis0108_OnscreenTwoShotsTextInFirstShotOnly(t *testing.T) {
	t.Parallel()
	input := synopsisOnscreenInput(t, []int{4000}, onlyShotText)
	assertOnscreenInput(t, input, []string{"On-screen text:\n[00:00:00] Jane Roe"}, nil)
}

// A two-shot video with a logo: the last chunk [0,10000) is the persistent
// one and is not input; the shot text is.
func TestSynopsis0108_OnscreenTwoShotsPersistentChunkIsLeftOut(t *testing.T) {
	t.Parallel()
	input := synopsisOnscreenInput(t, []int{4000}, watermarkAndShotText)
	assertOnscreenInput(t, input, []string{"On-screen text:\n[00:00:00] Jane Roe"}, []string{"NEWS 24"})
}

// A one-shot video with only a watermark has one chunk [0,10000). The span
// cannot tell, so the stored response decides: its lines are persistent
// texts, so it is not input.
func TestSynopsis0108_OnscreenOneShotWatermarkOnly(t *testing.T) {
	t.Parallel()
	input := synopsisOnscreenInput(t, nil, onlyWatermark)
	assertOnscreenInput(t, input, nil, []string{"NEWS 24", "On-screen text:"})
}

// A one-shot video with only shot text has one chunk [0,10000). The stored
// response shows that its lines are not persistent, so it is input.
func TestSynopsis0108_OnscreenOneShotShotTextOnly(t *testing.T) {
	t.Parallel()
	input := synopsisOnscreenInput(t, nil, onlyShotText)
	assertOnscreenInput(t, input, []string{"On-screen text:\n[00:00:00] Jane Roe"}, nil)
}

// The chunks are read with the shots that built the representation, not the
// current shots. A one-shot video has shot text in one chunk [0,10000). Shot
// detection then finds two shots with other sample times, so the on-screen
// text step must request again. The backend fails, and the earlier
// representation (built with one shot) stays active. Its chunk is shot text,
// so it stays in the synopsis input.
func TestSynopsis0108_OnscreenShotChangeWithFailedRefreshKeepsShotText(t *testing.T) {
	t.Parallel()
	r := newOnscreenRig(t)
	r.det.cuts = nil
	r.ocr.set(0, onlyShotText)
	writeFile(t, filepath.Join(r.root, "news.en.vtt"),
		"WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nGood evening.\n")
	gen := &fakeChat{}
	scan := func(prompt string) {
		t.Helper()
		svc := r.service(t, func(c *config.Config) {
			c.SynopsisEnabled = true
			c.SynopsisPrompt = &prompt
		})
		svc.SetSynopsisGenerator(gen, synopsisProfile)
		r.run(t, svc)
	}
	scan("Summarize the recording.")
	if meta, ok := r.rep(t); !ok || meta["shots"] != 1.0 {
		t.Fatalf("onscreen_text meta = %v, want one shot", meta)
	}

	doc := documentByPath(t, r.st, "news.mp4")
	split := []shots.Shot{{Index: 0, StartMS: 0, EndMS: 5000}, {Index: 1, StartMS: 5000, EndMS: 10000}}
	if got := onscreen.SampleTimes(split, 2.0); reflect.DeepEqual(got, []int{1000, 3000, 5000, 7000, 9000}) {
		t.Fatalf("the test needs other sample times, got %v", got)
	}
	if err := r.st.ReplaceShots(context.Background(), doc.DocID, r.det.LocalIdentity(), doc.ContentHash, time.Now().Unix(), split); err != nil {
		t.Fatalf("ReplaceShots: %v", err)
	}
	r.ocr.set(http.StatusInternalServerError, nil)
	// A new prompt makes the synopsis step send a request, so the test can
	// read the input.
	scan("Summarize the recording again.")
	if r.row(t).FailedUnix == 0 {
		t.Fatal("the on-screen text refresh did not fail: the test does not cover the case")
	}
	if meta, ok := r.rep(t); !ok || meta["shots"] != 1.0 {
		t.Fatalf("onscreen_text meta = %v, want the earlier one-shot representation", meta)
	}
	if gen.count() != 2 {
		t.Fatalf("chat calls = %d, want 2", gen.count())
	}
	assertOnscreenInput(t, gen.prompt(1), []string{"On-screen text:\n[00:00:00] Jane Roe"}, nil)
}

// A one-shot video with both has two chunks with the span [0,10000): the
// shot chunk, then the persistent chunk. The last one is left out.
func TestSynopsis0108_OnscreenOneShotTwoChunks(t *testing.T) {
	t.Parallel()
	input := synopsisOnscreenInput(t, nil, watermarkAndShotText)
	assertOnscreenInput(t, input, []string{"On-screen text:\n[00:00:00] Jane Roe"}, []string{"NEWS 24"})
}
