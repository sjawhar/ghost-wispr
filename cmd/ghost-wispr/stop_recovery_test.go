package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/logtest"
	recordingname "github.com/sjawhar/ghost-wispr/internal/recording"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/stopping"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/storage/storagetest"
	"github.com/sjawhar/ghost-wispr/internal/storeguard"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// batchFunc is a batch transcriber made of a function.
type batchFunc func(context.Context, string) (transcribe.BatchResult, error)

func (f batchFunc) Transcribe(ctx context.Context, path string) (transcribe.BatchResult, error) {
	return f(ctx, path)
}

// transcriptions is a batch transcriber that records which recordings it
// transcribed, and answers each with one word.
type transcriptions struct {
	mu   sync.Mutex
	done []string
}

func (r *transcriptions) Transcribe(_ context.Context, path string) (transcribe.BatchResult, error) {
	r.mu.Lock()
	r.done = append(r.done, filepath.Base(path))
	r.mu.Unlock()
	return transcribe.BatchResult{Model: "fixture", Words: []transcribe.TimestampedWord{{Text: "resumed", Start: 0, End: 1}}}, nil
}

func (r *transcriptions) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.done)
}

func openResumeStore(t *testing.T, path string) *storage.SQLiteStore {
	t.Helper()
	store, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// endedResumeSession ends session id with a synthetic recording in dir and
// returns the recording's path.
func endedResumeSession(t *testing.T, store *storage.SQLiteStore, dir, id string) string {
	t.Helper()
	at := time.Date(2026, 11, 20, 8, 1, 25, 0, time.UTC)
	path := filepath.Join(dir, id+".mp3")
	if err := os.WriteFile(path, []byte("synthetic fixture; no room audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession(id, at); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession(id, at.Add(21*time.Second), path, ""); err != nil {
		t.Fatal(err)
	}
	return path
}

// cutOffRefinement leaves session id's refinement running, as a stop inside
// it does: an attempt's start and its claim of the recording at path. It
// returns the claim.
func cutOffRefinement(t *testing.T, store *storage.SQLiteStore, id, path string) storage.RefinementClaim {
	t.Helper()
	claim, err := store.StartRefinement(id, storage.OwesRefinement)
	if err != nil {
		t.Fatalf("start the refinement of %s: %v", id, err)
	}
	claim, claimed, err := store.ClaimRefinement(claim, path)
	if err != nil || !claimed {
		t.Fatalf("claim the refinement of %s: claimed=%t, %v", id, claimed, err)
	}
	return claim
}

// app is one run of the app's start and stop on a store, as main makes them:
// the real session manager, refining through transcriber, the real "Retry
// refinement" action (the recordings are on this unit, so it restores none),
// and the stop recovery main drives.
type app struct {
	t        *testing.T
	store    *storage.SQLiteStore
	dir      string
	recovery *stopRecovery
	manager  *session.Manager
	warnings *warningsRegistry
	cancel   context.CancelFunc
}

// start runs the start's part, as main does: the recovery, before anything
// can refine, then the retries. recorder is the session's recorder, or nil.
// The recordings are on this unit, so the Retry action restores none.
func start(ctx context.Context, t *testing.T, store *storage.SQLiteStore, dir string, transcriber transcribe.BatchTranscriber, recorder session.Recorder) *app {
	t.Helper()
	return startWith(ctx, t, store, dir, transcriber, recorder, nothingToRestore, nil)
}

// nothingToRestore is the Retry action's restore on a unit that holds its
// recordings: it restores none.
func nothingToRestore(context.Context, storage.Session) (deletionRecordingSet, error) {
	return deletionRecordingSet{}, errors.New("the recording is on this unit: nothing to restore")
}

// startWith is start with the Retry action restoring recordings with
// restore, and with sealed, unless nil, set as the manager's sealed hook
// before the start's retries begin, as main sets the roster's
// (startJoinedAgents).
func startWith(ctx context.Context, t *testing.T, store *storage.SQLiteStore, dir string, transcriber transcribe.BatchTranscriber, recorder session.Recorder, restore func(context.Context, storage.Session) (deletionRecordingSet, error), sealed func(string) error) *app {
	t.Helper()
	recovery := recoverAtStart(store)
	manager := session.NewManager(store, recorder, nil, nil, session.NewDetector(time.Hour), 0)
	manager.SetBatchTranscriber(transcriber)
	manager.SetSessionSealedHook(sealed)
	warnings := newWarningsRegistry()
	retry := retryRunner(store, func() string { return dir }, restore, manager.RefineSession, warnings).retryRefinement
	// The app's context, which the stop ends with stopping.ErrStopped, as
	// main's does (newAppContext): a retry the stop cuts off reads as
	// stopped, and not as failed.
	ctx, cancelCause := context.WithCancelCause(ctx)
	cancel := func() { cancelCause(stopping.ErrStopped) }
	recovery.retry(ctx, warnings, retry)
	a := &app{t: t, store: store, dir: dir, recovery: recovery, manager: manager, warnings: warnings, cancel: cancel}
	t.Cleanup(cancel)
	return a
}

// stopBeforeTheRetries is a start that a stop cuts off after its recovery
// and before its retries begin, as main's start is between recoverAtStart and
// recovery.retry: the store then owes session id its retry. A whole start
// stopped at once cannot stand for it, since its retries may already have run
// before the stop, and then nothing is owed.
func stopBeforeTheRetries(t *testing.T, store *storage.SQLiteStore, id string) {
	t.Helper()
	recoverAtStart(store)
	if pending, _, err := store.RefinementResumes(); err != nil || !slices.Equal(pending, []string{id}) {
		t.Fatalf("after a start stopped before its retries, the store owes %v (%v), want the retry of %s", pending, err, id)
	}
}

// settle waits until the start's retries have ended on their own.
func (a *app) settle() {
	a.t.Helper()
	done := make(chan struct{})
	go func() { a.recovery.retries.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		a.t.Fatal("the start's retries did not end within 10 s")
	}
}

// stop runs the stop's part, as main does: it cancels the run, then stops
// with the given shutdown deadline and lifecycle wait, and returns how long
// the stop took, from the cancel: work the cancel ends starts to give up
// then, so a clock started after it can miss part of that work's wait.
func (a *app) stop(deadline, lifecycleWait time.Duration) time.Duration {
	a.t.Helper()
	began := time.Now()
	a.cancel()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	a.recovery.stop(shutdownCtx, a.manager, lifecycleWait)
	return time.Since(began)
}

func refinementOf(t *testing.T, store *storage.SQLiteStore, id string) storage.Session {
	t.Helper()
	got, err := store.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// retryWarning is the warning GET /api/status lists for session id's
// refinement in app a (apiStatusWarnings, which reads it from the session's
// row), or "" if it lists none.
func retryWarning(a *app, id string) string {
	for _, text := range apiStatusWarnings(a.warnings, newRefusedCuts(a.store), func() string { return a.dir })() {
		if strings.HasPrefix(text, "Session "+id+" ") {
			return text
		}
	}
	return ""
}

// cutOffWarning is the warning of session id, whose automatic retry a stop
// cut off, with its recording on the unit (decision D3).
func cutOffWarning(id string) string {
	return "Session " + id + " is not refined: its automatic retry was cut off. Press Retry refinement."
}

// TestARefinementAStopCutOffRunsAgainOnce fails if a refinement the app was
// running when it stopped is not run again at the next start, or is run again
// more than once. On the office Pi on 2026-11-20 a restart during a session's
// refinement left it "failed", and nothing ran it again, so a meeting cut off
// that way stayed unrefined until a person pressed Retry. Here a start and a
// stop run as main runs them, twice: the first start retries the cut-off
// refinement, which completes, and stops on time; the second retries nothing.
// A completed refinement is left alone throughout.
func TestARefinementAStopCutOffRunsAgainOnce(t *testing.T) {
	runParallel(t)
	dir := t.TempDir()
	db := filepath.Join(dir, "resume.db")
	store := openResumeStore(t, db)
	cutOff, done := "20261120080131", "20261120000356"
	cutOffRefinement(t, store, cutOff, endedResumeSession(t, store, dir, cutOff))
	endedResumeSession(t, store, dir, done)
	// A completed refinement, whose commit's summary is left pending, as
	// the session's summary was.
	_, summary := storagetest.Refine(t, store, done, "", "", nil, nil)
	if released, err := store.ReleaseSummary(summary); err != nil || !released {
		t.Fatalf("release the summary the refinement started: %t, %v", released, err)
	}

	transcriber := &transcriptions{}
	for run := 1; run <= 2; run++ {
		if run == 2 {
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			store = openResumeStore(t, db)
		}
		a := start(t.Context(), t, store, dir, transcriber, nil)
		a.settle()
		if took := a.stop(2*time.Second, lifecyclePublishWait); took > 500*time.Millisecond {
			t.Fatalf("run %d: the stop took %v with nothing to wait for", run, took)
		}
		if got := transcriber.list(); !slices.Equal(got, []string{cutOff + ".mp3"}) {
			t.Fatalf("after run %d the app transcribed %v, want the cut-off session's recording once", run, got)
		}
		for _, id := range []string{cutOff, done} {
			if got := refinementOf(t, store, id).RefinementStatus; got != storage.RefinementCompleted {
				t.Fatalf("after run %d session %s refinement is %q, want completed", run, id, got)
			}
		}
		if warning := retryWarning(a, cutOff); warning != "" {
			t.Fatalf("after run %d the app shows %q", run, warning)
		}
	}
}

// TestAStopDuringARetryEndsOnTimeAndTheRetryIsNotRunAgain fails if a stop
// that comes while the start retries a cut-off refinement, and while a
// pause's end of the current session is held by its recorder, outlasts its
// shutdown deadline, or if the next start runs that retry again. The retry's
// transcription hangs, as a Deepgram call can, and the pause's end holds its
// recorder, as saving a long recording does: the stop must still return at
// its deadline (main's 30 s and 5 s, scaled to 50 ms and 150 ms). Before, its
// wait for the session's events began a time limit of its own after the
// deadline was spent. The hung refinement is the app's background work too
// (session.Manager.RefineSession runs inside Run), so the stop warns that this
// work did not end, as well as the retries. The next start leaves the
// refinement failed, with its row's warning, and transcribes nothing.
func TestAStopDuringARetryEndsOnTimeAndTheRetryIsNotRunAgain(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "stop.db")
	store := openResumeStore(t, db)
	const id = "20261120080131"
	cutOffRefinement(t, store, id, endedResumeSession(t, store, dir, id))

	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	hung := batchFunc(func(context.Context, string) (transcribe.BatchResult, error) {
		once.Do(func() { close(entered) })
		<-release // it does not heed its context
		return transcribe.BatchResult{}, errors.New("the hung call failed")
	})
	recorder := &heldEndRecorder{held: make(chan struct{}), release: make(chan struct{})}
	a := start(t.Context(), t, store, dir, hung, recorder)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the start did not retry the refinement the stop cut off")
	}
	if _, err := a.manager.ManualStartSession(t.Context(), ""); err != nil {
		t.Fatalf("start session: %v", err)
	}
	pauseEnded := make(chan error, 1)
	go func() { pauseEnded <- a.manager.ForceEndSession(context.Background()) }() // the pause's end
	select {
	case <-recorder.held:
	case <-time.After(2 * time.Second):
		t.Fatal("the pause's end never reached the recorder")
	}

	logs := logtest.Capture(t)
	const deadline = 50 * time.Millisecond
	took := a.stop(deadline, 150*time.Millisecond)
	var warned []string
	for _, record := range logs.Records() {
		if record.Level == "WARN" {
			warned = append(warned, record.Message)
		}
	}
	t.Logf("the stop took %v; warned %q", took, warned)
	if took > deadline+50*time.Millisecond {
		t.Fatalf("the stop took %v, past its %v shutdown deadline", took, deadline)
	}
	if want := []string{"force end session failed", "lifecycle event publishing did not finish before shutdown", "the app's background work on the store did not end before shutdown", "the refinement retries a stop cut off did not end before shutdown"}; !slices.Equal(warned, want) {
		t.Fatalf("the stop warned %q, want %q", warned, want)
	}

	// The process ends; the hung call and the held end let go.
	close(release)
	close(recorder.release)
	if err := <-pauseEnded; err != nil {
		t.Fatalf("the pause's end: %v", err)
	}
	a.settle()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = openResumeStore(t, db)
	transcriber := &transcriptions{}
	next := start(t.Context(), t, store, dir, transcriber, nil)
	next.settle()
	next.stop(2*time.Second, lifecyclePublishWait)
	if got := transcriber.list(); len(got) != 0 {
		t.Fatalf("the next start transcribed %v: it ran again the retry the stop cut off", got)
	}
	if got := refinementOf(t, store, id).RefinementStatus; got != storage.RefinementFailed {
		t.Fatalf("the refinement is %q after the next start, want failed", got)
	}
	if warning := retryWarning(next, id); warning != cutOffWarning(id) {
		t.Fatalf("the next start shows %q, want %q", warning, cutOffWarning(id))
	}
}

// TestTheStopWaitsForARetryItCancels fails if the stop returns while a retry
// it cancelled is still running: the database closes after the stop, under
// it. The retry's transcription takes 100 ms to give up once cancelled. The
// stop cut the retry off, so it writes nothing, and the refinement stays
// running for the next start's recovery, as a process that exits inside it
// leaves it.
func TestTheStopWaitsForARetryItCancels(t *testing.T) {
	runParallel(t)
	dir := t.TempDir()
	store := openResumeStore(t, filepath.Join(dir, "cancel.db"))
	const id = "20261120080131"
	cutOffRefinement(t, store, id, endedResumeSession(t, store, dir, id))
	entered := make(chan struct{})
	var once sync.Once
	var gaveUp atomic.Bool
	slow := batchFunc(func(ctx context.Context, _ string) (transcribe.BatchResult, error) {
		once.Do(func() { close(entered) })
		<-ctx.Done()
		time.Sleep(100 * time.Millisecond)
		gaveUp.Store(true)
		return transcribe.BatchResult{}, ctx.Err()
	})
	a := start(t.Context(), t, store, dir, slow, nil)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the start did not retry the refinement the stop cut off")
	}
	if took := a.stop(2*time.Second, lifecyclePublishWait); took < 100*time.Millisecond || took > time.Second {
		t.Fatalf("the stop took %v, want it to wait the 100 ms its cancelled retry takes, and no longer", took)
	}
	if !gaveUp.Load() {
		t.Fatal("the stop returned while the retry it cancelled was still transcribing")
	}
	if got := refinementOf(t, store, id).RefinementStatus; got != storage.RefinementRunning {
		t.Fatalf("the refinement is %q after the stop; want running: the retry the stop cut off writes nothing, and the next start recovers it", got)
	}
}

