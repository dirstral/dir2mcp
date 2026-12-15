package tests

import (
	"path/filepath"
	"testing"

	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/store"
)

// A title is copied from document content. When a policy change withholds
// the document, a warmed file listing must withhold that copy too (§7.2).
func TestSecretPolicyReadinessWithholdsTitle(t *testing.T) {
	ctx := t.Context()
	st := store.NewSQLiteStore(filepath.Join(t.TempDir(), "meta.sqlite"))
	if err := st.Init(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	doc := model.Document{RelPath: "notes.md", DocType: "md", Status: "ok", Title: "Field notes", ContentHash: "v1"}
	if err := st.UpsertDocument(ctx, doc); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertChunkTask(ctx, model.ChunkTask{
		Label: 1, IndexKind: "text", Text: "Field notes",
		Metadata: model.ChunkMetadata{ChunkID: 1, RelPath: doc.RelPath, DocType: doc.DocType},
	}); err != nil {
		t.Fatal(err)
	}

	checkSecretPolicyListing(t, st, "ok", doc.Title, 1)
	checkSecretPolicyListing(t, st, "ok", doc.Title, 1) // prime both page totals and the indexed-count cache
	if _, err := st.ResetForSecretPolicy(ctx, "v2", []string{"orchid"}, nil, true); err != nil {
		t.Fatal(err)
	}
	checkSecretPolicyListing(t, st, "pending", "", 0)
	if err := st.UpsertDocument(model.WithSecretPolicyIdentity(ctx, "v1"), doc); err != nil {
		t.Fatal(err)
	}
	checkSecretPolicyListing(t, st, "pending", "", 0) // a scan under the previous policy cannot release it

	// A current scan may publish the unchanged title or withhold the file.
	current := model.WithSecretPolicyIdentity(ctx, "v2")
	if err := st.UpsertDocument(current, doc); err != nil {
		t.Fatal(err)
	}
	checkSecretPolicyListing(t, st, "ok", doc.Title, 1)
	doc.Status, doc.Title = "secret_excluded", ""
	if err := st.UpsertDocument(current, doc); err != nil {
		t.Fatal(err)
	}
	checkSecretPolicyListing(t, st, "secret_excluded", "", 0)
}

func checkSecretPolicyListing(t *testing.T, st *store.SQLiteStore, status, title string, indexed int64) {
	t.Helper()
	ctx := t.Context()
	for _, glob := range []string{"", "*.md"} {
		files, total, err := st.ListVisibleFiles(ctx, "", glob, 1, 0, false)
		if err != nil || len(files) != 1 || total != 1 {
			t.Fatalf("glob %q: files=%d total=%d err=%v", glob, len(files), total, err)
		}
		if got := files[0]; got.Status != status || got.Title != title {
			t.Errorf("glob %q: status=%q title=%q, want %q and %q", glob, got.Status, got.Title, status, title)
		}
	}
	stats, err := st.CorpusStats(ctx)
	if err != nil || stats.Indexed != indexed {
		t.Fatalf("indexed=%d err=%v, want %d", stats.Indexed, err, indexed)
	}
}
