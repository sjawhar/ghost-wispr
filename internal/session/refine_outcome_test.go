package session

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/stopping"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// failingTranscriber is a batch transcriber whose every call fails with err.
type failingTranscriber struct{ err error }

func (f failingTranscriber) Transcribe(context.Context, string) (transcribe.BatchResult, error) {
	return transcribe.BatchResult{}, f.err
}

// stopWaitTranscriber is a batch transcriber that closes entered when it is
// called and then waits until its context ends, as a transcription the stop
// cuts off does.
type stopWaitTranscriber struct{ entered chan struct{} }

func (s stopWaitTranscriber) Transcribe(ctx context.Context, _ string) (transcribe.BatchResult, error) {
	close(s.entered)
	<-ctx.Done()
	return transcribe.BatchResult{}, context.Cause(ctx)
}

// refinementRow is the refinement's part of session id's row.
func refinementRow(t *testing.T, db *storage.SQLiteStore, id string) string {
	t.Helper()
	var got string
	if err := db.DB().QueryRow(`SELECT refinement_status || '|' || refinement_resume || '|' || refinement_error || '|' || refinement_attempt FROM sessions WHERE id = ?`, id).Scan(&got); err != nil {
		t.Fatal(err)
	}
	return got
}

// TestRefineSessionReturnsItsOutcome fails if RefineSession returns anything
// but the outcome its attempt left on the session's row (R6, the tests
// file's I7): nil for a published refinement; an error that wraps
// ErrRefinementFailed and holds the stored refinement_error for a recorded
// failure, a claim's store error included (R9); ErrRefinementSuperseded when
// a newer start took the row; ErrRefinementWaitEnded when its context ended
// the wait for the sealed lines; the stop's error when the stop cut it off;
// and the "not configured" error with no batch transcriber. A caller that
// reads a nil return as "refined" (the Retry route, a merge's fallback
// summary) would otherwise act on a refinement that failed.
func TestRefineSessionReturnsItsOutcome(t *testing.T) {
	runParallel(t)
	const id = "20261120080131"
	for _, tc := range []struct {
		name       string
		claimFails bool // the store's claim of the refinement fails once
		// run refines the session on db with manager, and returns its error
		// and what it expects of the row after it (refinementRow).
		run func(t *testing.T, db *storage.SQLiteStore, manager *Manager, audio string) (check func(t *testing.T, err error, row string), err error)
	}{
		{"published", false, func(t *testing.T, db *storage.SQLiteStore, manager *Manager, audio string) (func(*testing.T, error, string), error) {
			manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the refined line"})
			refineErr := manager.RefineSession(context.Background(), id, audio, time.Time{})
			return func(t *testing.T, err error, row string) {
				if err != nil || !strings.HasPrefix(row, storage.RefinementCompleted+"||") {
					t.Errorf("RefineSession = %v with the row %q; want nil and completed", err, row)
				}
			}, refineErr
		}},
		{"failed", false, func(t *testing.T, db *storage.SQLiteStore, manager *Manager, audio string) (func(*testing.T, error, string), error) {
			manager.SetBatchTranscriber(failingTranscriber{err: errors.New("deepgram: 400 the model is gone")})
			refineErr := manager.RefineSession(context.Background(), id, audio, time.Time{})
			return func(t *testing.T, err error, row string) {
				sess, getErr := db.GetSession(id)
				if getErr != nil {
					t.Fatal(getErr)
				}
				if !errors.Is(err, ErrRefinementFailed) || sess.RefinementError == "" || !strings.Contains(err.Error(), sess.RefinementError) || sess.RefinementStatus != storage.RefinementFailed {
					t.Errorf("RefineSession = %v with the row %q; want ErrRefinementFailed holding the stored reason, and failed", err, row)
				}
			}, refineErr
		}},
		{"failed at the claim", true, func(t *testing.T, db *storage.SQLiteStore, manager *Manager, audio string) (func(*testing.T, error, string), error) {
			manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the refined line"})
			refineErr := manager.RefineSession(context.Background(), id, audio, time.Time{})
			return func(t *testing.T, err error, row string) {
				sess, getErr := db.GetSession(id)
				if getErr != nil {
					t.Fatal(getErr)
				}
				if !errors.Is(err, ErrRefinementFailed) || !strings.Contains(sess.RefinementError, "synthetic failure of the claim's write") || !strings.Contains(err.Error(), sess.RefinementError) {
					t.Errorf("RefineSession = %v with the row %q; want ErrRefinementFailed holding the claim's error, which the row stores", err, row)
				}
			}, refineErr
		}},
		{"superseded", false, func(t *testing.T, db *storage.SQLiteStore, manager *Manager, audio string) (func(*testing.T, error, string), error) {
			manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the refined line"})
			var newer storage.RefinementClaim
			manager.SetSessionSealedHook(func(string) error {
				if !newer.Held() {
					var err error
					if newer, err = db.StartRefinement(id, storage.OwesRefinement); err != nil {
						t.Errorf("the newer start: %v", err)
					}
				}
				return errors.New("the last ranges could not be fixed")
			})
			// Bounded: a wait that never sees the newer start ends here, and
			// returns ErrRefinementWaitEnded, not ErrRefinementSuperseded.
			ctx, cancel := context.WithTimeout(context.Background(), owedWait)
			defer cancel()
			refineErr := manager.RefineSession(ctx, id, audio, time.Time{})
			return func(t *testing.T, err error, row string) {
				if held, heldErr := db.RefinementHeld(newer); !errors.Is(err, ErrRefinementSuperseded) || heldErr != nil || !held {
					t.Errorf("RefineSession = %v with the row %q (newer start held %t, %v); want ErrRefinementSuperseded, the newer start holding the row", err, row, held, heldErr)
				}
			}, refineErr
		}},
		{"wait ended", false, func(t *testing.T, db *storage.SQLiteStore, manager *Manager, audio string) (func(*testing.T, error, string), error) {
			manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the refined line"})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			manager.SetSessionSealedHook(func(string) error {
				cancel()
				return errors.New("the last ranges could not be fixed")
			})
			refineErr := manager.RefineSession(ctx, id, audio, time.Time{})
			return func(t *testing.T, err error, row string) {
				if !errors.Is(err, ErrRefinementWaitEnded) || !strings.HasPrefix(row, storage.RefinementPending+"|seal_wait|") {
					t.Errorf("RefineSession = %v with the row %q; want ErrRefinementWaitEnded, and the refinement still owed (seal_wait)", err, row)
				}
			}, refineErr
		}},
		{"cut off", false, func(t *testing.T, db *storage.SQLiteStore, manager *Manager, audio string) (func(*testing.T, error, string), error) {
			transcriber := stopWaitTranscriber{entered: make(chan struct{})}
			manager.SetBatchTranscriber(transcriber)
			go func() {
				<-transcriber.entered
				_ = manager.StopBackground(context.Background())
			}()
			refineErr := manager.RefineSession(context.Background(), id, audio, time.Time{})
			return func(t *testing.T, err error, row string) {
				if !errors.Is(err, stopping.ErrStopped) || !strings.HasPrefix(row, storage.RefinementRunning+"||") {
					t.Errorf("RefineSession = %v with the row %q; want the stop's error, the refinement left running for the next start", err, row)
				}
			}, refineErr
		}},
		{"not configured", false, func(t *testing.T, db *storage.SQLiteStore, manager *Manager, audio string) (func(*testing.T, error, string), error) {
			before := refinementRow(t, db, id)
			refineErr := manager.RefineSession(context.Background(), id, audio, time.Time{})
			return func(t *testing.T, err error, row string) {
				if err == nil || !strings.Contains(err.Error(), "batch transcription not configured") || row != before {
					t.Errorf("RefineSession = %v with the row %q (before %q); want the not-configured error, the row unchanged", err, row, before)
				}
			}, refineErr
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openStore(t, "outcome.db")
			audio := endedWithRecording(t, db, id)
			var store Store = db
			if tc.claimFails {
				faults := &writeFaultStore{SQLiteStore: db}
				faults.claimFailures.Store(1)
				store = faults
			}
			manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
			check, err := tc.run(t, db, manager, audio)
			check(t, err, refinementRow(t, db, id))
		})
	}
}

