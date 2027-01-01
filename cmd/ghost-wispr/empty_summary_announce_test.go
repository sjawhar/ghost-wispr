package main

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestCmdsEmptySummaryIsAnnouncedAsACompletedOne fails if a summary that
// cmd's own summary paths complete empty, for a session with no words, is
// not announced as a completed summary is (review finding 6): the hub's
// "completed" status with the title, summary and preset the session keeps,
// and one hand-off to Envoy's publisher. Without them an open page shows the
// summary pending until a reload. The routes: a backlog's or a merge's
// summary (summarizeClaimed) and a batch submit (newSummaryBatchSubmitter).
// A write the store refused, under a claim a newer start took, announces
// nothing on either route: that start's run announces its own summary.
func TestCmdsEmptySummaryIsAnnouncedAsACompletedOne(t *testing.T) {
	runParallel(t)
	const id = "20261120080140"
	for _, tc := range []struct {
		name      string
		announced bool
		run       func(t *testing.T, store *storage.SQLiteStore, hub summaryBroadcaster, publish func(string))
	}{
		{"a backlog's or a merge's summary (summarizeClaimed)", true, func(t *testing.T, store *storage.SQLiteStore, hub summaryBroadcaster, publish func(string)) {
			claim, err := store.StartSummary(id, nil)
			if err != nil {
				t.Fatal(err)
			}
			summarizeClaimed(context.Background(), store, &countingSummarizer{}, hub, publish, claim)
		}},
		{"a batch submit (newSummaryBatchSubmitter)", true, func(t *testing.T, store *storage.SQLiteStore, hub summaryBroadcaster, publish func(string)) {
			url, _ := geminiBatches(t)
			cfg := config.Config{
				Providers:    map[string]config.Provider{"gemini": {API: config.APIGemini, URL: url, Auth: config.ProviderAuth{Kind: config.AuthAPIKey, Env: exampleGeminiKeyEnv}}},
				ProviderKeys: map[string]string{exampleGeminiKeyEnv: "gk-1"},
				Summarization: config.Summarization{
					Model: "gemini/gemini-x", MinSummaryWords: 1, BatchJobs: true,
					Presets: map[string]config.Preset{"default": {Description: "Summary", UserTemplate: "{{transcript}}"}},
				},
			}
			held := &heldConfig{cfg: cfg}
			summaries := newSummarizers(summaryClients(held), func(error) {})
			if summaries.apply(&cfg) == nil {
				t.Fatal("the test config cannot summarize")
			}
			job, count, err := newSummaryBatchSubmitter(store, hub, summaries, held, publish)(t.Context(), []string{id})
			t.Logf("the batch submit: job %q, %d sessions, %v", job, count, err)
		}},
		{"a write the store refused: a newer start took the summary", false, func(t *testing.T, store *storage.SQLiteStore, hub summaryBroadcaster, publish func(string)) {
			claim, err := store.StartSummary(id, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.StartSummary(id, nil); err != nil {
				t.Fatal(err)
			}
			summarizeClaimed(context.Background(), store, &countingSummarizer{}, hub, publish, claim)
		}},
		{"a batch submit's write the store refused: a newer start took the summary", false, func(t *testing.T, store *storage.SQLiteStore, hub summaryBroadcaster, publish func(string)) {
			batch, err := startBatchSummaries(store, []string{id})
			if err != nil || len(batch.empty) != 1 {
				t.Fatalf("control: the batch job's start took %d empty summaries (%v); want the session's", len(batch.empty), err)
			}
			if _, err := store.StartSummary(id, nil); err != nil {
				t.Fatal(err)
			}
			completeEmptySummaries(store, hub, publish, batch.empty)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			started := time.Date(2026, 11, 20, 8, 1, 40, 0, time.UTC)
			if err := store.CreateSession(id, started); err != nil {
				t.Fatal(err)
			}
			if err := store.EndSession(id, started.Add(time.Minute), "", ""); err != nil {
				t.Fatal(err)
			}
			// The session keeps a title, a summary and a preset from before
			// its words were deleted; its summary is owed again.
			if _, err := store.DB().Exec(`UPDATE sessions SET title = 'the kept title', summary = 'the kept summary', summary_preset = 'detailed', summary_status = ? WHERE id = ?`, storage.SummaryPending, id); err != nil {
				t.Fatal(err)
			}
			hub := &recordingBroadcaster{}
			var mu sync.Mutex
			var published []string
			publish := func(sessionID string) {
				mu.Lock()
				defer mu.Unlock()
				published = append(published, sessionID)
			}

			tc.run(t, store, hub, publish)

			row, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			hub.mu.Lock()
			var completed []summaryEvent
			for _, e := range hub.events {
				if e.sessionID == id && e.status == storage.SummaryCompleted {
					completed = append(completed, e)
				}
			}
			hub.mu.Unlock()
			mu.Lock()
			handed := append([]string(nil), published...)
			mu.Unlock()
			t.Logf("summary %q %q %q %q; completed announcements %+v; handed to the publisher %v", row.SummaryStatus, row.Title, row.Summary, row.SummaryPreset, completed, handed)
			if !tc.announced {
				if len(completed) != 0 || len(handed) != 0 {
					t.Errorf("FAULT: a write the store refused announced %+v and handed %v to the publisher; want neither", completed, handed)
				}
				return
			}
			if row.SummaryStatus != storage.SummaryCompleted || row.Title != "the kept title" || row.Summary != "the kept summary" {
				t.Fatalf("control: the summary is %q with %q %q; want it completed empty, keeping the title and summary", row.SummaryStatus, row.Title, row.Summary)
			}
			want := summaryEvent{sessionID: id, title: row.Title, summary: row.Summary, status: storage.SummaryCompleted, preset: row.SummaryPreset}
			if len(completed) != 1 || completed[0] != want {
				t.Errorf("FAULT: the empty summary was announced completed as %+v; want once, as %+v", completed, want)
			}
			if len(handed) != 1 || handed[0] != id {
				t.Errorf("FAULT: the empty summary was handed to the publisher %v; want once, for %s", handed, id)
			}
		})
	}
}
