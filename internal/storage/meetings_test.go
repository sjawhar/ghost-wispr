package storage

import (
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"
)

var meetingClock = time.Date(2026, 11, 19, 23, 4, 0, 0, time.UTC)

func openTestMeeting(t *testing.T, store *SQLiteStore, at time.Time) Meeting {
	t.Helper()
	m, err := store.OpenMeeting(t.Context(), at, "")
	if err != nil {
		t.Fatalf("OpenMeeting: %v", err)
	}
	return m
}

func readMeeting(t *testing.T, store *SQLiteStore, id string) Meeting {
	t.Helper()
	m, err := store.Meeting(t.Context(), id)
	if err != nil {
		t.Fatalf("Meeting(%s): %v", id, err)
	}
	return m
}

// TestAddWakeSession fails if the session a wake was heard in does not join
// the meeting the wake opened when it stopped before the open ran, or if a
// test session, a session that was not recording at the wake, one in
// another meeting, or an unknown one joins; or if joining a meeting that has
// ended leaves the notes made without the session current.
func TestAddWakeSession(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	session := func(id string, from, to time.Duration) {
		t.Helper()
		if err := store.CreateSession(id, meetingClock.Add(from)); err != nil {
			t.Fatal(err)
		}
		if err := store.EndSession(id, meetingClock.Add(to), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	earlier := openTestMeeting(t, store, meetingClock.Add(-2*time.Hour))
	if err := store.CreateSession("elsewhere", meetingClock.Add(-90*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.CloseMeeting(ctx, earlier.ID, meetingClock.Add(-80*time.Minute), MeetingEndWrapup); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("elsewhere", meetingClock.Add(time.Second), "", ""); err != nil {
		t.Fatal(err)
	}
	session("stopped", -time.Minute, time.Second)
	session("stopped-too", -time.Minute, time.Second)
	session("before", -time.Hour, -30*time.Minute)
	session("after", time.Minute, 2*time.Minute)
	if err := store.CreateTestSession("test", meetingClock.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("test", meetingClock.Add(time.Second), "", ""); err != nil {
		t.Fatal(err)
	}
	m := openTestMeeting(t, store, meetingClock)
	if len(m.SessionIDs) != 0 {
		t.Fatalf("the open took %v; want none recording when it ran", m.SessionIDs)
	}
	for _, id := range []string{"stopped", "test", "before", "after", "elsewhere", "unknown"} {
		if err := store.AddWakeSession(ctx, m.ID, id, meetingClock); err != nil {
			t.Fatalf("AddWakeSession %s: %v", id, err)
		}
	}
	if got := readMeeting(t, store, m.ID).SessionIDs; !slices.Equal(got, []string{"stopped"}) {
		t.Fatalf("sessions after the wake's joins = %v, want [stopped]", got)
	}
	if got := readMeeting(t, store, earlier.ID).SessionIDs; !slices.Equal(got, []string{"elsewhere"}) {
		t.Fatalf("the earlier meeting's sessions = %v, want [elsewhere] kept", got)
	}

	if err := store.CloseMeeting(ctx, m.ID, meetingClock.Add(time.Hour), MeetingEndSilence); err != nil {
		t.Fatal(err)
	}
	generation, err := store.StartMeetingNotes(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreMeetingNotes(ctx, m.ID, generation, "", &Notes{BottomLine: []string{"x"}}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddWakeSession(ctx, m.ID, "stopped-too", meetingClock); err != nil {
		t.Fatal(err)
	}
	if got := readMeeting(t, store, m.ID); !slices.Equal(got.SessionIDs, []string{"stopped", "stopped-too"}) || got.Generation != generation+1 || got.NotesJSON != "" {
		t.Fatalf("the ended meeting after a late join = sessions %v, generation %d, notes %q; want both sessions, generation %d, the notes emptied",
			got.SessionIDs, got.Generation, got.NotesJSON, generation+1)
	}
}

// TestMeetingHoldsTheSessionsRecordedWhileItIsOpen fails if a meeting does
// not take the session recording at its first "Wispr" and each session that
// starts before it ends, or takes a test session, an earlier session, or one
// that starts after it ended.
func TestMeetingHoldsTheSessionsRecordedWhileItIsOpen(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	if err := store.CreateSession("before", meetingClock.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("before", meetingClock.Add(-50*time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession("recording", meetingClock.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateTestSession("test", meetingClock.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	m := openTestMeeting(t, store, meetingClock)
	if !m.StartAt.Equal(meetingClock) || m.EndAt != nil || m.EventID != "" {
		t.Fatalf("opened meeting = %+v, want open since %s with no event", m, meetingClock)
	}
	if want := []string{"recording"}; !slices.Equal(m.SessionIDs, want) {
		t.Fatalf("sessions at the wake = %v, want %v", m.SessionIDs, want)
	}
	if again := openTestMeeting(t, store, meetingClock.Add(time.Minute)); again.ID != m.ID {
		t.Fatalf("a second wake opened meeting %s, want the open meeting %s", again.ID, m.ID)
	}
	if err := store.EndSession("recording", meetingClock.Add(2*time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession("later", meetingClock.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.CloseMeeting(ctx, m.ID, meetingClock.Add(20*time.Minute), MeetingEndSilence); err != nil {
		t.Fatalf("CloseMeeting: %v", err)
	}
	if err := store.CreateSession("after", meetingClock.Add(30*time.Minute)); err != nil {
		t.Fatal(err)
	}

	closed := readMeeting(t, store, m.ID)
	if want := []string{"recording", "later"}; !slices.Equal(closed.SessionIDs, want) {
		t.Fatalf("meeting sessions = %v, want %v", closed.SessionIDs, want)
	}
	if closed.EndAt == nil || !closed.EndAt.Equal(meetingClock.Add(20*time.Minute)) || closed.EndReason != MeetingEndSilence {
		t.Fatalf("closed meeting = %+v, want ended at +20m by silence", closed)
	}
	for id, want := range map[string]string{"recording": m.ID, "later": m.ID} {
		got, err := store.MeetingForSession(ctx, id)
		if err != nil || got.ID != want {
			t.Fatalf("MeetingForSession(%s) = %s, %v; want %s", id, got.ID, err, want)
		}
	}
	for _, id := range []string{"before", "test", "after"} {
		if got, err := store.MeetingForSession(ctx, id); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("MeetingForSession(%s) = %s, %v; want sql.ErrNoRows", id, got.ID, err)
		}
	}

	next := openTestMeeting(t, store, meetingClock.Add(31*time.Minute))
	if next.ID == m.ID || !slices.Equal(next.SessionIDs, []string{"after"}) {
		t.Fatalf("the wake after the end opened %+v, want a new meeting holding [after]", next)
	}
}

// TestCloseMeeting fails if a meeting closes for a reason C1 does not list,
// closes twice, or an unknown meeting closes.
func TestCloseMeeting(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := openTestMeeting(t, store, meetingClock)
	if err := store.CloseMeeting(ctx, m.ID, meetingClock.Add(time.Minute), "bored"); err == nil {
		t.Fatal("CloseMeeting took the reason bored")
	}
	if readMeeting(t, store, m.ID).EndAt != nil {
		t.Fatal("a refused close ended the meeting")
	}
	if err := store.CloseMeeting(ctx, m.ID, meetingClock.Add(time.Minute), MeetingEndWrapup); err != nil {
		t.Fatal(err)
	}
	if err := store.CloseMeeting(ctx, m.ID, meetingClock.Add(time.Hour), MeetingEndSilence); !errors.Is(err, ErrMeetingClosed) {
		t.Fatalf("second close = %v, want ErrMeetingClosed", err)
	}
	if got := readMeeting(t, store, m.ID); got.EndReason != MeetingEndWrapup || !got.EndAt.Equal(meetingClock.Add(time.Minute)) {
		t.Fatalf("meeting after a second close = %+v, want the wrap-up's end kept", got)
	}
	if err := store.CloseMeeting(ctx, "no-such-meeting", meetingClock, MeetingEndCallLeft); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("closing an unknown meeting = %v, want sql.ErrNoRows", err)
	}
	if _, err := store.Meeting(ctx, "no-such-meeting"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("reading an unknown meeting = %v, want sql.ErrNoRows", err)
	}
}

// TestOpenMeetingKeepsTheEvent fails if a meeting opened for a calendar
// event does not keep its id.
func TestOpenMeetingKeepsTheEvent(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	m, err := store.OpenMeeting(t.Context(), meetingClock, "event-1")
	if err != nil {
		t.Fatal(err)
	}
	if got := readMeeting(t, store, m.ID); got.EventID != "event-1" {
		t.Fatalf("event id = %q, want event-1", got.EventID)
	}
}

// TestMeetingGenerationFollowsItsSessions fails if a deletion in a member
// session, a merge of one, or a member session's delete leaves the
// meeting's generation as it was, if a merge's new session does not take
// its sources' place, or if a change to a session outside the meeting moves
// its generation.
func TestMeetingGenerationFollowsItsSessions(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	if err := store.CreateSession("outside", meetingClock.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("outside", meetingClock.Add(-time.Hour), "", ""); err != nil {
		t.Fatal(err)
	}
	m := openTestMeeting(t, store, meetingClock)
	_, _ = segmentTestSession(t, store, "deleted-in")
	for _, id := range []string{"a", "b"} {
		if err := store.CreateSession(id, meetingClock.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if err := store.EndSession(id, meetingClock.Add(3*time.Minute), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	generation := readMeeting(t, store, m.ID).Generation

	if _, err := store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = 'outside'`); err != nil {
		t.Fatal(err)
	}
	if got := readMeeting(t, store, m.ID).Generation; got != generation {
		t.Fatalf("a deletion outside the meeting moved its generation from %d to %d", generation, got)
	}

	revision, segments := publishRefinedSegmentTestSession(t, store, "deleted-in", "recording.mp3", "recording-sha")
	generation = readMeeting(t, store, m.ID).Generation
	if err := store.DeleteRefinedSegmentText("deleted-in", segments[1].ID, revision); err != nil {
		t.Fatalf("DeleteRefinedSegmentText: %v", err)
	}
	if got := readMeeting(t, store, m.ID).Generation; got <= generation {
		t.Fatalf("Delete text in a member session left the generation at %d, want above %d", got, generation)
	}

	generation = readMeeting(t, store, m.ID).Generation
	if err := store.MergeSessions("merged", []string{"a", "outside"}, meetingClock.Add(-2*time.Hour), meetingClock.Add(3*time.Minute)); err != nil {
		t.Fatalf("MergeSessions: %v", err)
	}
	merged := readMeeting(t, store, m.ID)
	if merged.Generation <= generation {
		t.Fatalf("a merge of a member session left the generation at %d, want above %d", merged.Generation, generation)
	}
	if want := []string{"deleted-in", "merged", "b"}; !slices.Equal(merged.SessionIDs, want) {
		t.Fatalf("sessions after the merge = %v, want %v", merged.SessionIDs, want)
	}
	if _, err := store.MeetingForSession(ctx, "a"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("the merged source still names a meeting: %v", err)
	}

	generation = merged.Generation
	if _, err := store.DeleteSession("b", t.TempDir()); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	deleted := readMeeting(t, store, m.ID)
	if deleted.Generation <= generation || slices.Contains(deleted.SessionIDs, "b") {
		t.Fatalf("after deleting member b: generation %d (was %d), sessions %v; want it moved and b gone", deleted.Generation, generation, deleted.SessionIDs)
	}
}

// TestAnEmptiedVersionClearsAnOfficeMeetingsTitle fails if the version a
// deletion makes by emptying an office meeting's notes keeps the title those
// notes gave it, or if it clears the title of a meeting for a calendar
// event, which the event gave it.
func TestAnEmptiedVersionClearsAnOfficeMeetingsTitle(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	storeTitled := func(id, title string) {
		t.Helper()
		generation, err := store.StartMeetingNotes(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.StoreMeetingNotes(ctx, id, generation, title, &Notes{BottomLine: []string{"x"}}); err != nil {
			t.Fatal(err)
		}
	}
	office := endedMeetingWith(t, store, "s1", "We met.")
	storeTitled(office.ID, "Projector budget")
	if got := readMeeting(t, store, office.ID).Title; got != "Projector budget" {
		t.Fatalf("control: the office meeting's title = %q, want its notes' title", got)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = 's1'`); err != nil {
		t.Fatal(err)
	}
	if got := readMeeting(t, store, office.ID); got.NotesJSON != "" || got.Title != "" {
		t.Errorf("office meeting after a deletion emptied its notes = title %q, notes %q; want both empty", got.Title, got.NotesJSON)
	}

	start := meetingClock.Add(3 * time.Hour)
	event, err := store.OpenMeeting(ctx, start, "event-9")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession("s2", start.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("s2", start.Add(5*time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CloseMeeting(ctx, event.ID, start.Add(10*time.Minute), MeetingEndCallLeft); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE meetings SET title = 'Quarterly review' WHERE id = ?`, event.ID); err != nil {
		t.Fatal(err)
	}
	storeTitled(event.ID, "Projector budget")
	if _, err := store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = 's2'`); err != nil {
		t.Fatal(err)
	}
	if got := readMeeting(t, store, event.ID); got.NotesJSON != "" || got.Title != "Quarterly review" {
		t.Errorf("event meeting after a deletion emptied its notes = title %q, notes %q; want the event's title kept and no notes", got.Title, got.NotesJSON)
	}
}

// TestALaterRefinementMakesTheNotesStale fails if a refinement that
// completes for a member session after the meeting's notes were made (at
// the 2-hour fallback, or by a refinement retried later) does not empty
// them as a new version owing new notes, or if notes made before a
// refinement completed are stored.
func TestALaterRefinementMakesTheNotesStale(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := openTestMeeting(t, store, meetingClock)
	_, _ = segmentTestSession(t, store, "s1")
	end := meetingClock.Add(time.Hour)
	if err := store.CloseMeeting(ctx, m.ID, end, MeetingEndWrapup); err != nil {
		t.Fatal(err)
	}
	generation, err := store.StartMeetingNotes(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreMeetingNotes(ctx, m.ID, generation, "", &Notes{BottomLine: []string{"x"}}); err != nil {
		t.Fatal(err)
	}
	before := readMeeting(t, store, m.ID)
	if owing, err := store.MeetingsOwingNotes(ctx, end.Add(3*time.Hour)); err != nil || slices.Contains(owing, m.ID) {
		t.Fatalf("control: owing before the refinement = %v, %v; want the meeting's notes made", owing, err)
	}

	publishRefinedSegmentTestSession(t, store, "s1", "recording.mp3", "recording-sha")
	after := readMeeting(t, store, m.ID)
	if after.Generation <= before.Generation || after.NotesStatus != NotesPending {
		t.Fatalf("after a later refinement the meeting is at generation %d (was %d) with notes %s; want a new generation owing notes", after.Generation, before.Generation, after.NotesStatus)
	}
	if after.NotesVersion != before.NotesVersion+1 || after.NotesJSON != "" || after.EnvoyPublishStatus != EnvoyPublishPending {
		t.Fatalf("after a later refinement the notes are version %d (was %d) with %q, announcement %q; want them emptied as a new version owed to Envoy", after.NotesVersion, before.NotesVersion, after.NotesJSON, after.EnvoyPublishStatus)
	}
	if owing, err := store.MeetingsOwingNotes(ctx, end.Add(time.Minute)); err != nil || !slices.Contains(owing, m.ID) {
		t.Fatalf("owing once every transcript is final = %v, %v; want %s", owing, err, m.ID)
	}

	generation, err = store.StartMeetingNotes(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	publishRefinedSegmentTestSession(t, store, "s1", "recording.mp3", "recording-sha")
	if _, err := store.StoreMeetingNotes(ctx, m.ID, generation, "", &Notes{BottomLine: []string{"y"}}); !errors.Is(err, ErrMeetingNotesStale) {
		t.Fatalf("storing notes made while a refinement completed = %v, want ErrMeetingNotesStale", err)
	}
}

// TestARefinementClearsAMemberSessionsSpeakerMap fails if a refinement of a
// member session keeps the speaker map the summary made for the old speaker
// numbers, which the next notes would read beside the new numbers, or if a
// refinement of a session in no meeting clears its map.
func TestARefinementClearsAMemberSessionsSpeakerMap(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	const speakers = `{"0":{"name":"Ada","confidence":"mentioned"}}`
	_, _ = segmentTestSession(t, store, "outside")
	m := openTestMeeting(t, store, meetingClock)
	_, _ = segmentTestSession(t, store, "s1")
	if err := store.CloseMeeting(ctx, m.ID, meetingClock.Add(time.Hour), MeetingEndWrapup); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"outside", "s1"} {
		if _, err := store.DB().Exec(`UPDATE sessions SET speaker_names = ? WHERE id = ?`, speakers, id); err != nil {
			t.Fatal(err)
		}
	}
	if text, err := store.MeetingTranscript(ctx, m.ID); err != nil || len(text.Speakers) != 1 {
		t.Fatalf("control: the meeting's speakers before the refinement = %v, %v; want s1's map", text.Speakers, err)
	}
	for _, id := range []string{"outside", "s1"} {
		publishRefinedSegmentTestSession(t, store, id, id+".mp3", id+"-sha")
	}
	if got := speakerMapOf(t, store, "s1"); got != "{}" {
		t.Fatalf("the member session's speaker map after a refinement = %q, want {}", got)
	}
	if text, err := store.MeetingTranscript(ctx, m.ID); err != nil || len(text.Speakers) != 0 {
		t.Fatalf("the meeting's speakers after the refinement = %v, %v; want none for the new numbers", text.Speakers, err)
	}
	if got := speakerMapOf(t, store, "outside"); got != speakers {
		t.Fatalf("the speaker map of a session in no meeting after a refinement = %q, want %q kept", got, speakers)
	}
}

// TestMergeSessionsRefusesSessionsOfTwoMeetings fails if a merge of
// sessions of two meetings is made, which would take one meeting's speech
// out of it; if its refusal is not ErrMergeAcrossMeetings, which a caller
// can tell from other refusals, and ErrMergeSourceUnavailable, which the
// merge route answers 409; if it changes either meeting; or if a merge of
// sessions of one meeting is refused.
func TestMergeSessionsRefusesSessionsOfTwoMeetings(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	recorded := func(id string, at time.Time) {
		t.Helper()
		if err := store.CreateSession(id, at); err != nil {
			t.Fatal(err)
		}
		if err := store.EndSession(id, at.Add(time.Minute), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	first := openTestMeeting(t, store, meetingClock)
	recorded("a", meetingClock.Add(time.Minute))
	second := openTestMeetingAfterClose(t, store, first.ID)
	recorded("b", meetingClock.Add(2*time.Hour+time.Minute))
	recorded("c", meetingClock.Add(2*time.Hour+3*time.Minute))
	if err := store.CloseMeeting(ctx, second.ID, meetingClock.Add(3*time.Hour), MeetingEndWrapup); err != nil {
		t.Fatal(err)
	}
	before := []Meeting{readMeeting(t, store, first.ID), readMeeting(t, store, second.ID)}

	err := store.MergeSessions("x", []string{"a", "b"}, meetingClock, meetingClock.Add(3*time.Hour))
	assertMergeRefusedUnchanged(t, store, "x", []string{"a", "b"}, err, ErrMergeAcrossMeetings, first.ID, second.ID)
	if !errors.Is(err, ErrMergeSourceUnavailable) {
		t.Errorf("the refusal %v is not ErrMergeSourceUnavailable, which the merge route answers 409", err)
	}
	for _, was := range before {
		if got := readMeeting(t, store, was.ID); !slices.Equal(got.SessionIDs, was.SessionIDs) || got.Generation != was.Generation {
			t.Errorf("meeting %s after the refused merge = sessions %v at generation %d, want %v at %d", was.ID, got.SessionIDs, got.Generation, was.SessionIDs, was.Generation)
		}
	}

	if err := store.MergeSessions("y", []string{"b", "c"}, meetingClock.Add(2*time.Hour), meetingClock.Add(3*time.Hour)); err != nil {
		t.Fatalf("control: a merge within one meeting = %v", err)
	}
	if got := readMeeting(t, store, second.ID).SessionIDs; !slices.Equal(got, []string{"y"}) {
		t.Errorf("the meeting's sessions after a merge within it = %v, want [y]", got)
	}
}

// TestRecordItem fails if RecordItem does not find its row by id, then by
// kind and text alike up to case, spacing and end punctuation, before it
// adds one; stamps a row with a generation other than the meeting's; lets
// a new version change a settled or filed row's owner or date; or takes an
// item C1 does not allow.
func TestRecordItem(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := openTestMeeting(t, store, meetingClock)
	other := openTestMeetingAfterClose(t, store, m.ID)
	said := meetingClock.Add(10 * time.Minute)

	id, err := store.RecordItem(ctx, m.ID, Item{Kind: ItemAction, Text: "Write the plan for the load-test report", Owner: "Aditya", SaidAt: &said})
	if err != nil {
		t.Fatalf("RecordItem: %v", err)
	}
	same, err := store.RecordItem(ctx, m.ID, Item{Kind: ItemAction, Text: "  write the plan for the  load-test report. ", Due: "2026-11-20"})
	if err != nil || same != id {
		t.Fatalf("the same item again = %d, %v; want row %d", same, err, id)
	}
	decision, err := store.RecordItem(ctx, m.ID, Item{Kind: ItemDecision, Text: "Write the plan for the load-test report", Status: DecisionProposed})
	if err != nil || decision == id {
		t.Fatalf("a decision with the action item's text = %d, %v; want a row of its own", decision, err)
	}
	if _, err := store.RecordItem(ctx, other.ID, Item{Kind: ItemAction, Text: "Write the plan for the load-test report"}); err != nil {
		t.Fatal(err)
	}
	byID, err := store.RecordItem(ctx, m.ID, Item{ID: decision, Kind: ItemDecision, Text: "Try the canary-rollout plan on billing", Status: DecisionAgreedDirection})
	if err != nil || byID != decision {
		t.Fatalf("RecordItem by id = %d, %v; want %d", byID, err, decision)
	}

	items, err := store.MeetingItems(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("items = %+v, want the action item and the decision", items)
	}
	action, dec := items[0], items[1]
	if action.ID != id || action.Kind != ItemAction || action.Text != "write the plan for the  load-test report." || action.Owner != "Aditya" || action.Due != "2026-11-20" || action.SaidAt == nil || !action.SaidAt.Equal(said) {
		t.Fatalf("action item = %+v, want its owner and time kept and the later text and date taken", action)
	}
	if dec.Text != "Try the canary-rollout plan on billing" || dec.Status != DecisionAgreedDirection {
		t.Fatalf("decision = %+v, want the text and status given with its id", dec)
	}

	if err := store.SettleItem(ctx, id, "Aditya", "2026-11-20", said.Add(time.Minute)); err != nil {
		t.Fatalf("SettleItem: %v", err)
	}
	if _, err := store.DB().Exec(`UPDATE meetings SET generation = generation + 1 WHERE id = ?`, m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordItem(ctx, m.ID, Item{ID: id, Kind: ItemAction, Text: "Plan for the load-test report", Owner: "Jason", Due: "Friday"}); err != nil {
		t.Fatal(err)
	}
	settled := itemByID(t, store, m.ID, id)
	if settled.Text != "Plan for the load-test report" || settled.Owner != "Aditya" || settled.Due != "2026-11-20" || settled.SettledAt == nil {
		t.Fatalf("settled item after a new version = %+v, want only its text changed", settled)
	}
	if want := readMeeting(t, store, m.ID).Generation; settled.Generation != want {
		t.Fatalf("item generation = %d, want the meeting's %d", settled.Generation, want)
	}

	if _, err := store.RecordItem(ctx, other.ID, Item{ID: id, Kind: ItemAction, Text: "x"}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("an id of another meeting's item = %v, want sql.ErrNoRows", err)
	}
	if _, err := store.RecordItem(ctx, m.ID, Item{ID: id, Kind: ItemDecision, Text: "x", Status: DecisionDecided}); err == nil {
		t.Fatal("RecordItem changed an action item into a decision")
	}
	for name, it := range map[string]Item{
		"unknown kind":            {Kind: "risk", Text: "x"},
		"no text":                 {Kind: ItemAction, Text: "  "},
		"decision with no status": {Kind: ItemDecision, Text: "x"},
		"unknown status":          {Kind: ItemDecision, Text: "x", Status: "agreed"},
		"action with a status":    {Kind: ItemAction, Text: "x", Status: DecisionDecided},
	} {
		if _, err := store.RecordItem(ctx, m.ID, it); err == nil {
			t.Errorf("%s: RecordItem took %+v", name, it)
		}
	}
	if _, err := store.RecordItem(ctx, "no-such-meeting", Item{Kind: ItemAction, Text: "x"}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("RecordItem in an unknown meeting = %v, want sql.ErrNoRows", err)
	}
}

func openTestMeetingAfterClose(t *testing.T, store *SQLiteStore, id string) Meeting {
	t.Helper()
	if err := store.CloseMeeting(t.Context(), id, meetingClock.Add(time.Hour), MeetingEndWrapup); err != nil {
		t.Fatal(err)
	}
	return openTestMeeting(t, store, meetingClock.Add(2*time.Hour))
}

func itemByID(t *testing.T, store *SQLiteStore, meetingID string, id int64) Item {
	t.Helper()
	items, err := store.MeetingItems(t.Context(), meetingID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range items {
		if items[i].ID == id {
			return items[i]
		}
	}
	t.Fatalf("meeting %s has no item %d", meetingID, id)
	return Item{}
}

// TestSettleAndFileItems fails if an item settles without an owner or a
// date, or with a quotation mark in either (the notes take both from the
// row after their quote check, and quote nobody), or a filed item does not
// keep its key.
func TestSettleAndFileItems(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := openTestMeeting(t, store, meetingClock)
	id, err := store.RecordItem(ctx, m.ID, Item{Kind: ItemAction, Text: "Ask for a second pager name", Owner: "Jason"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SettleItem(ctx, id, "Jason", "", meetingClock); err == nil {
		t.Fatal("SettleItem settled an item with no date")
	}
	if err := store.SettleItem(ctx, id, "", "Friday", meetingClock); err == nil {
		t.Fatal("SettleItem settled an item with no owner")
	}
	for _, quoted := range [][2]string{{"Jason", `before "launch"`}, {"Jason", "before «launch»"}, {"“Jason”", "Friday"}, {"Jason", "before 「launch」"}} {
		if err := store.SettleItem(ctx, id, quoted[0], quoted[1], meetingClock); err == nil {
			t.Fatalf("SettleItem settled an item with owner %q and date %q, which quote", quoted[0], quoted[1])
		}
	}
	if got := itemByID(t, store, m.ID, id); got.SettledAt != nil {
		t.Fatalf("a refused settlement settled %+v", got)
	}
	if err := store.SettleItem(ctx, id, "Jason", "Friday", meetingClock.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkFiled(ctx, id, "sandbox-12"); err != nil {
		t.Fatal(err)
	}
	got := itemByID(t, store, m.ID, id)
	if got.Owner != "Jason" || got.Due != "Friday" || got.SettledAt == nil || !got.SettledAt.Equal(meetingClock.Add(time.Minute)) || got.FiledKey != "SANDBOX-12" {
		t.Fatalf("settled and filed item = %+v", got)
	}
	if err := store.MarkFiled(ctx, id, "not a key"); err == nil {
		t.Fatal("MarkFiled took a key that is no issue key")
	}
	if err := store.SettleItem(ctx, 9999, "Jason", "Friday", meetingClock); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("settling an unknown item = %v, want sql.ErrNoRows", err)
	}
	if err := store.MarkFiled(ctx, 9999, "SANDBOX-1"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("filing an unknown item = %v, want sql.ErrNoRows", err)
	}
}

// TestMeetingIssues fails if a meeting's issues are not kept once each, in
// the order named, with the source that named them first, or if a key or
// source C1 does not allow is kept.
func TestMeetingIssues(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := openTestMeeting(t, store, meetingClock)
	for _, add := range []struct{ key, source string }{
		{"LINUX-2718", MeetingIssueEvent}, {"infra-3416", MeetingIssueSpoken}, {"LINUX-2718", MeetingIssueWritten},
	} {
		if err := store.AddMeetingIssue(ctx, m.ID, add.key, add.source); err != nil {
			t.Fatalf("AddMeetingIssue(%s, %s): %v", add.key, add.source, err)
		}
	}
	for _, bad := range []struct{ key, source string }{{"LINUX 2718", MeetingIssueSpoken}, {"LINUX-1", "heard"}} {
		if err := store.AddMeetingIssue(ctx, m.ID, bad.key, bad.source); err == nil {
			t.Errorf("AddMeetingIssue took %q from %q", bad.key, bad.source)
		}
	}
	if err := store.AddMeetingIssue(ctx, "no-such-meeting", "LINUX-1", MeetingIssueSpoken); err == nil {
		t.Error("AddMeetingIssue named an issue for an unknown meeting")
	}
	want := []MeetingIssue{{Key: "LINUX-2718", Source: MeetingIssueEvent}, {Key: "INFRA-3416", Source: MeetingIssueSpoken}}
	if got := readMeeting(t, store, m.ID).Issues; !slices.Equal(got, want) {
		t.Fatalf("issues = %+v, want %+v", got, want)
	}
}

// TestNoteTargets fails if a note target is not named meeting-YYYY-MM-DD
// from its meeting's start, does not keep its requester, takes the name
// another meeting's notes already have on that issue, or forgets the
// highest version written to it.
func TestNoteTargets(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := openTestMeeting(t, store, meetingClock)
	asked := meetingClock.Add(70 * time.Minute)
	if err := store.AddNoteTarget(ctx, m.ID, "linux-2718", "Jason", asked); err != nil {
		t.Fatal(err)
	}
	if err := store.AddNoteTarget(ctx, m.ID, "LINUX-2718", "Sami", asked.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.AddNoteTarget(ctx, m.ID, "INFRA-3416", "", asked); err != nil {
		t.Fatal(err)
	}
	second := openTestMeetingAfterClose(t, store, m.ID)
	if err := store.AddNoteTarget(ctx, second.ID, "LINUX-2718", "Aditya", asked); err != nil {
		t.Fatal(err)
	}
	if err := store.AddNoteTarget(ctx, m.ID, "LINUX 2718", "Jason", asked); err == nil {
		t.Fatal("AddNoteTarget took a key that is no issue key")
	}

	if err := store.MarkNoteWritten(ctx, m.ID, "LINUX-2718", "meeting-2026-11-19", 2); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkNoteWritten(ctx, m.ID, "LINUX-2718", "meeting-2026-11-19", 1); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkNoteWritten(ctx, m.ID, "LINUX-2718", "meeting-2026-11-20", 3); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("MarkNoteWritten of another document = %v, want sql.ErrNoRows", err)
	}

	targets, err := store.NoteTargets(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := []NoteTarget{
		{MeetingID: m.ID, Key: "LINUX-2718", ArtifactSlug: "meeting-2026-11-19", Requester: "Jason", RequestedAt: asked, WrittenVersion: 2},
		{MeetingID: m.ID, Key: "INFRA-3416", ArtifactSlug: "meeting-2026-11-19", Requester: "", RequestedAt: asked},
	}
	if len(targets) != len(want) {
		t.Fatalf("targets = %+v, want %+v", targets, want)
	}
	for i := range want {
		if targets[i].MeetingID != want[i].MeetingID || targets[i].Key != want[i].Key || targets[i].ArtifactSlug != want[i].ArtifactSlug ||
			targets[i].Requester != want[i].Requester || !targets[i].RequestedAt.Equal(want[i].RequestedAt) || targets[i].WrittenVersion != want[i].WrittenVersion {
			t.Fatalf("target %d = %+v, want %+v", i, targets[i], want[i])
		}
	}
	others, err := store.NoteTargets(ctx, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(others) != 1 || others[0].ArtifactSlug != "meeting-2026-11-20" {
		t.Fatalf("the second meeting's targets = %+v, want its own date", others)
	}
}

// TestNoteTargetsOfTwoMeetingsOnOneDay fails if two meetings of one day
// that put their notes on one issue share a document.
func TestNoteTargetsOfTwoMeetingsOnOneDay(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	first := openTestMeeting(t, store, meetingClock.Add(-12*time.Hour))
	if err := store.AddNoteTarget(ctx, first.ID, "LINUX-2718", "Jason", meetingClock); err != nil {
		t.Fatal(err)
	}
	if err := store.CloseMeeting(ctx, first.ID, meetingClock.Add(-11*time.Hour), MeetingEndWrapup); err != nil {
		t.Fatal(err)
	}
	second := openTestMeeting(t, store, meetingClock)
	if err := store.AddNoteTarget(ctx, second.ID, "LINUX-2718", "Jason", meetingClock); err != nil {
		t.Fatal(err)
	}
	targets, err := store.NoteTargets(ctx, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].ArtifactSlug != "meeting-2026-11-19-2" {
		t.Fatalf("the day's second meeting's targets = %+v, want meeting-2026-11-19-2", targets)
	}
}

// TestRemoveNoteTarget fails if a withdrawal of a meeting's notes from an
// issue does not keep when and at whose request, keeps a second
// withdrawal over the first, or takes an issue never asked for.
func TestRemoveNoteTarget(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := openTestMeeting(t, store, meetingClock)
	if err := store.AddNoteTarget(ctx, m.ID, "LINUX-2718", "Jason", meetingClock); err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveNoteTarget(ctx, m.ID, "linux-2718", "Sami", meetingClock.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveNoteTarget(ctx, m.ID, "LINUX-2718", "Aditya", meetingClock.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	targets, err := store.NoteTargets(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].WithdrawnAt == nil || !targets[0].WithdrawnAt.Equal(meetingClock.Add(time.Minute)) || targets[0].WithdrawnBy != "Sami" {
		t.Fatalf("targets = %+v, want LINUX-2718 withdrawn at +1m by Sami", targets)
	}
	if err := store.RemoveNoteTarget(ctx, m.ID, "INFRA-3416", "Sami", meetingClock); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("withdrawing an issue never asked for = %v, want sql.ErrNoRows", err)
	}
}

// TestNoteTargetAskedAgainAfterItsWithdrawal fails if an issue whose notes
// were withdrawn and then asked for again stays withdrawn, or does not take
// the new request; if one whose withdrawal was written is not owed the
// current notes again at once, which would leave the issue saying they were
// withdrawn; or if one whose withdrawal was not written yet is owed a
// version it already holds.
func TestNoteTargetAskedAgainAfterItsWithdrawal(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := endedMeetingWith(t, store, "s1", "We met.")
	generation, err := store.StartMeetingNotes(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	version, err := store.StoreMeetingNotes(ctx, m.ID, generation, "", &Notes{BottomLine: []string{"x"}})
	if err != nil {
		t.Fatal(err)
	}
	slug := "meeting-" + meetingClock.Format("2006-01-02")
	for _, key := range []string{"OPS-12", "OPS-13"} {
		if err := store.AddNoteTarget(ctx, m.ID, key, "Ada", meetingClock); err != nil {
			t.Fatal(err)
		}
		if err := store.MarkNoteWritten(ctx, m.ID, key, slug, version); err != nil {
			t.Fatal(err)
		}
		if err := store.RemoveNoteTarget(ctx, m.ID, key, "Ben", meetingClock.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.MarkNoteWithdrawalWritten(ctx, m.ID, "OPS-12", slug); err != nil {
		t.Fatal(err)
	}
	again := meetingClock.Add(time.Hour)
	for _, key := range []string{"OPS-12", "OPS-13"} {
		if err := store.AddNoteTarget(ctx, m.ID, key, "Cleo", again); err != nil {
			t.Fatal(err)
		}
	}
	targets, err := store.NoteTargets(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := []NoteTarget{
		{MeetingID: m.ID, Key: "OPS-12", ArtifactSlug: slug, Requester: "Cleo", RequestedAt: again},
		{MeetingID: m.ID, Key: "OPS-13", ArtifactSlug: slug, Requester: "Cleo", RequestedAt: again, WrittenVersion: version},
	}
	if !slices.EqualFunc(targets, want, func(a, b NoteTarget) bool {
		return a.Key == b.Key && a.ArtifactSlug == b.ArtifactSlug && a.Requester == b.Requester && a.RequestedAt.Equal(b.RequestedAt) &&
			a.WrittenVersion == b.WrittenVersion && a.WithdrawnAt == nil && a.WithdrawnBy == "" && !a.WithdrawalWritten
	}) {
		t.Fatalf("targets asked for again = %+v, want %+v, neither withdrawn", targets, want)
	}
	owing, err := store.MeetingsOwingNoteTargets(ctx)
	if err != nil || len(owing) != 1 || owing[0].ID != m.ID {
		t.Fatalf("MeetingsOwingNoteTargets = %+v, %v; want %s, for OPS-12's notes", owing, err, m.ID)
	}
	if err := store.AddNoteTarget(ctx, m.ID, "OPS-13", "Dev", again.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if targets, err := store.NoteTargets(ctx, m.ID); err != nil || targets[1].Requester != "Cleo" {
		t.Fatalf("an issue asked for while it stays = %+v, %v; want it to keep Cleo's request", targets, err)
	}
}
