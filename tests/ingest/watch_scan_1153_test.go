package tests

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dirstral/dir2mcp/internal/appstate"
	"github.com/dirstral/dir2mcp/internal/config"
	"github.com/dirstral/dir2mcp/internal/ingest"
	"github.com/dirstral/dir2mcp/internal/retrieval"
	"github.com/dirstral/dir2mcp/internal/store"
	"github.com/dirstral/dir2mcp/tests/testutil"
)

// Pause the first scan after reading a file but before publishing its chunks.
// The watcher must still drain events, then reconcile the latest path once the
// scan finishes. An edit published earlier is overwritten by the old bytes.
func TestWatchDuringInitialScan(t *testing.T) {
	skipOnWindows(t, "uses POSIX filesystem events")
	for _, change := range []string{"edit", "rename", "delete"} {
		t.Run(change, func(t *testing.T) {
			cfg := config.Default()
			cfg.RootDir, cfg.StateDir = testutil.TempDir(t), testutil.TempDir(t)
			cfg.STTProvider = "off"
			cfg.IngestWatchDebounce = 20 * time.Millisecond
			target := filepath.Join(cfg.RootDir, "meeting.md")
			writeFile(t, target, "oldvenue")
			st := newRealStore(t)
			svc := mustNewIngestService(t, cfg, st)
			state := appstate.NewIndexingState(appstate.ModeIncremental)
			svc.SetIndexingState(state)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			pauseAndChange(t, svc, state, target, change, cfg.IngestWatchDebounce)
			startWatcher(t, ctx, svc)
			waitFor(t, "watch startup", func() bool { return state.Snapshot().WatchActive })
			if err := svc.Run(ctx); err != nil {
				t.Fatal(err)
			}
			if state.Snapshot().Running {
				t.Error("idle scan reported as running")
			}
			waitFor(t, "search to reflect the "+change, func() bool {
				before, err := st.SearchBM25(ctx, "oldvenue", 5, "")
				if err != nil {
					t.Fatal(err)
				}
				if change == "rename" {
					return len(before) == 1 && before[0].RelPath == "moved.md"
				}
				if change == "delete" {
					return len(before) == 0
				}
				after, err := st.SearchBM25(ctx, "newvenue", 5, "")
				if err != nil {
					t.Fatal(err)
				}
				return len(before) == 0 && len(after) == 1 && after[0].RelPath == "meeting.md"
			})
			if change != "delete" {
				assertWatchedCitation(t, cfg, st, change)
			}
		})
	}
}

func assertWatchedCitation(t *testing.T, cfg config.Config, st *store.SQLiteStore, change string) {
	t.Helper()
	term := "newvenue"
	if change == "rename" {
		term = "oldvenue"
	}
	hits, err := st.SearchBM25(t.Context(), term, 5, "")
	if err != nil || len(hits) != 1 {
		t.Fatalf("search after %s: %v, %v", change, hits, err)
	}
	svc := retrieval.NewService(st, nil, nil, nil)
	svc.SetRootDir(cfg.RootDir)
	svc.SetStateDir(cfg.StateDir)
	text, err := svc.OpenFile(t.Context(), hits[0].RelPath, hits[0].Span, 1000)
	if err != nil || strings.TrimSpace(text) != term {
		t.Fatalf("open citation after %s: %q, %v", change, text, err)
	}
}

func changeWatchedPath(t *testing.T, target, change string) {
	t.Helper()
	switch change {
	case "edit":
		writeFile(t, target, "newvenue")
	case "rename":
		if err := os.Rename(target, filepath.Join(filepath.Dir(target), "moved.md")); err != nil {
			t.Fatal(err)
		}
	case "delete":
		if err := os.Remove(target); err != nil {
			t.Fatal(err)
		}
	}
}

func pauseAndChange(t *testing.T, svc *ingest.Service, state *appstate.IndexingState, target, change string, debounce time.Duration) {
	t.Helper()
	var paused atomic.Bool
	t.Cleanup(func() {
		if !paused.Load() {
			t.Error("initial scan never paused")
		}
	})
	edited := make(chan struct{}, 1)
	svc.SetOnDocumentContentHash(func(path, hash string) {
		if path == "meeting.md" && hash == "" && paused.CompareAndSwap(false, true) {
			if !state.Snapshot().Running {
				t.Error("scan not reported as running")
			}
			changeWatchedPath(t, target, change)
			// Give the worker time to consume the event. The final assertion
			// waits for the actual search result, independent of timing.
			select {
			case <-edited:
				t.Error("watcher published an edit before the initial scan finished")
			case <-time.After(10 * debounce):
			}
		}
		if hash == ingest.ComputeContentHash([]byte("newvenue")) {
			select {
			case edited <- struct{}{}:
			default:
			}
		}
	})
}

// A safety rescan waiting behind another writer must not change its progress
// or mark it idle if the rescan is cancelled before it can start.
func TestCancelledQueuedScanLeavesActiveProgressAlone(t *testing.T) {
	cfg := config.Config{RootDir: testutil.TempDir(t), StateDir: testutil.TempDir(t), STTProvider: "off"}
	svc := mustNewIngestService(t, cfg, newRealStore(t))
	state := appstate.NewIndexingState(appstate.ModeFull)
	state.SetRunning(true)
	state.AddScanned(3)
	svc.SetIndexingState(state)
	release := svc.HoldIndexWriteForTest()
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- svc.Run(ctx) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("queued scan returned %v, want deadline exceeded", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queued scan did not honor cancellation")
	}
	if snap := state.Snapshot(); !snap.Running || snap.Mode != appstate.ModeFull || snap.Scanned != 3 {
		t.Fatalf("waiting scan changed the active scan's progress: %+v", snap)
	}
}

// Changing only .gitignore requests a full rescan through the same worker
// as the safety timer. The untouched file is visited only by that scan.
func TestWatchRescanReportsRunning(t *testing.T) {
	skipOnWindows(t, "uses POSIX filesystem events")
	cfg := config.Config{RootDir: testutil.TempDir(t), StateDir: testutil.TempDir(t), STTProvider: "off", IngestGitignore: true, IngestWatchDebounce: 20 * time.Millisecond}
	writeFile(t, filepath.Join(cfg.RootDir, "keep.txt"), "unchanged")
	svc := mustNewIngestService(t, cfg, newRealStore(t))
	state := appstate.NewIndexingState(appstate.ModeIncremental)
	svc.SetIndexingState(state)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := svc.Run(ctx); err != nil {
		t.Fatal(err)
	}
	observed := make(chan bool, 1)
	svc.SetOnDocumentContentHash(func(path, _ string) {
		if path == "keep.txt" {
			select {
			case observed <- state.Snapshot().Running:
			default:
			}
		}
	})
	startWatcher(t, ctx, svc)
	waitFor(t, "watch startup", func() bool { return state.Snapshot().WatchActive })
	writeFile(t, filepath.Join(cfg.RootDir, ".gitignore"), "ignored/\n")
	select {
	case running := <-observed:
		if !running {
			t.Error("watch rescan was reported as idle")
		}
	case <-ctx.Done():
		t.Fatal("watch rescan did not visit the unchanged file")
	}
	waitFor(t, "watch rescan to finish", func() bool { return !state.Snapshot().Running })
}
