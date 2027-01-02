package session

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// reviewBlockedMark is a SQLite store whose first start of a refinement
// attempt (StartRefinement, the one statement that takes the attempt's
// number and writes its mark) waits until release is closed and then fails,
// as a write that stalls on the database and errors does. It closes entered
// when that first start begins. Every later start is the store's own.
type reviewBlockedMark struct {
	*storage.SQLiteStore
	entered, release chan struct{}
	calls            atomic.Int32
}

func (s *reviewBlockedMark) StartRefinement(id string, opts ...storage.EndOption) (storage.RefinementClaim, error) {
	if s.calls.Add(1) == 1 {
		close(s.entered)
		<-s.release
		return storage.RefinementClaim{}, errors.New("planted start failure")
	}
	return s.SQLiteStore.StartRefinement(id, opts...)
}

// TestReviewFailedMarkCannotOverwriteACompletedRetry fails if a refinement
// attempt whose start failed records the refinement failed over a newer
// attempt of the same session that completed meanwhile. Two Retry presses
// each start an attempt (internal/server, the Retry route runs each in its
// own goroutine). Sol's probe of the review of 4e6c5d47, in its row-level
// form: the mark was a write of its own, made under a lock of the manager's,
// and is now part of the start, one statement on the session's row that
// takes the attempt's number (storage's StartRefinement). A start that fails
// writes nothing and holds nothing, so the newer attempt, which nothing makes
// wait for it, completes, and the older attempt returns its start's error
// with no outcome written.
func TestReviewFailedMarkCannotOverwriteACompletedRetry(t *testing.T) {
	runParallel(t)
	db := openStore(t, "concurrent.db")
	const id = "20261120080131"
	audio := endedWithRecording(t, db, id)
	broken := &reviewBlockedMark{SQLiteStore: db, entered: make(chan struct{}), release: make(chan struct{})}
	manager := NewManager(broken, nil, nil, nil, NewDetector(time.Hour), 0)
	manager.SetBatchTranscriber(batchTranscriberMock{transcript: "successful concurrent retry"})
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	returned := make(chan error, 1)
	go func() { returned <- manager.RefineSession(context.Background(), id, audio, time.Time{}) }()
	<-broken.entered
	newerAttemptRan(t, manager, id, audio)
	before, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if before.RefinementStatus != storage.RefinementCompleted || !strings.Contains(before.RefinedTranscript, "successful concurrent retry") {
		t.Fatalf("control: concurrent retry not complete: %+v", before)
	}
	close(broken.release)
	if err := <-returned; err == nil {
		t.Fatal("control: the attempt whose start failed returned no error")
	}
	after, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("before the failed start returned: status=%s transcript=%q; after: status=%s transcript=%q error=%q", before.RefinementStatus, before.RefinedTranscript, after.RefinementStatus, after.RefinedTranscript, after.RefinementError)
	if after.RefinementStatus != storage.RefinementCompleted || after.RefinedTranscript != before.RefinedTranscript || after.RefinementError != "" {
		t.Fatal("the attempt whose start failed overwrote a concurrent successful refinement")
	}
}

// refinementStatuses returns the refinement statuses hub announced for
// session id, in order.
func refinementStatuses(hub *hubMock, id string) []string {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	var statuses []string
	for _, event := range hub.componentStatuses {
		if event.sessionID == id && event.component == "refinement" {
			statuses = append(statuses, event.status)
		}
	}
	return statuses
}

