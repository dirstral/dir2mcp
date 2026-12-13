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
