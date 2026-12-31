package session

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// countingSummaries is a summarizer that counts its calls and names each
// summary by its call.
type countingSummaries struct{ calls atomic.Int32 }

func (s *countingSummaries) Summarize(_ context.Context, _ string, text string) (string, string, string, string, error) {
	n := s.calls.Add(1)
	return fmt.Sprintf("summary %d", n), fmt.Sprintf("summary %d of %s", n, text), "", "", nil
}

// TestAnEndThatLostItsRefinementMakesNoSummarizerCall fails if the end's
// summary calls the summarizer once a newer attempt at the session's
// refinement (a person's Retry, pressed while the end waits for the sealed
// lines) owns it. The end's summary waits for the refined transcript; the
// Retry refines the session and makes its own summary, so the end's call
// would be a second model call whose result is never stored. The end's
// attempt is begun as endSession begins it, and its summary is
// generateSummaryAs fenced by that attempt, as endSession runs it. The
// controls: the end's summary had started (the store reads it running)
// before the Retry began, and the Retry's summary is stored.
func TestAnEndThatLostItsRefinementMakesNoSummarizerCall(t *testing.T) {
	db := openStore(t, "end-summary.db")
	const id = "20261120080131"
	audio := endedWithRecording(t, db, id)
	summaries := &countingSummaries{}
	manager := NewManager(db, nil, summaries, nil, NewDetector(time.Hour), 0)
	manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the retry's transcript"})
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	if _, status, err := db.GetRefinement(id); err != nil || status != storage.RefinementPending {
		t.Fatalf("control: the ended session's refinement is %q (%v); want pending, which the end's summary waits on", status, err)
	}

	// The end's attempt, waiting for the sealed lines, and its summary.
	end := manager.beginRefinement(id)
	defer manager.endRefinement(id, end)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		ctx := context.Background()
		manager.generateSummaryAs(ctx, id, time.Time{}, manager.ownsRefinement(ctx, id, end))
	}()
	deadline := time.Now().Add(30 * time.Second)
	for {
		sess, err := db.GetSession(id)
		if err != nil {
			t.Fatal(err)
		}
		if sess.SummaryStatus == storage.SummaryRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("control: the end's summary did not start within 30 s (summary %q)", sess.SummaryStatus)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// A person's Retry, during the end's wait.
	if err := manager.RefineSession(context.Background(), id, audio, time.Time{}); err != nil {
		t.Fatalf("the Retry: %v", err)
	}
	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		t.Fatal("the end's summary did not end within 30 s of the Retry")
	}
	sess, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("summarizer calls=%d; stored title=%q summary=%q", summaries.calls.Load(), sess.Title, sess.Summary)
	if sess.RefinedTranscript != "the retry's transcript" || !strings.Contains(sess.Summary, "the retry's transcript") {
		t.Fatalf("control: the Retry left %q with summary %q", sess.RefinedTranscript, sess.Summary)
	}
	if n := summaries.calls.Load(); n != 1 {
		t.Errorf("the summarizer was called %d times; want once, by the Retry, which owns the refinement: the end, which lost it, called it too", n)
	}
}
