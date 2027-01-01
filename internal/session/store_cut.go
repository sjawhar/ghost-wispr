package session

import (
	"context"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// cutStore is the store the manager calls (db). Once StopBackground's limit
// has cut the ends (cut is done) it starts no call of the store it wraps, on
// any path: a flush, a session end, its words, its segment count, its
// discard, a summary or a refinement. Each such call returns errStoreCut
// instead, as the store closes once the stop returns. A call already under
// way goes on.
type cutStore struct {
	store Store
	cut   context.Context
}

// db is the store every call of the manager's goes through: m.store, which
// takes no call once the stop's limit has cut the ends (cutStore).
func (m *Manager) db() cutStore {
	return cutStore{store: m.store, cut: m.endsCut}
}

// refused is errStoreCut once the ends are cut, else nil.
func (s cutStore) refused() error {
	if s.cut.Err() != nil {
		return errStoreCut
	}
	return nil
}

func (s cutStore) CreateSession(id string, startedAt time.Time) error {
	if err := s.refused(); err != nil {
		return err
	}
	return s.store.CreateSession(id, startedAt)
}

func (s cutStore) CreateTestSession(id string, startedAt time.Time) error {
	if err := s.refused(); err != nil {
		return err
	}
	return s.store.CreateTestSession(id, startedAt)
}

func (s cutStore) TestSession(id string) (bool, error) {
	if err := s.refused(); err != nil {
		return false, err
	}
	return s.store.TestSession(id)
}

func (s cutStore) EndSession(id string, endedAt time.Time, audioPath, queueEvent string) error {
	if err := s.refused(); err != nil {
		return err
	}
	return s.store.EndSession(id, endedAt, audioPath, queueEvent)
}

func (s cutStore) RecordSessionClose(id string, closedAt time.Time) error {
	if err := s.refused(); err != nil {
		return err
	}
	return s.store.RecordSessionClose(id, closedAt)
}

func (s cutStore) DiscardSession(id string) error {
	if err := s.refused(); err != nil {
		return err
	}
	return s.store.DiscardSession(id)
}

//nolint:gocritic // It implements Store, whose append API passes one segment by value.
func (s cutStore) AppendSegment(sessionID string, seg transcribe.Segment) error {
	if err := s.refused(); err != nil {
		return err
	}
	return s.store.AppendSegment(sessionID, seg)
}

func (s cutStore) GetSegments(sessionID string) ([]transcribe.Segment, error) {
	if err := s.refused(); err != nil {
		return nil, err
	}
	return s.store.GetSegments(sessionID)
}

func (s cutStore) CountSegments(sessionID string) (int, error) {
	if err := s.refused(); err != nil {
		return 0, err
	}
	return s.store.CountSegments(sessionID)
}

func (s cutStore) UpdateSummaryAtRead(sessionID, title, summary, status, preset, speakerNames, model string, read storage.SummaryRead) error {
	if err := s.refused(); err != nil {
		return err
	}
	return s.store.UpdateSummaryAtRead(sessionID, title, summary, status, preset, speakerNames, model, read)
}

func (s cutStore) StartSummary(sessionID string) (int, error) {
	if err := s.refused(); err != nil {
		return 0, err
	}
	return s.store.StartSummary(sessionID)
}

func (s cutStore) StartEmptySummary(sessionID string) (int, error) {
	if err := s.refused(); err != nil {
		return 0, err
	}
	return s.store.StartEmptySummary(sessionID)
}

func (s cutStore) CompleteWithoutSummarizerAtGeneration(sessionID string, generation int) error {
	if err := s.refused(); err != nil {
		return err
	}
	return s.store.CompleteWithoutSummarizerAtGeneration(sessionID, generation)
}

func (s cutStore) ReleaseSummary(sessionID string, attempt int) (bool, error) {
	if err := s.refused(); err != nil {
		return false, err
	}
	return s.store.ReleaseSummary(sessionID, attempt)
}

func (s cutStore) FailSummaryAtGeneration(sessionID, errMsg string, generation int) (storage.Session, error) {
	if err := s.refused(); err != nil {
		return storage.Session{}, err
	}
	return s.store.FailSummaryAtGeneration(sessionID, errMsg, generation)
}

func (s cutStore) DeletionGeneration(sessionID string) (int, error) {
	if err := s.refused(); err != nil {
		return 0, err
	}
	return s.store.DeletionGeneration(sessionID)
}

func (s cutStore) UpdateRefinementAtGeneration(sessionID, transcript, status, model string, generation int) error {
	if err := s.refused(); err != nil {
		return err
	}
	return s.store.UpdateRefinementAtGeneration(sessionID, transcript, status, model, generation)
}

func (s cutStore) PublishRefinementAtGeneration(sessionID, transcript, model string, words []storage.RefinedWord, segments []storage.RefinedSegment, generation int) (int, error) {
	if err := s.refused(); err != nil {
		return 0, err
	}
	return s.store.PublishRefinementAtGeneration(sessionID, transcript, model, words, segments, generation)
}

func (s cutStore) ClaimRefinement(sessionID, audioPath string) (int, bool, error) {
	if err := s.refused(); err != nil {
		return 0, false, err
	}
	return s.store.ClaimRefinement(sessionID, audioPath)
}

func (s cutStore) GetRefinement(sessionID string) (string, string, error) {
	if err := s.refused(); err != nil {
		return "", "", err
	}
	return s.store.GetRefinement(sessionID)
}

func (s cutStore) TextDeletionSpans(recording string) ([]storage.TextDeletionSpan, error) {
	if err := s.refused(); err != nil {
		return nil, err
	}
	return s.store.TextDeletionSpans(recording)
}

func (s cutStore) UpdateTitle(sessionID, title string) error {
	if err := s.refused(); err != nil {
		return err
	}
	return s.store.UpdateTitle(sessionID, title)
}

func (s cutStore) Canonicalize(sessionID string) (string, int, error) {
	if err := s.refused(); err != nil {
		return "", 0, err
	}
	return s.store.Canonicalize(sessionID)
}

func (s cutStore) CanonicalizeForSummaryAt(sessionID string) (string, string, storage.SummaryRead, error) {
	if err := s.refused(); err != nil {
		return "", "", storage.SummaryRead{}, err
	}
	return s.store.CanonicalizeForSummaryAt(sessionID)
}
