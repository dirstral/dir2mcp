package tests

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dirstral/dir2mcp/internal/config"
	"github.com/dirstral/dir2mcp/internal/secretmatch"
	"github.com/dirstral/dir2mcp/internal/synopsis"
)

// partsChat answers each part with one segment at the start of its Part line
// and answers the final request with final.
func partsChat(final string) func(int, string) (string, error) {
	return func(_ int, prompt string) (string, error) {
		if strings.HasPrefix(prompt, synopsis.DefaultFinalPrompt) {
			return final, nil
		}
		i := strings.Index(prompt, "Part: ")
		line := prompt[i : i+strings.Index(prompt[i:], "\n")]
		var k, n int
		var from, to string
		if _, err := fmt.Sscanf(line, "Part: %d of %d, %s to %s", &k, &n, &from, &to); err != nil {
			return "", err
		}
		return fmt.Sprintf(`{"segments": [{"t": "%s", "text": "Part %d starts."}]}`, from, k), nil
	}
}

// SPEC §8.13.4: a dropped item of any answer counts in items_dropped, the
// final answer included. The final answer gives only the header and the
// description, so its segments never reach the record.
func TestSynopsis0108_FinalAnswerDroppedItemsAreCounted(t *testing.T) {
	t.Parallel()
	r := newSynopsisRig(t)
	writeFile(t, filepath.Join(r.root, "talk.en.vtt"), longVTT(200))
	r.gen.answer = partsChat(`{"header": "Long recording", "description": "A long recording in parts.",
		"segments": [{"text": "a segment with no time"}, {"t": 1, "text": "a valid final segment"}]}`)
	svc := r.service(t, func(c *config.Config) { c.SynopsisMaxInputChars = config.MinSynopsisMaxInputChars })
	svc.ProbeDurationFunc = func(context.Context, string) (time.Duration, error) { return 2000 * time.Second, nil }
	r.run(t, svc)
	parts := r.gen.count() - 1
	if parts < 2 {
		t.Fatalf("parts = %d, want at least 2", parts)
	}
	meta, ok := r.synopsisRep(t, "talk.mp3")
	if !ok {
		t.Fatal("no synopsis")
	}
	if fmt.Sprint(meta["items_dropped"]) != "1" {
		t.Fatalf("items_dropped = %v, want 1: the invalid item of the final answer counts", meta["items_dropped"])
	}
	if fmt.Sprint(meta["segments"]) != fmt.Sprint(parts) {
		t.Fatalf("segments = %v, want %d: a final-answer segment is not in the record", meta["segments"], parts)
	}
	if hits := r.synopsisHits(t, "valid final segment"); len(hits) != 0 {
		t.Fatalf("a final-answer segment became a chunk: %+v", hits)
	}
}

// A delete tombstones the document while its first part request runs. The
// store keeps no answer, so the pass sends no later part and no final
// request, and it reports no failure: the provider did not fail.
func TestSynopsis0108_TombstoneDuringAPartStopsTheRequests(t *testing.T) {
	t.Parallel()
	r := newSynopsisRig(t)
	writeFile(t, filepath.Join(r.root, "talk.en.vtt"), longVTT(200))
	parts := partsChat(`{"header": "Long recording", "description": "A long recording in parts."}`)
	docID := int64(-1)
	r.gen.answer = func(call int, prompt string) (string, error) {
		if call == 1 {
			docs, _, err := r.st.ListFiles(context.Background(), "", "", 1000, 0)
			if err != nil {
				t.Errorf("ListFiles: %v", err)
			}
			for _, d := range docs {
				if d.RelPath == "talk.mp3" {
					docID = d.DocID
				}
			}
			if err := r.st.MarkDocumentDeleted(context.Background(), "talk.mp3"); err != nil {
				t.Errorf("MarkDocumentDeleted: %v", err)
			}
		}
		return parts(call, prompt)
	}
	manifest := filepath.Join(t.TempDir(), "run.jsonl")
	svc := r.service(t, func(c *config.Config) {
		c.SynopsisMaxInputChars = config.MinSynopsisMaxInputChars
		c.MediaBatchManifest = manifest
	})
	svc.ProbeDurationFunc = func(context.Context, string) (time.Duration, error) { return 2000 * time.Second, nil }
	r.run(t, svc)
	if r.gen.count() != 1 {
		t.Fatalf("chat calls = %d, want 1: no request follows an answer that was not stored", r.gen.count())
	}
	logs := r.logs.String()
	if !strings.Contains(logs, "synopsis of talk.mp3: the document was removed during the request (part 1 of") {
		t.Fatalf("the stop is not logged:\n%s", logs)
	}
	if strings.Contains(logs, "failed:") {
		t.Fatalf("a removed document was reported as a failure:\n%s", logs)
	}
	if raw, err := os.ReadFile(manifest); err == nil && strings.Contains(string(raw), "SYNOPSIS_FAILED") {
		t.Fatalf("the run manifest has a SYNOPSIS_FAILED record:\n%s", raw)
	}
	if docID < 0 {
		t.Fatal("the document id was not found before the tombstone")
	}
	if n, err := r.st.DeleteUnusedSynopsisAnswers(context.Background(), docID, "", "", ""); err != nil || n != 0 {
		t.Fatalf("stored answers = %d (err %v), want 0", n, err)
	}
}

