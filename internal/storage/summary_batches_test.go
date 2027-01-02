package storage

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// TestSummaryBatchGenerationsSurviveRestart fails if a batch job's record
// does not give back, after a restart, each claim as its start returned it
// (StartBatchSummary, RecordSummaryBatch, SummaryBatchSessions), pending,
// with the provider that took the job.
func TestSummaryBatchGenerationsSurviveRestart(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "batch.db")
	store, err := openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	claimTestSession(t, store, "s")
	claim, err := store.StartBatchSummary("s")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordSummaryBatch("batches/one", "gemini", []SummaryClaim{claim}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	sessions, err := store.SummaryBatchSessions("batches/one")
	if err != nil {
		t.Fatal(err)
	}
	if got := sessions["s"]; len(sessions) != 1 || got.Claim != claim || !got.Claim.Held() || got.State != "pending" {
		t.Fatalf("persisted sessions = %+v, want session s's claim %+v as its start returned it, pending", sessions, claim)
	}
	if provider, err := store.SummaryBatchProvider("batches/one"); err != nil || provider != "gemini" {
		t.Fatalf("the provider that took the job = %q, %v; want gemini", provider, err)
	}
	if _, err := store.SummaryBatchProvider("batches/unknown"); !errors.Is(err, ErrUnknownSummaryBatch) {
		t.Fatalf("the provider of a job with no record: %v; want %v", err, ErrUnknownSummaryBatch)
	}
}

// TestABatchRecordedBeforeItsProviderWasKeptReadsNone fails if a database
// whose summary_batches table has no provider column does not gain it at
// open, with "" for the jobs it holds.
func TestABatchRecordedBeforeItsProviderWasKeptReadsNone(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "batch.db")
	store, err := openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession("s", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`ALTER TABLE summary_batches DROP COLUMN provider`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`INSERT INTO summary_batches(batch_name, session_id, generation) VALUES('batches/old', 's', 3)`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if provider, err := store.SummaryBatchProvider("batches/old"); err != nil || provider != "" {
		t.Fatalf("the provider of a job recorded before it was kept = %q, %v; want none", provider, err)
	}
}
