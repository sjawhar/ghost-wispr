package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// heldFirstMarkStore is a SQLite store whose first mark of an owed
// refinement (MarkRefinementSealWait) waits until release is closed and then
// fails, as a write that stalls on the database and errors does. It closes
// entered when that first mark begins; every later mark is the store's own.
type heldFirstMarkStore struct {
	*storage.SQLiteStore
	entered, release chan struct{}
	calls            atomic.Int32
}

func (s *heldFirstMarkStore) MarkRefinementSealWait(id string) error {
	if s.calls.Add(1) == 1 {
		close(s.entered)
		<-s.release
		return errors.New("synthetic failure of the older attempt's mark")
	}
	return s.SQLiteStore.MarkRefinementSealWait(id)
}

// oneLineTranscriber is a batch transcriber that hears one line in every
// recording.
type oneLineTranscriber string

func (l oneLineTranscriber) Transcribe(context.Context, string) (transcribe.BatchResult, error) {
	return transcribe.BatchResult{Transcript: string(l), Words: []transcribe.TimestampedWord{{Text: string(l), Start: 0, End: 0.5}}}, nil
}

// supersededRefinement is an ended session with its recording on this unit,
// and a manager that refines it through a store whose first mark of the
// refinement stalls and then fails (heldFirstMarkStore): the first attempt
// at the refinement fails once a second attempt has begun.
type supersededRefinement struct {
	db      *storage.SQLiteStore
	store   *heldFirstMarkStore
	manager *session.Manager
	dir     string
	id      string
	audio   string
	started time.Time
}

const supersededLine = "the newer attempt's line"

func newSupersededRefinement(t *testing.T) *supersededRefinement {
	t.Helper()
	s := &supersededRefinement{dir: t.TempDir(), id: "20261120080131", started: time.Date(2026, 11, 20, 8, 1, 31, 0, time.UTC)}
	s.db = openTestStore(t, filepath.Join(t.TempDir(), "superseded.db"))
	s.audio = filepath.Join(s.dir, s.id+".mp3")
	if err := os.WriteFile(s.audio, []byte("recorded audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.db.CreateSession(s.id, s.started); err != nil {
		t.Fatal(err)
	}
	if err := s.db.EndSession(s.id, s.started.Add(time.Minute), s.audio, ""); err != nil {
		t.Fatal(err)
	}
	s.store = &heldFirstMarkStore{SQLiteStore: s.db, entered: make(chan struct{}), release: make(chan struct{})}
	s.manager = session.NewManager(s.store, nil, nil, nil, session.NewDetector(time.Hour), 0)
	s.manager.SetBatchTranscriber(oneLineTranscriber(supersededLine))
	t.Cleanup(func() { _ = s.manager.StopBackground(context.Background()) })
	return s
}

// refinement is the session's refinement status and refined transcript.
func (s *supersededRefinement) refinement(t *testing.T) (status, transcript string) {
	t.Helper()
	got, err := s.db.GetSession(s.id)
	if err != nil {
		t.Fatal(err)
	}
	return got.RefinementStatus, got.RefinedTranscript
}

func waitSuperseded(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("%s within 30 s", what)
	}
}

// TestAMergeWhoseRefinementWasSupersededRecordsNoFailure fails if the merge
// hook records a merged session's refinement failed, or makes its fallback
// summary, when the merge's attempt at the refinement failed after a newer
// attempt (a person's Retry) had begun and completed. The merge restores a
// removed recording through retryRefinement, which ends in RefineSession;
// its error comes back up, and the failure recorder
// (newMergedRefinementFailureRecorder) wrote failed over the newer
// attempt's completed transcript, past the manager's own check. The newer
// attempt's outcome stands, and it makes the summary itself.
func TestAMergeWhoseRefinementWasSupersededRecordsNoFailure(t *testing.T) {
	runParallel(t)
	s := newSupersededRefinement(t)
	// A merge that took a recording removed from this unit restores it
	// first, through retryRefinement (onSessionMerged).
	if _, err := s.db.DB().Exec(`UPDATE sessions SET audio_removed_at = ? WHERE id = ?`, "2026-11-20T09:00:00Z", s.id); err != nil {
		t.Fatal(err)
	}
	retry := func(ctx context.Context, id string) error {
		return s.manager.RefineSession(ctx, id, s.audio, s.started)
	}
	var summaries atomic.Int32
	summarize := func(context.Context, string, time.Time) error { summaries.Add(1); return nil }
	merged := make(chan struct{})
	go func() {
		defer close(merged)
		onSessionMerged(context.Background(), s.db, s.manager.RefineSession, summarize, retry, newMergedRefinementFailureRecorder(s.db), s.id)
	}()
	waitSuperseded(t, s.store.entered, "the merge's refinement did not try to mark itself owed")
	if err := s.manager.RefineSession(context.Background(), s.id, s.audio, s.started); err != nil {
		t.Fatalf("a person's Retry: %v", err)
	}
	if status, transcript := s.refinement(t); status != storage.RefinementCompleted || transcript != supersededLine {
		t.Fatalf("control: the person's Retry left the refinement %q with %q; want it completed with its line", status, transcript)
	}
	close(s.store.release)
	waitSuperseded(t, merged, "the merge hook did not return")
	if status, transcript := s.refinement(t); status != storage.RefinementCompleted || transcript != supersededLine {
		t.Errorf("the merge's attempt, whose mark failed after a person's Retry completed, left the refinement %q with %q; want it completed with %q: the merge's failure recorder wrote over the newer attempt", status, transcript, supersededLine)
	}
	if got := summaries.Load(); got != 0 {
		t.Errorf("the merge made %d fallback summary(ies) for a refinement whose newer attempt completed and summarizes it; want none", got)
	}
}

// TestARetryWhoseRefinementWasSupersededLeavesNoFailureWarning fails if a
// Retry press whose attempt at the refinement failed after a newer press
// had begun and completed leaves "Retry refinement failed" on /api/status.
// Every press goes through retryRefinement, whose warning outlives the
// newer press that cleared it: the page would warn of a failure the
// session's refinement does not have.
func TestARetryWhoseRefinementWasSupersededLeavesNoFailureWarning(t *testing.T) {
	runParallel(t)
	s := newSupersededRefinement(t)
	warnings := newWarningsRegistry()
	retry := retryRunner(s.db, func() string { return s.dir }, nil, s.manager.RefineSession, warnings).retryRefinement
	older := make(chan error, 1)
	go func() { older <- retry(context.Background(), s.id) }()
	waitSuperseded(t, s.store.entered, "the older press's refinement did not try to mark itself owed")
	if err := retry(context.Background(), s.id); err != nil {
		t.Fatalf("the newer press: %v", err)
	}
	if keys := warnings.KeysWithPrefix(refinementRetryWarningKeyPrefix); len(keys) != 0 {
		t.Fatalf("control: after the newer press completed, /api/status warns %v", warnings.List())
	}
	close(s.store.release)
	select {
	case err := <-older:
		if err == nil {
			t.Fatal("control: the older press, whose mark failed, returned no error")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the older press did not return within 30 s")
	}
	if keys := warnings.KeysWithPrefix(refinementRetryWarningKeyPrefix); len(keys) != 0 {
		t.Errorf("after the older press, whose mark failed once the newer press had completed, /api/status warns %v; want no warning: the newer press's refinement completed", warnings.List())
	}
	if status, transcript := s.refinement(t); status != storage.RefinementCompleted || transcript != supersededLine {
		t.Errorf("the refinement is %q with %q after both presses; want it completed with %q", status, transcript, supersededLine)
	}
}