// TestTheStopWaitsForTheEventsWithinItsLimit fails if the stop gives up on
// the session's lifecycle events before its limit with time left on the
// shutdown deadline, or waits past the limit.
func TestTheStopWaitsForTheEventsWithinItsLimit(t *testing.T) {
	const lifecycleWait = 80 * time.Millisecond
	began := time.Now()
	(&stopRecovery{}).stop(t.Context(), &stoppingManager{}, lifecycleWait)
	if took := time.Since(began); took < lifecycleWait || took > lifecycleWait+100*time.Millisecond {
		t.Fatalf("the stop waited %v for the session's events, want about %v", took, lifecycleWait)
	}
}

// stoppingManager ends at once, its lifecycle events never finish, and it
// leaves no work running.
type stoppingManager struct{}

func (*stoppingManager) ForceEndSession(context.Context) error { return nil }
func (*stoppingManager) WaitForLifecyclePublishes(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}
func (*stoppingManager) StopBackground(context.Context) error { return nil }

// heldSummarizer is a summarizer whose Summarize waits until its context
// ends, as a model call does, then takes stall more to return, writing
// nothing: the store's writes come after it. work records when it saw the
// cut and when it returned.
type heldSummarizer struct {
	entered chan struct{}
	once    sync.Once
	stall   time.Duration
	work    cutWork
}

