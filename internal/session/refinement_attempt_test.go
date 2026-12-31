package session

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// reviewBlockedMark is a SQLite store whose first mark of an owed
// refinement (MarkRefinementSealWait) waits until release is closed and
// then fails, as a write that stalls on the database and errors does. It
// closes entered when that first mark begins. Every later mark is the
// store's own.
type reviewBlockedMark struct {
	*storage.SQLiteStore
	entered, release chan struct{}
	calls            atomic.Int32
}

func (s *reviewBlockedMark) MarkRefinementSealWait(id string) error {
	if s.calls.Add(1) == 1 {
		close(s.entered)
		<-s.release
		return errors.New("planted mark failure")
	}
	return s.SQLiteStore.MarkRefinementSealWait(id)
}

// TestReviewFailedMarkCannotOverwriteACompletedRetry fails if a refinement
// attempt whose mark failed records the refinement failed over a newer
// attempt of the same session that completed meanwhile: the older attempt's
// write is fenced only by the transcript generation, which two attempts at
// the same generation share. Two Retry presses each start an attempt
// (internal/server, the Retry route runs each in its own goroutine). Sol's
// probe of the review of 4e6c5d47, kept as written apart from its format and
// one change, the one TestASupersededAttemptLeavesNoOwedMarkAfterANewerCompletion
// makes: the mark is made under the manager's lock on refinements, so the
// newer attempt cannot begin while the older one's mark is held. The test
// lets the older mark go once the newer attempt has completed or waits to
// begin (newerAttemptRanOrWaits), and holds both orders to the newer
// attempt's completed refinement.
func TestReviewFailedMarkCannotOverwriteACompletedRetry(t *testing.T) {
	db := openStore(t, "concurrent.db")
	const id = "20261120080131"
	audio := endedWithRecording(t, db, id)
	broken := &reviewBlockedMark{SQLiteStore: db, entered: make(chan struct{}), release: make(chan struct{})}
	first := NewManager(broken, nil, nil, nil, NewDetector(time.Hour), 0)
	first.SetBatchTranscriber(batchTranscriberMock{transcript: "successful concurrent retry"})
	t.Cleanup(func() { _ = first.StopBackground(context.Background()) })
	returned := make(chan error, 1)
	go func() { returned <- first.RefineSession(context.Background(), id, audio, time.Time{}) }()
	<-broken.entered
	second := first
	newer := make(chan error, 1)
	go func() { newer <- second.RefineSession(context.Background(), id, audio, time.Time{}) }()
	newerFirst := newerAttemptRanOrWaits(t, newer)
	var before storage.Session
	if newerFirst {
		var err error
		if before, err = db.GetSession(id); err != nil {
			t.Fatal(err)
		}
		if before.RefinementStatus != storage.RefinementCompleted || !strings.Contains(before.RefinedTranscript, "successful concurrent retry") {
			t.Fatalf("control: concurrent retry not complete: %+v", before)
		}
	}
	close(broken.release)
	if err := <-returned; err == nil {
		t.Fatal("control: failing mark returned no error")
	}
	if !newerFirst {
		if err := <-newer; err != nil {
			t.Fatalf("the newer attempt: %v", err)
		}
	}
	after, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("the newer attempt ran first=%t; before failed attempt returned: status=%s transcript=%q; after: status=%s transcript=%q", newerFirst, before.RefinementStatus, before.RefinedTranscript, after.RefinementStatus, after.RefinedTranscript)
	if after.RefinementStatus != storage.RefinementCompleted || !strings.Contains(after.RefinedTranscript, "successful concurrent retry") || (newerFirst && after.RefinedTranscript != before.RefinedTranscript) {
		t.Fatal("failed unclaimed attempt overwrote a concurrent successful refinement")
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
// refinement attempt whose mark failed announces the refinement failed to
// the page after a newer attempt of the same session completed: the page
// would show a failure for a refinement that is complete. The older attempt
// still returns its error to its caller. The newer attempt cannot begin
// while the older one's mark is held (the change
// TestReviewFailedMarkCannotOverwriteACompletedRetry names); when it waited,
// the older attempt's failure may come first, made while it still owned the
// refinement, and the newer attempt's completion must then follow it.
func TestAnOlderRefinementAttemptWhoseMarkFailedAnnouncesNoFailure(t *testing.T) {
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
	newer := make(chan error, 1)
	go func() { newer <- manager.RefineSession(context.Background(), id, audio, time.Time{}) }()
	newerFirst := newerAttemptRanOrWaits(t, newer)
	if newerFirst {
		if got := refinementStatuses(hub, id); len(got) != 1 || got[0] != storage.ComponentStatusConnected {
			t.Fatalf("control: the newer attempt announced %v; want its completion alone, [%s]", got, storage.ComponentStatusConnected)
		}
	}
	close(broken.release)
	if err := <-returned; err == nil {
		t.Fatal("control: the older attempt, whose mark failed, returned no error")
	}
	if !newerFirst {
		if err := <-newer; err != nil {
			t.Fatalf("the newer attempt: %v", err)
		}
	}
	got := refinementStatuses(hub, id)
	t.Logf("the newer attempt ran first=%t; the refinement announcements: %v", newerFirst, got)
	completionAlone := len(got) == 1 && got[0] == storage.ComponentStatusConnected
	failureThenCompletion := !newerFirst && len(got) == 2 && got[0] == storage.ComponentStatusError && got[1] == storage.ComponentStatusConnected
	if !completionAlone && !failureThenCompletion {
		t.Fatalf("the refinement announcements are %v; want the newer attempt's completion last, after at most the older attempt's failure from before the newer attempt began: the older attempt, whose mark failed, announced its failure over the newer one's completion", got)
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
// fails if a refinement attempt that had claimed the session, and whose
// transcription then fails, records the refinement failed, or announces it
// failed, over a newer attempt of the same session that claimed it after
// and completed. The claim moves no generation, so the older attempt's
// write of its failure, fenced only by the generation it claimed at, is
// still accepted.
func TestAnOlderRefinementWhoseTranscriptionFailsLeavesANewerOnesTranscript(t *testing.T) {
	db := openStore(t, "transcription.db")
	const id = "20261120080131"
	audio := endedWithRecording(t, db, id)
	hub := &hubMock{}
	manager := NewManager(db, nil, nil, hub, NewDetector(time.Hour), 0)
	transcriber := &heldFirstTranscriber{entered: make(chan struct{}), release: make(chan struct{}), transcript: "the newer attempt's lines"}
	manager.SetBatchTranscriber(transcriber)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	returned := make(chan error, 1)
	go func() { returned <- manager.RefineSession(context.Background(), id, audio, time.Time{}) }()
	<-transcriber.entered
	if err := manager.RefineSession(context.Background(), id, audio, time.Time{}); err != nil {
		t.Fatalf("the newer attempt: %v", err)
	}
	before, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if before.RefinementStatus != storage.RefinementCompleted || before.RefinedTranscript != "the newer attempt's lines" {
		t.Fatalf("control: the newer attempt left the refinement %q with %q; want it completed with its lines", before.RefinementStatus, before.RefinedTranscript)
	}
	close(transcriber.release)
	if err := <-returned; !errors.Is(err, ErrRefinementSuperseded) {
		t.Fatalf("the older attempt, whose transcription failed after the newer one began, returned %v; want an error that wraps ErrRefinementSuperseded", err)
	}
	after, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if after.RefinementStatus != storage.RefinementCompleted || after.RefinedTranscript != before.RefinedTranscript {
		t.Errorf("the older attempt, whose transcription failed after the newer one completed, left the refinement %q with %q; want it completed with %q", after.RefinementStatus, after.RefinedTranscript, before.RefinedTranscript)
	}
	if got := refinementStatuses(hub, id); len(got) != 1 || got[0] != storage.ComponentStatusConnected {
		t.Errorf("the refinement announcements are %v; want the newer attempt's completion alone, [%s]", got, storage.ComponentStatusConnected)
	}
}

// TestAnOlderRefinementWhoseTranscriptionFailsMakesNoSummary fails if a
// refinement attempt whose transcription fails after a newer attempt of the
// same session began makes a summary, or returns an error that does not
// wrap ErrRefinementSuperseded. The newer attempt summarizes the session
// with its own transcript; the older one's summary was a second one of the
// same transcript, and its nil told its caller that it had refined the
// session.
func TestAnOlderRefinementWhoseTranscriptionFailsMakesNoSummary(t *testing.T) {
	db := openStore(t, "superseded-summary.db")
	const id = "20261120080131"
	audio := endedWithRecording(t, db, id)
	summarizer := &countingSummarizer{}
	manager := NewManager(db, nil, summarizer, nil, NewDetector(time.Hour), 0)
	transcriber := &heldFirstTranscriber{entered: make(chan struct{}), release: make(chan struct{}), transcript: "the newer attempt's lines"}
	manager.SetBatchTranscriber(transcriber)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	returned := make(chan error, 1)
	go func() { returned <- manager.RefineSession(context.Background(), id, audio, time.Time{}) }()
	<-transcriber.entered
	if err := manager.RefineSession(context.Background(), id, audio, time.Time{}); err != nil {
		t.Fatalf("the newer attempt: %v", err)
	}
	if got := summarizer.calls.Load(); got != 1 {
		t.Fatalf("control: the newer attempt made %d summaries; want 1", got)
	}
	close(transcriber.release)
	if err := <-returned; !errors.Is(err, ErrRefinementSuperseded) {
		t.Errorf("the older attempt, whose transcription failed after the newer one began, returned %v; want an error that wraps ErrRefinementSuperseded", err)
	}
	if got := summarizer.calls.Load(); got != 1 {
		t.Errorf("summaries after both attempts = %d; want 1, the newer attempt's: the older, superseded attempt summarized the session again", got)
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
// refinement attempt whose transcription succeeds after a newer attempt of
// the same session completed publishes its transcript, moves the refined
// revision, makes a second summary, or returns anything but an error that
// wraps ErrRefinementSuperseded. The two share the transcript generation,
// so only the attempt's ownership tells them apart. Sol's probe B1 of the
// review of 31aeec8e, kept as written apart from its format.
func TestAnOlderSuccessfulRefinementCannotReplaceANewerCompletion(t *testing.T) {
	db := openStore(t, "older-success.db")
	const id = "20261120080131"
	audio := endedWithRecording(t, db, id)
	summarizer := &countingSummarizer{}
	manager := NewManager(db, nil, summarizer, nil, NewDetector(time.Hour), 0)
	transcriber := &heldFirstSuccess{entered: make(chan struct{}), release: make(chan struct{}), first: "older attempt transcript", later: "newer attempt transcript"}
	manager.SetBatchTranscriber(transcriber)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	older := make(chan error, 1)
	go func() { older <- manager.RefineSession(context.Background(), id, audio, time.Time{}) }()
	<-transcriber.entered
	if err := manager.RefineSession(context.Background(), id, audio, time.Time{}); err != nil {
		t.Fatalf("the newer attempt: %v", err)
	}
	before, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if before.RefinementStatus != storage.RefinementCompleted || before.RefinedTranscript != "newer attempt transcript" || summarizer.calls.Load() != 1 {
		t.Fatalf("control: the newer attempt left %s %q with %d summaries; want completed, its transcript, 1", before.RefinementStatus, before.RefinedTranscript, summarizer.calls.Load())
	}
	close(transcriber.release)
	olderErr := <-older
	after, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("before=%q revision=%d; after=%q revision=%d; older error=%v; summaries=%d", before.RefinedTranscript, before.RefinedRevision, after.RefinedTranscript, after.RefinedRevision, olderErr, summarizer.calls.Load())
	if !errors.Is(olderErr, ErrRefinementSuperseded) {
		t.Errorf("the superseded attempt, whose transcription succeeded, returned %v; want an error that wraps ErrRefinementSuperseded", olderErr)
	}
	if after.RefinedTranscript != before.RefinedTranscript || after.RefinedRevision != before.RefinedRevision {
		t.Error("the older attempt's transcript replaced the newer attempt's completed one")
	}
	if got := summarizer.calls.Load(); got != 1 {
		t.Errorf("summaries = %d; want 1, the newer attempt's", got)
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
// the same session failed replaces that failure with its transcript: the
// newest attempt's outcome stands, a failure as well as a completion. Sol's
// reverse of the named limit F3 in the review of 31aeec8e, kept as written
// apart from its format.
func TestANewerFailureSurvivesAnOlderSuccessfulRefinement(t *testing.T) {
	db := openStore(t, "newer-failure.db")
	const id = "20261120080131"
	audio := endedWithRecording(t, db, id)
	summarizer := &countingSummarizer{}
	manager := NewManager(db, nil, summarizer, nil, NewDetector(time.Hour), 0)
	manager.SetRefinementWaitTimeout(time.Millisecond)
	transcriber := &heldTwoTranscriptions{firstEntered: make(chan struct{}), secondEntered: make(chan struct{}), releaseFirst: make(chan struct{}), releaseSecond: make(chan struct{}), first: "older completed refinement text"}
	manager.SetBatchTranscriber(transcriber)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	older, newer := make(chan error, 1), make(chan error, 1)
	go func() { older <- manager.RefineSession(context.Background(), id, audio, time.Time{}) }()
	<-transcriber.firstEntered
	go func() { newer <- manager.RefineSession(context.Background(), id, audio, time.Time{}) }()
	<-transcriber.secondEntered
	close(transcriber.releaseSecond)
	if err := <-newer; err != nil {
		t.Fatalf("the newer attempt: %v", err)
	}
	before, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if before.RefinementStatus != storage.RefinementFailed {
		t.Fatalf("control: the newer attempt left the refinement %s; want failed", before.RefinementStatus)
	}
	close(transcriber.releaseFirst)
	olderErr := <-older
	after, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("after the newer failure=%s; after the older success=%s %q; older error=%v; summaries=%d", before.RefinementStatus, after.RefinementStatus, after.RefinedTranscript, olderErr, summarizer.calls.Load())
	if after.RefinementStatus != storage.RefinementFailed {
		t.Error("the older attempt's success replaced the newer attempt's failure")
	}
	if !errors.Is(olderErr, ErrRefinementSuperseded) {
		t.Errorf("the superseded attempt returned %v; want an error that wraps ErrRefinementSuperseded", olderErr)
	}
}

// heldFirstMarkStore is a SQLite store whose first mark of an owed
// refinement (MarkRefinementSealWait) waits until release is closed and
// then makes the store's own mark; it closes entered when that first mark
// begins.
type heldFirstMarkStore struct {
	*storage.SQLiteStore
	entered, release chan struct{}
	calls            atomic.Int32
}

func (s *heldFirstMarkStore) MarkRefinementSealWait(id string) error {
	if s.calls.Add(1) == 1 {
		close(s.entered)
		<-s.release
	}
	return s.SQLiteStore.MarkRefinementSealWait(id)
}

// TestASupersededAttemptLeavesNoOwedMarkAfterANewerCompletion fails if a
// refinement attempt's mark that its refinement is owed lands after a newer
// attempt of the same session completed: the next start's recovery then
// makes the completed refinement failed and owes it an automatic retry.
// Sol's probe B3 of the review of 31aeec8e, with one change: Sol's probe
// ran the newer attempt to its end while the older one's mark was held, an
// order this test still takes when the mark is not made under the
// attempt's ownership. When it is, the newer attempt cannot begin until
// the mark is made, so the test lets the older mark go once the newer
// attempt has either completed or is waiting to begin, and holds both
// orders to the same outcome.
func TestASupersededAttemptLeavesNoOwedMarkAfterANewerCompletion(t *testing.T) {
	db := openStore(t, "late-mark.db")
	const id = "20261120080131"
	audio := endedWithRecording(t, db, id)
	store := &heldFirstMarkStore{SQLiteStore: db, entered: make(chan struct{}), release: make(chan struct{})}
	manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
	manager.SetBatchTranscriber(batchTranscriberMock{transcript: "newer completed transcript"})
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	older, newer := make(chan error, 1), make(chan error, 1)
	go func() { older <- manager.RefineSession(context.Background(), id, audio, time.Time{}) }()
	<-store.entered
	go func() { newer <- manager.RefineSession(context.Background(), id, audio, time.Time{}) }()
	newerDone := newerAttemptRanOrWaits(t, newer)
	close(store.release)
	olderErr := <-older
	if !newerDone {
		if err := <-newer; err != nil {
			t.Fatalf("the newer attempt: %v", err)
		}
	}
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
	t.Logf("the newer attempt ran first=%t; older error=%v; mark left=%q; before the restart=%s; after=%s; automatic retries=%v", newerDone, olderErr, mark, before.RefinementStatus, after.RefinementStatus, pending)
	if !errors.Is(olderErr, ErrRefinementSuperseded) {
		t.Errorf("the older attempt returned %v; want an error that wraps ErrRefinementSuperseded", olderErr)
	}
	if mark != "" {
		t.Errorf("the superseded attempt left the completed refinement marked owed (%q)", mark)
	}
	if after.RefinementStatus != storage.RefinementCompleted || len(pending) != 0 {
		t.Errorf("the next start made the completed refinement %s and owes it %v; want it completed and owed nothing", after.RefinementStatus, pending)
	}
}

// newerAttemptRanOrWaits waits until the newer attempt at a session's
// refinement, whose result newer delivers, has returned without an error,
// or waits for the lock an attempt begins under (waitingToBeginARefinement),
// and reports whether it returned. An older attempt held inside its owed
// mark holds that lock (the mark is made under Manager.asNewestRefinement),
// so the newer attempt cannot begin until the mark is made: the caller then
// lets the older attempt go on, and either may take the lock first.
func newerAttemptRanOrWaits(t *testing.T, newer <-chan error) bool {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !waitingToBeginARefinement() {
		select {
		case err := <-newer:
			if err != nil {
				t.Fatalf("the newer attempt: %v", err)
			}
			return true
		case <-time.After(time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("the newer attempt neither completed nor waited to begin")
		}
	}
	return false
}

// waitingToBeginARefinement reports whether a goroutine waits for the lock
// an attempt at a refinement begins under (Manager.beginRefinement).
func waitingToBeginARefinement() bool {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "sync.(*Mutex).Lock") && strings.Contains(g, "session.(*Manager).beginRefinement") {
			return true
		}
	}
	return false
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
// its format.
func TestAnOlderAttemptsSummaryCannotReplaceANewerAttemptsSummary(t *testing.T) {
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
	if !errors.Is(olderErr, ErrRefinementSuperseded) {
		t.Errorf("the overtaken attempt returned %v; want an error that wraps ErrRefinementSuperseded", olderErr)
	}
}
