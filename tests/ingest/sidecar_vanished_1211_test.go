package tests

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dirstral/dir2mcp/internal/appstate"
	"github.com/dirstral/dir2mcp/internal/corpusfs"
	"github.com/dirstral/dir2mcp/internal/ingest"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/store"
	"github.com/dirstral/dir2mcp/tests/testutil"
)

// SPEC §8.6.4 (spec 0.111.0, #1211): a sidecar transcript lasts only as long as
// its sidecar. A removed sidecar changes the media's content_hash, so the next
// scan derives the transcript again; the transcript an earlier scan ingested
// from that sidecar must not stay live, whatever replaces it.

// vanishedSidecarFixture is one audio file in a fresh corpus. Each scan builds a
// new service over the same store and state dir, as a daemon restart would.
type vanishedSidecarFixture struct {
	root     string
	stateDir string
	st       *store.SQLiteStore
}

func newVanishedSidecarFixture(t *testing.T, sidecars map[string]string) vanishedSidecarFixture {
	t.Helper()
	fx := vanishedSidecarFixture{root: testutil.TempDir(t), stateDir: testutil.TempDir(t), st: newRealStore(t)}
	writeFile(t, filepath.Join(fx.root, "talk.mp3"), "fake-audio")
	for name, body := range sidecars {
		writeFile(t, filepath.Join(fx.root, name), body)
	}
	return fx
}

func (fx vanishedSidecarFixture) service(t *testing.T, tr *fakeTranscriber, summarize, disabled bool) *ingest.Service {
	t.Helper()
	cfg := hierarchicalConfig(fx.stateDir)
	if !summarize {
		cfg.RetrievalHierarchicalEnabled = false
	}
	cfg.RootDir = fx.root
	cfg.MediaSidecarsDisabled = disabled
	cfg.STTProvider = "off"
	svc := mustNewIngestService(t, cfg, fx.st)
	svc.SetIndexingState(appstate.NewIndexingState(appstate.ModeIncremental))
	svc.SetTranscriber(tr)
	svc.SetSTTIdentity("whisper", "large-v3")
	if summarize {
		svc.SetSummarizer(&fakeSummarizer{out: "summarywordzq of the talk"}, "mistral", "mistral-small-latest")
	}
	return svc
}

func (fx vanishedSidecarFixture) scan(t *testing.T, tr *fakeTranscriber, summarize bool) {
	t.Helper()
	if err := fx.service(t, tr, summarize, false).Run(context.Background()); err != nil {
		t.Fatalf("scan: %v", err)
	}
}

func (fx vanishedSidecarFixture) remove(t *testing.T, name string) {
	t.Helper()
	if err := os.Remove(filepath.Join(fx.root, name)); err != nil {
		t.Fatalf("remove %s: %v", name, err)
	}
}

func bm25Hits(t *testing.T, st *store.SQLiteStore, word string) int {
	t.Helper()
	hits, err := st.SearchBM25(context.Background(), word, 5, "")
	if err != nil {
		t.Fatalf("SearchBM25(%q): %v", word, err)
	}
	return len(hits)
}

// liveSidecarTranscripts returns the rep_types of the live transcripts of
// relPath that were ingested from a sidecar.
func liveSidecarTranscripts(t *testing.T, st *store.SQLiteStore, relPath string) []string {
	t.Helper()
	reps, err := st.ActiveRepresentations(context.Background(), relPath)
	if err != nil {
		t.Fatalf("ActiveRepresentations(%s): %v", relPath, err)
	}
	var out []string
	for _, rep := range reps {
		if strings.Contains(rep.MetaJSON, `"source":"sidecar"`) {
			out = append(out, rep.RepType)
		}
	}
	return out
}