// TestAnOlderRefinementAttemptWhoseMarkFailedAnnouncesNoFailure fails if a
// refinement attempt whose start failed announces the refinement failed to
// the page after a newer attempt of the same session completed: the page
// would show a failure for a refinement that is complete. The older attempt
// still returns its error to its caller. Its row-level form: the mark is part
// of the start (TestReviewFailedMarkCannotOverwriteACompletedRetry), and a
// start that fails writes and announces nothing, so the newer attempt's
// completion is the one announcement.
func TestAnOlderRefinementAttemptWhoseMarkFailedAnnouncesNoFailure(t *testing.T) {
	runParallel(t)
	db := openStore(t, "announced.db")
	const id = "20261120080131"
	audio := endedWithRecording(t, db, id)
	broken := &reviewBlockedMark{SQLiteStore: db, entered: make(chan struct{}), release: make(chan struct{})}
	hub := &hubMock{}
	manager := NewManager(broken, nil, nil, hub, NewDetector(time.Hour), 0)
	manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the newer attempt's lines"})
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	returned := make(chan error, 1)
	go func() { returned <- manager.RefineSession(context.Background(), id, audio, time.Time{}) }()
	<-broken.entered
	newerAttemptRan(t, manager, id, audio)
	if got := refinementStatuses(hub, id); len(got) != 1 || got[0] != storage.ComponentStatusConnected {
		t.Fatalf("control: the newer attempt announced %v; want its completion alone, [%s]", got, storage.ComponentStatusConnected)
	}
	close(broken.release)
	if err := <-returned; err == nil {
		t.Fatal("control: the older attempt, whose start failed, returned no error")
	}
	got := refinementStatuses(hub, id)
	t.Logf("the refinement announcements: %v", got)
	if len(got) != 1 || got[0] != storage.ComponentStatusConnected {
		t.Fatalf("the refinement announcements are %v; want the newer attempt's completion alone: the older attempt, whose start failed, announced a failure", got)
	}
}

// heldFirstTranscriber is a batch transcriber whose first transcription
// waits until release is closed and then fails, as a provider that stalls
// and refuses does; it closes entered when that first call begins. Every
// later call returns transcript.
type heldFirstTranscriber struct {
	entered, release chan struct{}
	calls            atomic.Int32
	transcript       string
}

func (h *heldFirstTranscriber) Transcribe(ctx context.Context, audioPath string) (transcribe.BatchResult, error) {
	if h.calls.Add(1) == 1 {
		close(h.entered)
		<-h.release
		return transcribe.BatchResult{}, errors.New("the provider refused the older attempt's recording")
	}
	return batchTranscriberMock{transcript: h.transcript}.Transcribe(ctx, audioPath)
}

// TestAnOlderRefinementWhoseTranscriptionFailsLeavesANewerOnesTranscript
// fails if a Retry pressed while an attempt that had claimed the session
// transcribes starts a second attempt, or if the running attempt's failure is
// then not the outcome recorded and announced. Its row-level form: the probe's
// newer attempt claimed and completed while the older one transcribed; a
// start is now refused while the refinement runs (decision D2), so the
// running attempt's outcome stands, recorded and announced once.
func TestAnOlderRefinementWhoseTranscriptionFailsLeavesANewerOnesTranscript(t *testing.T) {
	runParallel(t)
	db := openStore(t, "transcription.db")
	const id = "20261120080131"
	audio := endedWithRecording(t, db, id)
	hub := &hubMock{}
	manager := NewManager(db, nil, nil, hub, NewDetector(time.Hour), 0)
	transcriber := &heldFirstTranscriber{entered: make(chan struct{}), release: make(chan struct{}), transcript: "the newer attempt's lines"}
	manager.SetBatchTranscriber(transcriber)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	release := releaseOnCleanup(t, transcriber.release)
	returned := make(chan error, 1)
	go func() { returned <- manager.RefineSession(context.Background(), id, audio, time.Time{}) }()
	<-transcriber.entered
	pressRefusedWhileRunning(t, manager, db, id, audio)
	release()
	if err := <-returned; !errors.Is(err, ErrRefinementFailed) {
		t.Fatalf("the running attempt, whose transcription failed, returned %v; want an error that wraps ErrRefinementFailed", err)
	}
	after, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if after.RefinementStatus != storage.RefinementFailed || !strings.Contains(after.RefinementError, "the provider refused the older attempt's recording") {
		t.Errorf("the refinement is %q (%q); want failed with the running attempt's reason", after.RefinementStatus, after.RefinementError)
	}
	if got := refinementStatuses(hub, id); len(got) != 1 || got[0] != storage.ComponentStatusError {
		t.Errorf("the refinement announcements are %v; want the running attempt's failure alone, [%s]", got, storage.ComponentStatusError)
	}
}

