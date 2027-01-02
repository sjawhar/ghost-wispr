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
// lines) holds it. The end's summary is a fallback that waits for its
// refinement's commit (endSummary, D4); the Retry refines the session and its
// commit makes the summary, so a call by the end would be a second model call
// whose result is never stored. The end's attempt is started on the row as
// endSession starts it (storage's StartRefinement), and its summary is
// endSummary under that claim. The Retry is pressed once an end that did not
// wait would have called the summarizer (its first call, or 1 s, well inside
// the end's 10 s wait), so such an end is caught every time, not only when it
// wins a race with the Retry. The controls: the end's attempt held the
// refinement before the Retry began, and the Retry's summary is stored; and
// with no Retry, the end's fallback summarizes once the wait ends.
func TestAnEndThatLostItsRefinementMakesNoSummarizerCall(t *testing.T) {
	runParallel(t)
	db := openStore(t, "end-summary.db")
	const id = "20261120080131"
	// The session has words: the summary of one with none calls no
	// summarizer (summarizeUnder), so with none an end that did not wait for
	// its refinement's commit would make no call either, and pass.
	audio := endedWithWords(t, db, id, "the live words")
	summaries := &countingSummaries{}
	manager := NewManager(db, nil, summaries, nil, NewDetector(time.Hour), 0)
	manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the retry's transcript"})
	manager.SetRefinementWaitTimeout(10 * time.Second)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })

	// The end's attempt, waiting for the sealed lines, and its summary.
	end, err := db.StartRefinement(id, storage.OwesRefinement)
	if err != nil {
		t.Fatal(err)
	}
	if held, err := db.RefinementHeld(end); err != nil || !held {
		t.Fatalf("control: the end's attempt does not hold the refinement: %v, %v", held, err)
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		manager.endSummary(context.Background(), id, time.Time{}, &end)
	}()

	// A person's Retry, during the end's wait, once an end that did not wait
	// would have called the summarizer.
	pressAt := time.Now().Add(time.Second)
	for summaries.calls.Load() == 0 && time.Now().Before(pressAt) {
		time.Sleep(10 * time.Millisecond)
	}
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
		t.Errorf("the summarizer was called %d times; want once, by the Retry, which holds the refinement: the end, which lost it, called it too", n)
	}
}

// TestAnEndWhoseRefinementOutlastsTheWaitSummarizesItsLiveText is the
// control of the one above: with no newer attempt, an end whose refinement
// is still pending when the wait ends summarizes the session's live text
// under its own attempt (D4).
func TestAnEndWhoseRefinementOutlastsTheWaitSummarizesItsLiveText(t *testing.T) {
	runParallel(t)
	db := openStore(t, "end-summary-fallback.db")
	const id = "20261120080131"
	endedWithWords(t, db, id, "the live words")
	summaries := &countingSummaries{}
	manager := NewManager(db, nil, summaries, nil, NewDetector(time.Hour), 0)
	manager.SetRefinementWaitTimeout(200 * time.Millisecond)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	end, err := db.StartRefinement(id, storage.OwesRefinement)
	if err != nil {
		t.Fatal(err)
	}
	manager.endSummary(context.Background(), id, time.Time{}, &end)
	sess, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if n := summaries.calls.Load(); n != 1 || sess.SummaryStatus != storage.SummaryCompleted {
		t.Errorf("the end's fallback: %d summarizer calls, summary %s; want 1, completed", n, sess.SummaryStatus)
	}
}
