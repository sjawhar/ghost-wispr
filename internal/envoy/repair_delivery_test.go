package envoy

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/storage/storagetest"
)

// endedSessionForRepair is ended session id in store, with summary as its
// completed summary.
func endedSessionForRepair(t *testing.T, store *storage.SQLiteStore, id, summary string) {
	t.Helper()
	startedAt := time.Date(2026, 11, 11, 7, 20, 0, 0, time.UTC)
	if err := store.CreateSession(id, startedAt); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := store.EndSession(id, startedAt.Add(time.Minute), "", ""); err != nil {
		t.Fatalf("EndSession: %v", err)
	}
	if summary == "" {
		return
	}
	if err := storagetest.StoreSummary(store, id, storage.SummaryFields{Title: "Team Sync", Summary: summary, Preset: "default", SpeakerNames: "{}"}); err != nil {
		t.Fatalf("store the summary: %v", err)
	}
}

// TestARepairedSummaryAFailedSummaryKeptIsSentToEnvoy fails if the readable
// summary a start's repair writes over the raw structured summary a failed
// re-summary kept never reaches Envoy. The failed re-summary keeps the text
// under a failed status; the repair rewrites it and queues Envoy
// (RepairStructuredSummary). Before the fix the repair's publish sent
// nothing (it sent only a completed summary) and the sweep
// (GetSessionsNeedingEnvoyPublish) selected only completed summaries, so the
// row stayed pending and Envoy kept the raw text (the order test's cases,
// I4: a repair after a failed summary). The control: the same summary
// repaired under a completed status is sent.
func TestARepairedSummaryAFailedSummaryKeptIsSentToEnvoy(t *testing.T) {
	const raw = `{"title":"Team Sync","summary":"Reviewed the hub cutover.","speaker_names":{}}`
	for _, tc := range []struct {
		name   string
		failed bool
	}{
		{name: "a failed re-summary kept the raw summary", failed: true},
		{name: "control: the raw summary is the completed one"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
			if err != nil {
				t.Fatalf("NewSQLiteStore: %v", err)
			}
			defer func() { _ = store.Close() }()
			endedSessionForRepair(t, store, "session-1", raw)
			listener := newHubListener(t)
			publisher := testPublisher(t, listener, store)
			if err := publisher.PublishSummaryReady(context.Background(), "session-1"); err != nil {
				t.Fatalf("PublishSummaryReady of the raw summary: %v", err)
			}
			if got := len(listener.requests()); got != 1 {
				t.Fatalf("control: summary_ready publishes of the raw summary = %d, want 1", got)
			}
			if tc.failed {
				if sess := storagetest.FailSummary(t, store, "session-1", "the summarizer timed out"); sess.SummaryStatus != storage.SummaryFailed || sess.Summary != raw {
					t.Fatalf("control: the failed re-summary left %q (%s); want the raw summary kept, failed", sess.Summary, sess.SummaryStatus)
				}
			}

			// The start's repair (repairStructuredSummaries) rewrites the
			// kept raw text as its readable form, then publishes it.
			sess, generation, err := store.GetSessionWithGeneration("session-1")
			if err != nil {
				t.Fatal(err)
			}
			wrote, err := store.RepairStructuredSummary("session-1", sess.Summary, sess.Title, generation, "Team Sync", "Reviewed the hub cutover.", "{}")
			if err != nil || !wrote {
				t.Fatalf("control: the repair wrote %t, %v", wrote, err)
			}
			if ids, err := store.GetSessionsNeedingEnvoyPublish(); err != nil || !slices.Equal(ids, []string{"session-1"}) {
				t.Errorf("the sweep after the repair selects %v, %v; want [session-1]", ids, err)
			}
			if err := publisher.PublishSummaryReady(context.Background(), "session-1"); err != nil {
				t.Fatalf("PublishSummaryReady of the repaired summary: %v", err)
			}
			got := listener.requests()
			if len(got) != 2 || payloadOf(t, got[0])["version"] == payloadOf(t, got[len(got)-1])["version"] {
				t.Errorf("summary_ready publishes after the repair = %d; want 2, the repaired one at its new version", len(got))
			}
			after, err := store.GetSession("session-1")
			if err != nil {
				t.Fatal(err)
			}
			if after.EnvoyPublishStatus != storage.EnvoyPublishPublished {
				t.Errorf("envoy_publish_status after the repaired summary's publish = %q, want %q", after.EnvoyPublishStatus, storage.EnvoyPublishPublished)
			}
			if ids, err := store.GetSessionsNeedingEnvoyPublish(); err != nil || len(ids) != 0 {
				t.Errorf("the sweep after delivery selects %v, %v; want none", ids, err)
			}
		})
	}
}

// TestARunningOrEmptyFailedSummaryIsNotSentToEnvoy fails if the repair's
// delivery rule sends more than a kept summary under a failed status: a
// summary that is running, though Envoy has not had the session's last
// summary, or a failed summary with no text, is neither sent nor selected by
// the sweep, and the empty failed one is not recorded as skipped.
func TestARunningOrEmptyFailedSummaryIsNotSentToEnvoy(t *testing.T) {
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	defer func() { _ = store.Close() }()
	endedSessionForRepair(t, store, "running", "A summary Envoy has not had.")
	if _, err := store.StartSummary("running", nil); err != nil {
		t.Fatalf("start the summary: %v", err)
	}
	endedSessionForRepair(t, store, "empty", "")
	if sess := storagetest.FailSummary(t, store, "empty", "the summarizer timed out"); sess.SummaryStatus != storage.SummaryFailed || sess.Summary != "" {
		t.Fatalf("control: the empty failed summary is %q (%s)", sess.Summary, sess.SummaryStatus)
	}
	listener := newHubListener(t)
	publisher := testPublisher(t, listener, store)
	if ids, err := store.GetSessionsNeedingEnvoyPublish(); err != nil || len(ids) != 0 {
		t.Errorf("the sweep selects %v, %v; want none", ids, err)
	}
	for _, id := range []string{"running", "empty"} {
		if err := publisher.PublishSummaryReady(context.Background(), id); err != nil {
			t.Fatalf("PublishSummaryReady(%s): %v", id, err)
		}
	}
	if got := len(listener.requests()); got != 0 {
		t.Errorf("summary_ready publishes = %d, want none", got)
	}
	if sess, err := store.GetSession("empty"); err != nil || sess.EnvoyPublishStatus == storage.EnvoyPublishSkipped {
		t.Errorf("the empty failed summary's envoy_publish_status = %q, %v; want it not skipped", sess.EnvoyPublishStatus, err)
	}
}
