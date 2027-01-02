package main

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/storage/storagetest"
	"github.com/sjawhar/ghost-wispr/internal/summary"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// A repair that rewrites the kept summary while a batch job holds the
// session's summary queues it for Envoy, but its own send finds the summary
// running, which Envoy's publisher does not send. When the job's result is a
// failure, the session keeps the repaired text, and the failure sends it at
// once (publish), so Envoy does not wait for the next sweep.
func TestABatchFailureSendsTheRepairedSummaryItKeeps(t *testing.T) {
	runParallel(t)
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "batch.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const id = "a"
	started := time.Date(2027, 1, 1, 6, 0, 0, 0, time.UTC)
	if err := store.CreateSession(id, started); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendSegment(id, transcribe.Segment{Text: "We agreed to move the launch to Friday.", StartTime: 0, EndTime: 3, Timestamp: started}); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession(id, started.Add(time.Minute), "recording.mp3", ""); err != nil {
		t.Fatal(err)
	}
	const raw = `{"title":"Launch planning","summary":"We moved the launch to Friday."}`
	const readable = "We moved the launch to Friday."
	if err := storagetest.StoreSummary(store, id, storage.SummaryFields{Title: "Launch planning", Summary: raw, Preset: "default", SpeakerNames: "{}"}); err != nil {
		t.Fatal(err)
	}
	sess, err := store.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := store.UpdateEnvoyPublishStatusAtVersion(id, sess.SummaryVersion, storage.EnvoyPublishPublished); err != nil || !ok {
		t.Fatalf("mark the raw summary sent: %v, %v", ok, err)
	}
	// The summary is owed again (a start put it back to pending), with its
	// text kept, and a batch job takes it.
	owed, err := store.StartSummary(id, nil)
	if err != nil {
		t.Fatal(err)
	}
	if released, err := store.ReleaseSummary(owed); err != nil || !released {
		t.Fatalf("release the summary: %v, %v", released, err)
	}
	claim, err := store.StartBatchSummary(id)
	if err != nil {
		t.Fatal(err)
	}
	const batchName = "batches/repair"
	if err := store.RecordSummaryBatch(batchName, "gemini", []storage.SummaryClaim{claim}); err != nil {
		t.Fatal(err)
	}
	generation, err := store.DeletionGeneration(id)
	if err != nil {
		t.Fatal(err)
	}
	if repaired, err := store.RepairStructuredSummary(id, raw, "Launch planning", generation, "", readable, "{}"); err != nil || !repaired {
		t.Fatalf("repair the kept summary: %v, %v", repaired, err)
	}

	var sends []storage.Session
	publish := func(sessionID string) {
		row, err := store.GetSession(sessionID)
		if err != nil {
			t.Errorf("read the row at the send: %v", err)
			return
		}
		sends = append(sends, row)
	}
	_, failed, err := applySummaryBatchResults(store, nil, publish, batchName, []summary.BatchResult{{SessionID: id, Error: errors.New("the model refused the request")}})
	if err != nil || failed != 1 {
		t.Fatalf("apply the failed batch result = failed:%d err:%v, want 1 nil", failed, err)
	}
	if len(sends) != 1 {
		t.Fatalf("the failure made %d summary_ready sends, want 1: the repaired summary it keeps", len(sends))
	}
	row := sends[0]
	if row.SummaryStatus != storage.SummaryFailed || row.Summary != readable ||
		row.EnvoyPublishStatus == storage.EnvoyPublishPublished || row.EnvoyPublishStatus == storage.EnvoyPublishSkipped {
		t.Fatalf("the send read status %q, envoy %q, summary %q; want failed, still owed to Envoy, and the repaired summary", row.SummaryStatus, row.EnvoyPublishStatus, row.Summary)
	}
}
