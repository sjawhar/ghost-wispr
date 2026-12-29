package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// recordingAt is a recorder that saves each session's recording as a
// synthetic file in dir, named after the session, and returns its path.
type recordingAt struct{ dir string }

func (*recordingAt) StartSession(string) error     { return nil }
func (*recordingAt) StartTestSession(string) error { return nil }
func (r *recordingAt) EndSession(id string) (string, error) {
	path := filepath.Join(r.dir, id+".mp3")
	return path, os.WriteFile(path, []byte("synthetic fixture; no room audio"), 0o600)
}
func (*recordingAt) DiscardUnsaved() string            { return "" }
func (*recordingAt) HoldPreroll(time.Duration)         {}
func (*recordingAt) ReleasePreroll()                   {}
func (*recordingAt) SetLookback(time.Duration)         {}
func (*recordingAt) Pending() time.Duration            { return 0 }
func (*recordingAt) SinceClose() (time.Duration, bool) { return 0, true }

// sealedLines is a sealed hook (session.Manager.SetSessionSealedHook) that
// reports an error for its first `failures` calls, as the roster of joined
// agents does while a join of the meeting is still open, and records each
// call with how many recordings transcriber had transcribed by then.
type sealedLines struct {
	mu          sync.Mutex
	failures    int
	calls       []int
	called      chan struct{}
	transcriber *transcriptions
}

func newSealedLines(failures int, transcriber *transcriptions) *sealedLines {
	return &sealedLines{failures: failures, called: make(chan struct{}, 64), transcriber: transcriber}
}

func (s *sealedLines) seal(string) error {
	s.mu.Lock()
	s.calls = append(s.calls, len(s.transcriber.list()))
	fail := len(s.calls) <= s.failures
	s.mu.Unlock()
	select {
	case s.called <- struct{}{}:
	default: // waitCalls counts no more than the buffer holds
	}
	if fail {
		return errors.New("a join of the meeting is still open")
	}
	return nil
}

func (s *sealedLines) transcribedAtEachCall() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

// waitCalls waits until the hook has been called n times.
func (s *sealedLines) waitCalls(t *testing.T, n int) {
	t.Helper()
	for range n {
		select {
		case <-s.called:
		case <-time.After(10 * time.Second):
			t.Fatalf("the sealed hook was not called %d times within 10 s", n)
		}
	}
}

// startSealed is start with the roster's sealed hook set on the manager
// before the start's retries begin, as main sets it (startJoinedAgents), and
// with a recorder that saves recordings in dir.
func startSealed(ctx context.Context, t *testing.T, store *storage.SQLiteStore, dir string, transcriber transcribe.BatchTranscriber, sealed func(string) error) *app {
	t.Helper()
	recovery := recoverAtStart(store)
	manager := session.NewManager(store, &recordingAt{dir: dir}, nil, nil, session.NewDetector(time.Hour), 0)
	manager.SetBatchTranscriber(transcriber)
	manager.SetSessionSealedHook(sealed)
	warnings := newWarningsRegistry()
	retry := retryRunner(store, func() string { return dir }, func(context.Context, storage.Session) (deletionRecordingSet, error) {
		return deletionRecordingSet{}, errors.New("the recording is on this unit: nothing to restore")
	}, manager.RefineSession, warnings).retryRefinement
	ctx, cancel := context.WithCancel(ctx)
	recovery.retry(ctx, warnings, retry)
	a := &app{t: t, recovery: recovery, manager: manager, warnings: warnings, cancel: cancel}
	t.Cleanup(cancel)
	return a
}

// meeting starts a session on a's manager and ends it, and returns its id
// and the name of its recording.
func (a *app) meeting() (id, recording string) {
	a.t.Helper()
	id, err := a.manager.ManualStartSession(a.t.Context(), "")
	if err != nil {
		a.t.Fatal(err)
	}
	if err := a.manager.ForceEndSession(a.t.Context()); err != nil {
		a.t.Fatal(err)
	}
	return id, id + ".mp3"
}