// TestSidecarVanished_NoSpeech_RetiresTranscriptAndSummary is the #1211
// regression guard, the archive case: a silent recording carried a sidecar of
// hallucinated cues, the sidecar was removed, and STT then heard no speech. The
// document is recorded no_speech, and neither the sidecar transcript nor the
// summary derived from it answers a query.
//
// Mutant killed: retiring sidecar transcripts only under --force (the code
// before #1211), which left the deleted cues searchable on a no_speech item.
func TestSidecarVanished_NoSpeech_RetiresTranscriptAndSummary(t *testing.T) {
	t.Parallel()
	fx := newVanishedSidecarFixture(t, map[string]string{
		"talk.ru.vtt": "WEBVTT\n\n00:00:00.000 --> 00:00:02.000\nhallucinatedwordzq in the cues\n",
	})
	tr := &fakeTranscriber{}
	fx.scan(t, tr, true)
	if tr.calls != 0 {
		t.Fatalf("scan 1 called STT %d time(s); the sidecar must stand in for it", tr.calls)
	}
	sidecarRep := ingest.TranscriptRepType("ru")
	types := activeRepTypes(t, fx.st, "talk.mp3")
	if !types[sidecarRep] || !types[model.SummaryRepType] {
		t.Fatalf("scan 1 must index the sidecar transcript and its summary, got %v", types)
	}
	transcriptID := repIDForType(t, fx.st, "talk.mp3", sidecarRep)
	summaryID := repIDForType(t, fx.st, "talk.mp3", model.SummaryRepType)
	for _, word := range []string{"hallucinatedwordzq", "summarywordzq"} {
		if bm25Hits(t, fx.st, word) == 0 {
			t.Fatalf("%q gives no lexical hit after scan 1; the fixture is wrong", word)
		}
	}

	fx.remove(t, "talk.ru.vtt")
	fx.scan(t, tr, true)
	if tr.calls != 1 {
		t.Fatalf("scan 2 called STT %d time(s), want 1 (the removed sidecar changed the content_hash)", tr.calls)
	}
	doc := mustGetDoc(t, fx.st, "talk.mp3")
	if doc.Status != string(model.DocumentStatusSkipped) || doc.SkipReason != model.SkipReasonNoSpeech {
		t.Fatalf("scan 2: status=%q skip_reason=%q error=%q, want skipped/no_speech", doc.Status, doc.SkipReason, doc.ErrorMessage)
	}
	if types := activeRepTypes(t, fx.st, "talk.mp3"); len(types) != 0 {
		t.Errorf("live representations after the sidecar was removed and STT heard no speech = %v, want none (SPEC §8.6.4)", types)
	}
	assertChunksTombstoned(t, fx.st, transcriptID)
	assertChunksTombstoned(t, fx.st, summaryID)
	for _, word := range []string{"hallucinatedwordzq", "summarywordzq"} {
		if n := bm25Hits(t, fx.st, word); n != 0 {
			t.Errorf("%q still gives %d lexical hit(s) after its sidecar was removed", word, n)
		}
	}
}

