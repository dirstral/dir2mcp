package tests

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/dirstral/dir2mcp/internal/cli"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/store"
)

func seedSkippedFiles(t *testing.T, paths ...string) string {
	t.Helper()
	dir := t.TempDir()
	st := store.NewSQLiteStore(filepath.Join(dir, "meta.sqlite"))
	if err := st.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	add := func(path, status, reason string, deleted bool) {
		t.Helper()
		if err := st.UpsertDocument(t.Context(), model.Document{
			RelPath: path, DocType: "document", Status: status, SkipReason: reason, Deleted: deleted,
			ErrorMessage: "diagnostic text should never be in a path listing",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if len(paths) > 0 {
		for _, path := range paths {
			add(path, "skipped", "unsupported_format", false)
		}
		return dir
	}
	for i := 11; i >= 0; i-- {
		add(fmt.Sprintf("files/part %02d.odt", i), "skipped", "unsupported_format", false)
	}
	add("old.bin", "skipped", "", false)
	add("secret.txt", "secret_excluded", "secret_excluded", false)
	add("deleted.odt", "skipped", "unsupported_format", true)
	add("failed.md", "error", "", false)
	add("readable.md", "ok", "", false)
	return dir
}

func skippedStatus(t *testing.T, dir string, args ...string) (int, string, string) {
	t.Helper()
	var out, errs bytes.Buffer
	base := []string{"--dir", filepath.Dir(dir), "--state-dir", dir, "--non-interactive", "status"}
	rc := cli.NewAppWithIO(&out, &errs).Run(append(base, args...))
	return rc, out.String(), errs.String()
}

func TestStatusSkippedListsEveryStoredSkip(t *testing.T) {
	dir := seedSkippedFiles(t)
	rc, out, errOut := skippedStatus(t, dir, "--skipped")
	if rc != 0 {
		t.Fatalf("exit %d: %s", rc, errOut)
	}
	for i := 0; i < 12; i++ {
		if !strings.Contains(out, fmt.Sprintf("files/part %02d.odt", i)) {
			t.Errorf("missing file %d: %s", i, out)
		}
	}
	for _, part := range []string{"secret.txt", "secret_excluded", "old.bin", "unknown", "unsupported_format"} {
		if !strings.Contains(out, part) {
			t.Errorf("missing %q: %s", part, out)
		}
	}
	for _, part := range []string{"deleted.odt", "failed.md", "readable.md", "diagnostic text"} {
		if strings.Contains(out, part) {
			t.Errorf("unexpected %q: %s", part, out)
		}
	}
}

func TestStatusSkippedFilteredPages(t *testing.T) {
	dir := seedSkippedFiles(t)
	after := ""
	for i := 0; i < 3; i++ {
		rc, out, errOut := skippedStatus(t, dir, "--json", "--skipped", "--reason", "unsupported_format", "--limit", "4", "--after="+after)
		if rc != 0 {
			t.Fatalf("exit %d: %s", rc, errOut)
		}
		var page struct {
			Files []model.SkipSample `json:"files"`
			Next  string             `json:"next_after"`
		}
		if err := json.Unmarshal([]byte(out), &page); err != nil || len(page.Files) != 4 {
			t.Fatalf("bad page: %v, %s", err, out)
		}
		for j, entry := range page.Files {
			if entry.RelPath != fmt.Sprintf("files/part %02d.odt", 4*i+j) || entry.Reason != "unsupported_format" {
				t.Errorf("page %d, row %d: %+v", i, j, entry)
			}
		}
		after = page.Next
		if (i < 2 && after == "") || (i == 2 && after != "") {
			t.Fatalf("bad cursor for page %d: %s", i, out)
		}
	}
	rc, out, errOut := skippedStatus(t, dir, "--skipped", "--json", "--reason", "no_speech")
	if rc != 0 || strings.TrimSpace(out) != `{"files":[]}` {
		t.Fatalf("empty page: %d %q %q", rc, out, errOut)
	}
}

func TestStatusSkippedNeedsMetadataAndValidArguments(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "corpus.json"), []byte(runningCorpusJSON1005()), 0600); err != nil {
		t.Fatal(err)
	}
	rc, out, errOut := skippedStatus(t, dir, "--json", "--skipped")
	if rc != 1 || out != "" || !json.Valid([]byte(errOut)) {
		t.Errorf("missing store: exit %d, stdout=%q stderr=%q", rc, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "meta.sqlite")); !os.IsNotExist(err) {
		t.Fatal("listing created a new store")
	}

	dir = seedSkippedFiles(t)
	for _, args := range [][]string{
		{"--skipped", "--limit", "0"},
		{"--skipped", "--limit", "1001"},
		{"--skipped", "--after", "malformed!"},
		{"--skipped", "--after", "v1."},
		{"--skipped", "--after", "v1.!!"},
		{"--reason", "unknown"},
		{"--skipped", "extra"},
	} {
		rc, out, errOut := skippedStatus(t, dir, append([]string{"--json"}, args...)...)
		if rc != 2 || out != "" || !json.Valid([]byte(errOut)) {
			t.Errorf("%v: exit %d, stdout=%q stderr=%q", args, rc, out, errOut)
		}
	}
}

func TestStatusSkippedPreservesBoundedSummary(t *testing.T) {
	dir := seedSkippedFiles(t)
	rc, out, errOut := skippedStatus(t, dir, "--json")
	if rc != 0 {
		t.Fatalf("exit %d: %s", rc, errOut)
	}
	var result struct {
		Snapshot struct {
			Indexing struct {
				Summary model.SkipSummary `json:"skip_summary"`
			} `json:"indexing"`
		} `json:"snapshot"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatal(err)
	}
	summary := result.Snapshot.Indexing.Summary
	if len(summary.Samples) != 10 || summary.Categories["unsupported_format"] != 12 {
		t.Fatalf("expected ten samples and all skips counted, got %+v", summary)
	}
}

// Unix paths need not be valid UTF-8. These are stored names, so this test
// also runs on hosts where some of them cannot be created on disk.
func TestStatusSkippedCursorRoundTripsPathBytes(t *testing.T) {
	paths := []string{"a\ttab.bin", "a\nnewline.bin", "bad\xff.bin", "z.bin"}
	dir := seedSkippedFiles(t, paths...)
	safe := regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
	after := ""
	for i, path := range paths {
		args := []string{"--skipped", "--limit", "1", "--after=" + after}
		rc, out, errs := skippedStatus(t, dir, append(args, "--json")...)
		var page struct {
			Files []struct {
				Path string `json:"rel_path"`
				Raw  []byte `json:"rel_path_base64"`
			} `json:"files"`
			Next string `json:"next_after"`
		}
		if err := json.Unmarshal([]byte(out), &page); err != nil || rc != 0 || len(page.Files) != 1 {
			t.Fatalf("page %d: exit %d: %v, output=%q stderr=%q", i, rc, err, out, errs)
		}
		file := page.Files[0]
		got := file.Path
		if file.Raw != nil {
			got = string(file.Raw)
		}
		if got != path {
			t.Errorf("page %d: got %q, want %q", i, got, path)
		}
		if i == len(paths)-1 {
			if page.Next != "" {
				t.Errorf("unexpected final cursor %q", page.Next)
			}
			break
		}
		rc, out, errs = skippedStatus(t, dir, args...)
		if rc != 0 || !safe.MatchString(page.Next) || !strings.Contains(out, "--after "+page.Next+"\n") {
			t.Errorf("continuation %q must be reusable in a shell, stdout=%q stderr=%q", page.Next, out, errs)
		}
		if !strings.Contains(out, fmt.Sprintf("%q", path)) {
			t.Errorf("expected quoted filename %q in %q", path, out)
		}
		after = page.Next
	}
}
