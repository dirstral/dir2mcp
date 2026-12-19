package tests

import (
	"context"
	"testing"

	"github.com/dirstral/dir2mcp/internal/appstate"
	"github.com/dirstral/dir2mcp/internal/ingest"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/store"
)

func silentVisualService(t *testing.T, svc *ingest.Service) (*countingNoSpeechTranscriber, *appstate.IndexingState, *[]string) {
	t.Helper()
	tr := &countingNoSpeechTranscriber{}
	svc.SetRecognizer(nil)
	svc.SetTranscriber(tr)
	svc.SetSTTIdentity("whisper", "silent-fixture")
	svc.ExtractAudioTrackFunc = func(context.Context, string) ([]byte, error) { return []byte("silence"), nil }
	state := appstate.NewIndexingState(appstate.ModeIncremental)
	svc.SetIndexingState(state)
	var skips []string
	svc.SetOnDocumentSkip(func(path, _, reason string) { skips = append(skips, path+" "+reason) })
	return tr, state, &skips
}

func assertSilentVisual(t *testing.T, st *store.SQLiteStore, state *appstate.IndexingState, skips []string) {
	t.Helper()
	doc := documentByPath(t, st, "news.mp4")
	if doc.Status != "ok" || doc.SkipReason != "" || doc.ErrorMessage != "" || doc.ContentHash == "" {
		t.Fatalf("visual-only document: %+v", doc)
	}
	snap := state.Snapshot()
	if snap.Indexed != 1 || snap.Skipped != 0 || snap.Errors != 0 || len(skips) != 0 {
		t.Fatalf("wrong coverage: %+v events=%v", snap, skips)
	}
	if absent, err := st.NoSpeechTranscriptAbsent(context.Background(), doc.RelPath); err != nil || !absent {
		t.Fatalf("no-speech identity lost: %v, %v", absent, err)
	}
}

func TestSilentVisual1231Caption(t *testing.T) {
	t.Parallel()
	r := newCaptionsRig(t)
	svc := r.service(t, captionsOpts{})
	tr, state, skips := silentVisualService(t, svc)
	r.run(t, svc)
	assertSilentVisual(t, r.st, state, *skips)
	assertCaptionHits(t, r.captionHits(t, "shot frame"))
	r.run(t, svc)
	if tr.callCount() != 1 || r.vis.count() != 2 {
		t.Fatalf("unchanged media reprocessed: STT=%d captions=%d", tr.callCount(), r.vis.count())
	}
}

func TestSilentVisual1231OnscreenText(t *testing.T) {
	t.Parallel()
	r := newOnscreenRig(t)
	svc := r.service(t, nil)
	_, state, skips := silentVisualService(t, svc)
	r.run(t, svc)
	assertSilentVisual(t, r.st, state, *skips)
	if got := r.hits(t, "Jane Roe"); len(got) == 0 {
		t.Fatal("no OCR hits for a readable silent video")
	}
}

func TestSilentVisual1231ShotsAloneStaySkipped(t *testing.T) {
	t.Parallel()
	r := newCaptionsRig(t)
	svc := r.service(t, captionsOpts{disabled: true})
	_, state, skips := silentVisualService(t, svc)
	r.run(t, svc)
	assertNoSpeechSkip(t, r.st, "news.mp4")
	if r.det.calls != 1 || state.Snapshot().Skipped != 1 || len(*skips) != 1 {
		t.Fatalf("detector=%d counters=%+v events=%v", r.det.calls, state.Snapshot(), *skips)
	}
	// Adding captions on a later scan can promote a cached silent item.
	svc = r.service(t, captionsOpts{})
	tr, state, skips := silentVisualService(t, svc)
	r.run(t, svc)
	assertSilentVisual(t, r.st, state, *skips)
	if tr.callCount() != 0 || r.det.calls != 1 {
		t.Fatalf("STT=%d shots=%d", tr.callCount(), r.det.calls)
	}
}

func TestSilentVisual1231StaleRevisionBlocked(t *testing.T) {
	t.Parallel()
	st := newShotsStore(t)
	ctx := context.Background()
	doc := model.Document{RelPath: "news.mp4", DocType: "video", ContentHash: "current", Status: "skipped", SkipReason: model.SkipReasonNoSpeech}
	if err := st.UpsertDocument(ctx, doc); err != nil {
		t.Fatal(err)
	}
	doc = documentByPath(t, st, doc.RelPath)
	publish := func(hash string) error {
		return st.WithTx(ctx, func(tx model.RepresentationStore) error {
			return tx.(interface {
				PrepareVisualOutput(context.Context, int64, string) error
			}).PrepareVisualOutput(ctx, doc.DocID, hash)
		})
	}
	if publish("older") == nil {
		t.Fatal("stale revision accepted")
	}
	assertNoSpeechSkip(t, st, doc.RelPath)
	doc.Status = "secret_excluded"
	doc.SkipReason = model.SkipReasonSecretExcluded
	if err := st.UpsertDocument(ctx, doc); err != nil {
		t.Fatal(err)
	}
	if publish("current") == nil {
		t.Fatal("withheld video accepted")
	}
	if states, err := st.VideoShotStates(ctx); err != nil || len(states) != 0 {
		t.Fatalf("withheld video in shots pass: %+v, %v", states, err)
	}
}

func TestSilentVisual1231DeferredSkipMatchesCurrentRevision(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		replace     bool
		indexed     bool
		wantSkipped int
	}{
		{"unchanged", false, false, 1},
		{"replaced", true, false, 0},
		{"indexed", false, true, 0},
		{"replacement indexed", true, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCaptionsRig(t)
			svc := r.service(t, captionsOpts{})
			_, state, skips := silentVisualService(t, svc)
			// Simulate a watcher commit while the first caption is in flight.
			// A failed caption leaves the provisional event for the final flush.
			r.vis.answer = func(call int, _ []model.Image) (string, error) {
				if call == 1 {
					ctx := context.Background()
					doc, err := r.st.GetDocumentByPath(ctx, "news.mp4")
					if err != nil || doc.ContentHash == "" || doc.SkipReason != model.SkipReasonNoSpeech {
						t.Errorf("missing skipped revision: %+v, %v", doc, err)
						return "", context.Canceled
					}
					if tc.replace {
						doc.ContentHash = "replacement"
					}
					if tc.indexed {
						doc.Status, doc.SkipReason, doc.ErrorMessage = "ok", "", ""
					}
					if err := r.st.UpsertDocument(ctx, doc); err != nil {
						t.Error(err)
					}
				}
				return "", &model.ProviderError{Code: "OPENAI_FAILED", StatusCode: 502}
			}
			r.run(t, svc)
			if r.vis.count() == 0 || len(*skips) != tc.wantSkipped || state.Snapshot().Skipped != int64(tc.wantSkipped) {
				t.Fatalf("vision calls=%d events=%v counters=%+v", r.vis.count(), *skips, state.Snapshot())
			}
		})
	}
}
