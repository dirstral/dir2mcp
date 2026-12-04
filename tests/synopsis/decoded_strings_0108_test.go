package tests

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/dirstral/dir2mcp/internal/synopsis"
)

// jsonEscape writes r as a JSON \uXXXX escape. The backslash is byte 92, so
// the escape is built at run time and no tool can decode it in the source.
func jsonEscape(r rune) string {
	return fmt.Sprintf("%su%04X", string(rune(92)), r)
}

// TestSynopsis0108_DecodedStringsWalksTheWholeObject: the secret screen of
// SPEC §8.13.6 reads every string of the answer's JSON object. That includes
// keys, nested members that the parser ignores, and array items, with the
// JSON escapes decoded. Numbers, booleans and null give no string.
func TestSynopsis0108_DecodedStringsWalksTheWholeObject(t *testing.T) {
	answer := "Here is the record:\n" +
		`{"header": "H", "x` + jsonEscape('A') + `": {"deep": ["one", 2, true, null, {"k": "t` + jsonEscape('w') + `o"}]}}` +
		"\nDone."
	if !strings.Contains(answer, string(rune(92))+"u0041") {
		t.Fatalf("the fixture holds no JSON escape: %q", answer)
	}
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

// TestSynopsis0108_DecodedStringsKeepsOverwrittenMembers: a decoded Go map
// keeps only the last of two members with one name, so
// {"header":"x","x":"SECRET","x":"safe"} would hide the first value. The
// token walk returns it.
func TestSynopsis0108_DecodedStringsKeepsOverwrittenMembers(t *testing.T) {
	answer := `{"header":"x","x":"S` + jsonEscape('E') + `CRET","x":"safe"}`
	got := synopsis.DecodedStrings(answer)
	found := false
	for _, s := range got {
		if s == "SECRET" {
			found = true
		}
	}
	if !found {
		t.Fatalf("DecodedStrings = %q, want the overwritten value SECRET", got)
	}
}
