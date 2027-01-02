// Package storagetest writes a session's outcomes as the app's writers do,
// for tests outside package storage that need a session refined or
// summarized as a fixture: every write is a start that takes the session's
// owner number, then the write under the claim that start returns. A test
// of the ownership rule itself uses the storage API directly.
package storagetest

import (
	"fmt"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// StoreSummary completes session id's summary with f, as a summarizer's run
// does: it starts the summary (StartSummary) and stores f under the start's
// claim at the session's transcript generation now, with no summarized
// revision (SummaryReadAt), so an empty summary stays owed (UpdateSummary).
// It returns the error of the first step the store refused.
func StoreSummary(store *storage.SQLiteStore, id string, f storage.SummaryFields) error { //nolint:gocritic // hugeParam: SummaryFields is the value the write stores, and callers pass a literal
	generation, err := store.DeletionGeneration(id)
	if err != nil {
		return fmt.Errorf("storagetest: read the transcript generation of session %s: %w", id, err)
	}
	return StoreSummaryAt(store, id, f, generation)
}

// StoreSummaryAt is StoreSummary for a run that read the text at transcript
// generation generation: when a deletion has moved the generation since, the
// start still takes the summary and the write stores nothing
// (storage.ErrSuperseded, which wraps sql.ErrNoRows).
func StoreSummaryAt(store *storage.SQLiteStore, id string, f storage.SummaryFields, generation int) error { //nolint:gocritic // hugeParam: SummaryFields is the value the write stores, and callers pass a literal
	claim, err := store.StartSummary(id, nil)
	if err != nil {
		return fmt.Errorf("storagetest: start the summary of session %s: %w", id, err)
	}
	return store.UpdateSummary(claim, storage.SummaryReadAt(generation), f)
}

// Summarize is StoreSummary, and fails the test if the store refuses any
// step. It returns the claim the summary was stored under.
func Summarize(t testing.TB, store *storage.SQLiteStore, id string, f storage.SummaryFields) storage.SummaryClaim { //nolint:gocritic // hugeParam: SummaryFields is the value the write stores, and callers pass a literal
	t.Helper()
	claim, err := store.StartSummary(id, nil)
	if err != nil {
		t.Fatalf("storagetest: start the summary of session %s: %v", id, err)
	}
	generation, err := store.DeletionGeneration(id)
	if err != nil {
		t.Fatalf("storagetest: read the transcript generation of session %s: %v", id, err)
	}
	if err := store.UpdateSummary(claim, storage.SummaryReadAt(generation), f); err != nil {
		t.Fatalf("storagetest: store the summary of session %s: %v", id, err)
	}
	return claim
}

// FailSummary records that session id's summary failed with errMsg, as a
// summarizer's run does: a start (StartSummary), then FailSummary under its
// claim. It returns the session as the write left it.
func FailSummary(t testing.TB, store *storage.SQLiteStore, id, errMsg string) storage.Session {
	t.Helper()
	claim, err := store.StartSummary(id, nil)
	if err != nil {
		t.Fatalf("storagetest: start the summary of session %s: %v", id, err)
	}
	session, err := store.FailSummary(claim, errMsg)
	if err != nil {
		t.Fatalf("storagetest: record the failed summary of session %s: %v", id, err)
	}
	return session
}

// StartAndClaimRefinement starts an attempt at session id's refinement, on
// a unit that refines its recordings (StartRefinement with OwesRefinement),
// and claims its transcription of the recording the session names
// (ClaimRefinement). It returns the claim, with which the refinement is
// running, or the error of the first step the store refused; a claim that
// finds the session no longer names its recording is an error too.
func StartAndClaimRefinement(store *storage.SQLiteStore, id string) (storage.RefinementClaim, error) {
	session, err := store.GetSession(id)
	if err != nil {
		return storage.RefinementClaim{}, fmt.Errorf("storagetest: read session %s: %w", id, err)
	}
	claim, err := store.StartRefinement(id, storage.OwesRefinement)
	if err != nil {
		return storage.RefinementClaim{}, fmt.Errorf("storagetest: start the refinement of session %s: %w", id, err)
	}
	claim, claimed, err := store.ClaimRefinement(claim, session.AudioPath)
	if err != nil {
		return storage.RefinementClaim{}, fmt.Errorf("storagetest: claim the refinement of session %s: %w", id, err)
	}
	if !claimed {
		return storage.RefinementClaim{}, fmt.Errorf("storagetest: claim the refinement of session %s: it no longer names recording %q", id, session.AudioPath)
	}
	return claim, nil
}

// ClaimRefinement is StartAndClaimRefinement, and fails the test if the
// store refuses any step.
func ClaimRefinement(t testing.TB, store *storage.SQLiteStore, id string) storage.RefinementClaim {
	t.Helper()
	claim, err := StartAndClaimRefinement(store, id)
	if err != nil {
		t.Fatal(err)
	}
	return claim
}

// PublishRefinement publishes a completed refinement of session id, as an
// attempt does: StartAndClaimRefinement, then PublishRefinement under its
// claim. It returns the new transcript revision and the claim of the summary
// the publication started, which the refinement's commit then makes, or the
// error of the first step the store refused.
func PublishRefinement(store *storage.SQLiteStore, id, transcript, model string, words []storage.RefinedWord, segments []storage.RefinedSegment) (int, storage.SummaryClaim, error) {
	claim, err := StartAndClaimRefinement(store, id)
	if err != nil {
		return 0, storage.SummaryClaim{}, err
	}
	return store.PublishRefinement(claim, transcript, model, words, segments)
}

// Refine is PublishRefinement, and fails the test if the store refuses any
// step.
func Refine(t testing.TB, store *storage.SQLiteStore, id, transcript, model string, words []storage.RefinedWord, segments []storage.RefinedSegment) (int, storage.SummaryClaim) {
	t.Helper()
	revision, summary, err := PublishRefinement(store, id, transcript, model, words, segments)
	if err != nil {
		t.Fatalf("storagetest: publish the refinement of session %s: %v", id, err)
	}
	return revision, summary
}

// FailRefinement records that an attempt at session id's refinement failed
// with reason after it claimed the transcription: ClaimRefinement, then
// FailRefinement under its claim. It returns the claim of the summary the
// failure started, if it started one.
func FailRefinement(t testing.TB, store *storage.SQLiteStore, id, reason string) (storage.SummaryClaim, bool) {
	t.Helper()
	summary, started, err := store.FailRefinement(ClaimRefinement(t, store, id), reason)
	if err != nil {
		t.Fatalf("storagetest: record the failed refinement of session %s: %v", id, err)
	}
	return summary, started
}
