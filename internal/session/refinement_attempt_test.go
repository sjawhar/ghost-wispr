package session

import (
	"context"
	"errors"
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
// probe of the review of 4e6c5d47, kept as written apart from its format.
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
	if err := second.RefineSession(context.Background(), id, audio, time.Time{}); err != nil {
		t.Fatal(err)
	}
	before, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if before.RefinementStatus != storage.RefinementCompleted || !strings.Contains(before.RefinedTranscript, "successful concurrent retry") {
		t.Fatalf("control: concurrent retry not complete: %+v", before)
	}
	close(broken.release)
	if err := <-returned; err == nil {
		t.Fatal("control: failing mark returned no error")
	}
	after, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("before failed attempt returned: status=%s transcript=%q; after: status=%s transcript=%q", before.RefinementStatus, before.RefinedTranscript, after.RefinementStatus, after.RefinedTranscript)
	if after.RefinementStatus != storage.RefinementCompleted || after.RefinedTranscript != before.RefinedTranscript {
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
// still returns its error to its caller.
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
	if err := manager.RefineSession(context.Background(), id, audio, time.Time{}); err != nil {
		t.Fatalf("the newer attempt: %v", err)
	}
	if got := refinementStatuses(hub, id); len(got) != 1 || got[0] != storage.ComponentStatusConnected {
		t.Fatalf("control: the newer attempt announced %v; want its completion alone, [%s]", got, storage.ComponentStatusConnected)
	}
	close(broken.release)
	if err := <-returned; err == nil {
		t.Fatal("control: the older attempt, whose mark failed, returned no error")
	}
	if got := refinementStatuses(hub, id); len(got) != 1 {
		t.Fatalf("the refinement announcements are %v; the older attempt, whose mark failed after the newer one completed, announced %v over the newer one's completion", got, got[1:])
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
