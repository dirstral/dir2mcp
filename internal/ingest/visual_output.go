package ingest

import (
	"context"
	"fmt"
	"sort"

	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/store"
)

// publishVisualOutput publishes a nonempty, screened caption or OCR result.
// Recheck the video and commit its searchable status in the same transaction
// as its chunks. A failed or empty result never promotes a silent video.
func (s *Service) publishVisualOutput(ctx context.Context, state store.VideoShotState, rep model.Representation, segments []chunkSegment) error {
	if len(segments) == 0 {
		return nil
	}
	err := s.repGen.store.WithTx(ctx, func(tx model.RepresentationStore) error {
		guard, ok := tx.(interface {
			PrepareVisualOutput(context.Context, int64, string) error
		})
		if !ok {
			return fmt.Errorf("store cannot validate visual source revision")
		}
		if err := guard.PrepareVisualOutput(ctx, state.DocID, state.ContentHash); err != nil {
			return err
		}
		repID, err := tx.UpsertRepresentation(ctx, rep)
		if err != nil {
			return fmt.Errorf("upsert %s representation: %w", rep.RepType, err)
		}
		return s.repGen.upsertChunksForRepresentationWithStore(ctx, tx, repID, "text", segments, quarantineDecision{})
	})
	if err != nil {
		return err
	}
	s.addRepresentations(1)
	s.onDocumentSkipMu.Lock()
	pending, ok := s.visualSkips[state.RelPath]
	counted := ok && pending == (visualSkipRevision{state.DocID, state.ContentHash})
	if counted {
		delete(s.visualSkips, state.RelPath)
	}
	s.onDocumentSkipMu.Unlock()
	if counted {
		s.addSkipped(-1)
		s.addIndexed(1)
	}
	return nil
}

type visualSkipRevision struct {
	docID int64
	hash  string
}

// A no_speech skip is provisional until the end-of-scan visual passes finish.
// Defer its file_skip event so an indexed video is never reported as skipped.
func (s *Service) beginVisualSkips() {
	if s.cfg.CaptionsEnabled || onscreenTextServe(s.cfg) {
		s.onDocumentSkipMu.Lock()
		s.visualSkips = make(map[string]visualSkipRevision)
		s.onDocumentSkipMu.Unlock()
	}
}

func (s *Service) deferVisualSkip(doc model.Document) bool {
	s.onDocumentSkipMu.Lock()
	defer s.onDocumentSkipMu.Unlock()
	if s.visualSkips == nil {
		return false
	}
	if _, pending := s.visualSkips[doc.RelPath]; pending {
		// A second skip at the same path replaces the pending event.
		s.addSkipped(-1)
	}
	s.visualSkips[doc.RelPath] = visualSkipRevision{doc.DocID, doc.ContentHash}
	return true
}

// A newly processed video withholds its content hash until its representations
// commit. Bind the provisional skip to that revision when the marker is saved.
func (s *Service) finalizeVisualSkip(doc model.Document) {
	if doc.DocType != "video" || !isNoSpeechSkip(doc) {
		return
	}
	s.onDocumentSkipMu.Lock()
	defer s.onDocumentSkipMu.Unlock()
	if pending, ok := s.visualSkips[doc.RelPath]; ok && pending.docID == doc.DocID && pending.hash == "" {
		s.visualSkips[doc.RelPath] = visualSkipRevision{doc.DocID, doc.ContentHash}
	}
}

func (s *Service) flushVisualSkips(ctx context.Context) {
	s.onDocumentSkipMu.Lock()
	remaining := s.visualSkips
	s.visualSkips = nil
	s.onDocumentSkipMu.Unlock()
	paths := make([]string, 0, len(remaining))
	for path := range remaining {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		// A watcher can replace a video while its visual requests are in
		// flight. The watcher accounts for its own outcome.
		doc, err := s.store.GetDocumentByPath(ctx, path)
		if err != nil || doc.Deleted || doc.DocType != "video" || !isNoSpeechSkip(doc) ||
			remaining[path] != (visualSkipRevision{doc.DocID, doc.ContentHash}) {
			s.addSkipped(-1)
			continue
		}
		s.notifyDocumentSkip(doc)
	}
}
