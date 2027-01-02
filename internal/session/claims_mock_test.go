package session

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// Claims can be made only by storage's starts, so storeMock gets each claim
// it hands out from a start on a real store kept for that alone (minter): one
// row there per session of each mock. A claim then names that row, which
// storeMock maps back to its own session, and storeMock compares a claim it
// is given with the newest it handed out for the session, as the store
// compares the numbers on the row.
var (
	mintMu   sync.Mutex
	minter   *storage.SQLiteStore
	mintErr  error
	mintSeq  int
	mintOnce sync.Once
)

// The minter opens before any test, so no synctest bubble owns its
// connections. Every call on it holds mintMu, so no goroutine waits inside
// database/sql for its one connection: a goroutine in a synctest bubble that
// waits there waits on a channel of its bubble, which a call outside the
// bubble (a summary an earlier test left running) holds, and the bubble then
// ends as a deadlock. A wait on mintMu is not one. The lock order is s.mu,
// then mintMu.
func init() { _, _ = mintStore() }

// startedForTest starts an attempt at session id's refinement on store, as an
// end or RefineSession starts one, and returns its claim.
func startedForTest(t *testing.T, store Store, id string) storage.RefinementClaim {
	t.Helper()
	claim, err := store.StartRefinement(id, storage.OwesRefinement)
	if err != nil {
		t.Fatalf("start the refinement of session %s: %v", id, err)
	}
	return claim
}

// mintStore is the store the mocks' claims come from.
func mintStore() (*storage.SQLiteStore, error) {
	mintOnce.Do(func() {
		dir, err := os.MkdirTemp("", "session-mock-claims-")
		if err != nil {
			mintErr = err
			return
		}
		minter, mintErr = storage.NewSQLiteStore(filepath.Join(dir, "claims.db"))
	})
	return minter, mintErr
}

// mintRow returns the minter row of storeMock session id, made on first use.
// s.mu is held.
func (s *storeMock) mintRow(id string) (string, *storage.SQLiteStore, error) {
	store, err := mintStore()
	if err != nil {
		return "", nil, err
	}
	if row, ok := s.mintRows[id]; ok {
		return row, store, nil
	}
	mintMu.Lock()
	defer mintMu.Unlock()
	mintSeq++
	row := fmt.Sprintf("mint-%d", mintSeq)
	started := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := store.CreateSession(row, started); err != nil {
		return "", nil, err
	}
	if err := store.EndSession(row, started.Add(time.Minute), "/mint/"+row+".mp3", "", storage.OwesRefinement); err != nil {
		return "", nil, err
	}
	s.mintRows[id] = row
	s.mintSessions[row] = id
	return row, store, nil
}

// mintSummary returns a new summary claim for session id, which is then the
// newest. s.mu is held.
func (s *storeMock) mintSummary(id string) (storage.SummaryClaim, error) {
	row, store, err := s.mintRow(id)
	if err != nil {
		return storage.SummaryClaim{}, err
	}
	mintMu.Lock()
	claim, err := store.StartSummary(row, nil)
	mintMu.Unlock()
	if err != nil {
		return storage.SummaryClaim{}, err
	}
	s.summaryClaims[id] = claim
	s.summaryClaimGeneration[id] = s.canonicalizeGeneration[id]
	s.summaryStatus[id] = storage.SummaryRunning
	if s.summaryAttempts == nil {
		s.summaryAttempts = map[string]int{}
	}
	s.summaryAttempts[id]++
	return claim, nil
}

// StartRefinement starts an attempt at the session's refinement, as the
// store does: refused while it runs, or for a test session; it takes the
// summary from a summary that runs. It logs "start <id>".
func (s *storeMock) StartRefinement(id string, _ ...storage.EndOption) (storage.RefinementClaim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sealWaitLog = append(s.sealWaitLog, "start "+id)
	if s.startRefinementErr != nil {
		return storage.RefinementClaim{}, s.startRefinementErr
	}
	if s.refinementStatus[id] == storage.RefinementRunning {
		return storage.RefinementClaim{}, storage.ErrRefinementRunning
	}
	if s.test[id] {
		return storage.RefinementClaim{}, storage.ErrRefinementNotOwed
	}
	row, store, err := s.mintRow(id)
	if err != nil {
		return storage.RefinementClaim{}, err
	}
	mintMu.Lock()
	claim, err := store.StartRefinement(row, storage.OwesRefinement)
	mintMu.Unlock()
	if err != nil {
		return storage.RefinementClaim{}, err
	}
	s.refinementClaims[id] = claim
	// The start takes the summary's number: no summary claim handed out
	// before is the newest now, and none is the zero claim.
	s.summaryClaims[id] = storage.SummaryClaim{}
	return claim, nil
}

// session returns the storeMock session claim's minter row stands for.
// s.mu is held.
func (s *storeMock) session(row string) string { return s.mintSessions[row] }

// RefinementHeld reports whether claim is the newest start of its session's
// refinement.
func (s *storeMock) RefinementHeld(claim storage.RefinementClaim) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.session(claim.SessionID())
	return id != "" && s.refinementClaims[id] == claim, nil
}

// ClaimRefinement claims the refinement under claim only while the session
// still names audioPath, as the real store does. It logs "claim <id>".
func (s *storeMock) ClaimRefinement(claim storage.RefinementClaim, audioPath string) (storage.RefinementClaim, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.session(claim.SessionID())
	s.sealWaitLog = append(s.sealWaitLog, "claim "+id)
	if id == "" || s.refinementClaims[id] != claim {
		return storage.RefinementClaim{}, false, storage.ErrSuperseded
	}
	if audioPath == "" || s.audio[id] != audioPath || s.test[id] || s.refinementStatus[id] == storage.RefinementRunning {
		return claim, false, nil
	}
	s.refinementStatus[id] = storage.RefinementRunning
	delete(s.refinedTranscript, id)
	s.claimGeneration[id] = s.canonicalizeGeneration[id]
	return claim, true, nil
}

