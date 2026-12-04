package tests

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dirstral/dir2mcp/internal/config"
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

// SPEC §8.13.6: each answer is screened in full before it is stored. The
// secret is in a member that the parser ignores, and one letter is written
// as a JSON escape (A is "A"). So neither the answer as written nor the
// record matches. The screen decodes every string of the object, so it still
// finds the secret, and the stored answer is empty.
func TestSynopsis0108_EscapedSecretInIgnoredMemberIsScreened(t *testing.T) {
	t.Parallel()
	r := newSynopsisRig(t)
	answer := `{"header": "Evening news", "description": "The budget vote.",
		"notes": {"debug": ["key sk_live_ABCDEF123456"]}}`
	r.gen.answer = func(int, string) (string, error) { return answer, nil }
	svc := r.service(t, func(c *config.Config) {
		c.SecretPatterns = append(c.SecretPatterns, `sk_live_[A-Z0-9]{6,}`)
	})
	r.run(t, svc)
	if !strings.Contains(r.logs.String(), "synopsis answer of talk.mp3 (whole document) matched a secret pattern") {
		t.Fatalf("the escaped secret in an ignored member was not screened:\n%s", r.logs.String())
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
