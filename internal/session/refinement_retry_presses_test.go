package session

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// signalledMarks is a SQLite store that signals marked once each start of a
// refinement attempt (StartRefinement, which takes the attempt's number and
// writes its mark) is written: the RefineSession that wrote it has begun its
// attempt by then.
type signalledMarks struct {
	*storage.SQLiteStore
	marked chan struct{}
}

func (s *signalledMarks) StartRefinement(id string, opts ...storage.EndOption) (storage.RefinementClaim, error) {
	claim, err := s.SQLiteStore.StartRefinement(id, opts...)
	s.marked <- struct{}{}
	return claim, err
}

// TestTwoRetriesDuringTheSealedWaitRunOneRefinement fails if two Retry
// presses while a session's refinement waits for its lines to be sealed run
// two refinements. The page offers Retry for a failed refinement while it
// waits (the status stays failed until the claim), and the Retry route
// starts each press in its own goroutine (internal/server), so each press is
// a RefineSession of its own. The older attempt gives way to the newer one,
// and returns ErrRefinementSuperseded; the session is refined once.
func TestTwoRetriesDuringTheSealedWaitRunOneRefinement(t *testing.T) {
	runParallel(t)
	db := openStore(t, "retries.db")
	const id = "20261120080131"
	audio := endedWithRecording(t, db, id)
	store := &signalledMarks{SQLiteStore: db, marked: make(chan struct{}, 2)}
	manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	refining := make(chan string, 2)
	manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the refined line", calledPath: refining})
	var sealed atomic.Bool
	asked := make(chan struct{}, 64)
	manager.SetSessionSealedHook(func(string) error {
		select {
		case asked <- struct{}{}:
		default:
		}
		if sealed.Load() {
			return nil
		}
		return errors.New("the last ranges could not be fixed")
	})

	returned := make(chan error, 2)
	press := func() { returned <- manager.RefineSession(context.Background(), id, audio, time.Time{}) }
	go press()
	waitR3(t, store.marked, "the first Retry's refinement was not marked owed")
	waitR3(t, asked, "the first Retry's refinement did not ask the sealed hook")
	go press()
	waitR3(t, store.marked, "the second Retry's refinement was not marked owed")
	sealed.Store(true)
	var refined, gaveWay int
	for range 2 {
		select {
		case err := <-returned:
			switch {
			case err == nil:
				refined++
			case errors.Is(err, ErrRefinementSuperseded):
				gaveWay++
			default:
				t.Fatalf("a Retry's refinement: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("a Retry's refinement did not return once the sealed hook reported the lines sealed")
		}
	}
	if refined != 1 || gaveWay != 1 {
		t.Errorf("of two Retry presses, %d returned nil and %d gave way (ErrRefinementSuperseded); want one of each", refined, gaveWay)
	}
	if got := len(refining); got != 1 {
		t.Errorf("two Retry presses while the refinement waited for the sealed hook ran %d refinements; want one", got)
	}
	session, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if session.RefinementStatus != storage.RefinementCompleted || session.RefinedTranscript != "the refined line" {
		t.Errorf("control: the refinement is %q with %q; want it completed with the refined line", session.RefinementStatus, session.RefinedTranscript)
	}
}

// TestARetryThatOvertakesAnAttemptBetweenItsSealAndItsClaimRunsOnce fails if
// an attempt whose sealed hook has reported the lines sealed, and which a
// newer attempt overtakes before its claim, still claims and refines: the
// session would be refined twice. The wait gives way only before a call of
// the hook (awaitSessionSealed), so here the claim's own check
// (runBatchRefinement) is all that stops the older attempt. The first Retry
// is held in the call of the hook that reports the lines sealed; a second
// Retry begins, refines and returns; then the first goes on, and must give
// way, returning ErrRefinementSuperseded. The second Retry's one refinement
// is the control that the session is refined.
func TestARetryThatOvertakesAnAttemptBetweenItsSealAndItsClaimRunsOnce(t *testing.T) {
	runParallel(t)
	db := openStore(t, "overtaken-at-claim.db")
	const id = "20261120080131"
	audio := endedWithRecording(t, db, id)
	manager := NewManager(db, nil, nil, nil, NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	refining := make(chan string, 2)
	manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the refined line", calledPath: refining})
	held, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	manager.SetSessionSealedHook(func(string) error {
		if calls.Add(1) == 1 {
			close(held)
			<-release
		}
		return nil
	})

	first := make(chan error, 1)
	go func() { first <- manager.RefineSession(context.Background(), id, audio, time.Time{}) }()
	waitR3(t, held, "the first Retry's refinement did not call the sealed hook")
	if err := manager.RefineSession(context.Background(), id, audio, time.Time{}); err != nil {
		t.Fatalf("the second Retry's refinement: %v", err)
	}
	if got := len(refining); got != 1 {
		t.Fatalf("control: the second Retry, the newest attempt, ran %d refinements; want one", got)
	}
	close(release)
	select {
	case err := <-first:
		if !errors.Is(err, ErrRefinementSuperseded) {
			t.Fatalf("the first Retry's refinement, overtaken at its claim, returned %v; want an error that wraps ErrRefinementSuperseded", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the first Retry's refinement did not return once its sealed hook reported the lines sealed")
	}
	if got := len(refining); got != 1 {
		t.Errorf("a Retry overtaken between its sealed hook and its claim refined the session too: %d refinements; want one, the newer Retry's", got)
	}
	session, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if session.RefinementStatus != storage.RefinementCompleted || session.RefinedTranscript != "the refined line" {
		t.Errorf("control: the refinement is %q with %q; want it completed with the refined line", session.RefinementStatus, session.RefinedTranscript)
	}
}
