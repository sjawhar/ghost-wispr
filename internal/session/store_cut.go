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

func (s cutStore) CreateSession(id string, startedAt time.Time, opts ...storage.CreateOption) error {
	if err := s.refused(); err != nil {
		return err
	}
	return s.store.CreateSession(id, startedAt, opts...)
}

func (s cutStore) CreateTestSession(id string, startedAt time.Time, opts ...storage.CreateOption) error {
	if err := s.refused(); err != nil {
		return err
	}
	return s.store.CreateTestSession(id, startedAt, opts...)
}

func (s cutStore) RecordingStarted(id string) error {
	if err := s.refused(); err != nil {
		return err
	}
	return s.store.RecordingStarted(id)
}

func (s cutStore) TestSession(id string) (bool, error) {
	if err := s.refused(); err != nil {
		return false, err
	}
	return s.store.TestSession(id)
}

func (s cutStore) EndSession(id string, endedAt time.Time, audioPath, queueEvent string, opts ...storage.EndOption) error {
	if err := s.refused(); err != nil {
		return err
	}
	return s.store.EndSession(id, endedAt, audioPath, queueEvent, opts...)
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

func (s cutStore) StartRefinement(sessionID string, opts ...storage.EndOption) (storage.RefinementClaim, error) {
	if err := s.refused(); err != nil {
		return storage.RefinementClaim{}, err
	}
	return s.store.StartRefinement(sessionID, opts...)
}

func (s cutStore) RefinementHeld(claim storage.RefinementClaim) (bool, error) {
	if err := s.refused(); err != nil {
		return false, err
	}
	return s.store.RefinementHeld(claim)
}

func (s cutStore) ClaimRefinement(claim storage.RefinementClaim, audioPath string) (storage.RefinementClaim, bool, error) {
	if err := s.refused(); err != nil {
		return storage.RefinementClaim{}, false, err
	}
	return s.store.ClaimRefinement(claim, audioPath)
}

func (s cutStore) PublishRefinement(claim storage.RefinementClaim, transcript, model string, words []storage.RefinedWord, segments []storage.RefinedSegment) (int, storage.SummaryClaim, error) {
	if err := s.refused(); err != nil {
		return 0, storage.SummaryClaim{}, err
	}
	return s.store.PublishRefinement(claim, transcript, model, words, segments)
}

func (s cutStore) FailRefinement(claim storage.RefinementClaim, reason string) (storage.SummaryClaim, bool, error) {
	if err := s.refused(); err != nil {
		return storage.SummaryClaim{}, false, err
	}
	return s.store.FailRefinement(claim, reason)
}

func (s cutStore) StartSummary(sessionID string, under *storage.RefinementClaim) (storage.SummaryClaim, error) {
	if err := s.refused(); err != nil {
		return storage.SummaryClaim{}, err
	}
	return s.store.StartSummary(sessionID, under)
}

func (s cutStore) UpdateSummary(claim storage.SummaryClaim, read storage.SummaryRead, f storage.SummaryFields) error { //nolint:gocritic // hugeParam: it wraps the store method, which takes the fields by value
	if err := s.refused(); err != nil {
		return err
	}
	return s.store.UpdateSummary(claim, read, f)
}

func (s cutStore) FailSummary(claim storage.SummaryClaim, errMsg string) (storage.Session, error) {
	if err := s.refused(); err != nil {
		return storage.Session{}, err
	}
	return s.store.FailSummary(claim, errMsg)
}

func (s cutStore) ReleaseSummary(claim storage.SummaryClaim) (bool, error) {
	if err := s.refused(); err != nil {
		return false, err
	}
	return s.store.ReleaseSummary(claim)
}

func (s cutStore) ReleaseRefinementSummary(claim storage.RefinementClaim) (bool, error) {
	if err := s.refused(); err != nil {
		return false, err
	}
	return s.store.ReleaseRefinementSummary(claim)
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

func (s cutStore) CanonicalizeForSummaryAt(sessionID string) (string, string, storage.SummaryRead, error) {
	if err := s.refused(); err != nil {
		return "", "", storage.SummaryRead{}, err
	}
	return s.store.CanonicalizeForSummaryAt(sessionID)
}

// ReadSession reads session id's row, when the store reads rows
// (sessionReader); ok is false for a store that reads none. Once the ends
// are cut it starts no read, and returns errStoreCut.
func (s cutStore) ReadSession(id string) (sess storage.Session, ok bool, err error) {
	reader, ok := s.store.(sessionReader)
	if !ok {
		return storage.Session{}, false, nil
	}
	if err := s.refused(); err != nil {
		return storage.Session{}, true, err
	}
	sess, err = reader.GetSession(id)
	return sess, true, err
}
