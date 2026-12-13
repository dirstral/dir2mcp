package tests

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/dirstral/dir2mcp/internal/config"
	"github.com/dirstral/dir2mcp/internal/ingest"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/store"
)

// Read as soon as the chunk transaction commits, before control returns to
// ingestion. This is the earliest a concurrent embedding worker can see it.
type firstChunkTitleStore struct {
	*store.SQLiteStore
	first []model.ChunkTask
}

func (s *firstChunkTitleStore) WithTx(ctx context.Context, fn func(model.RepresentationStore) error) error {
	if err := s.SQLiteStore.WithTx(ctx, fn); err != nil {
		return err
	}
	if len(s.first) == 0 {
		tasks, err := s.NextPending(ctx, 1, "text")
		if err != nil {
			return err
		}
		s.first = tasks
	}
	return nil
}

func TestRawTextTitleAtFirstChunkCommit(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"minutes.md", "# Field notes\n\nFirst observation.\n"},
		{"minutes.html", "<pre>\n# Field notes\nFirst observation.\n</pre>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.RootDir, cfg.StateDir = t.TempDir(), t.TempDir()
			if err := os.WriteFile(filepath.Join(cfg.RootDir, tc.name), []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			st := &firstChunkTitleStore{SQLiteStore: store.NewSQLiteStore(filepath.Join(cfg.StateDir, "meta.sqlite"))}
			if err := st.Init(t.Context()); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			svc, err := ingest.NewService(cfg, st)
			if err != nil {
				t.Fatal(err)
			}
			// An empty structured extraction exercises the HTML fallback.
			svc.SetDocumentExtractor(&fakeStructuredExtractor{})
			if err := svc.Run(t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(st.first) != 1 || st.first[0].Metadata.Title != "Field notes" {
				t.Fatalf("first pending task did not carry the heading: %+v", st.first)
			}
		})
	}
}

// Empty metadata updates retain a title, but a newly scanned document
// that no longer has a heading must not inherit the previous revision's.
func TestRawTextTitleFollowsEdits(t *testing.T) {
	cfg := config.Default()
	cfg.RootDir, cfg.StateDir = t.TempDir(), t.TempDir()
	st := store.NewSQLiteStore(filepath.Join(cfg.StateDir, "meta.sqlite"))
	if err := st.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	svc, err := ingest.NewService(cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	const name = "minutes.md"
	for _, tc := range []struct{ body, title string }{
		{"# Field notes\n\nObservation one.\n", "Field notes"},
		{"# Field notes\n\nObservation one.\n", "Field notes"},
		{"observation two without a heading.\n", ""},
		{"# New heading\n\nObservation three.\n", "New heading"},
	} {
		writeFile(t, filepath.Join(cfg.RootDir, name), tc.body)
		if err := svc.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
		doc, err := st.GetDocumentByPath(t.Context(), name)
		if err != nil || doc.Title != tc.title {
			t.Errorf("stored title = %q, want %q (err %v)", doc.Title, tc.title, err)
		}
		tasks, err := st.NextPending(t.Context(), 2, "text")
		if err != nil || len(tasks) != 1 {
			t.Fatalf("got %d pending tasks, want 1 (err %v)", len(tasks), err)
		}
		if title := tasks[0].Metadata.Title; title != tc.title {
			t.Errorf("pending task title = %q, want %q", title, tc.title)
		}
	}
}