// TestSidecarVanished_OneLanguageRemoved_RetiresOnlyThatLanguage: a media item
// that loses one language's sidecar and keeps another keeps the transcript of
// the sidecar still present and loses the other. STT never runs: a sidecar
// still stands in for it.
//
// Mutant killed: retiring every sidecar transcript when any sidecar changed,
// or none when one still yields a transcript.
func TestSidecarVanished_OneLanguageRemoved_RetiresOnlyThatLanguage(t *testing.T) {
	t.Parallel()
	fx := newVanishedSidecarFixture(t, map[string]string{
		"talk.ru.vtt": "WEBVTT\n\n00:00:00.000 --> 00:00:02.000\nruwordzq stays\n",
		"talk.en.vtt": "WEBVTT\n\n00:00:00.000 --> 00:00:02.000\nenwordzq goes\n",
	})
	tr := &fakeTranscriber{text: "[00:00] sttwordzq must not appear"}
	fx.scan(t, tr, false)
	if got := liveSidecarTranscripts(t, fx.st, "talk.mp3"); len(got) != 2 {
		t.Fatalf("scan 1 live sidecar transcripts = %v, want one per language", got)
	}
	enID := repIDForType(t, fx.st, "talk.mp3", ingest.TranscriptRepType("en"))

	fx.remove(t, "talk.en.vtt")
	fx.scan(t, tr, false)
	if tr.calls != 0 {
		t.Fatalf("STT called %d time(s); the remaining sidecar must stand in for it", tr.calls)
	}
	got := liveSidecarTranscripts(t, fx.st, "talk.mp3")
	if len(got) != 1 || got[0] != ingest.TranscriptRepType("ru") {
		t.Fatalf("live sidecar transcripts after talk.en.vtt was removed = %v, want only %q", got, ingest.TranscriptRepType("ru"))
	}
	assertChunksTombstoned(t, fx.st, enID)
	if n := bm25Hits(t, fx.st, "enwordzq"); n != 0 {
		t.Errorf("the removed sidecar's word still gives %d lexical hit(s)", n)
	}
	if bm25Hits(t, fx.st, "ruwordzq") == 0 {
		t.Errorf("the kept sidecar's word gives no lexical hit; a present sidecar keeps its transcript")
	}
	if doc := mustGetDoc(t, fx.st, "talk.mp3"); doc.Status != string(model.DocumentStatusOK) {
		t.Errorf("status = %q, want ok", doc.Status)
	}
}

// TestSidecarVanished_STTTranscriptReplacesIt: when STT hears speech after the
// sidecar was removed, the STT transcript is the only live transcript. The old
// sidecar transcript does not stay beside it under its language rep_type.
//
// Mutant killed: relying on the STT upsert to overwrite the sidecar row, which
// misses whenever the two rep_types differ.
func TestSidecarVanished_STTTranscriptReplacesIt(t *testing.T) {
	t.Parallel()
	fx := newVanishedSidecarFixture(t, map[string]string{
		"talk.ru.vtt": "WEBVTT\n\n00:00:00.000 --> 00:00:02.000\nsidecarwordzq in the cues\n",
	})
	tr := &fakeTranscriber{text: "[00:00] sttwordzq is what was said\n[00:03] second line"}
	fx.scan(t, tr, false)
	if tr.calls != 0 {
		t.Fatalf("scan 1 called STT %d time(s); the sidecar must stand in for it", tr.calls)
	}

	fx.remove(t, "talk.ru.vtt")
	fx.scan(t, tr, false)
	if tr.calls != 1 {
		t.Fatalf("scan 2 called STT %d time(s), want 1", tr.calls)
	}
	if got := liveSidecarTranscripts(t, fx.st, "talk.mp3"); len(got) != 0 {
		t.Errorf("live sidecar transcripts after the sidecar was removed = %v, want none (SPEC §8.6.4)", got)
	}
	if n := bm25Hits(t, fx.st, "sidecarwordzq"); n != 0 {
		t.Errorf("the removed sidecar's word still gives %d lexical hit(s)", n)
	}
	if bm25Hits(t, fx.st, "sttwordzq") == 0 {
		t.Errorf("the STT transcript gives no lexical hit")
	}
}

// A forced STT reindex supersedes the authored source even when discovery is
// disabled. No speech gives the old summary no replacement to hide behind.
func TestSidecarVanished_ForceRetiresSummaryWithDiscoveryDisabled(t *testing.T) {
	t.Parallel()
	fx := newVanishedSidecarFixture(t, map[string]string{
		"talk.ru.vtt": "WEBVTT\n\n00:00:00.000 --> 00:00:02.000\nsidecarwordzq in the cues\n",
	})
	tr := &fakeTranscriber{}
	fx.scan(t, tr, true)
	summaryID := repIDForType(t, fx.st, "talk.mp3", model.SummaryRepType)
	if err := fx.service(t, tr, true, true).Reindex(context.Background()); err != nil {
		t.Fatal(err)
	}
	if tr.calls != 1 || len(liveSidecarTranscripts(t, fx.st, "talk.mp3")) != 0 {
		t.Fatal("forced STT did not replace the authored transcript")
	}
	assertChunksTombstoned(t, fx.st, summaryID)
	if bm25Hits(t, fx.st, "summarywordzq") != 0 {
		t.Fatal("the superseded summary is still searchable")
	}
}