// synopsisJSONEscape writes r as a JSON \uXXXX escape. The backslash is
// byte 92, so the escape is built at run time and stays an escape.
func synopsisJSONEscape(r rune) string {
	return fmt.Sprintf("%su%04X", string(rune(92)), r)
}

// SPEC §8.13.6: each answer is screened in full before it is stored. In each
// case one letter of the secret is a JSON escape, so the secret pattern does
// not match the answer as written, and the record does not hold the secret.
// The screen decodes every key and string value of the object, with the
// members that the parser ignores and the members that a later member of the
// same name overwrites. So it finds the secret, and the stored answer is
// empty.
func TestSynopsis0108_EscapedSecretIsScreened(t *testing.T) {
	const pattern = `sk_live_[A-Z0-9]{6,}`
	secret := "sk_live_" + synopsisJSONEscape('A') + "BCDEF123456"
	cases := []struct{ name, answer string }{
		{"in an ignored member", `{"header": "Evening news", "description": "The budget vote.",
			"notes": {"debug": ["key ` + secret + `"]}}`},
		{"in an overwritten member", `{"header": "x", "x": "` + secret + `", "x": "safe"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			assertEscapedSecretScreened(t, pattern, c.answer)
		})
	}
}

func assertEscapedSecretScreened(t *testing.T, pattern, answer string) {
	t.Helper()
	r := newSynopsisRig(t)
	r.gen.answer = func(int, string) (string, error) { return answer, nil }
	mutate := func(c *config.Config) { c.SecretPatterns = append(c.SecretPatterns, pattern) }
	cfg := config.Default()
	mutate(&cfg)
	matcher, err := secretmatch.Compile(cfg.SecretPatterns, cfg.SecretAllowPatterns)
	if err != nil {
		t.Fatalf("compile the secret patterns: %v", err)
	}
	if !strings.Contains(answer, string(rune(92))+"u0041") || matcher.MatchString(answer) {
		t.Fatalf("the fixture must hold the escape and must not match as written: %q", answer)
	}
	for _, text := range synopsis.ParseAnswer(answer).Record.Texts() {
		if matcher.MatchString(text) {
			t.Fatalf("the record holds the secret, so the test does not need the decoded screen: %q", text)
		}
	}
	r.run(t, r.service(t, mutate))
	if !strings.Contains(r.logs.String(), "synopsis answer of talk.mp3 (whole document) matched a secret pattern") {
		t.Fatalf("the escaped secret was not screened:\n%s", r.logs.String())
	}
	if _, ok := r.synopsisRep(t, "talk.mp3"); ok {
		t.Fatal("a screened answer wrote a synopsis")
	}
	doc := documentByPath(t, r.st, "talk.mp3")
	id := synopsis.NewIdentity(synopsisProfile, synopsis.DefaultPrompt, synopsis.DefaultFinalPrompt,
		config.DefaultSynopsisMaxInputChars, config.DefaultSynopsisMaxOutputTokens, false)
	stored, err := r.st.SynopsisAnswers(context.Background(), doc.DocID, doc.ContentHash, id.Hash(), synopsis.SHA256Hex(synopsisWantInput))
	if err != nil {
		t.Fatalf("SynopsisAnswers: %v", err)
	}
	if len(stored) != 1 || stored[0].Answer != "" {
		t.Fatalf("stored answers = %+v, want one empty answer", stored)
	}
}
