package storage

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// Fixtures that put a session's row in a common state through the starts
// and claims the app uses (claims.go), so a test that needs "a completed
// refinement" or "a completed summary" gets it the way the app writes it.

// fixtureStarted is when the fixtures' sessions start.
var fixtureStarted = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// endedSessionForTest creates session id, gives it one live line, and ends
// it with recording audioPath ("" for none).
func endedSessionForTest(t *testing.T, store *SQLiteStore, id, audioPath string) {
	t.Helper()
	if err := store.CreateSession(id, fixtureStarted); err != nil {
		t.Fatalf("create session %s: %v", id, err)
	}
	if err := store.AppendSegment(id, transcribe.Segment{Text: "a live line", StartTime: 0, EndTime: 1, Timestamp: fixtureStarted}); err != nil {
		t.Fatalf("append a line to session %s: %v", id, err)
	}
	if err := store.EndSession(id, fixtureStarted.Add(time.Minute), audioPath, ""); err != nil {
		t.Fatalf("end session %s: %v", id, err)
	}
}

// claimedRefinementForTest starts and claims session id's refinement of its
// recording, and returns the claim, now running.
func claimedRefinementForTest(t *testing.T, store *SQLiteStore, id string) RefinementClaim {
	t.Helper()
	claim, err := store.StartRefinement(id, OwesRefinement)
	if err != nil {
		t.Fatalf("start the refinement of session %s: %v", id, err)
	}
	session, err := store.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := store.ClaimRefinement(claim, session.AudioPath)
	if err != nil || !ok {
		t.Fatalf("claim the refinement of session %s: claimed %v, %v", id, ok, err)
	}
	return claimed
}

// completedRefinementForTest refines session id through a start, a claim
// and a publish of transcript, as one word, and returns the summary claim
// the publish started.
func completedRefinementForTest(t *testing.T, store *SQLiteStore, id, transcript string) SummaryClaim {
	t.Helper()
	claim := claimedRefinementForTest(t, store, id)
	session, err := store.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	words := []RefinedWord{{RecordingPath: session.AudioPath, RecordingSHA256: "sha", Text: transcript, Start: 0, End: 1}}
	segments := []RefinedSegment{{RecordingPath: session.AudioPath, RecordingSHA256: "sha", Text: transcript, Start: 0, End: 1}}
	_, summary, err := store.PublishRefinement(claim, transcript, "refiner", words, segments)
	if err != nil {
		t.Fatalf("publish the refinement of session %s: %v", id, err)
	}
	return summary
}

// completedSummaryForTest stores title and text as session id's summary
// through a start and its claim, and returns the claim.
func completedSummaryForTest(t *testing.T, store *SQLiteStore, id, title, text string) SummaryClaim {
	t.Helper()
	claim, err := store.StartSummary(id, nil)
	if err != nil {
		t.Fatalf("start the summary of session %s: %v", id, err)
	}
	if err := store.UpdateSummary(claim, readForTest(t, store, id), SummaryFields{Title: title, Summary: text, Preset: "default", SpeakerNames: "{}", Model: "summarizer"}); err != nil {
		t.Fatalf("store the summary of session %s: %v", id, err)
	}
	return claim
}

// readForTest is what a summary's writer reads with session id's text now.
func readForTest(t *testing.T, store *SQLiteStore, id string) SummaryRead {
	t.Helper()
	_, _, read, err := store.CanonicalizeForSummaryAt(id)
	if err != nil {
		t.Fatalf("read the transcript of session %s: %v", id, err)
	}
	return read
}

// storeSummaryForTest completes session id's summary with f, as a
// summarizer's run does: a start (StartSummary), then f stored under its
// claim at the session's transcript generation now, with no summarized
// revision (SummaryReadAt), so an empty summary stays owed. It returns the
// error of the first step the store refused.
func storeSummaryForTest(store *SQLiteStore, id string, f SummaryFields) error {
	generation, err := store.DeletionGeneration(id)
	if err != nil {
		return err
	}
	return storeSummaryAtForTest(store, id, f, generation)
}