// TestARefinementAStopFoundWaitingForTheSealedLinesRunsAtTheNextStart fails
// if a meeting's refinement, which waits to start while the roster of joined
// agents cannot seal the meeting's lines, is not run at the next start when
// the stop comes during that wait, or is run more than once, or before the
// sealed hook reports the lines sealed. Before, the refinement stayed pending
// and no start ran it: the start retries only a refinement a stop cut off,
// and one that never started was not taken for one. It also fails if the
// start runs the refinement of a session that is merely pending, which no
// stop cut off.
func TestARefinementAStopFoundWaitingForTheSealedLinesRunsAtTheNextStart(t *testing.T) {
	runParallel(t)
	dir := t.TempDir()
	store := openResumeStore(t, filepath.Join(dir, "sealwait.db"))
	transcriber := &transcriptions{}
	// A session the stop did not cut off: ended, its refinement pending.
	const bystander = "20261120000356"
	endedResumeSession(t, store, dir, bystander)

	// The first run: the hook never reports the meeting's lines sealed, and
	// the stop comes while the refinement waits for it.
	never := newSealedLines(1<<30, transcriber)
	first := startSealed(t.Context(), t, store, dir, transcriber, never.seal)
	first.settle()
	id, recording := first.meeting()
	never.waitCalls(t, 2) // the end's call, and one by the wait
	first.stop(2*time.Second, lifecyclePublishWait)
	if got := transcriber.list(); len(got) != 0 {
		t.Fatalf("the first run transcribed %v, while the sealed hook never reported the lines sealed", got)
	}
	if got := refinementOf(t, store, id).RefinementStatus; got != storage.RefinementPending {
		t.Fatalf("control: after the stop the meeting's refinement is %q, want pending: it never started", got)
	}

	// The next start: the hook reports the lines sealed.
	sealed := newSealedLines(0, transcriber)
	next := startSealed(t.Context(), t, store, dir, transcriber, sealed.seal)
	next.settle()
	next.stop(2*time.Second, lifecyclePublishWait)
	if got := transcriber.list(); !slices.Equal(got, []string{recording}) {
		t.Fatalf("after the next start the app transcribed %v, want the meeting's recording %s once", got, recording)
	}
	if calls := sealed.transcribedAtEachCall(); len(calls) == 0 || calls[0] != 0 {
		t.Fatalf("the next start's retry called the sealed hook at %v transcriptions, want its first call before the refinement", calls)
	}
	if got := refinementOf(t, store, id).RefinementStatus; got != storage.RefinementCompleted {
		t.Fatalf("after the next start the meeting's refinement is %q, want completed", got)
	}
	if got := refinementOf(t, store, bystander).RefinementStatus; got != storage.RefinementPending {
		t.Fatalf("the session no stop cut off has refinement %q, want it left pending", got)
	}

	// A third start retries nothing.
	third := startSealed(t.Context(), t, store, dir, transcriber, sealed.seal)
	third.settle()
	third.stop(2*time.Second, lifecyclePublishWait)
	if got := transcriber.list(); !slices.Equal(got, []string{recording}) {
		t.Fatalf("after a third start the app transcribed %v, want the meeting's recording %s once", got, recording)
	}
}

// TestARefinementThatWaitedForTheSealedLinesAndRanIsNotRetried fails if the
// next start retries a meeting's refinement that waited for the roster to
// seal its lines, then ran and completed before the stop: the refinement's
// claim clears the mark of the wait.
func TestARefinementThatWaitedForTheSealedLinesAndRanIsNotRetried(t *testing.T) {
	runParallel(t)
	dir := t.TempDir()
	store := openResumeStore(t, filepath.Join(dir, "sealran.db"))
	transcriber := &transcriptions{}
	once := newSealedLines(1, transcriber)
	first := startSealed(t.Context(), t, store, dir, transcriber, once.seal)
	first.settle()
	id, recording := first.meeting()
	deadline := time.Now().Add(10 * time.Second)
	for refinementOf(t, store, id).RefinementStatus != storage.RefinementCompleted {
		if time.Now().After(deadline) {
			t.Fatalf("the meeting's refinement is %q 10 s after its end, want completed once the hook reported the lines sealed", refinementOf(t, store, id).RefinementStatus)
		}
		time.Sleep(20 * time.Millisecond)
	}
	first.stop(2*time.Second, lifecyclePublishWait)
	if calls := once.transcribedAtEachCall(); len(calls) < 2 {
		t.Fatalf("control: the sealed hook was called %d times, want the end's failed call and the wait's", len(calls))
	}

	next := startSealed(t.Context(), t, store, dir, transcriber, newSealedLines(0, transcriber).seal)
	next.settle()
	next.stop(2*time.Second, lifecyclePublishWait)
	if got := transcriber.list(); !slices.Equal(got, []string{recording}) {
		t.Fatalf("after the next start the app transcribed %v, want the meeting's recording %s once", got, recording)
	}
}