func TestSidecarVanished_ReenableWithUnchangedMedia(t *testing.T) {
	t.Parallel()
	checkSidecarReenable(t, false)
}

// An unresolved summarizer prevents the disabled scan from committing its
// output identity. It can still commit an empty sidecar fingerprint on the
// media row. Returning to the original config must revisit that row.
func TestSidecarVanished_ReenableAfterIncompleteReconciliation(t *testing.T) {
	t.Parallel()
	checkSidecarReenable(t, true)
}

func checkSidecarReenable(t *testing.T, unresolvedSummary bool) {
	t.Helper()
	fx := newVanishedSidecarFixture(t, map[string]string{
		"talk.ru.vtt": "WEBVTT\n\n00:00:00.000 --> 00:00:02.000\nsidecarwordzq in the cues\n",
	})
	tr := &fakeTranscriber{text: "[00:00] sttwordzq is what was said\n[00:03] second line"}
	fx.scan(t, tr, false)
	fx.remove(t, "talk.ru.vtt")
	disabled := fx.service(t, tr, unresolvedSummary, true)
	if unresolvedSummary {
		disabled.SetSummarizer(nil, "", "")
	}
	if err := disabled.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(liveSidecarTranscripts(t, fx.st, "talk.mp3")) != 1 {
		t.Fatal("disabled discovery retired a sidecar")
	}
	calls := tr.calls
	fx.scan(t, tr, false)
	if len(liveSidecarTranscripts(t, fx.st, "talk.mp3")) != 0 || bm25Hits(t, fx.st, "sidecarwordzq") != 0 {
		t.Fatal("re-enabled discovery trusted the identity from before the disabled scan")
	}
	if tr.calls != calls || bm25Hits(t, fx.st, "sttwordzq") == 0 {
		t.Fatal("reconciliation must preserve the existing machine transcript")
	}
}

type unreadableSidecarFS struct{ corpusfs.CorpusFS }

func (fs unreadableSidecarFS) Open(ctx context.Context, relPath string) (io.ReadSeekCloser, error) {
	if relPath == "talk.ru.vtt" {
		return nil, os.ErrPermission
	}
	return fs.CorpusFS.Open(ctx, relPath)
}

func TestSidecarVanished_UnreadableSiblingRetriesWholeSet(t *testing.T) {
	t.Parallel()
	fx := newVanishedSidecarFixture(t, map[string]string{
		"talk.ru.vtt": "WEBVTT\n\n00:00:00.000 --> 00:00:02.000\nruwordzq in the cues\n",
	})
	tr := &fakeTranscriber{}
	fx.scan(t, tr, true)
	writeFile(t, filepath.Join(fx.root, "talk.en.vtt"), "WEBVTT\n\n00:00:00.000 --> 00:00:02.000\nenwordzq new sibling\n")
	svc := fx.service(t, tr, true, false)
	svc.SetCorpusFS(unreadableSidecarFS{corpusfs.NewLocalFS(fx.root)})
	if err := svc.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if doc := mustGetDoc(t, fx.st, "talk.mp3"); doc.Status != string(model.DocumentStatusError) {
		t.Fatalf("unreadable sidecar left document status %q, want error", doc.Status)
	}
	if got := liveSidecarTranscripts(t, fx.st, "talk.mp3"); len(got) != 1 || got[0] != ingest.TranscriptRepType("ru") || !activeRepTypes(t, fx.st, "talk.mp3")[model.SummaryRepType] {
		t.Fatalf("a partially readable set changed the previous transcript or summary, got %v", got)
	}
	fx.scan(t, tr, true)
	if got := liveSidecarTranscripts(t, fx.st, "talk.mp3"); len(got) != 2 || tr.calls != 0 {
		t.Fatalf("retry on unchanged bytes yielded %v, STT called %d times", got, tr.calls)
	}
}
