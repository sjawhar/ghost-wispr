package session

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestASessionWithNoWordsIsSummarizedEmptyWithNoModelCall: every route to
// the manager's summary (summarizeUnder) of a session with no words gives it
// an empty completed summary with no summarizer call, as a backlog does: no
// model is sent an empty transcript, and no summary is made up for one. The
// empty summary is the summary of the text read, so the start's backlog does
// not make it again (owedEmptySummary). It is announced as a completed
// summary is, so an open page shows it with no reload, and handed to Envoy's
// publisher (PublishSummaryReady). With summaries off (no summarizer) a
// summary is completed empty whatever the text, and announced and handed to
// the publisher the same way; it stays owed (a read of no transcript
// revision, storage.SummaryReadAt), so the first backlog with a summarizer
// makes it. The session here ended with a recording and no words
// (endedWithRecording). A refinement that hears no words fails
// (refineRecordings), so its summary is the failure's.
func TestASessionWithNoWordsIsSummarizedEmptyWithNoModelCall(t *testing.T) {
	runParallel(t)
	const id = "20261120080131"
	routes := []struct {
		name string
		run  func(t *testing.T, db *storage.SQLiteStore, manager *Manager, audio string)
		// off has the manager run with summaries off: no summarizer.
		off bool
	}{
		{"a deletion's or a merge's summary (SummarizeSession)", func(t *testing.T, _ *storage.SQLiteStore, manager *Manager, _ string) {
			if err := manager.SummarizeSession(context.Background(), id, time.Time{}); err != nil {
				t.Fatalf("SummarizeSession: %v", err)
			}
		}, false},
		{"the live end with no refinement (endSummary)", func(t *testing.T, _ *storage.SQLiteStore, manager *Manager, _ string) {
			manager.endSummary(context.Background(), id, time.Time{}, nil)
		}, false},
		{"the live end whose refinement outlasts the wait (endSummary)", func(t *testing.T, db *storage.SQLiteStore, manager *Manager, _ string) {
			manager.SetRefinementWaitTimeout(200 * time.Millisecond)
			end, err := db.StartRefinement(id, storage.OwesRefinement)
			if err != nil {
				t.Fatal(err)
			}
			manager.endSummary(context.Background(), id, time.Time{}, &end)
		}, false},
		{"a Retry whose refinement failed (the failure's summary)", func(t *testing.T, _ *storage.SQLiteStore, manager *Manager, audio string) {
			manager.SetBatchTranscriber(batchTranscriberMock{err: errors.New("the transcription provider is down")})
			if err := manager.RefineSession(context.Background(), id, audio, time.Time{}); !errors.Is(err, ErrRefinementFailed) {
				t.Fatalf("the Retry returned %v; want ErrRefinementFailed", err)
			}
		}, false},
		{"summaries off: a deletion's or a merge's summary (SummarizeSession)", func(t *testing.T, _ *storage.SQLiteStore, manager *Manager, _ string) {
			if err := manager.SummarizeSession(context.Background(), id, time.Time{}); err != nil {
				t.Fatalf("SummarizeSession: %v", err)
			}
		}, true},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			db := openStore(t, "empty-summary.db")
			audio := endedWithRecording(t, db, id)
			summaries := &countingSummaries{}
			hub := &hubMock{}
			published := publisherMock{called: make(chan string, 8)}
			var summarizer Summarizer = summaries
			if route.off {
				summarizer = nil
			}
			manager := NewManager(db, nil, summarizer, hub, NewDetector(time.Hour), 0)
			manager.SetEventPublisher(published)
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })

			route.run(t, db, manager, audio)
			sess := summaryEnded(t, db, id)
			var summarized, refined int
			if err := db.DB().QueryRow(`SELECT summarized_revision, refined_revision FROM sessions WHERE id = ?`, id).Scan(&summarized, &refined); err != nil {
				t.Fatal(err)
			}
			backlog, err := db.GetSessionsForBackfill()
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("summarizer calls=%d; summary %s %q; summarized revision %d, refined revision %d; backlog %v",
				summaries.calls.Load(), sess.SummaryStatus, sess.Summary, summarized, refined, backlog)
			if n := summaries.calls.Load(); n != 0 {
				t.Errorf("FAULT: the summarizer was called %d times for a session with no words; want none", n)
			}
			if sess.SummaryStatus != storage.SummaryCompleted || sess.Summary != "" {
				t.Errorf("FAULT: the summary is %s %q; want it completed and empty", sess.SummaryStatus, sess.Summary)
			}
			owed := summarized != refined && slices.Contains(backlog, id)
			switch {
			case route.off && !owed:
				t.Errorf("FAULT: with summaries off the empty summary is not owed (summarized revision %d, refined revision %d; backlog %v); want it owed, for the first backlog with a summarizer", summarized, refined, backlog)
			case !route.off && (summarized != refined || slices.Contains(backlog, id)):
				t.Errorf("FAULT: the empty summary is owed again (summarized revision %d, refined revision %d; backlog %v); want it the summary of the text read", summarized, refined, backlog)
			}
			if announced := lastSummaryAnnounced(hub, id); announced != storage.SummaryCompleted {
				t.Errorf("FAULT: the empty summary was announced %q; want %q, as a completed summary is, so an open page shows it", announced, storage.SummaryCompleted)
			}
			select {
			case got := <-published.called:
				if got != id {
					t.Errorf("FAULT: Envoy's publisher was handed session %s; want %s", got, id)
				}
			case <-time.After(5 * time.Second):
				t.Error("FAULT: the empty summary was not handed to Envoy's publisher (PublishSummaryReady)")
			}
		})
	}
}

// summaryEnded waits up to 10 s for session id's summary to be completed or
// failed, and returns the session as last read.
func summaryEnded(t *testing.T, db *storage.SQLiteStore, id string) storage.Session {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		sess, err := db.GetSession(id)
		if err != nil {
			t.Fatal(err)
		}
		if sess.SummaryStatus == storage.SummaryCompleted || sess.SummaryStatus == storage.SummaryFailed || time.Now().After(deadline) {
			return sess
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// lastSummaryAnnounced waits up to 5 s for hub to announce session id's
// summary completed, and returns the status it last announced of it ("" for
// none).
func lastSummaryAnnounced(hub *hubMock, id string) string {
	deadline := time.Now().Add(5 * time.Second)
	for {
		hub.mu.Lock()
		status := ""
		if hub.latestSession == id {
			status = hub.latestStatus
		}
		hub.mu.Unlock()
		if status == storage.SummaryCompleted || time.Now().After(deadline) {
			return status
		}
		time.Sleep(10 * time.Millisecond)
	}
}