// TestAnOlderRefinementWhoseTranscriptionFailsMakesNoSummary fails if a
// Retry pressed while an attempt at the session's refinement transcribes
// starts a second attempt, or if the running attempt's failure then makes
// other than the one summary its commit starts. Its row-level form: a start
// is refused while the refinement runs (decision D2, storage's
// ErrRefinementRunning), so there is no newer attempt for the older one to
// race, and the running attempt's outcome stands. The supersession of a
// running attempt by a segment deletion is
// TestARefinementFromBeforeADeletionLeavesTheNewerRefinement's.
func TestAnOlderRefinementWhoseTranscriptionFailsMakesNoSummary(t *testing.T) {
	runParallel(t)
	db := openStore(t, "older-failure.db")
	const id = "20261120080131"
	audio := endedWithWords(t, db, id, "the live words")
	summarizer := &countingSummarizer{}
	manager := NewManager(db, nil, summarizer, nil, NewDetector(time.Hour), 0)
	transcriber := &heldFirstTranscriber{entered: make(chan struct{}), release: make(chan struct{}), transcript: "the newer attempt's lines"}
	manager.SetBatchTranscriber(transcriber)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	release := releaseOnCleanup(t, transcriber.release)
	returned := make(chan error, 1)
	go func() { returned <- manager.RefineSession(context.Background(), id, audio, time.Time{}) }()
	<-transcriber.entered
	pressRefusedWhileRunning(t, manager, db, id, audio)
	if got := summarizer.calls.Load(); got != 0 {
		t.Fatalf("the refused press made %d summaries; want none", got)
	}
	release()
	if err := <-returned; !errors.Is(err, ErrRefinementFailed) {
		t.Errorf("the running attempt, whose transcription failed, returned %v; want an error that wraps ErrRefinementFailed", err)
	}
	if got := summarizer.calls.Load(); got != 1 {
		t.Errorf("summaries = %d; want 1, the one the running attempt's failure started", got)
	}
}

// heldFirstSuccess is a batch transcriber whose first transcription waits
// until release is closed and then returns first; it closes entered when
// that first call begins. Every later call returns later at once.
type heldFirstSuccess struct {
	entered, release chan struct{}
	first, later     string
	calls            atomic.Int32
}

func (h *heldFirstSuccess) Transcribe(ctx context.Context, audioPath string) (transcribe.BatchResult, error) {
	if h.calls.Add(1) == 1 {
		close(h.entered)
		<-h.release
		return batchTranscriberMock{transcript: h.first}.Transcribe(ctx, audioPath)
	}
	return batchTranscriberMock{transcript: h.later}.Transcribe(ctx, audioPath)
}

// TestAnOlderSuccessfulRefinementCannotReplaceANewerCompletion fails if a
// Retry pressed while an attempt at the session's refinement transcribes
// starts a second attempt, or if the running attempt's transcript is not the
// one published, with one summary. Sol's probe B1 of the review of
// 31aeec8e, in its row-level form: the probe's newer attempt completed while
// the older one transcribed; a start is now refused while the refinement
// runs (decision D2), so the running attempt's outcome stands
// (TestAnOlderRefinementWhoseTranscriptionFailsMakesNoSummary).
func TestAnOlderSuccessfulRefinementCannotReplaceANewerCompletion(t *testing.T) {
	runParallel(t)
	db := openStore(t, "older-success.db")
	const id = "20261120080131"
	audio := endedWithRecording(t, db, id)
	summarizer := &countingSummarizer{}
	manager := NewManager(db, nil, summarizer, nil, NewDetector(time.Hour), 0)
	transcriber := &heldFirstSuccess{entered: make(chan struct{}), release: make(chan struct{}), first: "older attempt transcript", later: "newer attempt transcript"}
	manager.SetBatchTranscriber(transcriber)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	release := releaseOnCleanup(t, transcriber.release)
	older := make(chan error, 1)
	go func() { older <- manager.RefineSession(context.Background(), id, audio, time.Time{}) }()
	<-transcriber.entered
	pressRefusedWhileRunning(t, manager, db, id, audio)
	release()
	olderErr := <-older
	after, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("after=%q revision=%d; running attempt's error=%v; summaries=%d", after.RefinedTranscript, after.RefinedRevision, olderErr, summarizer.calls.Load())
	if olderErr != nil {
		t.Errorf("the running attempt, whose transcription succeeded, returned %v; want nil", olderErr)
	}
	if after.RefinementStatus != storage.RefinementCompleted || after.RefinedTranscript != "older attempt transcript" {
		t.Errorf("the refinement is %s %q; want the running attempt's transcript completed", after.RefinementStatus, after.RefinedTranscript)
	}
	if got := summarizer.calls.Load(); got != 1 {
		t.Errorf("summaries = %d; want 1, the running attempt's", got)
	}
}

