package storage

import (
	"log/slog"
	"testing"
	"time"
)

// The messages of the start's recovery lines, as deploy/pi/accept-voice.sh's
// seal-retry step greps the unit's journal for them. They are written out
// here, not read from the code, so a change of either line's form fails this
// test, as it would blind the step.
const (
	recoveryOwedLineMessage    = "the start owes one automatic retry to a refinement the last stop cut off"
	recoverySummaryLineMessage = "the start recovered the refinements the last stop cut off"
)

// TestTheStartsRecoveryLogsEachRetryItOwesAndWhatTheStopCutOff fails if the
// start's recovery (RecoverStaleRefinements) writes no journal line for a
// refinement it owes a retry, or one that does not say whether the stop cut
// off a refinement that ran or one owed and not yet claimed, as an end's
// refinement is while it waits for the meeting's lines to be sealed; if it
// writes such a line for a refinement it owes nothing; or if a start that
// owes nothing writes no line at all, so that a reader cannot tell "nothing
// owed" from "no line written". The Pi step seal-retry reads the first line
// to show that the start after its stop owed the retry of the wait it
// interrupted, and the second to show that a stop after a completed
// refinement owed none.
//
// It breaks if the per-session line is left out, if refinement_was is read
// from the row after the recovery wrote failed over it (every line would say
// owed), if a completed or merely pending refinement gets a line, or if the
// summary counts what the start still owes from before rather than what this
// recovery found: the second recovery below owes the same two retries and
// must count 0.
func TestTheStartsRecoveryLogsEachRetryItOwesAndWhatTheStopCutOff(t *testing.T) {
	_, lines := journalOf(t, slog.LevelInfo)
	store := newTestSQLiteStore(t)
	const (
		running   = "20261120080100"
		owed      = "20261120080200"
		completed = "20261120080300"
		pending   = "20261120080400"
		exhausted = "20261120080500"
	)
	endedWith(t, store, running, "/audio/a.mp3", RefinementRunning)
	// An end that owes its refinement marks it in its own write (seal_wait),
	// and the stop came before the refinement claimed it.
	at := time.Date(2026, 11, 20, 8, 2, 0, 0, time.UTC)
	if err := store.CreateSession(owed, at); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession(owed, at.Add(time.Minute), "/audio/b.mp3", "", RefinementOwed(true)...); err != nil {
		t.Fatal(err)
	}
	endedWith(t, store, completed, "/audio/c.mp3", RefinementCompleted)
	// Pending with no mark: a unit that refines no recordings owes it nothing.
	endedWith(t, store, pending, "/audio/d.mp3", RefinementPending)
	// An automatic retry that a stop cut off too is exhausted, not owed.
	endedWith(t, store, exhausted, "/audio/e.mp3", RefinementRunning)
	if _, err := store.DB().Exec(`UPDATE sessions SET refinement_resume = ? WHERE id = ?`, refinementResumeAttempted, exhausted); err != nil {
		t.Fatal(err)
	}

	recoverRefinements(t, store)
	expectResumes(t, store, "after the recovery", []string{running, owed}, []string{exhausted})
	wasOf := map[string]string{}
	for _, line := range lines(recoveryOwedLineMessage) {
		id, _ := line["session_id"].(string)
		was, _ := line["refinement_was"].(string)
		if _, twice := wasOf[id]; twice {
			t.Errorf("the recovery wrote two lines for %s", id)
		}
		wasOf[id] = was
	}
	want := map[string]string{running: "running", owed: "owed"}
	if len(wasOf) != len(want) || wasOf[running] != want[running] || wasOf[owed] != want[owed] {
		t.Errorf("the recovery's lines name %v (session: refinement_was), want %v", wasOf, want)
	}
	summaries := lines(recoverySummaryLineMessage)
	if len(summaries) != 1 || summaries[0]["owed"] != float64(2) || summaries[0]["exhausted"] != float64(1) {
		t.Fatalf("the recovery's summary lines are %v, want one that counts 2 owed and 1 exhausted", summaries)
	}

	// The next start owes the same two retries, which no start has run yet,
	// and finds nothing new: its summary counts 0, and no session line comes.
	recoverRefinements(t, store)
	expectResumes(t, store, "after a second recovery", []string{running, owed}, []string{exhausted})
	if got := len(lines(recoveryOwedLineMessage)); got != 2 {
		t.Errorf("after a second recovery the journal holds %d owed lines, want the first recovery's 2", got)
	}
	summaries = lines(recoverySummaryLineMessage)
	if len(summaries) != 2 || summaries[1]["owed"] != float64(0) || summaries[1]["exhausted"] != float64(0) {
		t.Errorf("the second recovery's summary is %v, want one that counts 0 owed and 0 exhausted", summaries)
	}
}
