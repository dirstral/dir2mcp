package tests

import (
	"sort"
	"strings"
	"testing"

	"github.com/dirstral/dir2mcp/internal/synopsis"
)

// TestSynopsis0108_DecodedStringsWalksTheWholeObject: the secret screen of
// SPEC §8.13.6 reads every string of the answer's JSON object. That includes
// keys, nested members that the parser ignores, and array items, with the
// JSON escapes decoded. Numbers, booleans and null give no string.
func TestSynopsis0108_DecodedStringsWalksTheWholeObject(t *testing.T) {
	answer := "Here is the record:\n" +
		`{"header": "H", "xA": {"deep": ["one", 2, true, null, {"k": "two"}]}}` +
		"\nDone."
	got := synopsis.DecodedStrings(answer)
	sort.Strings(got)
	want := []string{"H", "deep", "header", "k", "one", "two", "xA"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("DecodedStrings = %q, want %q", got, want)
	}
	if got := synopsis.DecodedStrings("no JSON object here"); got != nil {
		t.Fatalf("an answer with no object gave %q", got)
	}
}