func (s *heldSummarizer) Summarize(ctx context.Context, _, _ string) (string, string, string, string, error) {
	s.once.Do(func() { close(s.entered) })
	<-ctx.Done()
	s.work.cut()
	time.Sleep(s.stall)
	s.work.returned()
	return "", "", "", "", ctx.Err()
}

// cutWork records when a fake call the stop cuts off saw the cut (its
// context ended) and when it returned, so a test can tell the time the fake's
// own work took from the time the stop adds (stopWaitedOnlyForItsWork).
type cutWork struct {
	mu             sync.Mutex
	sawCut, didEnd time.Time
}

func (w *cutWork) cut() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.sawCut = time.Now()
}

func (w *cutWork) returned() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.didEnd = time.Now()
}

func (w *cutWork) times() (sawCut, didEnd time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sawCut, w.didEnd
}

// TestTheStopWaitsForASessionEndsSummary fails if the stop, as main runs it,
// returns while the summary a session's end started is still running: main
// closes the store after the stop, and the summary then writes to a closed
// database ("sql: database is closed"). It also fails if the summary the stop
// cut off is recorded failed, or not left for the next start's backfill, or if
// a session end after the stop starts a summary.
func TestTheStopWaitsForASessionEndsSummary(t *testing.T) {
	runParallel(t)
	dir := t.TempDir()
	store := openResumeStore(t, filepath.Join(dir, "summary.db"))
	summarizer := &heldSummarizer{entered: make(chan struct{}), stall: 100 * time.Millisecond}
	manager := session.NewManager(store, nil, summarizer, nil, session.NewDetector(time.Hour), 0)
	recovery := recoverAtStart(store)
	id, err := manager.ManualStartSession(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	// A session with no words gets an empty summary and no summarizer call
	// (summarizeUnder): each session here has a line, so its end calls it.
	lineSpoken(t, store, id)
	if err := manager.ForceEndSession(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-summarizer.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("control: the session's end started no summary")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), stopTestDeadline)
	defer cancel()
	began := time.Now()
	recovery.stop(shutdownCtx, manager, lifecyclePublishWait)
	stopWaitedOnlyForItsWork(t, shutdownCtx, began, time.Now(), &summarizer.work)
	got := refinementOf(t, store, id)
	if got.SummaryStatus != storage.SummaryRunning || got.SummaryError != "" {
		t.Fatalf("summary status %q, error %q after the stop; want it left running, with no error, for the next start", got.SummaryStatus, got.SummaryError)
	}
	if ids := nextStartsBackfill(t, store); !slices.Contains(ids, id) {
		t.Fatalf("the next start's backfill takes %v, want session %s", ids, id)
	}

	after, err := manager.ManualStartSession(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	lineSpoken(t, store, after)
	summarizer.entered = make(chan struct{})
	summarizer.once = sync.Once{}
	if err := manager.ForceEndSession(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-summarizer.entered:
		t.Fatal("a session end after the stop started a summary")
	case <-time.After(300 * time.Millisecond):
	}
}

// SummarizeReported is the backfill's summarizer (session.ReportedSummarizer).
func (s *heldSummarizer) SummarizeReported(ctx context.Context, sessionID, transcript string) (string, string, string, string, string, error) {
	title, summary, preset, speakers, err := s.Summarize(ctx, sessionID, transcript)
	return title, summary, preset, speakers, "", err
}

// SummarizeWithPreset is a requested summary's summarizer (presetSummarizer).
func (s *heldSummarizer) SummarizeWithPreset(ctx context.Context, sessionID, transcript, _ string) (string, string, string, error) {
	title, summary, _, speakers, err := s.Summarize(ctx, sessionID, transcript)
	return title, summary, speakers, err
}

// lineSpoken stores one line of words in session id, which is open.
func lineSpoken(t *testing.T, store *storage.SQLiteStore, id string) {
	t.Helper()
	if err := store.AppendSegment(id, transcribe.Segment{Text: "synthetic words, no room audio", StartTime: 0, EndTime: 1, Timestamp: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
}

// endedSessionWithWords is session id, ended, with one segment of words and
// the summary status given.
func endedSessionWithWords(t *testing.T, store *storage.SQLiteStore, id, summaryStatus string) {
	t.Helper()
	at := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession(id, at); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendSegment(id, transcribe.Segment{Text: "synthetic words, no room audio", StartTime: 0, EndTime: 1, Timestamp: at}); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession(id, at.Add(time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET summary_status = ? WHERE id = ?`, summaryStatus, id); err != nil {
		t.Fatal(err)
	}
}

// stopTestDeadline is the shutdown deadline a test of the stop's waits gives
// it: lifecyclePublishWait, the longest of the bounds the stop puts on them
// (stopRecovery.stop), so a stop that waits one of them out runs into it.
// Main's own is shutdownWait.
const stopTestDeadline = lifecyclePublishWait

// stopLatencyBound is the most time a stop may add to the cut-off work it
// waits for: its cut reaching the work, the work's own end once the fake call
// it makes returns, and its join. It takes milliseconds; a 1 s wall-time
// bound on the whole stop, the fake's stall and the start's store write
// inside it, failed on a loaded machine.
const stopLatencyBound = 500 * time.Millisecond

// stopWaitedOnlyForItsWork fails the test unless a stop that began at began
// and returned at stopped, with shutdownCtx's deadline (stopTestDeadline),
// cut its work off (the work's fake call saw the cut), waited for it (the
// call returned before the stop did), returned before its deadline, by the
// clock, not by shutdownCtx.Err, which its timer sets late, and added at most
// stopLatencyBound to the time the fake call took once cut.
func stopWaitedOnlyForItsWork(t *testing.T, shutdownCtx context.Context, began, stopped time.Time, work *cutWork) {
	t.Helper()
	deadline, _ := shutdownCtx.Deadline()
	sawCut, didEnd := work.times()
	switch {
	case sawCut.IsZero():
		t.Fatalf("the stop returned after %v, and its cut never reached the work", stopped.Sub(began))
	case didEnd.IsZero() || didEnd.After(stopped):
		t.Fatalf("the stop returned after %v, before the work it cut off ended", stopped.Sub(began))
	case !stopped.Before(deadline):
		t.Fatalf("the stop returned after %v, at its %v deadline: it waited out a bound rather than return once its work ended", stopped.Sub(began), stopTestDeadline)
	}
	if added := stopped.Sub(began) - didEnd.Sub(sawCut); added > stopLatencyBound {
		t.Fatalf("the stop took %v, %v more than the %v its cut-off work took once cut; want at most %v more", stopped.Sub(began), added, didEnd.Sub(sawCut), stopLatencyBound)
	}
}

// stopDuringSummary runs the stop, as main runs it, once summarizer is inside
// its call, and fails if the stop does not wait the summarizer's stall, or
// waits longer than the summary (stopWaitedOnlyForItsWork), if session id's
// summary is not left running, with no error, for the next start's backfill,
// or if anything writes the store once the stop has returned, when main
// closes the store (storeguard). before runs just before the stop, as main's
// other shutdown steps do; nil runs nothing.
func stopDuringSummary(t *testing.T, store *storage.SQLiteStore, manager *session.Manager, summarizer *heldSummarizer, id string, before func()) {
	t.Helper()
	guard := storeguard.New(t, store)
	select {
	case <-summarizer.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("control: no summary started")
	}
	// The start's recovery, a store write main makes at its start, not in the
	// stop.
	recovery := recoverAtStart(store)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), stopTestDeadline)
	defer cancel()
	began := time.Now()
	if before != nil {
		before()
	}
	recovery.stop(shutdownCtx, manager, lifecyclePublishWait)
	stopped := time.Now()
	guard.Close(t)
	stopWaitedOnlyForItsWork(t, shutdownCtx, began, stopped, &summarizer.work)
	got := refinementOf(t, store, id)
	if got.SummaryStatus != storage.SummaryRunning || got.SummaryError != "" {
		t.Fatalf("summary status %q, error %q after the stop; want it left running, with no error, for the next start", got.SummaryStatus, got.SummaryError)
	}
	time.Sleep(2 * summarizer.stall) // work the stop left would write now
	guard.Check(t)
	if ids := nextStartsBackfill(t, store); !slices.Contains(ids, id) {
		t.Fatalf("the next start's backfill takes %v, want session %s", ids, id)
	}
}

// nextStartsBackfill is what the next start's summary backfill takes from the
// database store has open, read as that start reads it, on a store of its
// own: the summaries this run left running are pending again
// (storage.SQLiteStore.RecoverInterruptedSummaries, which main runs before
// anything can start a summary), and the backfill lists them
// (GetSessionsForBackfill, which leaves a summary running now to the run that
// makes it).
func nextStartsBackfill(t *testing.T, store *storage.SQLiteStore) []string {
	t.Helper()
	var path string
	if err := store.DB().QueryRow(`SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&path); err != nil {
		t.Fatal(err)
	}
	next, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Close() }()
	if _, err := next.RecoverInterruptedSummaries(); err != nil {
		t.Fatal(err)
	}
	ids, err := next.GetSessionsForBackfill()
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// TestTheStopWaitsForTheStartsSummaryBackfill fails if the stop returns while
// the start's summary backfill, wired as main wires it, still runs (the store
// closes after the stop, under it), or if the summary it cut off is recorded
// failed instead of left for the next start.
func TestTheStopWaitsForTheStartsSummaryBackfill(t *testing.T) {
	runParallel(t)
	store := openResumeStore(t, filepath.Join(t.TempDir(), "backfill.db"))
	const id = "20261120090000"
	endedSessionWithWords(t, store, id, storage.SummaryFailed)
	manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
	summarizer := &heldSummarizer{entered: make(chan struct{}), stall: 100 * time.Millisecond}
	startSummaryBackfill(t.Context(), manager, failingBatchBackfill(store, summarizer, func(string) {}))
	stopDuringSummary(t, store, manager, summarizer, id, nil)
}

// failingBatchBackfill is the start's summary backfill with summarizer, whose
// batch job cannot be made, so it summarizes session by session.
func failingBatchBackfill(store *storage.SQLiteStore, summarizer unitSummarizer, publish func(string)) summaryBackfill {
	return summaryBackfill{
		store: store, batchJobs: true, pollEvery: time.Second,
		submit: func(context.Context, []string) (string, int, error) {
			return "", 0, errors.New("no batch for one session")
		},
		poll:   func(context.Context, string) (map[string]any, error) { return nil, errors.New("no batch") },
		online: newOnlineSummaries(store, fixedSummarizerOf(summarizer), &recordingBroadcaster{}, publish),
	}
}

// fixedSummarizerOf is a summary path's summarizer that is summarizer at
// every call (summarizers.summarizer, whose summarizer follows the settings).
func fixedSummarizerOf(summarizer unitSummarizer) func() unitSummarizer {
	return func() unitSummarizer { return summarizer }
}

// TestMainsShutdownLeavesTheBackfillsSummaryForTheNextStart fails if main's
// shutdown, in main's order (the app's context ends first, then the stop),
// records the summary the start's backfill was making as failed, instead of
// leaving it running, with no error, for the next start: the backfill runs on
// the app's context, whose end must say the stop cut it off.
func TestMainsShutdownLeavesTheBackfillsSummaryForTheNextStart(t *testing.T) {
	runParallel(t)
	store := openResumeStore(t, filepath.Join(t.TempDir(), "backfill.db"))
	const id = "20261120090000"
	endedSessionWithWords(t, store, id, storage.SummaryFailed)
	manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
	summarizer := &heldSummarizer{entered: make(chan struct{}), stall: 100 * time.Millisecond}
	appCtx, stopApp := newAppContext()
	t.Cleanup(stopApp)
	startSummaryBackfill(appCtx, manager, failingBatchBackfill(store, summarizer, func(string) {}))
	stopDuringSummary(t, store, manager, summarizer, id, stopApp)
}

// fixedSummarizer makes the same summary of every transcript at once.
type fixedSummarizer struct{}

func (fixedSummarizer) Summarize(context.Context, string, string) (string, string, string, string, error) {
	return "A title", "A summary.", "general", "{}", nil
}

func (fixedSummarizer) SummarizeWithPreset(context.Context, string, string, string) (string, string, string, error) {
	return "A title", "A summary.", "{}", nil
}

func (fixedSummarizer) SummarizeReported(context.Context, string, string) (string, string, string, string, string, error) {
	return "A title", "A summary.", "general", "{}", "test-model", nil
}

// TestTheStopWaitsForTheSummarysEnvoyPublish fails if the stop returns while
// the Envoy publish of a summary the start's backfill or the API made, through
// main's real publish (envoyPublishing.publishSummaryReady and the real
// publisher), still waits on the hub: the store then closes under it, and its
// delivery-status write after the hub answers fails with "sql: database is
// closed". The hub holds the publish until the store has closed.
func TestTheStopWaitsForTheSummarysEnvoyPublish(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  string // the summary status that brings the session to the path
		summary func(manager *session.Manager, store *storage.SQLiteStore, publish func(string), id string)
	}{
		{"the start's backfill", storage.SummaryFailed, func(manager *session.Manager, store *storage.SQLiteStore, publish func(string), _ string) {
			startSummaryBackfill(context.Background(), manager, failingBatchBackfill(store, fixedSummarizer{}, publish))
		}},
		{"a requested summary", storage.SummaryCompleted, func(manager *session.Manager, store *storage.SQLiteStore, publish func(string), id string) {
			hook := resummarizeUntilStop(manager, store, fixedSummarizerOf(fixedSummarizer{}), &recordingBroadcaster{}, publish)
			go func() { _ = requestSummary(context.Background(), hook, manager.Go, id, "") }() // as the API runs it
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := newEnvoyHub(t)
			arrived, release := hub.holdFirstPost(t)
			store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "publish.db"))
			if err != nil {
				t.Fatal(err)
			}
			const id = "20261120090000"
			endedSessionWithWords(t, store, id, tc.status)
			manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
			publishing := &envoyPublishing{store: store, manager: manager, warnings: newWarningsRegistry()}
			pub, err := envoy.NewPublisher(hub.URL, store, envoy.WithLogger(discardLogger))
			if err != nil {
				t.Fatal(err)
			}
			publishing.set(pub) // no sweep: only the summary's publish reaches the hub
			tc.summary(manager, store, publishing.publishSummaryReady, id)
			select {
			case <-arrived:
			case <-time.After(testWait):
				t.Fatal("control: the summary's publish never reached the hub")
			}

			logs := logtest.Capture(t)
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			recoverAtStart(store).stop(shutdownCtx, manager, lifecyclePublishWait)
			if err := store.Close(); err != nil { // as main's deferred Close does
				t.Fatal(err)
			}
			release()
			time.Sleep(300 * time.Millisecond) // a publish the stop left would write now
			for _, record := range logs.Records() {
				if strings.Contains(fmt.Sprint(record.Attrs), "database is closed") || strings.Contains(record.Message, "database is closed") {
					t.Fatalf("after the stop and the store's close, the publish wrote to the store: %s %v", record.Message, record.Attrs)
				}
			}
		})
	}
}

// TestTheStopWaitsForARequestedSummary fails if the stop returns while a
// summary the API asked for (its resummarize hook, as main wires it) still
// runs, or if the summary it cut off is recorded failed instead of left for
// the next start; and if a request after the stop summarizes anything.
func TestTheStopWaitsForARequestedSummary(t *testing.T) {
	runParallel(t)
	store := openResumeStore(t, filepath.Join(t.TempDir(), "resummarize.db"))
	const id = "20261120090000"
	endedSessionWithWords(t, store, id, storage.SummaryCompleted)
	manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
	summarizer := &heldSummarizer{entered: make(chan struct{}), stall: 100 * time.Millisecond}
	hook := resummarizeUntilStop(manager, store, fixedSummarizerOf(summarizer), &recordingBroadcaster{}, func(string) {})
	go func() { _ = requestSummary(context.Background(), hook, manager.Go, id, "minutes") }() // as the API runs it
	stopDuringSummary(t, store, manager, summarizer, id, nil)
	if err := requestSummary(context.Background(), hook, manager.Go, id, ""); !errors.Is(err, stopping.ErrStopped) {
		t.Fatalf("a requested summary after the stop = %v, want %v", err, stopping.ErrStopped)
	}
}

// idleRecorder is the part of a recorder a test does not watch: a start and
// a test start that record nothing, nothing unsaved, no preroll or lookback,
// nothing pending, and a recording closed long ago. A test recorder embeds
// it and defines EndSession.
type idleRecorder struct{}

func (idleRecorder) StartSession(string) error         { return nil }
func (idleRecorder) StartTestSession(string) error     { return nil }
func (idleRecorder) DiscardUnsaved() string            { return "" }
func (idleRecorder) HoldPreroll(time.Duration)         {}
func (idleRecorder) ReleasePreroll()                   {}
func (idleRecorder) SetLookback(time.Duration)         {}
func (idleRecorder) Pending() time.Duration            { return 0 }
func (idleRecorder) SinceClose() (time.Duration, bool) { return 0, true }

// heldEndRecorder is a recorder whose first EndSession waits until release
// closes, as a recorder saving a long recording does.
type heldEndRecorder struct {
	idleRecorder
	held, release chan struct{}
	once          sync.Once
}

func (r *heldEndRecorder) EndSession(string) (string, error) {
	r.once.Do(func() { close(r.held); <-r.release })
	return "", nil
}

// crashChildDB names the database TestAutomaticRefinementRetryCrashChild
// starts on.
const crashChildDB = "GHOST_WISPR_TEST_RESUME_CRASH_DB"

// TestAutomaticRefinementRetryCrashChild is the app's start in a process of
// its own: its automatic refinement retry crashes the process (exit 73) inside
// the real session manager's batch transcription, after the real claim.
func TestAutomaticRefinementRetryCrashChild(t *testing.T) {
	db := os.Getenv(crashChildDB)
	if db == "" {
		t.Skip("run by TestAnAutomaticRetryThatCrashesTheProcessRunsOnce")
	}
	store := openResumeStore(t, db)
	a := start(context.Background(), t, store, filepath.Dir(db), batchFunc(func(context.Context, string) (transcribe.BatchResult, error) {
		attempts, err := os.OpenFile(db+".attempts", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			_, err = attempts.WriteString("automatic retry\n")
		}
		if err == nil {
			err = attempts.Close()
		}
		if err != nil {
			t.Error(err)
		}
		os.Exit(73)
		return transcribe.BatchResult{}, nil
	}), nil)
	a.settle()
}

// TestAnAutomaticRetryThatCrashesTheProcessRunsOnce fails if a refinement
// whose automatic retry crashes the process is retried automatically again:
// it would crash it at every restart. The retry is recorded before it
// starts, so the start after the crash leaves the refinement failed with
// Retry's warning and runs nothing, and so does every start after it, until a
// person's Retry runs it.
func TestAnAutomaticRetryThatCrashesTheProcessRunsOnce(t *testing.T) {
	runParallel(t)
	dir := t.TempDir()
	db := filepath.Join(dir, "restart.db")
	store := openResumeStore(t, db)
	const id = "20261120080131"
	path := endedResumeSession(t, store, dir, id)
	cutOffRefinement(t, store, id, path)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	for run := 1; run <= 2; run++ {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAutomaticRefinementRetryCrashChild$", "-test.v")
		child.Env = append(os.Environ(), crashChildDB+"="+db)
		out, err := child.CombinedOutput()
		cancel()
		code := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		} else if err != nil {
			t.Fatalf("start %d: %v\n%s", run, err, out)
		}
		t.Logf("start %d exited %d\n%s", run, code, out)
		if code != 0 && code != 73 {
			t.Fatalf("start %d exited %d", run, code)
		}
	}
	attempts, err := os.ReadFile(db + ".attempts")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(attempts), "automatic retry\n"); got != 1 {
		t.Fatalf("the refinement was retried automatically %d times across two starts, want once: a refinement that crashes the process would crash it at every restart", got)
	}

	// A third start, in this process: nothing runs, and Retry's warning says why.
	store = openResumeStore(t, db)
	transcriber := &transcriptions{}
	a := start(t.Context(), t, store, dir, transcriber, nil)
	a.settle()
	if got := transcriber.list(); len(got) != 0 {
		t.Fatalf("a third start transcribed %v", got)
	}
	if got := refinementOf(t, store, id).RefinementStatus; got != storage.RefinementFailed {
		t.Fatalf("refinement %q after the crash in its retry, want failed", got)
	}
	if warning := retryWarning(a, id); warning != cutOffWarning(id) {
		t.Fatalf("the start shows %q for the session, want %q", warning, cutOffWarning(id))
	}

	// A person presses Retry, and the next start shows no warning.
	if err := retryRunner(store, func() string { return dir }, func(context.Context, storage.Session) (deletionRecordingSet, error) {
		return deletionRecordingSet{}, errors.New("nothing to restore")
	}, a.manager.RefineSession, a.warnings).retryRefinement(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if got := refinementOf(t, store, id).RefinementStatus; got != storage.RefinementCompleted {
		t.Fatalf("refinement %q after a person's Retry, want completed", got)
	}
	a.stop(2*time.Second, lifecyclePublishWait)
	next := start(t.Context(), t, store, dir, transcriber, nil)
	next.settle()
	if warning := retryWarning(next, id); warning != "" {
		t.Fatalf("after a person's Retry the next start still shows %q", warning)
	}
}