// TestARefinementClaimForAnotherSessionIsRefused fails if RefineSession runs
// an attempt under a claim its context carries for another session (D-11):
// the attempt would write session B's outcome under session A's number, or
// refine B with no start of its own. It must return an error that wraps
// ErrClaimForAnotherSession and leave both rows and the transcriber
// untouched.
func TestARefinementClaimForAnotherSessionIsRefused(t *testing.T) {
	runParallel(t)
	db := openStore(t, "another.db")
	const a, b = "20261120080131", "20261120090000"
	endedWithRecording(t, db, a)
	audioB := endedWithRecording(t, db, b)
	claimA, err := db.StartRefinement(a, storage.OwesRefinement)
	if err != nil {
		t.Fatal(err)
	}
	transcriber := &recordingTranscriber{}
	manager := NewManager(db, nil, nil, nil, NewDetector(time.Hour), 0)
	manager.SetBatchTranscriber(transcriber)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	beforeA, beforeB := refinementRow(t, db, a), refinementRow(t, db, b)
	for name, ctx := range map[string]context.Context{
		"the claim of A, given as B's": WithRefinementClaim(context.Background(), b, claimA),
		"the claim of A, given as A's": WithRefinementClaim(context.Background(), a, claimA),
	} {
		if err := manager.RefineSession(ctx, b, audioB, time.Time{}); !errors.Is(err, ErrClaimForAnotherSession) {
			t.Errorf("%s: RefineSession of B = %v; want ErrClaimForAnotherSession", name, err)
		}
	}
	if afterA, afterB := refinementRow(t, db, a), refinementRow(t, db, b); afterA != beforeA || afterB != beforeB {
		t.Errorf("the refused attempt changed the rows: A %q -> %q, B %q -> %q", beforeA, afterA, beforeB, afterB)
	}
	if len(transcriber.asked) != 0 {
		t.Errorf("the refused attempt transcribed %v", transcriber.asked)
	}
}