// heldTwoTranscriptions is a batch transcriber whose first transcription
// waits until releaseFirst is closed and then returns first, and whose
// second waits until releaseSecond is closed and then fails. It closes
// firstEntered and secondEntered as each begins.
type heldTwoTranscriptions struct {
	firstEntered, secondEntered, releaseFirst, releaseSecond chan struct{}
	first                                                    string
	calls                                                    atomic.Int32
}

func (h *heldTwoTranscriptions) Transcribe(ctx context.Context, audioPath string) (transcribe.BatchResult, error) {
	if h.calls.Add(1) == 1 {
		close(h.firstEntered)
		<-h.releaseFirst
		return batchTranscriberMock{transcript: h.first}.Transcribe(ctx, audioPath)
	}
	close(h.secondEntered)
	<-h.releaseSecond
	return transcribe.BatchResult{}, errors.New("the newest transcription fails")
}

// TestANewerFailureSurvivesAnOlderSuccessfulRefinement fails if a
// refinement attempt whose transcription succeeds after a newer attempt of
// the same session failed replaces that failure with its transcript, or
// makes a summary: the newest attempt's outcome stands, a failure as well as
// a completion. Sol's reverse of the named limit F3 in the review of
// 31aeec8e, in its row-level form: a start is refused while the refinement
// runs (decision D2), so the newer attempt begins after a segment deletion
// ended the running one's hold on the text (the deletion moves the
// transcript generation the older attempt claimed at, and owes the session a
// refinement), and the older attempt's commit is refused.
func TestANewerFailureSurvivesAnOlderSuccessfulRefinement(t *testing.T) {
	runParallel(t)
	store, segmentID := r3SessionStore(t)
	deleteSegment := r3Deletion(t, store, segmentID)
	summarizer := &countingSummarizer{}
	manager := NewManager(store, nil, summarizer, nil, NewDetector(time.Hour), 0)
	manager.SetRefinementWaitTimeout(time.Millisecond)
	transcriber := &heldTwoTranscriptions{firstEntered: make(chan struct{}), secondEntered: make(chan struct{}), releaseFirst: make(chan struct{}), releaseSecond: make(chan struct{}), first: "before bridge private deletion token after bridge"}
	manager.SetBatchTranscriber(transcriber)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	older, newer := make(chan error, 1), make(chan error, 1)
	go func() { older <- manager.RefineSession(context.Background(), "r3", "recording.mp3", time.Time{}) }()
	<-transcriber.firstEntered
	deleteSegment()
	go func() { newer <- manager.RefineSession(context.Background(), "r3", "recording.mp3", time.Time{}) }()
	<-transcriber.secondEntered
	close(transcriber.releaseSecond)
	if err := <-newer; !errors.Is(err, ErrRefinementFailed) {
		t.Fatalf("control: the newer attempt returned %v; want ErrRefinementFailed", err)
	}
	before, err := store.GetSession("r3")
	if err != nil {
		t.Fatal(err)
	}
	if before.RefinementStatus != storage.RefinementFailed || !strings.Contains(before.RefinementError, "the newest transcription fails") {
		t.Fatalf("control: the newer attempt left the refinement %s (%q); want failed with its reason", before.RefinementStatus, before.RefinementError)
	}
	summaries := summarizer.calls.Load()
	close(transcriber.releaseFirst)
	olderErr := <-older
	after, err := store.GetSession("r3")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("after the newer failure=%s; after the older success=%s %q (%q); older error=%v; summaries=%d", before.RefinementStatus, after.RefinementStatus, after.RefinedTranscript, after.RefinementError, olderErr, summarizer.calls.Load())
	if after.RefinementStatus != storage.RefinementFailed || after.RefinementError != before.RefinementError || strings.Contains(after.CanonicalTranscript, "private") {
		t.Error("the older attempt's success replaced the newer attempt's failure")
	}
	if !errors.Is(olderErr, ErrRefinementSuperseded) {
		t.Errorf("the superseded attempt returned %v; want an error that wraps ErrRefinementSuperseded", olderErr)
	}
	if got := summarizer.calls.Load(); got != summaries {
		t.Errorf("the superseded attempt made %d summaries", got-summaries)
	}
}

