package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// heldFirstMarkStore is a SQLite store whose first start of an attempt at
// the refinement (StartRefinement) waits until release is closed and then
// fails, writing nothing, as a write that stalls on the database and errors
// does. It closes entered when that first start begins; every later start
// is the store's own.
type heldFirstMarkStore struct {
	*storage.SQLiteStore
	entered, release chan struct{}
	calls            atomic.Int32
}

func (s *heldFirstMarkStore) StartRefinement(id string, opts ...storage.EndOption) (storage.RefinementClaim, error) {
	if s.calls.Add(1) == 1 {
		close(s.entered)
		<-s.release
		return storage.RefinementClaim{}, errors.New("synthetic failure of the older attempt's start")
	}
	return s.SQLiteStore.StartRefinement(id, opts...)
}

// startSignalStore is a SQLite store that calls started with the count of
// starts of an attempt at the refinement (StartRefinement) it has written,
// after each one.
type startSignalStore struct {
	*storage.SQLiteStore
	started func(n int32)
	calls   atomic.Int32
}

func (s *startSignalStore) StartRefinement(id string, opts ...storage.EndOption) (storage.RefinementClaim, error) {
	claim, err := s.SQLiteStore.StartRefinement(id, opts...)
	if err == nil {
		s.started(s.calls.Add(1))
	}
	return claim, err
}

// oneLineTranscriber is a batch transcriber that hears one line in every
// recording.
type oneLineTranscriber string

func (l oneLineTranscriber) Transcribe(context.Context, string) (transcribe.BatchResult, error) {
	return transcribe.BatchResult{Transcript: string(l), Words: []transcribe.TimestampedWord{{Text: string(l), Start: 0, End: 0.5}}}, nil
}

// supersededRefinement is an ended session with its recording on this unit,
// and a manager that refines it. Made by newSupersededRefinement, the
// manager's store is store, whose first start of an attempt at the
// refinement stalls and then fails (heldFirstMarkStore): a test lets the
// first attempt's start fail once a second attempt has returned, or waits
// to begin (newerAttemptRanOrWaits). Made by newRefinedSession, store is
// nil.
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

// newRefinedSession is an ended session with its recording in s.dir, and a
// manager that refines it through store(s.db).
func newRefinedSession(t *testing.T, store func(*storage.SQLiteStore) session.Store) *supersededRefinement {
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
	s.manager = session.NewManager(store(s.db), nil, nil, nil, session.NewDetector(time.Hour), 0)
	s.manager.SetBatchTranscriber(oneLineTranscriber(supersededLine))
	t.Cleanup(func() {
		// Bounded: background work that outlives its stop fails the test
		// here instead of hanging the package.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := s.manager.StopBackground(ctx); err != nil {
			t.Errorf("the manager's background work did not end within 30 s of its stop: %v", err)
		}
	})
	return s
}