// TestAStopDuringTheStartsRetriesKeepsTheRest fails if a stop while the
// start retries the refinements a stop cut off drops the ones it has not
// reached: they must run at the next start. The retry the stop cut off is not
// run again on its own.
func TestAStopDuringTheStartsRetriesKeepsTheRest(t *testing.T) {
	runParallel(t)
	dir := t.TempDir()
	db := filepath.Join(dir, "queue.db")
	store := openResumeStore(t, db)
	first, second := "20261120080131", "20261120081500"
	for _, id := range []string{first, second} {
		cutOffRefinement(t, store, id, endedResumeSession(t, store, dir, id))
	}

	// The first start: a stop comes during the first retry.
	entered := make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	var transcribed []string
	a := start(t.Context(), t, store, dir, batchFunc(func(ctx context.Context, path string) (transcribe.BatchResult, error) {
		mu.Lock()
		transcribed = append(transcribed, filepath.Base(path))
		mu.Unlock()
		once.Do(func() { close(entered) })
		<-ctx.Done()
		return transcribe.BatchResult{}, ctx.Err()
	}), nil)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first start retried nothing")
	}
	a.stop(2*time.Second, lifecyclePublishWait)
	if !slices.Equal(transcribed, []string{first + ".mp3"}) {
		t.Fatalf("the stopped start transcribed %v, want only the first", transcribed)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// The next start retries the second, and not the first.
	store = openResumeStore(t, db)
	transcriber := &transcriptions{}
	next := start(t.Context(), t, store, dir, transcriber, nil)
	next.settle()
	if got := transcriber.list(); !slices.Equal(got, []string{second + ".mp3"}) {
		t.Fatalf("the next start transcribed %v, want the second session's recording, which the stop kept it from", got)
	}
	if got := refinementOf(t, store, second).RefinementStatus; got != storage.RefinementCompleted {
		t.Errorf("the second session's refinement %q, want completed", got)
	}
	if got := refinementOf(t, store, first).RefinementStatus; got != storage.RefinementFailed {
		t.Errorf("the first session's refinement %q, want failed", got)
	}
	if warning := retryWarning(next, first); warning != cutOffWarning(first) {
		t.Errorf("the first session shows %q, want %q", warning, cutOffWarning(first))
	}
}