// heldFirstMarkStore is a SQLite store whose first start of a refinement
// attempt (StartRefinement, which writes the attempt's mark) waits until
// release is closed and then makes the store's own start; it closes entered
// when that first start begins.
type heldFirstMarkStore struct {
	*storage.SQLiteStore
	entered, release chan struct{}
	calls            atomic.Int32
}

func (s *heldFirstMarkStore) StartRefinement(id string, opts ...storage.EndOption) (storage.RefinementClaim, error) {
	if s.calls.Add(1) == 1 {
		close(s.entered)
		<-s.release
	}
	return s.SQLiteStore.StartRefinement(id, opts...)
}

// TestASupersededAttemptLeavesNoOwedMarkAfterANewerCompletion fails if a
// refinement attempt's mark that its refinement is owed lands after a newer
// attempt of the same session completed and stays: the next start's
// recovery then makes the completed refinement failed and owes it an
// automatic retry. Sol's probe B3 of the review of 31aeec8e, in its
// row-level form: the mark is part of the start (storage's StartRefinement),
// and the attempts are ordered by when their starts land on the row, not by
// when they were pressed. The older press's start lands after the newer
// attempt completed, so it is the session's newest attempt: it refines the
// session again, and its own commit ends its mark.
func TestASupersededAttemptLeavesNoOwedMarkAfterANewerCompletion(t *testing.T) {
	runParallel(t)
	db := openStore(t, "late-mark.db")
	const id = "20261120080131"
	audio := endedWithRecording(t, db, id)
	store := &heldFirstMarkStore{SQLiteStore: db, entered: make(chan struct{}), release: make(chan struct{})}
	manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
	manager.SetBatchTranscriber(batchTranscriberMock{transcript: "newer completed transcript"})
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	older := make(chan error, 1)
	go func() { older <- manager.RefineSession(context.Background(), id, audio, time.Time{}) }()
	<-store.entered
	newerAttemptRan(t, manager, id, audio)
	close(store.release)
	olderErr := <-older
	var mark string
	if err := db.DB().QueryRow("SELECT refinement_resume FROM sessions WHERE id = ?", id).Scan(&mark); err != nil {
		t.Fatal(err)
	}
	before, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if before.RefinementStatus != storage.RefinementCompleted {
		t.Fatalf("control: before the restart the refinement is %s; want completed", before.RefinementStatus)
	}
	if err := db.RecoverStaleRefinements(); err != nil {
		t.Fatal(err)
	}
	after, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	pending, _, err := db.RefinementResumes()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("late start's error=%v; mark left=%q; before the restart=%s; after=%s; automatic retries=%v", olderErr, mark, before.RefinementStatus, after.RefinementStatus, pending)
	if olderErr != nil {
		t.Errorf("the attempt whose start landed last returned %v; want nil, its own completion", olderErr)
	}
	if mark != "" {
		t.Errorf("the late start left the completed refinement marked owed (%q)", mark)
	}
	if after.RefinementStatus != storage.RefinementCompleted || len(pending) != 0 {
		t.Errorf("the next start made the completed refinement %s and owes it %v; want it completed and owed nothing", after.RefinementStatus, pending)
	}
}

// newerAttemptRan runs a newer attempt at session id's refinement
// (RefineSession) while an older one is held inside its start, and fails the
// test unless it completes within owedWait: nothing makes an attempt wait
// for another's start.
func newerAttemptRan(t *testing.T, manager *Manager, id, audio string) {
	t.Helper()
	newer := make(chan error, 1)
	go func() { newer <- manager.RefineSession(context.Background(), id, audio, time.Time{}) }()
	select {
	case err := <-newer:
		if err != nil {
			t.Fatalf("the newer attempt: %v", err)
		}
	case <-time.After(owedWait):
		t.Fatal("the newer attempt waited for the older attempt's start")
	}
}

// releaseOnCleanup returns a function that closes release once, and closes
// it when the test ends if the test has not: a test that fails while a fake
// holds an attempt inside its transcription must let it go before the
// manager's stop (registered before) waits for it.
func releaseOnCleanup(t *testing.T, release chan struct{}) func() {
	var once sync.Once
	closeIt := func() { once.Do(func() { close(release) }) }
	t.Cleanup(closeIt)
	return closeIt
}

