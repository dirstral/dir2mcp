package tests

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/tests/testutil"
)

// Re-read changed bytes under an unchanged policy. A change of type and a
// raw-byte secret must both retire the last successful scan's outputs.
func TestRescanWithdrawsOldText1151(t *testing.T) {
	t.Parallel()
	root := testutil.TempDir(t)
	cfg := policyConfig(root, testutil.TempDir(t), blueheronPatterns())
	st, _ := newPolicyStore(t)
	ctx := context.Background()
	writeFile(t, filepath.Join(root, "memo.md"), "safran inventory")
	writeFile(t, filepath.Join(root, "blob.dat"), "safran shipments")
	runPolicyScan(t, cfg, st)
	requireSearchable(t, st, "memo.md")
	requireSearchable(t, st, "blob.dat")
	if hits, err := st.SearchBM25(ctx, "safran", 10, "text"); err != nil || len(hits) != 2 {
		t.Fatalf("initial search: %v, %v", hits, err)
	}

	writeFile(t, filepath.Join(root, "memo.md"), "BLUEHERON-internal-2026")
	writeFile(t, filepath.Join(root, "blob.dat"), "abc\x00def")
	runPolicyScan(t, cfg, st)
	requireWithheldAndRetired(t, st, "memo.md")
	requireStatus(t, st, "blob.dat", model.DocumentStatusSkipped)
	if reps, err := st.ActiveRepresentations(ctx, "blob.dat"); err != nil || len(reps) != 0 {
		t.Fatalf("reclassified file still active: %v, %v", reps, err)
	}
	if hits, err := st.SearchBM25(ctx, "safran", 10, "text"); err != nil || len(hits) != 0 {
		t.Fatalf("withdrawn search hits: %v, %v", hits, err)
	}
	if tasks, err := st.NextPending(ctx, 10, "text"); err != nil || len(tasks) != 0 {
		t.Fatalf("withdrawn tasks: %v, %v", tasks, err)
	}
}