func newSupersededRefinement(t *testing.T) *supersededRefinement {
	t.Helper()
	var held *heldFirstMarkStore
	s := newRefinedSession(t, func(db *storage.SQLiteStore) session.Store {
		held = &heldFirstMarkStore{SQLiteStore: db, entered: make(chan struct{}), release: make(chan struct{})}
		return held
	})
	s.store = held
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

// newerAttemptRanOrWaits runs newer, an attempt at the session's
// refinement made while an older attempt is held inside its owed mark
// (heldFirstMarkStore), and waits until newer has returned or waits on the
// session manager's lock (waitsOnTheManager); it reports whether newer
// returned, and newer's error comes on the channel it returns either way.
// The mark is made under the manager's lock on refinements, so the newer
// attempt cannot begin while it is held: once newer waits, the caller lets
// the older attempt go on, and the older attempt's failure may then come
// before the newer attempt begins, made while it still owns the refinement.
func newerAttemptRanOrWaits(t *testing.T, newer func() error) (bool, <-chan error) {
	t.Helper()
	result := make(chan error, 1)
	ids := make(chan string, 1)
	go func() {
		ids <- fmt.Sprint(goroutineID())
		result <- newer()
	}()
	id := <-ids
	deadline := time.Now().Add(30 * time.Second)
	for {
		if len(result) == 1 {
			return true, result
		}
		if waitsOnTheManager(id) {
			return false, result
		}
		if time.Now().After(deadline) {
			t.Fatal("the newer attempt neither returned nor waited on the session manager within 30 s while the older one's mark was held")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestAMergeWhoseRefinementWasSupersededRecordsNoFailure fails if the merge
// hook records a merged session's refinement failed, or makes its fallback
// summary, when the merge's attempt at the refinement gave way to a newer
// attempt (a person's Retry) that began while the merge waited for the
// session's sealed lines and then completed. The merge's attempt is the
// start the hook made (mergedSessionHook); the newer start took the
// refinement from it, so its wait ends superseded and it writes nothing. The
// newer attempt's outcome stands, and its commit makes the one summary.
func TestAMergeWhoseRefinementWasSupersededRecordsNoFailure(t *testing.T) {
	runParallel(t)
	var sealed atomic.Bool
	s := newRefinedSession(t, func(db *storage.SQLiteStore) session.Store {
		// The lines are sealed once the newer attempt has started: the
		// merge's attempt, which started first, waited for them until then.
		return &startSignalStore{SQLiteStore: db, started: func(n int32) {
			if n == 2 {
				sealed.Store(true)
			}
		}}
	})
	asked := make(chan struct{}, 1)
	s.manager.SetSessionSealedHook(func(string) error {
		if sealed.Load() {
			return nil
		}
		select {
		case asked <- struct{}{}:
		default:
		}
		return errors.New("the session's lines are not sealed yet")
	})
	summaries := &countingUnitSummarizer{}
	s.manager.SetSummarizer(summaries)
	retry := func(context.Context, string) error {
		t.Error("the merge restored a recording this unit still has")
		return nil
	}
	hook := mergedSessionHook(s.manager, s.db, func() unitSummarizer { return nil }, &recordingBroadcaster{}, func(string) {}, retry)
	merged := make(chan struct{})
	go func() {
		defer close(merged)
		hook(context.Background(), s.id)
	}()
	waitSuperseded(t, asked, "the merge's refinement did not wait for the sealed lines")
	if err := s.manager.RefineSession(context.Background(), s.id, s.audio, s.started); err != nil {
		t.Fatalf("a person's Retry: %v", err)
	}
	if status, transcript := s.refinement(t); status != storage.RefinementCompleted || transcript != supersededLine {
		t.Fatalf("control: the person's Retry left the refinement %q with %q; want it completed with its line", status, transcript)
	}
	waitSuperseded(t, merged, "the merge hook did not return")
	t.Logf("summaries: %d", summaries.calls.Load())
	if status, transcript := s.refinement(t); status != storage.RefinementCompleted || transcript != supersededLine {
		t.Errorf("the merge's attempt, which gave way to a person's Retry, left the refinement %q with %q; want it completed with %q", status, transcript, supersededLine)
	}
	if got := summaries.calls.Load(); got != 1 {
		t.Errorf("the merge and a person's Retry made %d summaries; want 1, the Retry's: the merge's attempt gave way and makes none", got)
	}
}

// TestAMergeWhoseStartFailsWritesNothing fails if a merge whose start of
// its attempt at the refinement failed writes an outcome over a person's
// Retry that began and completed while that start was held. A start that
// fails wrote no number, so the merge holds nothing; it makes its summary
// at once, as a merge that starts no attempt does (onSessionMerged), from
// the text the Retry refined.
func TestAMergeWhoseStartFailsWritesNothing(t *testing.T) {
	runParallel(t)
	s := newSupersededRefinement(t)
	summaries := &countingUnitSummarizer{}
	s.manager.SetSummarizer(summaries)
	retry := func(context.Context, string) error {
		t.Error("the merge restored a recording this unit still has")
		return nil
	}
	hook := mergedSessionHook(s.manager, s.db, func() unitSummarizer { return nil }, &recordingBroadcaster{}, func(string) {}, retry)
	merged := make(chan struct{})
	go func() {
		defer close(merged)
		hook(context.Background(), s.id)
	}()
	waitSuperseded(t, s.store.entered, "the merge did not start its attempt")
	if err := s.manager.RefineSession(context.Background(), s.id, s.audio, s.started); err != nil {
		t.Fatalf("a person's Retry: %v", err)
	}
	close(s.store.release)
	waitSuperseded(t, merged, "the merge hook did not return")
	got, err := s.db.GetSession(s.id)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("refinement=%s error=%q summary=%s summaries=%d", got.RefinementStatus, got.RefinementError, got.SummaryStatus, summaries.calls.Load())
	if got.RefinementStatus != storage.RefinementCompleted || got.RefinedTranscript != supersededLine || got.RefinementError != "" {
		t.Errorf("the merge, whose start failed, left the refinement %q with %q and error %q; want the Retry's completed refinement", got.RefinementStatus, got.RefinedTranscript, got.RefinementError)
	}
	if got.SummaryStatus != storage.SummaryCompleted {
		t.Errorf("the summary is %q after the merge; want completed", got.SummaryStatus)
	}
}

// TestARetryWhoseRefinementWasSupersededLeavesNoFailureWarning fails if a
// Retry press whose attempt at the refinement failed after a newer press
// had begun and completed leaves "Retry refinement failed" on /api/status.
// Every press goes through retryRefinement, whose warning outlives the
// newer press that cleared it: the page would warn of a failure the
// session's refinement does not have. The newer press cannot begin while
// the older press's mark is held (newerAttemptRanOrWaits): when it waited,
// the older press may fail first and warn, and the newer press's
// completion must then clear that warning.
func TestARetryWhoseRefinementWasSupersededLeavesNoFailureWarning(t *testing.T) {
	runParallel(t)
	s := newSupersededRefinement(t)
	warnings := newWarningsRegistry()
	// The runner's background is the session manager, as the app's runner
	// has it (newAppDeleteRunner): each press is an attempt it tracks.
	retry := withTestDefaults(&segmentDeleteRunner{store: s.db, audioDir: func() string { return s.dir }, refine: s.manager.RefineSession, warnings: warnings, background: s.manager}).retryRefinement
	older := make(chan error, 1)
	go func() { older <- retry(context.Background(), s.id) }()
	waitSuperseded(t, s.store.entered, "the older press's refinement did not try to mark itself owed")
	newerFirst, newer := newerAttemptRanOrWaits(t, func() error { return retry(context.Background(), s.id) })
	if newerFirst {
		if err := <-newer; err != nil {
			t.Fatalf("the newer press: %v", err)
		}
		if keys := warnings.KeysWithPrefix(refinementRetryWarningKeyPrefix); len(keys) != 0 {
			t.Fatalf("control: after the newer press completed, /api/status warns %v", warnings.List())
		}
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
	if !newerFirst {
		if err := <-newer; err != nil {
			t.Fatalf("the newer press: %v", err)
		}
	}
	t.Logf("the newer press ran first=%t", newerFirst)
	if keys := warnings.KeysWithPrefix(refinementRetryWarningKeyPrefix); len(keys) != 0 {
		t.Errorf("after both presses, the older one's mark having failed, /api/status warns %v; want no warning: the newer press's refinement completed", warnings.List())
	}
	if status, transcript := s.refinement(t); status != storage.RefinementCompleted || transcript != supersededLine {
		t.Errorf("the refinement is %q with %q after both presses; want it completed with %q", status, transcript, supersededLine)
	}
}

// secondMarkFailsStore is a SQLite store whose second start of an attempt
// at the refinement (StartRefinement) fails and writes nothing, as a write
// that errors does. Every other start is the store's own.
type secondMarkFailsStore struct {
	*storage.SQLiteStore
	calls atomic.Int32
}

func (s *secondMarkFailsStore) StartRefinement(id string, opts ...storage.EndOption) (storage.RefinementClaim, error) {
	if s.calls.Add(1) == 2 {
		return storage.RefinementClaim{}, errors.New("synthetic failure of the newer press's start")
	}
	return s.SQLiteStore.StartRefinement(id, opts...)
}

// TestAnOlderRetryThatGivesWayKeepsTheNewerPressesFailureWarning fails if a
// Retry press that gives way to a newer press clears the newer press's
// "Retry refinement failed" warning from /api/status. The older press waits
// for the session's lines to be sealed; the newer press cannot mark the
// refinement owed, so it records the refinement failed and warns of it;
// the older press then sees the newer one and gives way, refining nothing.
// Its give-way returned nil, which the Retry wrapper
// (retryRefinementWithFailureWarning) read as a refinement that succeeded:
// it cleared the newer press's warning while the refinement stayed failed.
func TestAnOlderRetryThatGivesWayKeepsTheNewerPressesFailureWarning(t *testing.T) {
	runParallel(t)
	s := newRefinedSession(t, func(db *storage.SQLiteStore) session.Store { return &secondMarkFailsStore{SQLiteStore: db} })
	manager, id := s.manager, s.id
	var sealed atomic.Bool
	asked := make(chan struct{}, 1)
	manager.SetSessionSealedHook(func(string) error {
		select {
		case asked <- struct{}{}:
		default:
		}
		if sealed.Load() {
			return nil
		}
		return errors.New("the session's lines are not sealed yet")
	})
	warnings := newWarningsRegistry()
	retry := retryRunner(s.db, func() string { return s.dir }, nil, manager.RefineSession, warnings).retryRefinement
	older := make(chan error, 1)
	go func() { older <- retry(context.Background(), id) }()
	waitSuperseded(t, asked, "the older press did not call the sealed hook")
	// Bounded: a newer press that waits for the sealed lines, which the hook
	// never reports here, ends with this context.
	newerCtx, cancelNewer := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelNewer()
	if err := retry(newerCtx, id); err == nil {
		t.Fatal("control: the newer press, whose mark failed, returned no error")
	}
	if keys := warnings.KeysWithPrefix(refinementRetryWarningKeyPrefix); len(keys) != 1 {
		t.Fatalf("control: after the newer press's mark failed, /api/status warns %v; want its Retry warning", warnings.List())
	}
	sealed.Store(true)
	select {
	case err := <-older:
		if !errors.Is(err, session.ErrRefinementSuperseded) {
			t.Errorf("the older press, which gave way to the newer one, returned %v; want an error that wraps session.ErrRefinementSuperseded", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the older press did not return within 60 s")
	}
	if keys := warnings.KeysWithPrefix(refinementRetryWarningKeyPrefix); len(keys) != 1 {
		t.Errorf("after the older press gave way, /api/status warns %v; want the newer press's Retry warning, for a refinement that is still failed", warnings.List())
	}
	if status, _ := s.refinement(t); status != storage.RefinementFailed {
		t.Errorf("the refinement is %q after both presses; want it failed, as the newer press recorded it", status)
	}
}

// TestASupersededSegmentDeletionRefinementLeavesNoWarning fails if the
// refinement a segment deletion owes, which the start runs
// (refineUnfinishedDeletion), leaves "Refinement after segment deletion
// failed" on /api/status when its attempt failed after a newer attempt (a
// person's Retry) had begun and completed. The deletion's refinement wraps
// any error (refinementAfterSegmentDeletionError), and
// applyPendingSpliceRecoveryWarnings warned of every one: the page would
// warn of a failure the session's refinement does not have. The newer
// attempt cannot begin while the deletion's mark is held
// (newerAttemptRanOrWaits): when it waited, the deletion's refinement may
// fail first, while it still owns the refinement, and report its own
// failure, which the start, applying the outcomes after the newer attempt
// began, warns of no more.
func TestASupersededSegmentDeletionRefinementLeavesNoWarning(t *testing.T) {
	runParallel(t)
	s := newSupersededRefinement(t)
	// The runner's background is the session manager, as the app's runner
	// has it (newAppDeleteRunner): the deletion's refinement is an attempt
	// it tracks, and its failure is warned of only while it owns the
	// refinement.
	runner := withTestDefaults(&segmentDeleteRunner{store: s.db, audioDir: func() string { return s.dir }, refine: s.manager.RefineSession, background: s.manager})
	outcome := make(chan pendingSpliceOutcome, 1)
	go func() { outcome <- runner.refineUnfinishedDeletion(context.Background(), nil, s.dir, s.id) }()
	waitSuperseded(t, s.store.entered, "the deletion's refinement did not try to mark itself owed")
	newerFirst, newer := newerAttemptRanOrWaits(t, func() error { return s.manager.RefineSession(context.Background(), s.id, s.audio, s.started) })
	if newerFirst {
		if err := <-newer; err != nil {
			t.Fatalf("a person's Retry: %v", err)
		}
	}
	close(s.store.release)
	var got pendingSpliceOutcome
	select {
	case got = <-outcome:
	case <-time.After(30 * time.Second):
		t.Fatal("the deletion's refinement did not return within 30 s")
	}
	if !newerFirst {
		if err := <-newer; err != nil {
			t.Fatalf("a person's Retry: %v", err)
		}
	}
	t.Logf("the person's Retry ran first=%t; the deletion's refinement reported %v", newerFirst, got.Err)
	if newerFirst && !errors.Is(got.Err, session.ErrRefinementSuperseded) {
		t.Fatalf("control: the deletion's refinement, whose mark failed after a newer attempt began, reported %v; want an error that wraps session.ErrRefinementSuperseded", got.Err)
	}
	if got.Err == nil {
		t.Fatal("control: the deletion's refinement, whose mark failed, reported no error")
	}
	registry := newWarningsRegistry()
	applyPendingSpliceRecoveryWarnings(registry, []pendingSpliceOutcome{got})
	if keys := registry.KeysWithPrefix(pendingSpliceRefinementKeyPrefix); len(keys) != 0 {
		t.Errorf("after the deletion's refinement failed and a newer attempt completed, /api/status warns %v; want no warning: the newer attempt's refinement completed", registry.List())
	}
	if status, transcript := s.refinement(t); status != storage.RefinementCompleted || transcript != supersededLine {
		t.Errorf("the refinement is %q with %q; want it completed with %q", status, transcript, supersededLine)
	}
}

// TestAMergeWhoseRestoreFailsRecordsNoFailureOverARetry fails if the merge
// hook records a merged session's refinement failed over a person's Retry
// when the merge's restore of the session's recording fails after that
// Retry began. The restore fails before the merge's own RefineSession
// begins an attempt, so its error carries no sign of the Retry's attempt,
// and the failure recorder (newMergedRefinementFailureRecorder) wrote failed
// over the Retry's completed transcript, or under the Retry while it still
// waited for the session's lines to be sealed. With no Retry, the restore's
// failure is the merge's own, and still leaves the refinement failed.
func TestAMergeWhoseRestoreFailsRecordsNoFailureOverARetry(t *testing.T) {
	runParallel(t)
	for _, test := range []struct {
		name string
		// retry is when a person's Retry runs: "" for none, "completed"
		// for one that completes during the merge's restore, "waiting"
		// for one that waits for the sealed lines when the restore fails.
		retry string
		want  string
	}{
		{name: "a Retry completed during the restore", retry: "completed", want: storage.RefinementCompleted},
		{name: "a Retry waits when the restore fails", retry: "waiting", want: storage.RefinementCompleted},
		{name: "control: no Retry", want: storage.RefinementFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newRefinedSession(t, func(db *storage.SQLiteStore) session.Store { return db })
			// The merge took a recording removed from this unit, so it
			// restores it first (onSessionMerged).
			if _, err := s.db.DB().Exec(`UPDATE sessions SET audio_removed_at = ? WHERE id = ?`, "2026-11-20T09:00:00Z", s.id); err != nil {
				t.Fatal(err)
			}
			var sealed atomic.Bool
			sealed.Store(test.retry != "waiting")
			asked := make(chan struct{}, 1)
			s.manager.SetSessionSealedHook(func(string) error {
				if sealed.Load() {
					return nil
				}
				select {
				case asked <- struct{}{}:
				default:
				}
				return errors.New("the session's lines are not sealed yet")
			})
			restoring, fail := make(chan struct{}), make(chan struct{})
			runner := retryRunner(s.db, func() string { return s.dir }, func(ctx context.Context, _ storage.Session) (deletionRecordingSet, error) {
				close(restoring)
				select { // bounded: the stop ends a restore the test never failed
				case <-fail:
				case <-ctx.Done():
				}
				return deletionRecordingSet{}, errors.New("synthetic failure of the merge's restore")
			}, s.manager.RefineSession, newWarningsRegistry())
			runner.background = s.manager // as the app's runner has it
			hook := mergedSessionHook(s.manager, s.db, fixedSummarizerOf(fixedSummarizer{}), &recordingBroadcaster{}, func(string) {}, runner.retryRefinement)
			merged := make(chan struct{})
			go func() {
				defer close(merged)
				hook(context.Background(), s.id)
			}()
			waitSuperseded(t, restoring, "the merge hook did not restore the removed recording")
			pressed := make(chan error, 1)
			switch test.retry {
			case "completed":
				pressed <- s.manager.RefineSession(context.Background(), s.id, s.audio, s.started)
				if status, transcript := s.refinement(t); status != storage.RefinementCompleted || transcript != supersededLine {
					t.Fatalf("control: the person's Retry left the refinement %q with %q; want it completed with its line", status, transcript)
				}
			case "waiting":
				go func() { pressed <- s.manager.RefineSession(context.Background(), s.id, s.audio, s.started) }()
				waitSuperseded(t, asked, "the person's Retry did not wait for the sealed lines")
			}
			close(fail)
			waitSuperseded(t, merged, "the merge hook did not return")
			if status, _ := s.refinement(t); test.retry != "" && status == storage.RefinementFailed {
				t.Errorf("the merge's restore, which failed after a person's Retry began, left the refinement %q: the merge's failure recorder wrote over the Retry's attempt", status)
			}
			if test.retry != "" {
				sealed.Store(true)
				select {
				case err := <-pressed:
					if err != nil {
						t.Fatalf("the person's Retry: %v", err)
					}
				case <-time.After(60 * time.Second):
					t.Fatal("the person's Retry did not return within 60 s")
				}
			}
			status, transcript := s.refinement(t)
			if status != test.want {
				t.Errorf("the refinement is %q after the merge and the Retry; want %q", status, test.want)
			}
			if test.want == storage.RefinementCompleted && transcript != supersededLine {
				t.Errorf("the refined transcript is %q; want the Retry's %q", transcript, supersededLine)
			}
		})
	}
}

// TestARetryWhoseRestoreFailsWarnsNoFailureOverAnotherAttempt fails if a
// person's Retry whose restore of the session's recording fails, before its
// own RefineSession begins an attempt, leaves "Retry refinement failed" on
// /api/status while another attempt at the refinement completed it after the
// Retry began, or is refining it. The restore's error carries no sign of the
// other attempt, and the Retry wrapper (retryRefinementWithFailureWarning)
// warned of it. A failure with no other attempt is still warned, also when
// the refinement was completed before the Retry began.
func TestARetryWhoseRestoreFailsWarnsNoFailureOverAnotherAttempt(t *testing.T) {
	runParallel(t)
	for _, test := range []struct {
		name string
		// other is the other attempt at the refinement: "" for none,
		// "before" for one that completed before the Retry began,
		// "completed" for one that completes during the Retry's restore,
		// "waiting" for one that waits for the sealed lines when the
		// restore fails.
		other  string
		warned bool
	}{
		{name: "another attempt completed during the restore", other: "completed"},
		{name: "another attempt waits when the restore fails", other: "waiting"},
		{name: "control: no other attempt", warned: true},
		{name: "control: the refinement completed before the Retry began", other: "before", warned: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newRefinedSession(t, func(db *storage.SQLiteStore) session.Store { return db })
			// The recording was removed from this unit, so the Retry
			// restores it first (retryRefinement).
			if _, err := s.db.DB().Exec(`UPDATE sessions SET audio_removed_at = ? WHERE id = ?`, "2026-11-20T09:00:00Z", s.id); err != nil {
				t.Fatal(err)
			}
			var sealed atomic.Bool
			sealed.Store(test.other != "waiting")
			asked := make(chan struct{}, 1)
			s.manager.SetSessionSealedHook(func(string) error {
				if sealed.Load() {
					return nil
				}
				select {
				case asked <- struct{}{}:
				default:
				}
				return errors.New("the session's lines are not sealed yet")
			})
			if test.other == "before" {
				if err := s.manager.RefineSession(context.Background(), s.id, s.audio, s.started); err != nil {
					t.Fatalf("control: the earlier refinement: %v", err)
				}
			}
			restoring, fail := make(chan struct{}), make(chan struct{})
			warnings := newWarningsRegistry()
			runner := retryRunner(s.db, func() string { return s.dir }, func(context.Context, storage.Session) (deletionRecordingSet, error) {
				close(restoring)
				<-fail
				return deletionRecordingSet{}, errors.New("synthetic failure of the Retry's restore")
			}, s.manager.RefineSession, warnings)
			runner.background = s.manager // as the app's runner has it
			pressed := make(chan error, 1)
			go func() { pressed <- runner.retryRefinement(context.Background(), s.id) }()
			waitSuperseded(t, restoring, "the Retry did not restore the removed recording")
			other := make(chan error, 1)
			switch test.other {
			case "completed":
				other <- s.manager.RefineSession(context.Background(), s.id, s.audio, s.started)
			case "waiting":
				go func() { other <- s.manager.RefineSession(context.Background(), s.id, s.audio, s.started) }()
				waitSuperseded(t, asked, "the other attempt did not wait for the sealed lines")
			}
			close(fail)
			select {
			case err := <-pressed:
				if err == nil {
					t.Fatal("control: the Retry whose restore failed returned no error")
				}
			case <-time.After(60 * time.Second):
				t.Fatal("the Retry did not return within 60 s")
			}
			if warned := len(warnings.KeysWithPrefix(refinementRetryWarningKeyPrefix)) == 1; warned != test.warned {
				t.Errorf("after the Retry's restore failed, /api/status warns %v; want a Retry warning: %t", warnings.List(), test.warned)
			}
			if test.other != "completed" && test.other != "waiting" {
				return
			}
			sealed.Store(true)
			select {
			case err := <-other:
				if err != nil {
					t.Fatalf("the other attempt: %v", err)
				}
			case <-time.After(60 * time.Second):
				t.Fatal("the other attempt did not return within 60 s")
			}
			if status, transcript := s.refinement(t); status != storage.RefinementCompleted || transcript != supersededLine {
				t.Errorf("control: the other attempt left the refinement %q with %q; want it completed with %q", status, transcript, supersededLine)
			}
		})
	}
}

// TestARetryFailureWarningClearsWhenALaterRefinementPublishes fails if a
// "Retry refinement failed" warning stays on /api/status after a later
// refinement of the session that did not come through the Retry wrapper
// (here a direct RefineSession, as a kept recording's or a merge's)
// published: the page would tell of a failure the session no longer has.
// Sol's probe N1 of the review of 31aeec8e, kept as written apart from its
// format.
func TestARetryFailureWarningClearsWhenALaterRefinementPublishes(t *testing.T) {
	runParallel(t)
	s := newRefinedSession(t, func(db *storage.SQLiteStore) session.Store { return db })
	if _, err := s.db.DB().Exec(`UPDATE sessions SET audio_removed_at = ? WHERE id = ?`, "2026-11-20T09:00:00Z", s.id); err != nil {
		t.Fatal(err)
	}
	warnings := newWarningsRegistry()
	runner := retryRunner(s.db, func() string { return s.dir }, func(context.Context, storage.Session) (deletionRecordingSet, error) {
		return deletionRecordingSet{}, errors.New("the restore is refused")
	}, s.manager.RefineSession, warnings)
	runner.background = s.manager
	if err := runner.retryRefinement(context.Background(), s.id); err == nil {
		t.Fatal("control: the restore succeeded")
	}
	if n := len(warnings.KeysWithPrefix(refinementRetryWarningKeyPrefix)); n != 1 {
		t.Fatalf("control: the failed restore left the warnings %v; want one Retry warning", warnings.List())
	}
	if err := s.manager.RefineSession(context.Background(), s.id, s.audio, s.started); err != nil {
		t.Fatal(err)
	}
	status, text := s.refinement(t)
	if status != storage.RefinementCompleted || text != supersededLine {
		t.Fatalf("control: the later refinement left %q %q", status, text)
	}
	t.Logf("after the later refinement: status=%s transcript=%q warnings=%v", status, text, statusWarnings(t, warnings))
	if len(warnings.KeysWithPrefix(refinementRetryWarningKeyPrefix)) != 0 {
		t.Error("the Retry failure warning survived a later refinement that published")
	}
}

// countingUnitSummarizer is a summarizer that counts its summaries.
type countingUnitSummarizer struct{ calls atomic.Int32 }

func (s *countingUnitSummarizer) Summarize(context.Context, string, string) (string, string, string, string, error) {
	s.calls.Add(1)
	return "a title", "a summary", "", "", nil
}

// TestAMergeWhoseRestoreFailsAfterAnotherAttemptCompletedMakesNoSummary
// fails if a merge whose restore of the removed recording fails after
// another attempt at the session's refinement began and completed makes its
// fallback summary: the session gets a second summary, after the other
// attempt's. Sol's probe B2 of the review of 31aeec8e, kept as written
// apart from its format.
func TestAMergeWhoseRestoreFailsAfterAnotherAttemptCompletedMakesNoSummary(t *testing.T) {
	runParallel(t)
	s := newRefinedSession(t, func(db *storage.SQLiteStore) session.Store { return db })
	if _, err := s.db.DB().Exec(`UPDATE sessions SET audio_removed_at = ? WHERE id = ?`, "2026-11-20T09:00:00Z", s.id); err != nil {
		t.Fatal(err)
	}
	summaries := &countingUnitSummarizer{}
	s.manager.SetSummarizer(summaries)
	restoring, fail := make(chan struct{}), make(chan struct{})
	runner := retryRunner(s.db, func() string { return s.dir }, func(ctx context.Context, _ storage.Session) (deletionRecordingSet, error) {
		close(restoring)
		select { // bounded: the stop ends a restore the test never failed
		case <-fail:
		case <-ctx.Done():
		}
		return deletionRecordingSet{}, errors.New("the merge's restore is refused")
	}, s.manager.RefineSession, newWarningsRegistry())
	runner.background = s.manager
	hook := mergedSessionHook(s.manager, s.db, func() unitSummarizer { return nil }, &recordingBroadcaster{}, func(string) {}, runner.retryRefinement)
	merged := make(chan struct{})
	go func() {
		defer close(merged)
		hook(context.Background(), s.id)
	}()
	waitSuperseded(t, restoring, "the merge did not restore")
	if err := s.manager.RefineSession(context.Background(), s.id, s.audio, s.started); err != nil {
		t.Fatal(err)
	}
	if got := summaries.calls.Load(); got != 1 {
		t.Fatalf("control: the other attempt made %d summaries; want 1", got)
	}
	close(fail)
	waitSuperseded(t, merged, "the merge did not finish")
	status, text := s.refinement(t)
	t.Logf("status=%s transcript=%q summaries=%d", status, text, summaries.calls.Load())
	if status != storage.RefinementCompleted || text != supersededLine {
		t.Fatalf("the completed refinement was lost: %s %q", status, text)
	}
	if got := summaries.calls.Load(); got != 1 {
		t.Errorf("the merge whose restore lost to a completed attempt made another summary: %d in all; want 1", got)
	}
}

// TestACancelledOlderRetryKeepsTheNewerFailureWarning fails if a Retry
// whose wait for the session's sealed lines is cancelled after a newer
// Retry began and failed clears the newer one's failure warning: the page
// would show a failed refinement with no word of why. Sol's probe N3 of
// the review of 31aeec8e, kept as written apart from its format.
func TestACancelledOlderRetryKeepsTheNewerFailureWarning(t *testing.T) {
	runParallel(t)
	s := newRefinedSession(t, func(db *storage.SQLiteStore) session.Store { return &secondMarkFailsStore{SQLiteStore: db} })
	asked := make(chan struct{}, 1)
	s.manager.SetSessionSealedHook(func(string) error {
		select {
		case asked <- struct{}{}:
		default:
		}
		return errors.New("the lines are still unsealed")
	})
	warnings := newWarningsRegistry()
	runner := retryRunner(s.db, func() string { return s.dir }, nil, s.manager.RefineSession, warnings)
	runner.background = s.manager
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	older := make(chan error, 1)
	go func() { older <- runner.retryRefinement(ctx, s.id) }()
	waitSuperseded(t, asked, "the older Retry did not wait")
	// Bounded: a newer Retry that waits for the sealed lines, which the hook
	// never reports here, ends with this context.
	newerCtx, cancelNewer := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelNewer()
	if err := runner.retryRefinement(newerCtx, s.id); err == nil {
		t.Fatal("control: the newer Retry's mark did not fail")
	}
	if len(warnings.KeysWithPrefix(refinementRetryWarningKeyPrefix)) != 1 {
		t.Fatalf("control: the newer Retry's failure warning is missing: %v", warnings.List())
	}
	cancel()
	var err error
	select {
	case err = <-older:
	case <-time.After(10 * time.Second):
		t.Fatal("the cancelled Retry did not return")
	}
	status, _ := s.refinement(t)
	t.Logf("cancelled older error=%v refinement=%s warnings=%v", err, status, statusWarnings(t, warnings))
	if status != storage.RefinementFailed {
		t.Fatalf("control: the refinement is %s; want failed", status)
	}
	if len(warnings.KeysWithPrefix(refinementRetryWarningKeyPrefix)) != 1 {
		t.Error("the cancelled older Retry cleared the newer Retry's failure warning")
	}
	if !errors.Is(err, session.ErrRefinementSuperseded) {
		t.Errorf("the cancelled older Retry, which a newer one overtook, returned %v; want an error that wraps ErrRefinementSuperseded", err)
	}
}

// firstMarkFailsStore is a SQLite store whose first start of an attempt at
// the refinement (StartRefinement) fails and writes nothing; every later
// start is the store's own.
type firstMarkFailsStore struct {
	*storage.SQLiteStore
	calls atomic.Int32
}

func (s *firstMarkFailsStore) StartRefinement(id string, opts ...storage.EndOption) (storage.RefinementClaim, error) {
	if s.calls.Add(1) == 1 {
		return storage.RefinementClaim{}, errors.New("the first start fails")
	}
	return s.SQLiteStore.StartRefinement(id, opts...)
}

// TestADelayedDeletionFailureWarnsNothingAfterASuccessfulRetry fails if the
// start's recovery of a segment deletion, whose refinement failed, warns of
// that failure when its outcomes are applied after a person's Retry
// refined the session: the outcomes are applied once every recovery has
// run, and the Retry's outcome stands. The recovery runs through the
// runner the app builds, whose background is the session manager
// (newAppDeleteRunner), as the Retry does. Sol's probe N2 of the review of
// 31aeec8e, kept as written apart from its format and that background.
func TestADelayedDeletionFailureWarnsNothingAfterASuccessfulRetry(t *testing.T) {
	runParallel(t)
	s := newRefinedSession(t, func(db *storage.SQLiteStore) session.Store { return &firstMarkFailsStore{SQLiteStore: db} })
	recovery := recoveryRunner(s.db, s.dir, nil, s.manager.RefineSession)
	recovery.background = s.manager
	outcome := recovery.refineUnfinishedDeletion(context.Background(), nil, s.dir, s.id)
	if outcome.Err == nil || errors.Is(outcome.Err, session.ErrRefinementSuperseded) {
		t.Fatalf("control: the recovery's refinement returned %v; want its own failure", outcome.Err)
	}
	warnings := newWarningsRegistry()
	retry := retryRunner(s.db, func() string { return s.dir }, nil, s.manager.RefineSession, warnings)
	retry.background = s.manager
	if err := retry.retryRefinement(context.Background(), s.id); err != nil {
		t.Fatal(err)
	}
	status, text := s.refinement(t)
	if status != storage.RefinementCompleted || text != supersededLine {
		t.Fatalf("control: the Retry left %s %q", status, text)
	}
	if len(warnings.List()) != 0 {
		t.Fatalf("control: warnings before the outcomes are applied: %v", warnings.List())
	}
	applyPendingSpliceRecoveryWarnings(warnings, []pendingSpliceOutcome{outcome})
	t.Logf("after the Retry and then the recovery's outcomes: refinement=%s warnings=%v", status, statusWarnings(t, warnings))
	if len(warnings.KeysWithPrefix(pendingSpliceRefinementKeyPrefix)) != 0 {
		t.Error("the recovery's failure was warned of after a newer attempt, a Retry, refined the session")
	}
}