// pressRefusedWhileRunning presses Retry (RefineSession) on session id while
// an attempt at its refinement runs, and fails the test unless the start is
// refused (decision D2, storage.ErrRefinementRunning) and the session's row
// is unchanged.
func pressRefusedWhileRunning(t *testing.T, manager *Manager, db *storage.SQLiteStore, id, audio string) {
	t.Helper()
	row := func() string {
		var got string
		if err := db.DB().QueryRow(`SELECT refinement_status || '|' || refinement_attempt || '|' || refinement_resume || '|' || summary_status || '|' || summary_attempt FROM sessions WHERE id = ?`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	before := row()
	if err := manager.RefineSession(context.Background(), id, audio, time.Time{}); !errors.Is(err, storage.ErrRefinementRunning) {
		t.Fatalf("a Retry while the refinement runs returned %v; want it refused with storage.ErrRefinementRunning", err)
	}
	if after := row(); after != before {
		t.Fatalf("the refused Retry changed the row: %q -> %q", before, after)
	}
}

// heldFirstSummary is a summarizer whose first summary waits until release
// is closed and then returns an old summary of the text; it closes entered
// when that first call begins. Every later call returns a new summary at
// once.
type heldFirstSummary struct {
	entered, release chan struct{}
	calls            atomic.Int32
}

func (h *heldFirstSummary) Summarize(_ context.Context, _ string, text string) (string, string, string, string, error) {
	if h.calls.Add(1) == 1 {
		close(h.entered)
		<-h.release
		return "old title", "OLD SUMMARY: " + text, "", "", nil
	}
	return "new title", "NEW SUMMARY: " + text, "", "", nil
}

// sequentialTranscripts is a batch transcriber whose first transcription
// returns the older transcript and every later one the newer.
type sequentialTranscripts struct{ calls atomic.Int32 }

func (s *sequentialTranscripts) Transcribe(ctx context.Context, audioPath string) (transcribe.BatchResult, error) {
	text := "older transcript"
	if s.calls.Add(1) > 1 {
		text = "newer transcript"
	}
	return batchTranscriberMock{transcript: text}.Transcribe(ctx, audioPath)
}

// TestAnOlderAttemptsSummaryCannotReplaceANewerAttemptsSummary fails if
// the summary of a refinement attempt that a newer attempt of the same
// session overtook while its summarizer ran replaces the newer attempt's
// summary: the page would show a summary of words the transcript no longer
// has. Sol's probe P4 of the review of 31aeec8e, kept as written apart from
// its format and its older attempt's return: the newer attempt's start takes
// the session's summary number (storage's StartRefinement), so the older
// summary's write is refused, while the older attempt's refinement commit,
// made before, was its own and returns nil (RefineSession's published exit).
func TestAnOlderAttemptsSummaryCannotReplaceANewerAttemptsSummary(t *testing.T) {
	runParallel(t)
	db := openStore(t, "older-summary.db")
	const id = "20261120080131"
	audio := endedWithRecording(t, db, id)
	summarizer := &heldFirstSummary{entered: make(chan struct{}), release: make(chan struct{})}
	manager := NewManager(db, nil, summarizer, nil, NewDetector(time.Hour), 0)
	manager.SetBatchTranscriber(&sequentialTranscripts{})
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	older := make(chan error, 1)
	go func() { older <- manager.RefineSession(context.Background(), id, audio, time.Time{}) }()
	<-summarizer.entered
	if err := manager.RefineSession(context.Background(), id, audio, time.Time{}); err != nil {
		t.Fatalf("the newer attempt: %v", err)
	}
	before, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(before.Summary, "NEW SUMMARY:") || before.RefinedTranscript != "newer transcript" {
		t.Fatalf("control: the newer attempt left %q with summary %q", before.RefinedTranscript, before.Summary)
	}
	close(summarizer.release)
	olderErr := <-older
	after, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("newer summary=%q; final summary=%q; final transcript=%q; older error=%v", before.Summary, after.Summary, after.RefinedTranscript, olderErr)
	if after.Summary != before.Summary {
		t.Error("the older attempt's summary, of the older words, replaced the newer attempt's summary")
	}
	if olderErr != nil {
		t.Errorf("the overtaken attempt returned %v; want nil: its refinement's commit was its own, and only its summary was overtaken", olderErr)
	}
}
