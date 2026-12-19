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
	_, counted := s.visualSkips[state.RelPath]
	delete(s.visualSkips, state.RelPath)
	s.onDocumentSkipMu.Unlock()
	if counted {
		s.addSkipped(-1)
		s.addIndexed(1)
	}
	return nil
}

// A no_speech skip is provisional until the end-of-scan visual passes finish.
// Defer its file_skip event so an indexed video is never reported as skipped.
func (s *Service) beginVisualSkips() {
	if s.cfg.CaptionsEnabled || onscreenTextServe(s.cfg) {
		s.onDocumentSkipMu.Lock()
		s.visualSkips = make(map[string]struct{})
		s.onDocumentSkipMu.Unlock()
	}
}

func (s *Service) deferVisualSkip(path string) bool {
	s.onDocumentSkipMu.Lock()
	defer s.onDocumentSkipMu.Unlock()
	if s.visualSkips == nil {
		return false
	}
	s.visualSkips[path] = struct{}{}
	return true
}

func (s *Service) flushVisualSkips() {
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
		s.notifyDocumentSkip(model.Document{RelPath: path, DocType: "video", Status: string(model.DocumentStatusSkipped), SkipReason: model.SkipReasonNoSpeech})
	}
}
