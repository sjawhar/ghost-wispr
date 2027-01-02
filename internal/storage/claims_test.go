package storage

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestARefinementStartTakesARunningSummary fails if a summary that was
// running when a refinement attempt started can still release or write the
// summary: the refinement's commit makes it (spec R1).
func TestARefinementStartTakesARunningSummary(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	endedSessionForTest(t, store, "s", "s.mp3")
	older, err := store.StartSummary("s", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StartRefinement("s", OwesRefinement); err != nil {
		t.Fatal(err)
	}
	before := outcomeForTest(t, store, "s")
	if released, err := store.ReleaseSummary(older); err != nil || released {
		t.Errorf("the older summary released the summary a refinement took: released %v, %v", released, err)
	}
	if err := store.UpdateSummary(older, readForTest(t, store, "s"), SummaryFields{Title: "older", Summary: "older text"}); !errors.Is(err, ErrSuperseded) {
		t.Errorf("the older summary's write = %v, want ErrSuperseded", err)
	}
	if _, err := store.FailSummary(older, "older failed"); !errors.Is(err, ErrSuperseded) {
		t.Errorf("the older summary's failure = %v, want ErrSuperseded", err)
	}
	if after := outcomeForTest(t, store, "s"); after != before {
		t.Errorf("the older summary changed the outcome: %q -> %q", before, after)
	}
}

// TestASummaryWriteUnderAnOlderAttemptChangesNothing fails if a summary
// started before a newer one can store or fail the summary (spec R5).
func TestASummaryWriteUnderAnOlderAttemptChangesNothing(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	endedSessionForTest(t, store, "s", "")
	older, err := store.StartSummary("s", nil)
	if err != nil {
		t.Fatal(err)
	}
	newer, err := store.StartSummary("s", nil)
	if err != nil {
		t.Fatal(err)
	}
	read := readForTest(t, store, "s")
	if err := store.UpdateSummary(older, read, SummaryFields{Title: "older", Summary: "older text"}); !errors.Is(err, ErrSuperseded) {
		t.Errorf("the older summary's write = %v, want ErrSuperseded", err)
	}
	if _, err := store.FailSummary(older, "older failed"); !errors.Is(err, ErrSuperseded) {
		t.Errorf("the older summary's failure = %v, want ErrSuperseded", err)
	}
	if err := store.UpdateSummary(newer, read, SummaryFields{Title: "newer", Summary: "newer text"}); err != nil {
		t.Fatalf("the newer summary's write: %v", err)
	}
	if got := rowForTest(t, store, "s", `summary || '|' || summary_status`); got != "newer text|completed" {
		t.Errorf("summary = %q, want the newer one completed", got)
	}
	// A claim writes once: the newer summary's write again changes nothing.
	before := outcomeForTest(t, store, "s")
	if err := store.UpdateSummary(newer, read, SummaryFields{Title: "again", Summary: "again"}); !errors.Is(err, ErrSuperseded) {
		t.Errorf("a second write under one claim = %v, want ErrSuperseded", err)
	}
	if after := outcomeForTest(t, store, "s"); after != before {
		t.Errorf("a second write under one claim changed the outcome: %q -> %q", before, after)
	}
}

// TestAZeroClaimWritesNothing fails if the zero claim, which no start made,
// changes a session no start has claimed (summary_attempt 0).
func TestAZeroClaimWritesNothing(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	endedSessionForTest(t, store, "s", "s.mp3")
	setRowForTest(t, store, "s", `summary_status = 'running', refinement_status = 'running'`)
	before := outcomeForTest(t, store, "s")
	// A claim no start made: the zero attempt, naming the session (only
	// this package can write one; outside it, a claim names no session).
	summary := SummaryClaim{sessionID: "s"}
	refinement := RefinementClaim{sessionID: "s"}
	if err := store.UpdateSummary(summary, readForTest(t, store, "s"), SummaryFields{Summary: "x"}); !errors.Is(err, ErrSuperseded) {
		t.Errorf("UpdateSummary with the zero claim = %v", err)
	}
	if _, err := store.FailSummary(summary, "x"); !errors.Is(err, ErrSuperseded) {
		t.Errorf("FailSummary with the zero claim = %v", err)
	}
	if released, _ := store.ReleaseSummary(summary); released {
		t.Error("ReleaseSummary with the zero claim released")
	}
	if released, _ := store.ReleaseRefinementSummary(refinement); released {
		t.Error("ReleaseRefinementSummary with the zero claim released")
	}
	if _, _, err := store.FailRefinement(refinement, "x"); !errors.Is(err, ErrSuperseded) {
		t.Errorf("FailRefinement with the zero claim = %v", err)
	}
	if _, _, err := store.PublishRefinement(refinement, "x", "m", nil, nil); !errors.Is(err, ErrSuperseded) {
		t.Errorf("PublishRefinement with the zero claim = %v", err)
	}
	if after := outcomeForTest(t, store, "s"); after != before {
		t.Errorf("a zero claim changed the outcome: %q -> %q", before, after)
	}
}

// TestARefinementStartIsRefusedWhileTheRefinementRuns fails if a start
// takes a session whose refinement is running (decision D2): the running
// attempt's outcome stands.
func TestARefinementStartIsRefusedWhileTheRefinementRuns(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	endedSessionForTest(t, store, "s", "s.mp3")
	running := claimedRefinementForTest(t, store, "s")
	before := outcomeForTest(t, store, "s")
	if _, err := store.StartRefinement("s", OwesRefinement); !errors.Is(err, ErrRefinementRunning) {
		t.Fatalf("a start while the refinement runs = %v, want ErrRefinementRunning", err)
	}
	if after := outcomeForTest(t, store, "s"); after != before {
		t.Errorf("the refused start changed the row: %q -> %q", before, after)
	}
	if held, err := store.RefinementHeld(running); err != nil || !held {
		t.Errorf("the running attempt lost the refinement to a refused start: held %v, %v", held, err)
	}
	// While it waits for its sealed lines or restores, a newer start takes it.
	endedSessionForTest(t, store, "waiting", "w.mp3")
	waiting, err := store.StartRefinement("waiting", OwesRefinement)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StartRefinement("waiting", OwesRefinement); err != nil {
		t.Fatalf("a start while the older one waits: %v", err)
	}
	if _, _, err := store.ClaimRefinement(waiting, "w.mp3"); !errors.Is(err, ErrSuperseded) {
		t.Errorf("the overtaken attempt's claim = %v, want ErrSuperseded", err)
	}
}

// TestARefinementStartNeedsARefinementOwed fails if a start writes on a
// session this unit owes no refinement.
func TestARefinementStartNeedsARefinementOwed(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	endedSessionForTest(t, store, "s", "s.mp3")
	endedSessionForTest(t, store, "none", "")
	if err := store.CreateTestSession("test", fixtureStarted); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("test", fixtureStarted.Add(1), "t.mp3", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession("active", fixtureStarted); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		id   string
		opts []EndOption
	}{{"s", nil}, {"none", []EndOption{OwesRefinement}}, {"test", []EndOption{OwesRefinement}}, {"active", []EndOption{OwesRefinement}}} {
		before := outcomeForTest(t, store, c.id)
		if _, err := store.StartRefinement(c.id, c.opts...); !errors.Is(err, ErrRefinementNotOwed) {
			t.Errorf("start of %s (options %v) = %v, want ErrRefinementNotOwed", c.id, c.opts, err)
		}
		if after := outcomeForTest(t, store, c.id); after != before {
			t.Errorf("the refused start of %s changed the row: %q -> %q", c.id, before, after)
		}
	}
}

// TestARefinementStartReplacesTheAutomaticRetrysMark fails if a person's
// start keeps the automatic retry's attempted mark (spec R7): the retry's
// end would then clear the press's mark, and a stop would lose the press.
func TestARefinementStartReplacesTheAutomaticRetrysMark(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	endedSessionForTest(t, store, "s", "s.mp3")
	claimedRefinementForTest(t, store, "s")
	if err := store.RecoverStaleRefinements(); err != nil { // the stop cut it off
		t.Fatal(err)
	}
	retry, ok, err := store.ClaimRefinementResume("s")
	if err != nil || !ok {
		t.Fatalf("claim the automatic retry: %v %v", ok, err)
	}
	if _, err := store.StartRefinement("s", OwesRefinement); err != nil {
		t.Fatal(err)
	}
	if got := rowForTest(t, store, "s", "refinement_resume"); got != "seal_wait" {
		t.Fatalf("mark after the press = %q, want seal_wait", got)
	}
	if err := store.FinishRefinementResume(retry); err != nil {
		t.Fatal(err)
	}
	if got := rowForTest(t, store, "s", "refinement_resume"); got != "seal_wait" {
		t.Errorf("the automatic retry's end cleared the press's mark: %q", got)
	}
	if err := store.RecoverStaleRefinements(); err != nil { // a stop during the press's wait
		t.Fatal(err)
	}
	if got := rowForTest(t, store, "s", "refinement_resume"); got != "pending" {
		t.Errorf("a stop during the press's wait leaves %q, want an automatic retry owed (pending)", got)
	}
}

// removedRecordingForTest makes session id's recording one GC removed from
// the unit after a sync, so a refinement must restore it from Drive.
func removedRecordingForTest(t *testing.T, store *SQLiteStore, id string) {
	t.Helper()
	endedSessionForTest(t, store, id, id+".mp3")
	setRowForTest(t, store, id, `audio_path = '', audio_removed_at = '2026-12-01T12:00:00Z', refinement_status = 'no_audio',
		gdrive_folder_id = 'folder', sync_state = 'SYNCED', sync_status = 'synced'`)
}

// TestAnAttemptCutOffInItsRestoreIsOwedARetry fails if a start on a session
// whose recording is not on the unit does not mark it held before its
// restore, or the next start owes nothing for that mark (spec R11).
func TestAnAttemptCutOffInItsRestoreIsOwedARetry(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	removedRecordingForTest(t, store, "s")
	if _, err := store.StartRefinement("s", OwesRefinement); err != nil {
		t.Fatal(err)
	}
	if got := rowForTest(t, store, "s", "refinement_resume"); got != "restoring" {
		t.Fatalf("mark of a start that restores = %q, want restoring", got)
	}
	if err := store.RecoverStaleRefinements(); err != nil {
		t.Fatal(err)
	}
	if got := rowForTest(t, store, "s", "refinement_status || '|' || refinement_resume"); got != "no_audio|pending" {
		t.Errorf("after a stop in the restore = %q, want no_audio|pending", got)
	}
	if _, ok, err := store.ClaimRefinementResume("s"); err != nil || !ok {
		t.Errorf("the next start's automatic retry of it: %v %v", ok, err)
	}
}

// TestAFailedRestoreKeepsNoAudioAndItsReason fails if an attempt whose
// restore failed loses no_audio or its reason (spec R3): the warning is the
// row's, and must outlive a restart.
func TestAFailedRestoreKeepsNoAudioAndItsReason(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	removedRecordingForTest(t, store, "s")
	completedSummaryForTest(t, store, "s", "title", "summary")
	claim, err := store.StartRefinement("s", OwesRefinement)
	if err != nil {
		t.Fatal(err)
	}
	if _, summarize, err := store.FailRefinement(claim, "restore recording for refinement: Drive temporarily unavailable"); err != nil || summarize {
		t.Fatalf("FailRefinement: summarize %v, %v (a completed summary stays)", summarize, err)
	}
	if got := rowForTest(t, store, "s", "refinement_status || '|' || refinement_resume || '|' || refinement_error"); got != "no_audio||restore recording for refinement: Drive temporarily unavailable" {
		t.Errorf("after the failed restore = %q", got)
	}
	if err := store.RecoverStaleRefinements(); err != nil { // a restart
		t.Fatal(err)
	}
	warnings, err := store.RefinementWarnings()
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || warnings[0].Session.ID != "s" || !strings.Contains(warnings[0].Session.RefinementError, "Drive temporarily unavailable") {
		t.Errorf("warnings after a restart = %+v, want the failed restore's", warnings)
	}
}

// TestAFailedTranscriptionStartsTheSummaryOfTheLiveText fails if an attempt
// that claimed the transcription and failed does not start the summary in
// its commit (the live text's summary is the session's now), or one that
// failed before its claim replaces a completed summary.
func TestAFailedTranscriptionStartsTheSummaryOfTheLiveText(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	endedSessionForTest(t, store, "s", "s.mp3")
	completedSummaryForTest(t, store, "s", "title", "summary")
	claim := claimedRefinementForTest(t, store, "s")
	summary, summarize, err := store.FailRefinement(claim, "batch transcription failed")
	if err != nil || !summarize || !summary.Held() {
		t.Fatalf("FailRefinement after a claim: summarize %v held %v, %v", summarize, summary.Held(), err)
	}
	if got := rowForTest(t, store, "s", "refinement_status || '|' || summary_status"); got != "failed|running" {
		t.Errorf("after the failed commit = %q, want failed|running", got)
	}
	if _, _, err := store.FailRefinement(claim, "again"); !errors.Is(err, ErrSuperseded) && err != nil {
		t.Errorf("a second commit: %v", err)
	}
}

// TestRefinementWarningsListExactlyTheRowsThatWarn fails if the warning
// query lists a row that holds or owes an attempt, a merged, discarded or
// test session, or a no_audio row with no reason, or leaves out a failed
// row, a no_audio row with a reason, or an exhausted retry (plan 2.7).
func TestRefinementWarningsListExactlyTheRowsThatWarn(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	for _, row := range []struct {
		id, set string
		warns   bool
	}{
		{"failed", `refinement_status = 'failed'`, true},
		{"failed-reason", `refinement_status = 'failed', refinement_error = 'why'`, true},
		{"no-audio-reason", `refinement_status = 'no_audio', refinement_error = 'restore failed'`, true},
		{"no-audio-exhausted", `refinement_status = 'no_audio', refinement_resume = 'exhausted'`, true},
		{"failed-exhausted", `refinement_status = 'failed', refinement_resume = 'exhausted'`, true},
		{"no-audio", `refinement_status = 'no_audio'`, false},
		{"completed", `refinement_status = 'completed', refinement_error = ''`, false},
		{"owed", `refinement_status = 'failed', refinement_resume = 'pending'`, false},
		{"held", `refinement_status = 'failed', refinement_resume = 'seal_wait'`, false},
		{"restoring", `refinement_status = 'no_audio', refinement_error = 'x', refinement_resume = 'restoring'`, false},
		{"attempted", `refinement_status = 'failed', refinement_resume = 'attempted'`, false},
		{"merged", `refinement_status = 'failed', status = 'merged'`, false},
		{"discarded", `refinement_status = 'failed', status = 'discarded'`, false},
		{"test", `refinement_status = 'failed', test_session = 1`, false},
	} {
		endedSessionForTest(t, store, row.id, row.id+".mp3")
		setRowForTest(t, store, row.id, row.set)
	}
	warnings, err := store.RefinementWarnings()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, w := range warnings {
		got = append(got, w.Session.ID)
	}
	slices.Sort(got)
	want := []string{"failed", "failed-exhausted", "failed-reason", "no-audio-exhausted", "no-audio-reason"}
	if !slices.Equal(got, want) {
		t.Errorf("warned sessions = %v, want %v", got, want)
	}
}

// TestGCTakesNoRecordingFromAHeldSession fails if GC removes the recording
// of a session an attempt holds (spec R8).
func TestGCTakesNoRecordingFromAHeldSession(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	endedSessionForTest(t, store, "s", "s.mp3")
	setRowForTest(t, store, "s", `sync_state = 'SYNCED', sync_status = 'synced', gdrive_folder_id = 'folder'`)
	claim, err := store.StartRefinement("s", OwesRefinement)
	if err != nil {
		t.Fatal(err)
	}
	if _, removed, err := store.MarkAudioRemoved("s", "s.mp3", "", false, fixtureStarted); err != nil || removed {
		t.Fatalf("GC took the recording of a held session: removed %v, %v", removed, err)
	}
	if _, _, err := store.FailRefinement(claim, "x"); err != nil {
		t.Fatal(err)
	}
	if _, removed, err := store.MarkAudioRemoved("s", "s.mp3", "", false, fixtureStarted); err != nil || !removed {
		t.Errorf("control: GC did not take the recording once the attempt ended: removed %v, %v", removed, err)
	}
}

// TestAnExhaustedRetryCutOffInItsRestoreWarnsWithItsReason fails if an
// automatic retry cut off while it restored a no_audio session's recording
// leaves no reason and no warning (review finding D-1).
func TestAnExhaustedRetryCutOffInItsRestoreWarnsWithItsReason(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	removedRecordingForTest(t, store, "s")
	setRowForTest(t, store, "s", `refinement_resume = 'pending', refinement_resume_generation = deletion_generation`)
	if _, ok, err := store.ClaimRefinementResume("s"); err != nil || !ok {
		t.Fatalf("claim the automatic retry: %v %v", ok, err)
	}
	if err := store.RecoverStaleRefinements(); err != nil { // a stop in its restore
		t.Fatal(err)
	}
	if got := rowForTest(t, store, "s", "refinement_status || '|' || refinement_resume || '|' || refinement_error"); got != "no_audio|exhausted|its automatic retry was cut off" {
		t.Errorf("after the stop = %q", got)
	}
	warnings, err := store.RefinementWarnings()
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || !warnings[0].Exhausted() || warnings[0].Session.RefinementError == "" {
		t.Errorf("warnings = %+v, want the exhausted retry's, with its reason", warnings)
	}
}

// TestARestoreOnAUnitThatRefinesNothingTakesNoAttempt fails if the Retry's
// restore on a unit that refines nothing writes a mark, takes an attempt or
// makes the refinement pending (round 8 item 5).
func TestARestoreOnAUnitThatRefinesNothingTakesNoAttempt(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	removedRecordingForTest(t, store, "no-audio")
	endedSessionForTest(t, store, "failed", "f.mp3")
	setRowForTest(t, store, "failed", `audio_path = '', audio_removed_at = 'x', refinement_status = 'failed'`)
	for id, want := range map[string]string{"no-audio": "failed||0|0", "failed": "failed||0|0"} {
		if ok, err := store.RestoreAudioUnrefined(id, "", id+".restored.mp3"); err != nil || !ok {
			t.Fatalf("restore %s: %v %v", id, ok, err)
		}
		if got := rowForTest(t, store, id, "refinement_status || '|' || refinement_resume || '|' || refinement_attempt || '|' || summary_attempt"); got != want {
			t.Errorf("%s after the restore = %q, want %q", id, got, want)
		}
	}
}

// TestTheSessionsTableGainsTheOwnerColumns fails if a database an earlier
// build made lacks refinement_attempt or refinement_error after it is
// opened, or an old row does not read 0 and "".
func TestTheSessionsTableGainsTheOwnerColumns(t *testing.T) {
	runParallel(t)
	path, old := oldDatabase(t)
	oldExec(t, old, `INSERT INTO sessions(id, started_at, status, refinement_status) VALUES('old', '2026-11-30T10:00:00Z', 'ended', 'failed')`)
	_ = old.Close()
	store, err := openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if got := rowForTest(t, store, "old", "refinement_attempt || '|' || refinement_error || '|' || summary_attempt"); got != "0||0" {
		t.Errorf("old row's owner columns = %q, want 0||0", got)
	}
	warnings, err := store.RefinementWarnings()
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || warnings[0].Session.ID != "old" || warnings[0].Session.RefinementError != "" {
		t.Errorf("an old failed row's warning = %+v, want one with no stored reason", warnings)
	}
	if _, err := os.Stat(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
}

// TestAStartMovesNoDeliveryState fails if a summary start moves the summary
// version or queues Envoy again (review finding P-1): a run that stores no new
// text would send Envoy a summary it already has.
func TestAStartMovesNoDeliveryState(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	for _, id := range []string{"no-summarizer", "empty-backfill", "new-text"} {
		endedSessionForTest(t, store, id, "")
		completedSummaryForTest(t, store, id, "title", "summary Envoy has")
		if err := setEnvoyPublishStatus(store, id, EnvoyPublishPublished); err != nil {
			t.Fatal(err)
		}
	}
	delivery := func(id string) string {
		return rowForTest(t, store, id, "summary_version || '|' || envoy_publish_status || '|' || summary")
	}

	// A commit with no summarizer completes the summary with no text.
	before := delivery("no-summarizer")
	claim, err := store.StartSummary("no-summarizer", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateSummary(claim, readForTest(t, store, "no-summarizer"), SummaryFields{}); err != nil {
		t.Fatal(err)
	}
	if after := delivery("no-summarizer"); after != before {
		t.Errorf("an empty completion moved the delivery state: %q -> %q", before, after)
	}

	// A backfill of an empty transcript on a failed row that keeps an old summary.
	failed, err := store.StartSummary("empty-backfill", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.FailSummary(failed, "provider down"); err != nil {
		t.Fatal(err)
	}
	before = delivery("empty-backfill")
	backfill, err := store.StartBackfillSummary("empty-backfill")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateSummary(backfill, readForTest(t, store, "empty-backfill"), SummaryFields{}); err != nil {
		t.Fatal(err)
	}
	if after := delivery("empty-backfill"); after != before {
		t.Errorf("an empty backfill moved the delivery state: %q -> %q", before, after)
	}

	// A summary that stores new text is queued for Envoy at a higher version.
	before = rowForTest(t, store, "new-text", "summary_version")
	text, err := store.StartSummary("new-text", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateSummary(text, readForTest(t, store, "new-text"), SummaryFields{Summary: "new text"}); err != nil {
		t.Fatal(err)
	}
	if after := rowForTest(t, store, "new-text", "summary_version || '|' || envoy_publish_status"); after == before+"|published" || !strings.HasSuffix(after, "|pending") || after == before+"|pending" {
		t.Errorf("new text's delivery state = %q (version before %s), want pending at a higher version", after, before)
	}
}

// TestASummaryRunningAtATitleEditKeepsTheEdit fails if a summary that was
// already running when a person edited the title replaces the edit
// (decision D7), or one started after the edit does not set its title.
func TestASummaryRunningAtATitleEditKeepsTheEdit(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	endedSessionForTest(t, store, "s", "")
	running, err := store.StartSummary("s", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateTitle("s", "the person's title"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateSummary(running, readForTest(t, store, "s"), SummaryFields{Title: "model title", Summary: "text"}); err != nil {
		t.Fatal(err)
	}
	if got := rowForTest(t, store, "s", "title || '|' || summary"); got != "the person's title|text" {
		t.Errorf("after the running summary = %q, want the person's title and the summary's text", got)
	}
	later, err := store.StartSummary("s", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateSummary(later, readForTest(t, store, "s"), SummaryFields{Title: "later title", Summary: "later"}); err != nil {
		t.Fatal(err)
	}
	if got := rowForTest(t, store, "s", "title"); got != "later title" {
		t.Errorf("a summary started after the edit left the title %q", got)
	}
}

// TestTheStructuredRepairComparesTheTextItRead fails if the repair of a raw
// structured summary replaces a summary stored since it read, writes a
// status, or does not queue Envoy at a higher version (review finding P-4).
func TestTheStructuredRepairComparesTheTextItRead(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	endedSessionForTest(t, store, "s", "")
	completedSummaryForTest(t, store, "s", "title", `{"summary":"raw"}`)
	if err := setEnvoyPublishStatus(store, "s", EnvoyPublishPublished); err != nil {
		t.Fatal(err)
	}
	session, err := store.GetSession("s")
	if err != nil {
		t.Fatal(err)
	}
	generation, err := store.DeletionGeneration("s")
	if err != nil {
		t.Fatal(err)
	}
	completedSummaryForTest(t, store, "s", "title", "a newer summary")
	if ok, err := store.RepairStructuredSummary("s", session.Summary, session.Title, generation, "repaired", "raw", "{}"); err != nil || ok {
		t.Fatalf("the repair replaced a newer summary: %v %v", ok, err)
	}
	if got := rowForTest(t, store, "s", "summary"); got != "a newer summary" {
		t.Fatalf("summary = %q", got)
	}
	completedSummaryForTest(t, store, "s", "title", `{"summary":"raw"}`)
	if err := setEnvoyPublishStatus(store, "s", EnvoyPublishPublished); err != nil {
		t.Fatal(err)
	}
	session, _ = store.GetSession("s")
	before := session.SummaryVersion
	if ok, err := store.RepairStructuredSummary("s", session.Summary, session.Title, generation, "repaired", "raw", "{}"); err != nil || !ok {
		t.Fatalf("repair: %v %v", ok, err)
	}
	after, _ := store.GetSession("s")
	if after.Summary != "raw" || after.Title != "repaired" || after.SummaryStatus != SummaryCompleted || after.SummaryVersion != before+1 || after.EnvoyPublishStatus != EnvoyPublishPending {
		t.Errorf("after the repair: %+v (version before %d)", after, before)
	}
}

// TestFillEmptyTitleFillsOnlyAnEmptyTitleOfTheTextItRead fails if the
// start's title backfill replaces a title, or writes one made from text a
// deletion removed since.
func TestFillEmptyTitleFillsOnlyAnEmptyTitleOfTheTextItRead(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	endedSessionForTest(t, store, "s", "")
	generation, err := store.DeletionGeneration("s")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := store.FillEmptyTitle("s", "stale", generation+1); err != nil || ok {
		t.Errorf("a title of other text was written: %v %v", ok, err)
	}
	if ok, err := store.FillEmptyTitle("s", "filled", generation); err != nil || !ok {
		t.Fatalf("fill: %v %v", ok, err)
	}
	if ok, err := store.FillEmptyTitle("s", "again", generation); err != nil || ok {
		t.Errorf("a title replaced one the session has: %v %v", ok, err)
	}
	if got := rowForTest(t, store, "s", "title"); got != "filled" {
		t.Errorf("title = %q", got)
	}
}

// TestDropRefinementResumeWarnsOfARetryThatCannotRun fails if a session
// owed an automatic retry that cannot run stays owed and silent
// (review finding P-6).
func TestDropRefinementResumeWarnsOfARetryThatCannotRun(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	removedRecordingForTest(t, store, "s")
	setRowForTest(t, store, "s", `refinement_resume = 'pending', refinement_resume_generation = deletion_generation`)
	if err := store.DropRefinementResume("s", "no recording is available on this unit or Drive"); err != nil {
		t.Fatal(err)
	}
	warnings, err := store.RefinementWarnings()
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || warnings[0].Session.RefinementError != "no recording is available on this unit or Drive" {
		t.Errorf("warnings = %+v", warnings)
	}
}

// TestEndSessionEndsOnlyAnActiveSession fails if an end changes a session
// that is no longer active: a second end of an ended row would replace the
// mark of an attempt that holds it.
func TestEndSessionEndsOnlyAnActiveSession(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	endedSessionForTest(t, store, "s", "s.mp3")
	if _, err := store.StartRefinement("s", OwesRefinement); err != nil {
		t.Fatal(err)
	}
	before := outcomeForTest(t, store, "s")
	if err := store.EndSession("s", fixtureStarted.Add(2), "other.mp3", "", OwesRefinement); err == nil {
		t.Error("a second end of an ended session succeeded")
	}
	if after := outcomeForTest(t, store, "s"); after != before {
		t.Errorf("a second end changed the row: %q -> %q", before, after)
	}
}

// TestAKeptRecordingThatOwesARefinementStartsIt fails if the write that
// records a kept recording owed a refinement does not take the attempt in
// its own statement, or one owed none takes one.
func TestAKeptRecordingThatOwesARefinementStartsIt(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	endedSessionForTest(t, store, "owed", "")
	endedSessionForTest(t, store, "unowed", "")
	claim, ok, err := store.RecordKeptRecording("owed", "owed.mp3", nil, OwesRefinement)
	if err != nil || !ok || claim == nil {
		t.Fatalf("kept owed: claim %v ok %v, %v", claim, ok, err)
	}
	if got := rowForTest(t, store, "owed", "refinement_status || '|' || refinement_resume"); got != "pending|seal_wait" {
		t.Errorf("owed kept recording = %q", got)
	}
	if _, claimed, err := store.ClaimRefinement(*claim, "owed.mp3"); err != nil || !claimed {
		t.Errorf("the kept recording's claim does not claim: %v %v", claimed, err)
	}
	claim, ok, err = store.RecordKeptRecording("unowed", "unowed.mp3", nil)
	if err != nil || !ok || claim != nil {
		t.Fatalf("kept unowed: claim %v ok %v, %v", claim, ok, err)
	}
	if got := rowForTest(t, store, "unowed", "refinement_status || '|' || refinement_resume || '|' || refinement_attempt"); got != "pending||0" {
		t.Errorf("unowed kept recording = %q", got)
	}
}

// TestAnAttemptRunningAtAnUntimedDeletionWritesNothing fails if an attempt
// that claimed the refinement, or a summary started, before "Delete text" of
// an untimed segment can still write its outcome after it. That deletion runs
// while a refinement runs: it fails the refinement with its own reason, makes
// the summary pending and moves the transcript generation. The attempt's
// failure, its transcript, and the older summary's write and failure must
// each change nothing; the failure in particular names no status the
// deletion changed, so the generation is its only fence.
func TestAnAttemptRunningAtAnUntimedDeletionWritesNothing(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession("a", started); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendSegment("a", transcribeSegment("untimed running text", 0, started)); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("a", started.Add(time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession("b", started.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("b", started.Add(61*time.Minute), "/audio/b.mp3", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.MergeSessions("merged", []string{"a", "b"}, started, started.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	attempt, err := store.StartRefinement("merged", OwesRefinement)
	if err != nil {
		t.Fatal(err)
	}
	summaryClaim, err := store.StartSummary("merged", nil)
	if err != nil {
		t.Fatal(err)
	}
	read := readForTest(t, store, "merged")
	running, claimed, err := store.ClaimRefinement(attempt, "/audio/b.mp3")
	if err != nil || !claimed {
		t.Fatalf("control: the claim: claimed=%t, %v", claimed, err)
	}
	segments, err := store.GetSegments("merged")
	if err != nil {
		t.Fatal(err)
	}
	if len(segments) != 1 || !segments[0].Untimed {
		t.Fatalf("control: merged segments = %#v, want one untimed", segments)
	}
	if err := store.DeleteRefinedSegmentText("merged", segments[0].ID, 0); err != nil {
		t.Fatal(err)
	}
	before := outcomeForTest(t, store, "merged")
	if got := rowForTest(t, store, "merged", `refinement_status || '|' || refinement_error`); got != "failed|a segment deletion changed the text while it was refined" {
		t.Fatalf("control: after the deletion the refinement is %q", got)
	}
	if _, _, err := store.FailRefinement(running, "the attempt's own failure"); !errors.Is(err, ErrSuperseded) {
		t.Errorf("the attempt's failure after the deletion = %v, want ErrSuperseded", err)
	}
	words := []RefinedWord{{RecordingPath: "/audio/b.mp3", RecordingSHA256: "b", Ordinal: 0, Text: "batch words", Start: 0, End: 1}}
	if _, _, err := store.PublishRefinement(running, RefinedTranscript(words), "test", words, BuildRefinedSegments(words)); !errors.Is(err, ErrSuperseded) {
		t.Errorf("the attempt's transcript after the deletion = %v, want ErrSuperseded", err)
	}
	if err := store.UpdateSummary(summaryClaim, read, SummaryFields{Title: "older", Summary: "untimed running text", SpeakerNames: "{}"}); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("the older summary after the deletion = %v, want sql.ErrNoRows", err)
	}
	if _, err := store.FailSummary(summaryClaim, "older failed"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("the older summary's failure after the deletion = %v, want sql.ErrNoRows", err)
	}
	if after := outcomeForTest(t, store, "merged"); after != before {
		t.Errorf("a write from before the deletion changed the outcome: %q -> %q", before, after)
	}
}

// TestARefinementStartsSummaryNumberOnlyReleases fails if the summary number a
// refinement start takes can do more than put back a summary that was running
// before it (ReleaseRefinementSummary): on a row whose summary is pending, the
// release changes nothing; on a row with an older running summary, it makes
// the summary pending, and the older summary's write and release are refused.
func TestARefinementStartsSummaryNumberOnlyReleases(t *testing.T) {
	runParallel(t)
	t.Run("pending summary", func(t *testing.T) {
		store := newTestSQLiteStore(t)
		endedSessionForTest(t, store, "s", "s.mp3")
		claim, err := store.StartRefinement("s", OwesRefinement)
		if err != nil {
			t.Fatal(err)
		}
		before := outcomeForTest(t, store, "s")
		if released, err := store.ReleaseRefinementSummary(claim); err != nil || released {
			t.Errorf("the release on a pending summary: released %v, %v", released, err)
		}
		if after := outcomeForTest(t, store, "s"); after != before {
			t.Errorf("the release changed a pending summary's row: %q -> %q", before, after)
		}
	})
	t.Run("older running summary", func(t *testing.T) {
		store := newTestSQLiteStore(t)
		endedSessionForTest(t, store, "s", "s.mp3")
		older, err := store.StartSummary("s", nil)
		if err != nil {
			t.Fatal(err)
		}
		claim, err := store.StartRefinement("s", OwesRefinement)
		if err != nil {
			t.Fatal(err)
		}
		if released, err := store.ReleaseRefinementSummary(claim); err != nil || !released {
			t.Fatalf("the release of the summary the start took: released %v, %v", released, err)
		}
		if got := rowForTest(t, store, "s", "summary_status"); got != SummaryPending {
			t.Errorf("after the release the summary is %q, want pending", got)
		}
		before := outcomeForTest(t, store, "s")
		if err := store.UpdateSummary(older, readForTest(t, store, "s"), SummaryFields{Title: "older", Summary: "older text"}); !errors.Is(err, ErrSuperseded) {
			t.Errorf("the older summary's write = %v, want ErrSuperseded", err)
		}
		if released, err := store.ReleaseSummary(older); err != nil || released {
			t.Errorf("the older summary's release: released %v, %v", released, err)
		}
		if after := outcomeForTest(t, store, "s"); after != before {
			t.Errorf("the older summary changed the outcome: %q -> %q", before, after)
		}
	})
}

// TestARefinementCommitsOnce fails if a second commit under one claim
// (FailRefinement after a PublishRefinement or after a first FailRefinement)
// changes the row: it would write a failure reason on a refined row, or start
// a second summary over the one the first commit started (R4's shape). The
// commit also ends the automatic retry's mark, so a stop after it leaves no
// "cut off" reason over the real one. The controls: the first failure under a
// held claim, before and after the claim, is written.
func TestARefinementCommitsOnce(t *testing.T) {
	runParallel(t)
	words := []RefinedWord{{RecordingPath: "s.mp3", RecordingSHA256: "x", Text: "refined", End: 1}}
	for name, first := range map[string]func(*testing.T, *SQLiteStore, RefinementClaim){
		"after a publish": func(t *testing.T, store *SQLiteStore, claim RefinementClaim) {
			if _, _, err := store.PublishRefinement(claim, "refined", "m", words, BuildRefinedSegments(words)); err != nil {
				t.Fatalf("control: the publish: %v", err)
			}
		},
		"after a failure": func(t *testing.T, store *SQLiteStore, claim RefinementClaim) {
			if _, started, err := store.FailRefinement(claim, "the first failure"); err != nil || !started {
				t.Fatalf("control: the first failure: summary started %v, %v", started, err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := newTestSQLiteStore(t)
			endedSessionForTest(t, store, "s", "s.mp3")
			claim := claimedRefinementForTest(t, store, "s")
			first(t, store, claim)
			before := outcomeForTest(t, store, "s")
			if _, _, err := store.FailRefinement(claim, "a second commit"); !errors.Is(err, ErrSuperseded) {
				t.Errorf("a second commit under one claim = %v, want ErrSuperseded", err)
			}
			if after := outcomeForTest(t, store, "s"); after != before {
				t.Errorf("a second commit changed the row: %q -> %q", before, after)
			}
		})
	}
	t.Run("control: a failure before the claim", func(t *testing.T) {
		store := newTestSQLiteStore(t)
		endedSessionForTest(t, store, "s", "s.mp3")
		claim, err := store.StartRefinement("s", OwesRefinement)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.FailRefinement(claim, "the restore failed"); err != nil {
			t.Fatalf("the failure of a held, unclaimed attempt: %v", err)
		}
		if got := rowForTest(t, store, "s", "refinement_status || '|' || refinement_resume || '|' || refinement_error"); got != "failed||the restore failed" {
			t.Errorf("after the failure: %q", got)
		}
	})
	for name, commit := range map[string]struct {
		run  func(*testing.T, *SQLiteStore, RefinementClaim)
		want string
	}{
		"publish": {func(t *testing.T, store *SQLiteStore, claim RefinementClaim) {
			if _, _, err := store.PublishRefinement(claim, "refined", "m", words, BuildRefinedSegments(words)); err != nil {
				t.Fatal(err)
			}
		}, "completed||"},
		"failure": {func(t *testing.T, store *SQLiteStore, claim RefinementClaim) {
			if _, _, err := store.FailRefinement(claim, "the retry's real failure"); err != nil {
				t.Fatal(err)
			}
		}, "failed||the retry's real failure"},
	} {
		t.Run("the automatic retry's "+name+" ends its mark", func(t *testing.T) {
			store := newTestSQLiteStore(t)
			endedSessionForTest(t, store, "s", "s.mp3")
			setRowForTest(t, store, "s", "refinement_status = 'failed', refinement_resume = 'pending', refinement_resume_generation = deletion_generation")
			claim, ok, err := store.ClaimRefinementResume("s")
			if err != nil || !ok {
				t.Fatalf("control: the automatic retry's start: %v, %v", ok, err)
			}
			running, claimed, err := store.ClaimRefinement(claim, "s.mp3")
			if err != nil || !claimed {
				t.Fatalf("control: the retry's claim: %v, %v", claimed, err)
			}
			commit.run(t, store, running)
			const outcome = "refinement_status || '|' || refinement_resume || '|' || refinement_error"
			if got := rowForTest(t, store, "s", outcome); got != commit.want {
				t.Errorf("after the retry's %s: %q, want %q, the mark ended", name, got, commit.want)
			}
			if err := store.RecoverStaleRefinements(); err != nil {
				t.Fatal(err)
			}
			if got := rowForTest(t, store, "s", outcome); got != commit.want {
				t.Errorf("after a stop that followed the retry's %s: %q, want %q: no \"cut off\" over its own outcome", name, got, commit.want)
			}
		})
	}
}

// TestAClaimACutRefusesLeavesNothingHeld fails if an attempt that still
// holds its session's refinement, whose claim a deletion's pending cut
// refuses (ErrSplicePending), keeps its own mark (seal_wait, or restoring):
// nothing would run or clear it, so GC would keep the recording, the
// backfill would skip the session, and once the cut is done the next start
// would fail the completed refinement and owe it a retry. A mark that is
// not the refused attempt's own stays: the automatic retry's (attempted),
// which its end clears, and a newer start's. Control: with no cut pending,
// the claim takes the refinement.
func TestAClaimACutRefusesLeavesNothingHeld(t *testing.T) {
	runParallel(t)
	const row = `refinement_status || '|' || refinement_resume`
	for _, c := range []struct {
		name         string
		mark         string // the row's mark before the claim; "" keeps the start's, seal_wait
		newer, noCut bool
		wantErr      error
		want, atNext string // the row after the claim, and after the cut and the next start's recovery ("": not read)
	}{
		{name: "the attempt's own mark, seal_wait", wantErr: ErrSplicePending, want: "completed|", atNext: "completed|"},
		{name: "the attempt's own mark, restoring", mark: "restoring", wantErr: ErrSplicePending, want: "completed|", atNext: "completed|"},
		{name: "the automatic retry's own mark stays for its end", mark: "attempted", wantErr: ErrSplicePending, want: "completed|attempted"},
		{name: "a newer start's mark stays", newer: true, wantErr: ErrSuperseded, want: "completed|seal_wait"},
		{name: "control: no cut pending", noCut: true, want: "running|"},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := newTestSQLiteStore(t)
			const id = "cut"
			_, _ = segmentTestSession(t, store, id)
			revision, segments := publishRefinedSegmentTestSession(t, store, id, "recording.mp3", "before")
			claim, err := store.StartRefinement(id, OwesRefinement)
			if err != nil {
				t.Fatalf("UNKNOWN: the attempt's start: %v", err)
			}
			if c.newer {
				if _, err := store.StartRefinement(id, OwesRefinement); err != nil {
					t.Fatalf("UNKNOWN: the newer start: %v", err)
				}
			}
			span := DeletedSpan{SessionID: id, AudioPath: "recording.mp3", Start: 2, End: 4, SHA256Before: "before", SHA256After: "after"}
			if !c.noCut {
				if err := store.DeleteRefinedSegmentAudio(id, segments[1].ID, revision, &span); err != nil {
					t.Fatalf("UNKNOWN: the deletion: %v", err)
				}
				if pending, err := store.HasPendingSplice(id); err != nil || !pending {
					t.Fatalf("UNKNOWN: after the deletion the cut is pending %t (%v); the case needs it pending", pending, err)
				}
			}
			if c.mark != "" {
				setRowForTest(t, store, id, `refinement_resume = ?`, c.mark)
			}
			_, claimed, err := store.ClaimRefinement(claim, "recording.mp3")
			got := rowForTest(t, store, id, row)
			if !errors.Is(err, c.wantErr) || claimed != (c.wantErr == nil) || got != c.want {
				t.Errorf("FAULT: the claim = %v (claimed %t), the row %q; want %v, the row %q", err, claimed, got, c.wantErr, c.want)
			}
			if c.atNext == "" {
				return
			}
			if err := store.MarkSpliceComplete(&span); err != nil {
				t.Fatalf("UNKNOWN: the cut's end: %v", err)
			}
			if err := store.RecoverStaleRefinements(); err != nil {
				t.Fatal(err)
			}
			if got := rowForTest(t, store, id, row); got != c.atNext {
				t.Errorf("FAULT: at the next start the row is %q; want %q, the completed refinement owing nothing", got, c.atNext)
			}
		})
	}
}
