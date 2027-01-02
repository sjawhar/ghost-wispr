package storage

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// claimTestSession creates ended session id with a transcript in store and
// returns its transcript generation.
func claimTestSession(t *testing.T, store *SQLiteStore, id string) int {
	t.Helper()
	started := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession(id, started); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendSegment(id, transcribe.Segment{Text: "We talked about the bridge.", EndTime: 2, Timestamp: started}); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession(id, started.Add(time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	_, generation, err := store.Canonicalize(id)
	if err != nil {
		t.Fatal(err)
	}
	return generation
}

// TestABatchClaimAppliesOnlyWhileItIsTheSummaryAttempt fails if a batch
// job's claim of a session's summary (StartBatchSummary, kept with the job)
// stores its result or its failure after a newer summary attempt started on
// the session: an online summary after a restart (StartBackfillSummary once
// RecoverInterruptedSummaries made the summary pending), a summary made
// again (StartSummary) or a refinement's start (StartRefinement, which also
// takes the summary). It also fails if a claim still the session's attempt,
// including after a restart's recovery, does not store its result or its
// failure, or if a later claim reads the same attempt as an earlier one.
func TestABatchClaimAppliesOnlyWhileItIsTheSummaryAttempt(t *testing.T) {
	runParallel(t)
	fields := func(title, text, model string) SummaryFields {
		return SummaryFields{Title: title, Summary: text, Preset: "default", SpeakerNames: "{}", Model: model}
	}
	newer := map[string]func(*SQLiteStore, string) error{
		"an online summary after a restart": func(s *SQLiteStore, id string) error {
			if _, err := s.RecoverInterruptedSummaries(); err != nil {
				return err
			}
			claim, err := s.StartBackfillSummary(id)
			if err != nil {
				return err
			}
			return s.UpdateSummary(claim, SummaryReadAt(claim.generation), fields("Online", "The online summary.", "model-a"))
		},
		"a summary made again": func(s *SQLiteStore, id string) error {
			claim, err := s.StartSummary(id, nil)
			if err != nil {
				return err
			}
			return s.UpdateSummary(claim, SummaryReadAt(claim.generation), fields("Online", "The online summary.", "model-a"))
		},
	}
	for name, start := range newer {
		t.Run("after "+name, func(t *testing.T) {
			store := newTestSQLiteStore(t)
			claimTestSession(t, store, "s")
			claim, err := store.StartBatchSummary("s")
			if err != nil {
				t.Fatal(err)
			}
			if err := start(store, "s"); err != nil {
				t.Fatalf("the newer attempt: %v", err)
			}
			if err := store.UpdateSummary(claim, SummaryReadAt(claim.generation), fields("Batch", "The batch summary.", "model-b")); !errors.Is(err, ErrSuperseded) {
				t.Errorf("the old claim's result after %s = %v, want %v", name, err, ErrSuperseded)
			}
			if _, err := store.FailSummary(claim, "summarization failed: the batch job expired"); !errors.Is(err, ErrSuperseded) {
				t.Errorf("the old claim's failure after %s = %v, want %v", name, err, ErrSuperseded)
			}
			sess, err := store.GetSession("s")
			if err != nil {
				t.Fatal(err)
			}
			if sess.Summary != "The online summary." || sess.SummaryStatus != SummaryCompleted || sess.SummaryError != "" {
				t.Errorf("after the old claim: summary %q (%s), error %q; want the newer attempt's, completed, no error", sess.Summary, sess.SummaryStatus, sess.SummaryError)
			}
		})
	}
	t.Run("after a refinement's start", func(t *testing.T) {
		store := newTestSQLiteStore(t)
		endedSessionForTest(t, store, "s", "s.mp3")
		claim, err := store.StartBatchSummary("s")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.StartRefinement("s", RefinementOwed(true)...); err != nil {
			t.Fatal(err)
		}
		if err := store.UpdateSummary(claim, SummaryReadAt(claim.generation), fields("Batch", "The batch summary.", "model-b")); !errors.Is(err, ErrSuperseded) {
			t.Errorf("the old claim's result after a refinement's start = %v, want %v", err, ErrSuperseded)
		}
		if sess, _ := store.GetSession("s"); sess.Summary != "" {
			t.Errorf("after a refinement's start the old claim stored %q", sess.Summary)
		}
	})

	t.Run("control: still the attempt after a restart", func(t *testing.T) {
		store := newTestSQLiteStore(t)
		claimTestSession(t, store, "s")
		first, err := store.StartBatchSummary("s")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.RecoverInterruptedSummaries(); err != nil {
			t.Fatal(err)
		}
		if _, err := store.FailSummary(first, "summarization failed: the batch job expired"); err != nil {
			t.Fatalf("the claim's failure, still the attempt: %v", err)
		}
		second, err := store.StartBatchSummary("s")
		if err != nil {
			t.Fatal(err)
		}
		if second == first {
			t.Fatalf("two claims read one attempt: %+v", first)
		}
		if err := store.UpdateSummary(second, SummaryReadAt(second.generation), fields("Batch", "The batch summary.", "model-b")); err != nil {
			t.Fatalf("the claim's result, still the attempt: %v", err)
		}
		if sess, _ := store.GetSession("s"); sess.Summary != "The batch summary." || sess.SummaryStatus != SummaryCompleted {
			t.Errorf("the claim's result: %q (%s); want it stored", sess.Summary, sess.SummaryStatus)
		}
	})
}

// TestABatchKeepsTheAttemptItClaimed fails if a batch job's record does not
// keep each claim as its start returned it (RecordSummaryBatch,
// SummaryBatchSessions), or if a job this unit has no record of is not
// ErrUnknownSummaryBatch.
func TestABatchKeepsTheAttemptItClaimed(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	claimTestSession(t, store, "s")
	claim, err := store.StartBatchSummary("s")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordSummaryBatch("batches/one", "gemini", []SummaryClaim{claim}); err != nil {
		t.Fatal(err)
	}
	sessions, err := store.SummaryBatchSessions("batches/one")
	if err != nil {
		t.Fatal(err)
	}
	if got := sessions["s"]; got.Claim != claim || !claim.Held() || got.State != "pending" {
		t.Fatalf("the batch's record of s = %+v; want the claim %+v (held), pending", got, claim)
	}
	if _, err := store.SummaryBatchProvider("batches/unknown"); !errors.Is(err, ErrUnknownSummaryBatch) {
		t.Fatalf("the provider of a job with no record: %v, want %v", err, ErrUnknownSummaryBatch)
	}
}

// TestAClaimRecordedBeforeAttemptsWereKeptIsRefused fails if a database
// whose sessions and summary_batches have no attempt column does not gain
// both at open; or if a batch's claim recorded before (attempt 0) stores its
// result or its failure: every write refuses the zero claim. Its row-level
// form (ledger H14): the claim applied, before the owner numbers, until the
// session's next summary start; the session's summary is now made by the
// start's backlog, which the control shows takes it.
func TestAClaimRecordedBeforeAttemptsWereKeptIsRefused(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "claims.db")
	store, err := openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	generation := claimTestSession(t, store, "kept")
	if _, err := store.StartSummary("kept", nil); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`ALTER TABLE sessions DROP COLUMN summary_attempt`,
		`ALTER TABLE summary_batches DROP COLUMN attempt`,
		fmt.Sprintf(`INSERT INTO summary_batches(batch_name, session_id, generation) VALUES('batches/old', 'kept', %d)`, generation),
	} {
		if _, err := store.DB().Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	sessions, err := store.SummaryBatchSessions("batches/old")
	if err != nil {
		t.Fatal(err)
	}
	old := sessions["kept"]
	if old.Claim.Held() || old.Claim.SessionID() != "kept" || old.State != "pending" {
		t.Fatalf("the claim recorded before attempts were kept reads %+v; want session kept's zero-attempt claim, pending", old)
	}
	if err := store.UpdateSummary(old.Claim, old.Read(), SummaryFields{Title: "Batch", Summary: "The batch summary.", SpeakerNames: "{}"}); !errors.Is(err, ErrSuperseded) {
		t.Errorf("the result of a claim recorded before attempts were kept = %v; want %v", err, ErrSuperseded)
	}
	if _, err := store.FailSummary(old.Claim, "summarization failed: the batch job expired"); !errors.Is(err, ErrSuperseded) {
		t.Errorf("the failure of a claim recorded before attempts were kept = %v; want %v", err, ErrSuperseded)
	}
	if sess, _ := store.GetSession("kept"); sess.Summary != "" || sess.SummaryStatus != SummaryRunning {
		t.Errorf("after the old claim the summary is %q (%s); want it as the stop left it, running", sess.Summary, sess.SummaryStatus)
	}
	// Control: the start's recovery hands it back, and the backlog's start
	// stores it.
	if _, err := store.RecoverInterruptedSummaries(); err != nil {
		t.Fatal(err)
	}
	claim, err := store.StartBackfillSummary("kept")
	if err != nil {
		t.Fatalf("control: the backlog's start of the session: %v", err)
	}
	if err := store.UpdateSummary(claim, SummaryReadAt(claim.generation), SummaryFields{Title: "Online", Summary: "The online summary.", SpeakerNames: "{}"}); err != nil {
		t.Fatalf("control: the backlog's summary: %v", err)
	}
}