// TestTheStartsRetriesSkipDeletedSessionsAndSegments fails if the start's
// automatic retry refines a session deleted since the stop, or brings back a
// segment deleted since; a session kept is the control, and is refined.
func TestTheStartsRetriesSkipDeletedSessionsAndSegments(t *testing.T) {
	runParallel(t)
	dir := t.TempDir()
	db := filepath.Join(dir, "privacy.db")
	store := openResumeStore(t, db)
	for _, id := range []string{"gone", "segment-deleted", "kept"} {
		path := endedResumeSession(t, store, dir, id)
		if id == "segment-deleted" {
			if err := store.AppendSegment(id, transcribe.Segment{Text: "deleted synthetic words", Timestamp: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if _, err := store.DB().Exec(`UPDATE segments SET untimed = 1 WHERE session_id = ?`, id); err != nil {
				t.Fatal(err)
			}
		}
		cutOffRefinement(t, store, id, path)
	}
	if _, err := store.DeleteSession("gone", dir); err != nil {
		t.Fatal(err)
	}
	segments, err := store.GetSegments("segment-deleted")
	if err != nil || len(segments) != 1 {
		t.Fatalf("segments %v: %v", segments, err)
	}
	if err := store.DeleteRefinedSegmentText("segment-deleted", segments[0].ID, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = openResumeStore(t, db)
	transcriber := &transcriptions{}
	start(t.Context(), t, store, dir, transcriber, nil).settle()
	if got := transcriber.list(); !slices.Equal(got, []string{"kept.mp3"}) {
		t.Fatalf("the start transcribed %v, want only kept.mp3", got)
	}
	if _, err := store.GetSession("gone"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("the deleted session came back: %v", err)
	}
	if segments, err := store.GetSegments("segment-deleted"); err != nil || len(segments) != 0 {
		t.Fatalf("the deleted segment came back: %v (%v)", segments, err)
	}
}

// TestTheStartsRetryKeepsATextDeletion fails if the start's automatic retry
// of a refinement puts back words a "Delete text" removed before the stop:
// the transcriber hears them again, and the stored transcript must not have
// them. Without the deletion, the control keeps them.
func TestTheStartsRetryKeepsATextDeletion(t *testing.T) {
	runParallel(t)
	for _, deleteText := range []bool{false, true} {
		t.Run(map[bool]string{false: "control", true: "deleted"}[deleteText], func(t *testing.T) {
			dir := t.TempDir()
			db := filepath.Join(dir, "words.db")
			store := openResumeStore(t, db)
			path := endedResumeSession(t, store, dir, "recorded")
			hash, err := recordingname.SHA256(path)
			if err != nil {
				t.Fatal(err)
			}
			words := []storage.RefinedWord{
				{RecordingPath: path, RecordingSHA256: hash, Ordinal: 0, Text: "retained", Speaker: 0, Start: 0, End: 0.5},
				{RecordingPath: path, RecordingSHA256: hash, Ordinal: 1, Text: "synthetic-secret", Speaker: 1, Start: 1, End: 1.5},
				{RecordingPath: path, RecordingSHA256: hash, Ordinal: 2, Text: "neighbor", Speaker: 0, Start: 2, End: 2.5},
			}
			claim := cutOffRefinement(t, store, "recorded", path)
			if _, _, err := store.PublishRefinement(claim, storage.RefinedTranscript(words), "fixture", words, storage.BuildRefinedSegments(words)); err != nil {
				t.Fatal(err)
			}
			if deleteText {
				segments, err := store.GetSegments("recorded")
				if err != nil || len(segments) != 3 {
					t.Fatalf("segments %v: %v", segments, err)
				}
				if err := store.DeleteRefinedSegmentText("recorded", segments[1].ID, refinementOf(t, store, "recorded").RefinedRevision); err != nil {
					t.Fatal(err)
				}
			}
			cutOffRefinement(t, store, "recorded", path)
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}

			store = openResumeStore(t, db)
			start(t.Context(), t, store, dir, batchFunc(func(context.Context, string) (transcribe.BatchResult, error) {
				return transcribe.BatchResult{Model: "fixture", Words: []transcribe.TimestampedWord{
					{Text: "retained", Speaker: 0, Start: 0, End: 0.5},
					{Text: "synthetic-secret", Speaker: 1, Start: 1, End: 1.5},
					{Text: "neighbor", Speaker: 0, Start: 2, End: 2.5},
				}}, nil
			}), nil).settle()
			got := refinementOf(t, store, "recorded")
			if got.RefinementStatus != storage.RefinementCompleted || strings.Contains(got.CanonicalTranscript, "synthetic-secret") == deleteText || !strings.Contains(got.CanonicalTranscript, "neighbor") {
				t.Fatalf("after the start's retry: status %s, transcript %q", got.RefinementStatus, got.CanonicalTranscript)
			}
		})
	}
}

// TestADeletionWhileARetryIsOwedCancelsIt fails if a "Delete text" of an
// untimed segment of a merged session, made while the start owes its
// refinement a retry, leaves the next start to run it. Made while the
// refinement still runs, the same deletion fails it, and nothing runs it on
// its own; made while the retry is owed, after a stop before the start reached
// it, it must end the retry the same way. The real merge of a session without
// a recording and one with; the control, not deleted from, is retried.
func TestADeletionWhileARetryIsOwedCancelsIt(t *testing.T) {
	runParallel(t)
	for _, mode := range []string{"control-not-deleted", "deleted-while-running", "deleted-while-owed"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			db := filepath.Join(dir, "merged.db")
			store := openResumeStore(t, db)
			at := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
			if err := store.CreateSession("without-recording", at); err != nil {
				t.Fatal(err)
			}
			if err := store.AppendSegment("without-recording", transcribe.Segment{Text: "untimed synthetic words to delete", Timestamp: at}); err != nil {
				t.Fatal(err)
			}
			if err := store.EndSession("without-recording", at.Add(time.Minute), "", ""); err != nil {
				t.Fatal(err)
			}
			path := endedResumeSession(t, store, dir, "with-recording")
			if err := store.MergeSessions("merged", []string{"without-recording", "with-recording"}, at, at.Add(2*time.Hour)); err != nil {
				t.Fatal(err)
			}
			cutOffRefinement(t, store, "merged", path)
			if mode == "deleted-while-owed" {
				stopBeforeTheRetries(t, store, "merged")
			}
			if mode != "control-not-deleted" {
				segments, err := store.GetSegments("merged")
				if err != nil || len(segments) != 1 {
					t.Fatalf("the merged session's segments %v: %v", segments, err)
				}
				if err := store.DeleteRefinedSegmentText("merged", segments[0].ID, 0); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}

			store = openResumeStore(t, db)
			transcriber := &transcriptions{}
			start(t.Context(), t, store, dir, transcriber, nil).settle()
			want := 0
			if mode == "control-not-deleted" {
				want = 1
			}
			if got := len(transcriber.list()); got != want {
				t.Fatalf("the next start transcribed %d recordings, want %d", got, want)
			}
		})
	}
}

