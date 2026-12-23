package storage

import (
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// owedSummaries returns the ids of the sessions that owe a summary.
func owedSummaries(t *testing.T, store *SQLiteStore) []string {
	t.Helper()
	owed, err := store.OwedSummaries()
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(owed))
	for _, o := range owed {
		ids = append(ids, o.ID)
	}
	return ids
}

// TestASessionOwesASummaryUntilOneOfItsTextIsStored fails if a session is
// not owed a summary (OwedSummaries, StartOwedSummary) while no summary
// stored answers for its current text: before its first summary, and after a
// refinement numbered its voices anew, also once a writer that read no
// revision (UpdateSummaryAtGeneration, as the repair of an old structured
// summary writes) stored a summary or kept its status. It also fails if one
// is owed while a summary of its current text is stored, while a summary or
// its refinement runs, once its summary failed at this text, or for a test
// session or a session restored from a backup; or if a write with no status
// does not keep the status the session has.
func TestASessionOwesASummaryUntilOneOfItsTextIsStored(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	owes := func(id string) bool { return slices.Contains(owedSummaries(t, store), id) }
	status := func() string { return storeSession(t, store, "s").SummaryStatus }
	read := func() SummaryRead {
		t.Helper()
		_, _, read, err := store.CanonicalizeForSummary("s")
		if err != nil {
			t.Fatal(err)
		}
		return read
	}
	refine := func(firstSpeaker int) {
		t.Helper()
		refineVoiceSession(t, store, "s", []RefinedWord{
			{RecordingPath: "s.mp3", RecordingSHA256: "hs", Ordinal: 0, Text: "Morning,", Speaker: firstSpeaker, Start: 0, End: 0.5},
			{RecordingPath: "s.mp3", RecordingSHA256: "hs", Ordinal: 1, Text: "all.", Speaker: firstSpeaker, Start: 0.5, End: 1},
			{RecordingPath: "s.mp3", RecordingSHA256: "hs", Ordinal: 2, Text: "Ship", Speaker: 1 - firstSpeaker, Start: 1, End: 1.5},
			{RecordingPath: "s.mp3", RecordingSHA256: "hs", Ordinal: 3, Text: "it.", Speaker: 1 - firstSpeaker, Start: 1.5, End: 2},
		})
	}
	voiceSession(t, store, "s", meetingClock, meetingClock.Add(5*time.Minute), "s.mp3", []transcribe.Segment{
		{Speaker: 0, Text: "Morning, all.", StartTime: 0, EndTime: 1},
		{Speaker: 1, Text: "Ship it.", StartTime: 1, EndTime: 2},
	}, "{}")
	if !owes("s") {
		t.Error("an ended session no summary answered for yet is not owed one")
	}

	live := read()
	if err := store.UpdateSummaryAtRead("s", "Standup", "We agreed to ship.", SummaryCompleted, "default", `{"0":{"name":"Wen","confidence":"mentioned"}}`, "a-model", live); err != nil {
		t.Fatal(err)
	}
	if owes("s") {
		t.Error("a session whose summary of its current text is stored is owed one")
	}
	if _, err := store.StartOwedSummary("s"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("StartOwedSummary of a session owed none: %v, want sql.ErrNoRows", err)
	}

	refine(1)
	if !owes("s") || status() != SummaryPending {
		t.Errorf("after a refinement: owed %v, summary %s; want owed, pending", owes("s"), status())
	}
	if err := store.UpdateSummaryAtGeneration("s", "Standup", "We agreed to ship.", "", "default", "{}", "a-model", live.Generation); err != nil {
		t.Fatal(err)
	}
	if !owes("s") || status() != SummaryPending {
		t.Errorf("after a write with no revision and no status: owed %v, summary %s; want owed, pending kept", owes("s"), status())
	}
	if err := store.UpdateSummaryAtGeneration("s", "Standup", "We agreed to ship.", SummaryCompleted, "default", "{}", "a-model", live.Generation); err != nil {
		t.Fatal(err)
	}
	if !owes("s") || status() != SummaryCompleted {
		t.Errorf("after a completed summary with no revision: owed %v, summary %s; want owed, completed", owes("s"), status())
	}

	attempt, err := store.StartOwedSummary("s")
	if err != nil {
		t.Fatalf("StartOwedSummary of an owed summary: %v", err)
	}
	if owes("s") {
		t.Error("a session whose summary runs is owed one")
	}
	if _, err := store.StartOwedSummary("s"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("StartOwedSummary while one runs: %v, want sql.ErrNoRows", err)
	}
	failed := read()
	if _, err := store.FailSummaryAtClaim("s", "summarization failed: model unavailable", SummaryClaim{Generation: failed.Generation, Revision: failed.Revision, Attempt: attempt}); err != nil {
		t.Fatal(err)
	}
	if owes("s") {
		t.Error("a session whose summary failed at its current text is owed one")
	}

	refine(0)
	if !owes("s") || status() != SummaryPending {
		t.Errorf("after a refinement of a failed summary: owed %v, summary %s; want owed, pending", owes("s"), status())
	}
	generation, claimed, err := store.ClaimRefinement("s", "s.mp3")
	if err != nil || !claimed {
		t.Fatalf("claim the refinement: %v, %v", claimed, err)
	}
	if owes("s") {
		t.Error("a session whose refinement runs is owed a summary of the text the refinement replaces")
	}
	words := []RefinedWord{{RecordingPath: "s.mp3", RecordingSHA256: "hs", Ordinal: 0, Text: "Morning, all.", Speaker: 0, Start: 0, End: 1}}
	if _, err := store.PublishRefinementAtGeneration("s", RefinedTranscript(words), "nova-3", words, BuildRefinedSegments(words), generation); err != nil {
		t.Fatal(err)
	}
	if !owes("s") {
		t.Error("a session whose refinement landed is not owed a summary")
	}
	attempt, err = store.StartOwedSummary("s")
	if err != nil {
		t.Fatalf("StartOwedSummary after the refinement: %v", err)
	}
	fresh := read()
	if err := store.UpdateSummaryAtClaim("s", "Standup", "Morning.", SummaryCompleted, "default", "{}", "a-model", SummaryClaim{Generation: fresh.Generation, Revision: fresh.Revision, Attempt: attempt}); err != nil {
		t.Fatal(err)
	}
	if owes("s") {
		t.Error("a session whose summary of the refined text is stored is owed one")
	}

	if err := store.CreateTestSession("test", meetingClock); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("test", meetingClock.Add(time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	ended := meetingClock.Add(time.Hour)
	if err := store.ImportSession(&Session{ID: "restored", Title: "Standup", StartedAt: meetingClock, EndedAt: &ended, Status: SessionEnded,
		Summary: "The summary.", SummaryStatus: SummaryCompleted}, []transcribe.Segment{{Text: "Said.", EndTime: 1, Timestamp: meetingClock}}, nil); err != nil {
		t.Fatal(err)
	}
	if got := owedSummaries(t, store); len(got) != 0 {
		t.Errorf("owed summaries = %v, want none: not a test session's, not a restored one's", got)
	}
}

// TestADatabaseFromBeforeSummaryRevisionsOwesNoSummary fails if a database
// whose sessions and summary_batches have no revision column does not gain
// both at open with no session owed a summary (each summary answers for the
// text its session has then); or if a batch's claim recorded before
// (NoRevision) stores its result or its failure once a refinement since made
// the session owe a summary, or does not store its result while none is owed.
func TestADatabaseFromBeforeSummaryRevisionsOwesNoSummary(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "revisions.db")
	store, err := openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"summarized", "unsummarized", "kept", "refined"} {
		claimTestSession(t, store, id)
	}
	_, _, read, err := store.CanonicalizeForSummary("summarized")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateSummaryAtRead("summarized", "Bridge", "The bridge.", SummaryCompleted, "default", "{}", "model-a", read); err != nil {
		t.Fatal(err)
	}
	attempts := map[string]int{}
	for _, id := range []string{"kept", "refined"} {
		if attempts[id], err = store.StartBatchSummary(id); err != nil {
			t.Fatal(err)
		}
	}
	for _, stmt := range []string{
		`ALTER TABLE sessions DROP COLUMN summary_revision`,
		`ALTER TABLE summary_batches DROP COLUMN revision`,
		`DELETE FROM migrations WHERE name = 'summary-revision-of-existing-sessions'`,
	} {
		if _, err := store.DB().Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	for id, attempt := range attempts {
		if _, err := store.DB().Exec(`INSERT INTO summary_batches(batch_name, session_id, generation, attempt) VALUES('batches/old', ?, 0, ?)`, id, attempt); err != nil {
			t.Fatal(err)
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

	if owed := owedSummaries(t, store); len(owed) != 0 {
		t.Errorf("owed summaries after the upgrade = %v, want none", owed)
	}
	claims, err := store.SummaryBatchSessions("batches/old")
	if err != nil {
		t.Fatal(err)
	}
	for id := range attempts {
		if got := claims[id].Revision; got != NoRevision {
			t.Errorf("the revision of %s's claim recorded before revisions were kept = %d, want NoRevision", id, got)
		}
	}

	words := []RefinedWord{{RecordingPath: "refined.mp3", RecordingSHA256: "hr", Ordinal: 0, Text: "We talked about the bridge.", Speaker: 1, Start: 0, End: 2}}
	if _, err := store.PublishRefinementAtGeneration("refined", RefinedTranscript(words), "nova-3", words, BuildRefinedSegments(words), 0); err != nil {
		t.Fatal(err)
	}
	old := claims["refined"].SummaryClaim
	if err := store.UpdateSummaryAtClaim("refined", "Bridge", "The bridge.", SummaryCompleted, "default", "{}", "model-b", old); !errors.Is(err, ErrSummaryRevisionMoved) {
		t.Errorf("an old claim's result after a refinement since: %v, want ErrSummaryRevisionMoved", err)
	}
	if _, err := store.FailSummaryAtClaim("refined", "summarization failed: model unavailable", old); !errors.Is(err, ErrSummaryRevisionMoved) {
		t.Errorf("an old claim's failure after a refinement since: %v, want ErrSummaryRevisionMoved", err)
	}
	if got := storeSession(t, store, "refined"); got.SummaryStatus != SummaryRunning || got.Summary != "" {
		t.Errorf("after the old claim's result and failure, summary %s %q; want it running, empty", got.SummaryStatus, got.Summary)
	}
	if _, err := store.ReleaseSummary("refined", old.Attempt); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(owedSummaries(t, store), "refined") {
		t.Error("the refined session, its old claim released, is not owed a summary")
	}

	if err := store.UpdateSummaryAtClaim("kept", "Bridge", "The bridge.", SummaryCompleted, "default", "{}", "model-b", claims["kept"].SummaryClaim); err != nil {
		t.Errorf("an old claim's result with no summary owed: %v, want it stored", err)
	}
	if got := storeSession(t, store, "kept"); got.Summary != "The bridge." || slices.Contains(owedSummaries(t, store), "kept") {
		t.Errorf("after the old claim's result, summary %q, owed %v; want it stored, none owed", got.Summary, owedSummaries(t, store))
	}
}