// PublishRefinement publishes the refinement under claim while it runs at
// the generation claimed, and starts the summary, as the store does.
func (s *storeMock) PublishRefinement(claim storage.RefinementClaim, transcript, model string, _ []storage.RefinedWord, segments []storage.RefinedSegment) (int, storage.SummaryClaim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.session(claim.SessionID())
	if id == "" || s.refinementClaims[id] != claim || s.refinementStatus[id] != storage.RefinementRunning || s.claimGeneration[id] != s.canonicalizeGeneration[id] {
		return 0, storage.SummaryClaim{}, storage.ErrSuperseded
	}
	s.refinementStatus[id] = storage.RefinementCompleted
	s.refinementModel[id] = model
	s.refinedTranscript[id] = transcript
	s.canonicalTranscript[id] = transcript
	s.transcriptSource[id] = storage.TranscriptSourceRefined
	s.refinementError[id] = ""
	s.segments[id] = make([]transcribe.Segment, len(segments))
	for i, segment := range segments {
		s.segments[id][i] = transcribe.Segment{
			Speaker: segment.Speaker, Text: segment.Text, StartTime: segment.Start, EndTime: segment.End,
			TranscriptRevision: 1, RecordingPath: segment.RecordingPath, RecordingSHA256: segment.RecordingSHA256,
		}
	}
	summaryClaim, err := s.mintSummary(id)
	if err != nil {
		return 0, storage.SummaryClaim{}, err
	}
	return 1, summaryClaim, nil
}

// FailRefinement records the refinement failed under claim, and why, and
// starts the summary when one is owed, as the store does.
func (s *storeMock) FailRefinement(claim storage.RefinementClaim, reason string) (storage.SummaryClaim, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.session(claim.SessionID())
	if id == "" || s.refinementClaims[id] != claim {
		return storage.SummaryClaim{}, false, storage.ErrSuperseded
	}
	wasRunning := s.refinementStatus[id] == storage.RefinementRunning
	if wasRunning || s.refinementStatus[id] == storage.RefinementPending {
		s.refinementStatus[id] = storage.RefinementFailed
	}
	s.refinementError[id] = reason
	if !wasRunning && s.summaryStatus[id] == storage.SummaryCompleted {
		return storage.SummaryClaim{}, false, nil
	}
	summaryClaim, err := s.mintSummary(id)
	if err != nil {
		return storage.SummaryClaim{}, false, err
	}
	return summaryClaim, true, nil
}

// StartSummary starts the summary, as the store does; under a refinement
// claim, only while that claim holds the refinement and it is pending or
// running.
func (s *storeMock) StartSummary(id string, under *storage.RefinementClaim) (storage.SummaryClaim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.startSummaryErr != nil {
		return storage.SummaryClaim{}, s.startSummaryErr
	}
	if under != nil && (s.refinementClaims[id] != *under || !slices.Contains([]string{storage.RefinementPending, storage.RefinementRunning}, s.refinementStatus[id])) {
		return storage.SummaryClaim{}, sql.ErrNoRows
	}
	return s.mintSummary(id)
}

// heldSummary reports whether claim is the newest summary start of its
// session, running or pending, and returns the session. s.mu is held.
func (s *storeMock) heldSummary(claim storage.SummaryClaim) (string, bool) {
	id := s.session(claim.SessionID())
	status := s.summaryStatus[id]
	return id, id != "" && s.summaryClaims[id] == claim && (status == storage.SummaryRunning || status == storage.SummaryPending)
}

// UpdateSummary stores the summary under claim at read's generation, as the
// store does.
func (s *storeMock) UpdateSummary(claim storage.SummaryClaim, read storage.SummaryRead, f storage.SummaryFields) error { //nolint:gocritic // hugeParam: it implements the store method, which takes the fields by value
	s.mu.Lock()
	id, held := s.heldSummary(claim)
	s.mu.Unlock()
	if !held {
		return sql.ErrNoRows
	}
	return s.storeSummaryAt(id, f, read.Generation)
}

// FailSummary fails the summary under claim at the generation its start
// read, as the store does.
func (s *storeMock) FailSummary(claim storage.SummaryClaim, errMsg string) (storage.Session, error) {
	s.mu.Lock()
	id, held := s.heldSummary(claim)
	generation := s.summaryClaimGeneration[id]
	s.mu.Unlock()
	if !held {
		return storage.Session{}, sql.ErrNoRows
	}
	return s.failSummaryAt(id, errMsg, generation)
}

// ReleaseSummary puts the summary back to pending while claim is its newest
// start and it runs, as the store does.
func (s *storeMock) ReleaseSummary(claim storage.SummaryClaim) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.session(claim.SessionID())
	if id == "" || s.summaryClaims[id] != claim || s.summaryStatus[id] != storage.SummaryRunning {
		return false, nil
	}
	s.summaryStatus[id] = storage.SummaryPending
	return true, nil
}

// ReleaseRefinementSummary puts back to pending a summary that was running
// when claim's start took its number, while no summary start came since, as
// the store does.
func (s *storeMock) ReleaseRefinementSummary(claim storage.RefinementClaim) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.session(claim.SessionID())
	if id == "" || s.refinementClaims[id] != claim || s.summaryClaims[id] != (storage.SummaryClaim{}) || s.summaryStatus[id] != storage.SummaryRunning {
		return false, nil
	}
	s.summaryStatus[id] = storage.SummaryPending
	return true, nil
}