// storeSummaryAtForTest is storeSummaryForTest for a run that read the text
// at transcript generation generation: once a deletion has moved the
// generation, the start still takes the summary and the write stores
// nothing (ErrSuperseded).
func storeSummaryAtForTest(store *SQLiteStore, id string, f SummaryFields, generation int) error {
	claim, err := store.StartSummary(id, nil)
	if err != nil {
		return err
	}
	return store.UpdateSummary(claim, SummaryReadAt(generation), f)
}

// startAndClaimRefinementForTest starts an attempt at session id's
// refinement on a unit that refines (StartRefinement with OwesRefinement)
// and claims its transcription of the recording the session names
// (ClaimRefinement). It returns the claim, with which the refinement runs,
// or the error of the first step the store refused; a claim that finds the
// session no longer names its recording is an error too.
func startAndClaimRefinementForTest(store *SQLiteStore, id string) (RefinementClaim, error) {
	session, err := store.GetSession(id)
	if err != nil {
		return RefinementClaim{}, err
	}
	claim, err := store.StartRefinement(id, OwesRefinement)
	if err != nil {
		return RefinementClaim{}, err
	}
	claim, claimed, err := store.ClaimRefinement(claim, session.AudioPath)
	if err != nil {
		return RefinementClaim{}, err
	}
	if !claimed {
		return RefinementClaim{}, errors.New("the session no longer names recording " + session.AudioPath)
	}
	return claim, nil
}

// publishRefinementForTest publishes a completed refinement of session id
// as an attempt does: startAndClaimRefinementForTest, then
// PublishRefinement under its claim. It returns the new transcript revision
// and the claim of the summary the publication started.
func publishRefinementForTest(store *SQLiteStore, id, transcript, model string, words []RefinedWord, segments []RefinedSegment) (int, SummaryClaim, error) {
	claim, err := startAndClaimRefinementForTest(store, id)
	if err != nil {
		return 0, SummaryClaim{}, err
	}
	return store.PublishRefinement(claim, transcript, model, words, segments)
}

// gcRemovedHeldForTest writes what GC's removal of session id's recording
// before (leaving left) wrote before GC held the recordings of a session a
// refinement attempt holds (MarkAudioRemoved, removableCondition), for a
// test of the start's recovery of a row in that state, which a unit can
// still hold from an earlier build. It first checks that GC now refuses it.
func gcRemovedHeldForTest(t *testing.T, store *SQLiteStore, id, before, left string, audioLeft bool) {
	t.Helper()
	if _, changed, err := store.MarkAudioRemoved(id, before, left, audioLeft, time.Now()); err != nil || changed {
		t.Fatalf("GC took the recording of a session an attempt holds: changed=%t, %v", changed, err)
	}
	setRowForTest(t, store, id, `audio_path = ?, audio_removed_at = ?,
		refinement_status = CASE WHEN ? AND refinement_status IN ('pending', 'failed') THEN 'no_audio' ELSE refinement_status END`,
		left, time.Now().UTC().Format(time.RFC3339Nano), !audioLeft)
}

// setRowForTest sets columns of session id's row directly (set is the SQL
// after SET), for a state no app path reaches in one step.
func setRowForTest(t *testing.T, store *SQLiteStore, id, set string, args ...any) {
	t.Helper()
	if _, err := store.db.Exec(`UPDATE sessions SET `+set+` WHERE id = ?`, append(args, id)...); err != nil {
		t.Fatalf("set %s on session %s: %v", set, id, err)
	}
}

// rowForTest returns columns of session id's row as text, joined by "|".
func rowForTest(t *testing.T, store *SQLiteStore, id, columns string) string {
	t.Helper()
	var got string
	if err := store.db.QueryRow(`SELECT `+columns+` FROM sessions WHERE id = ?`, id).Scan(&got); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("session %s is not in the store", id)
		}
		t.Fatalf("read %s of session %s: %v", columns, id, err)
	}
	return got
}

// outcomeForTest returns session id's outcome columns and owner numbers, for
// a test that checks a write changed nothing.
func outcomeForTest(t *testing.T, store *SQLiteStore, id string) string {
	t.Helper()
	return rowForTest(t, store, id, `refinement_status || '|' || refinement_resume || '|' || refinement_error || '|' || refined_transcript || '|' ||
		summary_status || '|' || summary || '|' || summary_error || '|' || title || '|' || summary_version || '|' || envoy_publish_status || '|' ||
		refinement_attempt || '|' || summary_attempt`)
}