// refinedOnceAtTheNextStart runs the next start, with a sealed hook that
// reports the lines sealed at once, then a third start. It fails the test
// unless the next start refines meeting id's recording exactly once, after
// the hook's first call, and the third refines nothing more and owes nothing.
func refinedOnceAtTheNextStart(t *testing.T, store *storage.SQLiteStore, dir string, transcriber *transcriptions, id, recording string) {
	t.Helper()
	sealed := newSealedLines(0, transcriber)
	next := startSealed(t.Context(), t, store, dir, transcriber, sealed.seal)
	next.settle()
	next.stop(2*time.Second, lifecyclePublishWait)
	if got := transcriber.list(); !slices.Equal(got, []string{recording}) {
		t.Fatalf("after the next start the app transcribed %v, want the meeting's recording %s once", got, recording)
	}
	if calls := sealed.transcribedAtEachCall(); len(calls) == 0 || calls[0] != 0 {
		t.Fatalf("the next start's retry called the sealed hook at %v transcriptions, want its first call before the refinement", calls)
	}
	if got := refinementOf(t, store, id).RefinementStatus; got != storage.RefinementCompleted {
		t.Fatalf("after the next start the meeting's refinement is %q, want completed", got)
	}
	if w := retryWarning(next.warnings, id); w != "" {
		t.Fatalf("after the next start a Retry warning remains: %q", w)
	}
	third := startSealed(t.Context(), t, store, dir, transcriber, sealed.seal)
	third.settle()
	third.stop(2*time.Second, lifecyclePublishWait)
	if got := transcriber.list(); !slices.Equal(got, []string{recording}) {
		t.Fatalf("after a third start the app transcribed %v, want the meeting's recording %s once", got, recording)
	}
	if pending, exhausted, err := store.RefinementResumes(); err != nil || len(pending)+len(exhausted) != 0 {
		t.Fatalf("after a third start the store still owes pending %v and exhausted %v (%v)", pending, exhausted, err)
	}
}

// TestAnEndAfterTheStopIsRefinedAtTheNextStart fails if a meeting that ends
// once the stop has refused new background work is not refined at the next
// start, or is refined more than once, or before the sealed hook reports its
// lines sealed. An end under way when the stop comes can end so: the stop
// (StopBackground) refuses the end's refinement, which never starts. Before,
// an end whose lines the hook reported sealed at once left no mark of that
// refinement, so it stayed pending and no start ran it. It breaks if the end
// does not mark the refinement the stop refused for the next start
// (MarkRefinementSealWait), with the lines sealed or not, or if only the
// refused work itself writes that mark.
func TestAnEndAfterTheStopIsRefinedAtTheNextStart(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name     string
		failures int // how many calls of the first run's sealed hook fail
	}{
		{name: "lines sealed at the end"},
		{name: "lines not sealed at the end", failures: 1 << 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store := openResumeStore(t, filepath.Join(dir, "late.db"))
			transcriber := &transcriptions{}
			first := startSealed(t.Context(), t, store, dir, transcriber, newSealedLines(tc.failures, transcriber).seal)
			first.settle()
			id, err := first.manager.ManualStartSession(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			if err := first.manager.StopBackground(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := first.manager.ForceEndSession(t.Context()); err != nil {
				t.Fatal(err)
			}
			first.stop(2*time.Second, lifecyclePublishWait)
			if got := transcriber.list(); len(got) != 0 {
				t.Fatalf("control: the first run transcribed %v after its background work was stopped", got)
			}
			if got := refinementOf(t, store, id).RefinementStatus; got != storage.RefinementPending {
				t.Fatalf("control: after the stop the meeting's refinement is %q, want pending: it never started", got)
			}
			refinedOnceAtTheNextStart(t, store, dir, transcriber, id, id+".mp3")
		})
	}
}