// TestAnOwedRetryRunsAfterGCTookTheRecording fails if GC, which runs beside
// the start's retries, ends a retry it has not reached by taking the
// session's synced recording: the refinement becomes no_audio, and the Retry
// action restores the recording from Drive and runs it, as a pressed Retry
// does. The control keeps its recording.
func TestAnOwedRetryRunsAfterGCTookTheRecording(t *testing.T) {
	runParallel(t)
	for _, collected := range []bool{false, true} {
		t.Run(map[bool]string{false: "control-recording-kept", true: "recording-taken"}[collected], func(t *testing.T) {
			dir := t.TempDir()
			store := openResumeStore(t, filepath.Join(dir, "gc.db"))
			const id = "20261120080131"
			path := endedResumeSession(t, store, dir, id)
			if _, err := store.DB().Exec(`UPDATE sessions SET sync_state = ?, sync_status = ?, gdrive_folder_id = ?, summary_status = ? WHERE id = ?`,
				storage.SyncStateSynced, storage.SyncSynced, "synthetic-folder", storage.SummaryCompleted, id); err != nil {
				t.Fatal(err)
			}
			cutOffRefinement(t, store, id, path)
			stopBeforeTheRetries(t, store, id)
			if collected {
				if _, changed, err := store.MarkAudioRemoved(id, path, "", false, time.Now()); err != nil || !changed {
					t.Fatalf("GC's mark: changed=%t, %v", changed, err)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}

			var restored int
			transcriber := &transcriptions{}
			startWith(t.Context(), t, store, dir, transcriber, nil, func(context.Context, storage.Session) (deletionRecordingSet, error) {
				restored++
				copied := filepath.Join(dir, "restored", filepath.Base(path))
				if err := os.MkdirAll(filepath.Dir(copied), 0o700); err != nil {
					return deletionRecordingSet{}, err
				}
				if err := os.WriteFile(copied, []byte("synthetic fixture; no room audio"), 0o600); err != nil {
					return deletionRecordingSet{}, err
				}
				return deletionRecordingSet{Paths: []string{copied}, Downloaded: []string{copied}}, nil
			}, nil).settle()
			wantRestored := 0
			if collected {
				wantRestored = 1
			}
			if got := transcriber.list(); len(got) != 1 || restored != wantRestored {
				t.Fatalf("the start transcribed %v and restored %d recordings, want one transcription and %d restores", got, restored, wantRestored)
			}
			if got := refinementOf(t, store, id).RefinementStatus; got != storage.RefinementCompleted {
				t.Fatalf("the refinement is %q after the start's retry, want completed", got)
			}
		})
	}
}
