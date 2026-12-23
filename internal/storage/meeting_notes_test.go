package storage

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// endedMeetingWith opens a meeting at meetingClock, records session id in it
// with texts, one segment a minute from the meeting's start, ends both, and
// returns the meeting.
func endedMeetingWith(t *testing.T, store *SQLiteStore, id string, texts ...string) Meeting {
	t.Helper()
	ctx := t.Context()
	m := openTestMeeting(t, store, meetingClock)
	if err := store.CreateSession(id, meetingClock); err != nil {
		t.Fatal(err)
	}
	for i, text := range texts {
		if err := store.AppendSegment(id, transcribe.Segment{Speaker: i % 2, Text: text, StartTime: float64(60 * i), EndTime: float64(60*i + 5), Timestamp: meetingClock.Add(time.Duration(i) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.EndSession(id, meetingClock.Add(time.Duration(len(texts))*time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CloseMeeting(ctx, m.ID, meetingClock.Add(time.Duration(len(texts)+10)*time.Minute), MeetingEndSilence); err != nil {
		t.Fatal(err)
	}
	return readMeeting(t, store, m.ID)
}

func notesOf(t *testing.T, store *SQLiteStore, id string) *Notes {
	t.Helper()
	n, err := ParseNotes(readMeeting(t, store, id).NotesJSON)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestStoreMeetingNotes fails if storing notes does not record each of their
// items, take an action item's owner, date, settlement and filed key from
// its row (which takes a settled item's new date), name the meeting's
// issues before the ones the notes found, make a new version owed to Envoy
// and Drive; or if a deletion in a member session does not empty the notes
// as a version of its own; or if notes made before it are stored; or if the
// next notes keep an item of the old generation they left out that is
// neither settled nor filed.
func TestStoreMeetingNotes(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := endedMeetingWith(t, store, "s1", "We try the canary rollout on billing.", "Aditya writes the test plan by tomorrow.")
	if err := store.AddMeetingIssue(ctx, m.ID, "LINUX-2718", MeetingIssueSpoken); err != nil {
		t.Fatal(err)
	}
	settled, err := store.RecordItem(ctx, m.ID, Item{Kind: ItemAction, Text: "Write the eval plan", Owner: "Aditya"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SettleItem(ctx, settled, "Aditya", "2026-11-20", meetingClock.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkFiled(ctx, settled, "LINUX-2719"); err != nil {
		t.Fatal(err)
	}
	dropped, err := store.RecordItem(ctx, m.ID, Item{Kind: ItemQuestion, Text: "Is there a weekend deploy freeze?"})
	if err != nil {
		t.Fatal(err)
	}

	generation, err := store.StartMeetingNotes(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	notes := &Notes{
		BottomLine:  []string{"a", "b", "c"},
		Decisions:   []NotesDecision{{Text: "Try the canary rollout on billing", Status: DecisionAgreedDirection, Time: "0:00:00"}},
		ActionItems: []NotesActionItem{{ItemID: settled, Text: "Plan for the load-test report", Owner: "Jason", Due: "2026-11-27", Time: "0:01:00", Settled: false}, {ItemID: 9999, Text: "Ask for a second pager name", Owner: "Jason", Time: "0:02:00"}},
		Issues:      []string{"linux-2717", "LINUX-2718", "not a key"},
	}
	version, err := store.StoreMeetingNotes(ctx, m.ID, generation, "billing planning", notes)
	if err != nil || version != 1 {
		t.Fatalf("StoreMeetingNotes = %d, %v; want version 1", version, err)
	}
	stored := readMeeting(t, store, m.ID)
	if stored.NotesStatus != NotesCompleted || stored.EnvoyPublishStatus != EnvoyPublishPending || stored.SyncState != SyncStatePending || stored.Title != "billing planning" {
		t.Fatalf("meeting after its notes = %+v", stored)
	}
	got := notesOf(t, store, m.ID)
	if want := []string{"LINUX-2718", "LINUX-2717"}; !slices.Equal(got.Issues, want) {
		t.Fatalf("issues = %v, want %v", got.Issues, want)
	}
	if len(got.ActionItems) != 2 {
		t.Fatalf("action items = %+v", got.ActionItems)
	}
	first, second := got.ActionItems[0], got.ActionItems[1]
	if first.ItemID != settled || first.Owner != "Aditya" || first.Due != "2026-11-27" || !first.Settled || first.FiledKey != "LINUX-2719" || first.Text != "Plan for the load-test report" {
		t.Fatalf("settled action item in the notes = %+v, want its row's owner, settlement and key, and the new version's date", first)
	}
	if second.ItemID == 0 || second.ItemID == 9999 || second.Settled || second.Owner != "Jason" {
		t.Fatalf("new action item in the notes = %+v, want a row of its own", second)
	}
	items, err := store.MeetingItems(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 4 {
		t.Fatalf("items = %+v, want the settled one, the question, the decision and the new action item", items)
	}
	if said := itemByID(t, store, m.ID, second.ItemID).SaidAt; said == nil || !said.Equal(meetingClock.Add(2*time.Minute)) {
		t.Fatalf("the new item's time = %v, want 0:02:00 into the meeting", said)
	}

	if _, err := store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = 's1'`); err != nil {
		t.Fatal(err)
	}
	emptied := readMeeting(t, store, m.ID)
	if emptied.NotesJSON != "" || emptied.NotesVersion != 2 || emptied.NotesStatus != NotesPending || emptied.EnvoyPublishStatus != EnvoyPublishPending || emptied.SyncState != SyncStatePending {
		t.Fatalf("meeting after a deletion = %+v, want its notes emptied as version 2, owed again", emptied)
	}
	if _, err := store.StoreMeetingNotes(ctx, m.ID, generation, "", &Notes{}); !errors.Is(err, ErrMeetingNotesStale) {
		t.Fatalf("storing notes of the older text = %v, want ErrMeetingNotesStale", err)
	}

	generation, err = store.StartMeetingNotes(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if version, err := store.StoreMeetingNotes(ctx, m.ID, generation, "", &Notes{ActionItems: []NotesActionItem{{Text: "ask for a second pager name."}}}); err != nil || version != 3 {
		t.Fatalf("StoreMeetingNotes = %d, %v; want version 3", version, err)
	}
	items, err = store.MeetingItems(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for i := range items {
		ids = append(ids, items[i].ID)
	}
	if want := []int64{settled, second.ItemID}; !slices.Equal(ids, want) {
		t.Fatalf("items after the new version = %v, want the settled one and the matched one (%v); question %d left out", ids, want, dropped)
	}
	for _, title := range []string{"pager rota", ""} {
		if generation, err = store.StartMeetingNotes(ctx, m.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.StoreMeetingNotes(ctx, m.ID, generation, title, &Notes{BottomLine: []string{"x"}}); err != nil {
			t.Fatal(err)
		}
	}
	if got := readMeeting(t, store, m.ID); got.Title != "pager rota" {
		t.Fatalf("an untitled version took the meeting's title: %q", got.Title)
	}
}

// storeActionItems stores notes holding items as meeting id's next version,
// and returns the notes as stored.
func storeActionItems(t *testing.T, store *SQLiteStore, id string, items ...NotesActionItem) *Notes {
	t.Helper()
	generation, err := store.StartMeetingNotes(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreMeetingNotes(t.Context(), id, generation, "", &Notes{BottomLine: []string{"a", "b", "c"}, ActionItems: items}); err != nil {
		t.Fatal(err)
	}
	return notesOf(t, store, id)
}

// TestADateGivenInAnswerHoldsAgainstLaterNotes fails if a notes version
// replaces, in the item's row or in the notes, the date its owner gave in
// answer to Ghost Wispr's ask after the meeting.
func TestADateGivenInAnswerHoldsAgainstLaterNotes(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := endedMeetingWith(t, store, "s1", "We plan the offsite.")
	id, err := store.RecordItem(ctx, m.ID, Item{Kind: ItemAction, Text: "Send the venue shortlist", Owner: "Ines", Due: "2027-01-08"})
	if err != nil {
		t.Fatal(err)
	}
	storeActionItems(t, store, m.ID, NotesActionItem{ItemID: id, Text: "Send the venue shortlist", Owner: "Ines", Due: "2027-01-08", Time: "0:00:00"})
	if err := store.SettleItemByAnswer(ctx, id, &ItemAcceptance{Generation: m.Generation, Owner: "Ines", Due: "2027-01-20", At: meetingClock.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	n := storeActionItems(t, store, m.ID, NotesActionItem{ItemID: id, Text: "Send the venue shortlist", Owner: "Ines", Due: "2027-01-15", Time: "0:00:00"})
	if row := itemByID(t, store, m.ID, id); row.Due != "2027-01-20" {
		t.Fatalf("row after a later version = %+v, want the answer's date 2027-01-20", row)
	}
	if len(n.ActionItems) != 1 || n.ActionItems[0].Due != "2027-01-20" {
		t.Fatalf("notes' action items = %+v, want the answer's date 2027-01-20", n.ActionItems)
	}
}

// TestANotesVersionWithNoDateKeepsAnItemsDate fails if a notes version that
// gives an item no date changes the date of its row, settled or not, or
// the notes show another.
func TestANotesVersionWithNoDateKeepsAnItemsDate(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := endedMeetingWith(t, store, "s1", "We plan the offsite.")
	settled, err := store.RecordItem(ctx, m.ID, Item{Kind: ItemAction, Text: "Send the venue shortlist", Owner: "Ines"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SettleItem(ctx, settled, "Ines", "2027-01-08", meetingClock.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	open, err := store.RecordItem(ctx, m.ID, Item{Kind: ItemAction, Text: "Book the train tickets", Owner: "Tomas", Due: "2027-01-09"})
	if err != nil {
		t.Fatal(err)
	}
	n := storeActionItems(t, store, m.ID,
		NotesActionItem{ItemID: settled, Text: "Send the venue shortlist", Owner: "Ines", Time: "0:00:00"},
		NotesActionItem{ItemID: open, Text: "Book the train tickets", Owner: "Tomas", Time: "0:00:00"})
	want := map[int64]string{settled: "2027-01-08", open: "2027-01-09"}
	for id, due := range want {
		if row := itemByID(t, store, m.ID, id); row.Due != due {
			t.Errorf("row %d after a version with no date = %+v, want its date %s kept", id, row, due)
		}
	}
	for _, a := range n.ActionItems {
		if a.Due != want[a.ItemID] {
			t.Errorf("notes' action item %+v, want its date %s", a, want[a.ItemID])
		}
	}
}

// TestStoreMeetingNotesKeepsAnItemsContact fails if notes that name the
// Theorem contact of an owner outside Theorem do not store it in the item's
// row, if a later version that names none clears it, or if the notes do
// not read back the row's contact, such as one the organizer named
// (AssignItem).
func TestStoreMeetingNotesKeepsAnItemsContact(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := endedMeetingWith(t, store, "s1", "We close the vendor order.")
	contacts := func() map[int64]string {
		t.Helper()
		items, err := store.FollowUpItems(ctx, m.ID)
		if err != nil {
			t.Fatal(err)
		}
		got := map[int64]string{}
		for i := range items {
			got[items[i].ID] = items[i].Contact
		}
		return got
	}
	n := storeActionItems(t, store, m.ID,
		NotesActionItem{Text: "Send the signed order form", Owner: "Dana", Contact: "Priya", Time: "0:00:00"},
		NotesActionItem{Text: "Share the load-test numbers", Owner: "Kofi", Time: "0:00:00"})
	if len(n.ActionItems) != 2 || n.ActionItems[0].Contact != "Priya" || n.ActionItems[1].Contact != "" {
		t.Fatalf("notes' action items = %+v, want Priya as the order form's contact and none for the numbers", n.ActionItems)
	}
	order, numbers := n.ActionItems[0].ItemID, n.ActionItems[1].ItemID
	if got := contacts(); got[order] != "Priya" || got[numbers] != "" {
		t.Fatalf("rows' contacts = %v, want Priya for item %d only", got, order)
	}
	if err := store.AssignItem(ctx, numbers, readMeeting(t, store, m.ID).Generation, "", "Omar", false); err != nil {
		t.Fatal(err)
	}
	n = storeActionItems(t, store, m.ID,
		NotesActionItem{ItemID: order, Text: "Send the signed order form", Owner: "Dana", Time: "0:00:00"},
		NotesActionItem{ItemID: numbers, Text: "Share the load-test numbers", Owner: "Kofi", Time: "0:00:00"})
	if got := contacts(); got[order] != "Priya" || got[numbers] != "Omar" {
		t.Fatalf("rows' contacts after a version naming none = %v, want Priya and Omar kept", got)
	}
	if len(n.ActionItems) != 2 || n.ActionItems[0].Contact != "Priya" || n.ActionItems[1].Contact != "Omar" {
		t.Fatalf("notes' action items = %+v, want the rows' contacts Priya and Omar", n.ActionItems)
	}
}

// TestMeetingsOwingNotes fails if a meeting's notes are owed while it is
// open or a session's refinement is under way before the 2 hours are up,
// or not owed once its transcripts are final, 2 hours after its end, or a
// deletion made them stale.
func TestMeetingsOwingNotes(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	open := openTestMeeting(t, store, meetingClock.Add(-time.Hour))
	if err := store.CloseMeeting(ctx, open.ID, meetingClock.Add(-50*time.Minute), MeetingEndWrapup); err != nil {
		t.Fatal(err)
	}
	m := endedMeetingWith(t, store, "s1", "We met.")
	if _, err := store.DB().Exec(`UPDATE sessions SET refinement_status = ? WHERE id = 's1'`, RefinementRunning); err != nil {
		t.Fatal(err)
	}
	owing := func(at time.Time) []string {
		t.Helper()
		ids, err := store.MeetingsOwingNotes(ctx, at)
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}
	end := *m.EndAt
	if got := owing(end.Add(time.Minute)); !slices.Equal(got, []string{open.ID}) {
		t.Fatalf("owing with a refinement running = %v, want only the meeting with no session %s", got, open.ID)
	}
	if got := owing(end.Add(2 * time.Hour)); !slices.Contains(got, m.ID) {
		t.Fatalf("owing 2 hours after the end = %v, want %s", got, m.ID)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET refinement_status = ? WHERE id = 's1'`, RefinementCompleted); err != nil {
		t.Fatal(err)
	}
	if got := owing(end.Add(time.Minute)); !slices.Contains(got, m.ID) {
		t.Fatalf("owing once the refinement completed = %v, want %s", got, m.ID)
	}
	generation, err := store.StartMeetingNotes(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := owing(end.Add(time.Minute)); slices.Contains(got, m.ID) {
		t.Fatalf("owing while its notes run = %v", got)
	}
	if _, err := store.StoreMeetingNotes(ctx, m.ID, generation, "", &Notes{BottomLine: []string{"x"}}); err != nil {
		t.Fatal(err)
	}
	if got := owing(end.Add(time.Minute)); slices.Contains(got, m.ID) {
		t.Fatalf("owing once its notes are made = %v", got)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = 's1'`); err != nil {
		t.Fatal(err)
	}
	if got := owing(end.Add(time.Minute)); !slices.Contains(got, m.ID) {
		t.Fatalf("owing after a deletion = %v, want %s", got, m.ID)
	}
	generation, err = store.StartMeetingNotes(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FailMeetingNotes(ctx, m.ID, generation); err != nil {
		t.Fatal(err)
	}
	if got := owing(time.Now().Add(time.Minute)); slices.Contains(got, m.ID) {
		t.Fatalf("owing a minute after a failure = %v", got)
	}
	if got := owing(time.Now().Add(31 * time.Minute)); !slices.Contains(got, m.ID) {
		t.Fatalf("owing 31 minutes after a failure = %v, want %s", got, m.ID)
	}
}

// TestMeetingTranscript fails if the meeting's transcript does not time
// each line from the earliest of its start and its sessions' starts, or
// does not tell its sessions' speakers apart.
func TestMeetingTranscript(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	if err := store.CreateSession("early", meetingClock.Add(-30*time.Second)); err != nil {
		t.Fatal(err)
	}
	m := openTestMeeting(t, store, meetingClock)
	for i, seg := range []struct {
		session string
		at      time.Duration
		text    string
	}{{"early", 0, "Hello."}, {"early", 90 * time.Second, "Wispr, start."}} {
		if err := store.AppendSegment(seg.session, transcribe.Segment{Speaker: i, Text: seg.text, Timestamp: meetingClock.Add(-30*time.Second + seg.at)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.EndSession("early", meetingClock.Add(2*time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession("late", meetingClock.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendSegment("late", transcribe.Segment{Speaker: 0, Text: "Back again.", Timestamp: meetingClock.Add(time.Hour + 5*time.Second)}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET speaker_names = '{"1":{"name":"Sami","confidence":"mentioned"}}' WHERE id = 'early'`); err != nil {
		t.Fatal(err)
	}
	text, err := store.MeetingTranscript(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"[0:00:00] Part 1, Speaker 0: Hello.", "[0:01:30] Part 1, Speaker 1: Wispr, start.", "[1:00:35] Part 2, Speaker 0: Back again."}
	if !slices.Equal(text.Lines, want) || !text.Origin.Equal(meetingClock.Add(-30*time.Second)) {
		t.Fatalf("lines = %q from %s, want %q from the first session's start", text.Lines, text.Origin, want)
	}
	if want := []string{"Part 1: Speaker 1 may be Sami (mentioned)"}; !slices.Equal(text.Speakers, want) {
		t.Fatalf("speakers = %q, want %q", text.Speakers, want)
	}
	last, err := store.MeetingLastSpeech(ctx, m.ID)
	if err != nil || !last.Equal(meetingClock.Add(time.Hour+5*time.Second)) {
		t.Fatalf("MeetingLastSpeech = %s, %v; want the late session's segment", last, err)
	}
	current, err := store.CurrentMeeting(ctx)
	if err != nil || current.ID != m.ID {
		t.Fatalf("CurrentMeeting = %s, %v; want %s", current.ID, err, m.ID)
	}
}

// TestCreateMeetingOver fails if the operator's meeting does not hold the
// ended sessions that started in its bounds, or is made over bounds that
// overlap another meeting or hold no session.
func TestCreateMeetingOver(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	for id, start := range map[string]time.Duration{"before": -time.Hour, "in-1": 0, "in-2": 20 * time.Minute, "after": time.Hour} {
		if err := store.CreateSession(id, meetingClock.Add(start)); err != nil {
			t.Fatal(err)
		}
		if err := store.EndSession(id, meetingClock.Add(start+10*time.Minute), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.CreateTestSession("test", meetingClock.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	m, err := store.CreateMeetingOver(ctx, meetingClock, meetingClock.Add(30*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.SessionIDs, []string{"in-1", "in-2"}) || m.EndAt == nil || m.EndReason != "" {
		t.Fatalf("operator meeting = %+v, want ended over in-1 and in-2 with no end reason", m)
	}
	if _, err := store.CreateMeetingOver(ctx, meetingClock.Add(29*time.Minute), meetingClock.Add(2*time.Hour)); !errors.Is(err, ErrMeetingOverlap) {
		t.Fatalf("overlapping bounds = %v, want ErrMeetingOverlap", err)
	}
	if _, err := store.CreateMeetingOver(ctx, meetingClock.Add(3*time.Hour), meetingClock.Add(4*time.Hour)); !errors.Is(err, ErrNoSessionsInBounds) {
		t.Fatalf("empty bounds = %v, want ErrNoSessionsInBounds", err)
	}
	day, err := store.MeetingsByDate(ctx, "2026-11-19")
	if err != nil || len(day) != 1 || day[0].ID != m.ID {
		t.Fatalf("MeetingsByDate = %+v, %v; want the one meeting", day, err)
	}
}

// TestMeetingSyncFollowsTheVersion fails if a record of a Drive sync of an
// older version is kept over the current one's.
func TestMeetingSyncFollowsTheVersion(t *testing.T) {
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
	if owing, err := store.MeetingsOwingSync(ctx); err != nil || len(owing) != 1 || owing[0].ID != m.ID {
		t.Fatalf("MeetingsOwingSync = %+v, %v", owing, err)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = 's1'`); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.MarkMeetingSynced(ctx, m.ID, version, "folder"); err != nil || ok {
		t.Fatalf("recording an older version's sync = %v, %v; want false", ok, err)
	}
	current := readMeeting(t, store, m.ID)
	if ok, err := store.MarkMeetingSynced(ctx, m.ID, current.NotesVersion, "folder"); err != nil || !ok {
		t.Fatalf("recording the current version's sync = %v, %v", ok, err)
	}
	if got := readMeeting(t, store, m.ID); got.SyncState != SyncStateSynced || got.GDriveFolderID != "folder" {
		t.Fatalf("meeting = %+v", got)
	}
	if owing, err := store.MeetingsOwingSync(ctx); err != nil || len(owing) != 0 {
		t.Fatalf("still owing a sync = %+v, %v", owing, err)
	}
}

// TestEachNotesVersionIsRecordedForItsAnnouncement fails if a version of a
// meeting's notes, the version a deletion empties included, gets no
// announcement record of its own when it is made; if a record does not keep
// the issue keys and the model of its version, or does not say whether it
// is a version a deletion emptied; if a newer version takes the place of an
// older one's record before Envoy has had it; if the records are not listed
// meeting by meeting in version order; if marking one version marks
// another; or if the meeting's envoy_publish_status stops being its current
// version's.
func TestEachNotesVersionIsRecordedForItsAnnouncement(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	storeNotes := func(id, model string, issues ...string) {
		t.Helper()
		generation, err := store.StartMeetingNotes(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.StoreMeetingNotesMadeBy(ctx, id, generation, "", model, &Notes{BottomLine: []string{"x"}, Issues: issues}); err != nil {
			t.Fatal(err)
		}
	}
	m := endedMeetingWith(t, store, "s1", "We met.")
	if err := store.AddMeetingIssue(ctx, m.ID, "OPS-7", MeetingIssueSpoken); err != nil {
		t.Fatal(err)
	}
	storeNotes(m.ID, "model-a", "OPS-8")
	if _, err := store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = 's1'`); err != nil {
		t.Fatal(err)
	}
	storeNotes(m.ID, "model-b")
	later := endedMeetingWith(t, store, "s2", "We met again.")
	storeNotes(later.ID, "model-c")

	type record struct {
		meeting  string
		version  int
		issues   string
		model    string
		emptied  bool
		status   string
		recorded bool
	}
	records := func(list []MeetingAnnouncement, err error) []record {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		got := []record{}
		for _, a := range list {
			got = append(got, record{a.MeetingID, a.NotesVersion, strings.Join(a.Issues, ","), a.SummaryModel, a.Emptied, a.Status, !a.CreatedAt.IsZero()})
		}
		return got
	}
	want := []record{
		{m.ID, 1, "OPS-7,OPS-8", "model-a", false, EnvoyPublishPending, true},
		{m.ID, 2, "OPS-7", "", true, EnvoyPublishPending, true},
		{m.ID, 3, "OPS-7", "model-b", false, EnvoyPublishPending, true},
		{later.ID, 1, "", "model-c", false, EnvoyPublishPending, true},
	}
	if got := records(store.PendingMeetingAnnouncements(ctx)); !slices.Equal(got, want) {
		t.Fatalf("pending announcements = %+v, want %+v", got, want)
	}

	if err := store.SetMeetingAnnouncementStatus(ctx, m.ID, 1, EnvoyPublishPublished); err != nil {
		t.Fatal(err)
	}
	if err := store.SetMeetingAnnouncementStatus(ctx, m.ID, 3, EnvoyPublishFailed); err != nil {
		t.Fatal(err)
	}
	if got := readMeeting(t, store, m.ID).EnvoyPublishStatus; got != EnvoyPublishFailed {
		t.Fatalf("the meeting's envoy_publish_status = %q, want version 3's %q", got, EnvoyPublishFailed)
	}
	want = []record{{m.ID, 2, "OPS-7", "", true, EnvoyPublishPending, true}, {m.ID, 3, "OPS-7", "model-b", false, EnvoyPublishFailed, true}}
	if got := records(store.PendingAnnouncementsOfMeeting(ctx, m.ID)); !slices.Equal(got, want) {
		t.Fatalf("pending announcements of %s = %+v, want %+v", m.ID, got, want)
	}
	for _, version := range []int{3, 2} {
		if err := store.SetMeetingAnnouncementStatus(ctx, m.ID, version, EnvoyPublishPublished); err != nil {
			t.Fatal(err)
		}
	}
	if got := readMeeting(t, store, m.ID).EnvoyPublishStatus; got != EnvoyPublishPublished {
		t.Fatalf("the meeting's envoy_publish_status = %q, want %q", got, EnvoyPublishPublished)
	}
	if got := records(store.PendingAnnouncementsOfMeeting(ctx, m.ID)); len(got) != 0 {
		t.Fatalf("pending announcements of %s once each is published = %+v, want none", m.ID, got)
	}
	if err := store.SetMeetingAnnouncementStatus(ctx, m.ID, 4, EnvoyPublishPublished); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("marking a version never made = %v, want sql.ErrNoRows", err)
	}
}

// TestStoredNotesSetAnUnsettledItemsOwnerAndDate fails if a notes version
// that gives an action item no owner or no date leaves the owner or date
// that an earlier version or a live record gave it while the item is
// neither settled nor filed: a deletion can remove the words that named
// them. It also fails if the version changes a settled item's owner or
// date.
func TestStoredNotesSetAnUnsettledItemsOwnerAndDate(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := endedMeetingWith(t, store, "s1", "We met.")
	open, err := store.RecordItem(ctx, m.ID, Item{Kind: ItemAction, Text: "Book the review room", Owner: "Ben", Due: "Friday"})
	if err != nil {
		t.Fatal(err)
	}
	settled, err := store.RecordItem(ctx, m.ID, Item{Kind: ItemAction, Text: "Send the agenda", Owner: "Ada", Due: "Monday"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SettleItem(ctx, settled, "Ada", "Monday", meetingClock.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	generation, err := store.StartMeetingNotes(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreMeetingNotes(ctx, m.ID, generation, "", &Notes{
		ActionItems: []NotesActionItem{{ItemID: open, Text: "Book the review room"}, {ItemID: settled, Text: "Send the agenda"}},
	}); err != nil {
		t.Fatal(err)
	}
	if got := itemByID(t, store, m.ID, open); got.Owner != "" || got.Due != "" {
		t.Errorf("unsettled item after a version with no owner or date = %+v, want both empty", got)
	}
	if got := itemByID(t, store, m.ID, settled); got.Owner != "Ada" || got.Due != "Monday" {
		t.Errorf("settled item = %+v, want its owner Ada and date Monday kept", got)
	}
	actions := notesOf(t, store, m.ID).ActionItems
	if len(actions) != 2 || actions[0].Owner != "" || actions[0].Due != "" || actions[1].Owner != "Ada" || actions[1].Due != "Monday" {
		t.Errorf("the notes' action items = %+v, want the unsettled one with no owner or date and the settled one's kept", actions)
	}
}

// TestRecordMeetingFolder fails if a meeting's Drive folder is not kept
// before its first upload, is replaced by a second folder, or an unknown
// meeting takes one.
func TestRecordMeetingFolder(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := endedMeetingWith(t, store, "s1", "We met.")
	if err := store.RecordMeetingFolder(ctx, m.ID, "first"); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordMeetingFolder(ctx, m.ID, "second"); err != nil {
		t.Fatal(err)
	}
	if got := readMeeting(t, store, m.ID).GDriveFolderID; got != "first" {
		t.Fatalf("folder = %q, want the first one kept", got)
	}
	if err := store.RecordMeetingFolder(ctx, "no-such-meeting", "x"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("an unknown meeting = %v, want sql.ErrNoRows", err)
	}
}

// TestMeetingsOwingNoteTargets fails if a meeting with a notes version an
// asked-for issue lacks is not listed, is still listed once that version is
// written there, or is listed for a version a deletion emptied; or if an
// issue whose notes were withdrawn is owed further notes, or is not owed the
// one version saying so after it had notes, until that is written.
func TestMeetingsOwingNoteTargets(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	owing := func() []string {
		t.Helper()
		meetings, err := store.MeetingsOwingNoteTargets(ctx)
		if err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for i := range meetings {
			ids = append(ids, meetings[i].ID)
		}
		return ids
	}
	storeNotes := func(id string) int {
		t.Helper()
		generation, err := store.StartMeetingNotes(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		version, err := store.StoreMeetingNotes(ctx, id, generation, "", &Notes{BottomLine: []string{"x"}})
		if err != nil {
			t.Fatal(err)
		}
		return version
	}
	m := endedMeetingWith(t, store, "s1", "We met.")
	slug := "meeting-" + meetingClock.Format("2006-01-02")
	if err := store.AddNoteTarget(ctx, m.ID, "OPS-12", "Ada", meetingClock, nil); err != nil {
		t.Fatal(err)
	}
	if got := owing(); len(got) != 0 {
		t.Fatalf("owing before any notes = %v, want none", got)
	}
	version := storeNotes(m.ID)
	if got := owing(); !slices.Equal(got, []string{m.ID}) {
		t.Fatalf("owing after version %d = %v, want %s", version, got, m.ID)
	}
	if err := store.MarkNoteWritten(ctx, m.ID, "OPS-12", slug, version); err != nil {
		t.Fatal(err)
	}
	if got := owing(); len(got) != 0 {
		t.Fatalf("owing once the version is written = %v, want none", got)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = 's1'`); err != nil {
		t.Fatal(err)
	}
	if emptied := readMeeting(t, store, m.ID); emptied.NotesVersion != version+1 || emptied.NotesJSON != "" {
		t.Fatalf("control: the deletion made no emptied version: %+v", emptied)
	}
	if got := owing(); len(got) != 0 {
		t.Fatalf("owing for the emptied version = %v, want none", got)
	}
	storeNotes(m.ID)
	if got := owing(); !slices.Equal(got, []string{m.ID}) {
		t.Fatalf("owing after the next version = %v, want %s", got, m.ID)
	}

	if err := store.RemoveNoteTarget(ctx, m.ID, "OPS-12", "Ben", meetingClock.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := owing(); !slices.Equal(got, []string{m.ID}) {
		t.Fatalf("owing after the withdrawal of notes it had = %v, want %s for the withdrawal", got, m.ID)
	}
	if err := store.MarkNoteWithdrawalWritten(ctx, m.ID, "OPS-12", slug); err != nil {
		t.Fatal(err)
	}
	if got := owing(); len(got) != 0 {
		t.Fatalf("owing once the withdrawal is written = %v, want none", got)
	}
	targets, err := store.NoteTargets(ctx, m.ID)
	if err != nil || len(targets) != 1 || !targets[0].WithdrawalWritten || targets[0].WithdrawnBy != "Ben" {
		t.Fatalf("NoteTargets = %+v, %v; want OPS-12 withdrawn by Ben, its withdrawal written", targets, err)
	}
	storeNotes(m.ID)
	if got := owing(); len(got) != 0 {
		t.Fatalf("owing a version after the withdrawal = %v, want none", got)
	}

	if err := store.AddNoteTarget(ctx, m.ID, "OPS-13", "Ada", meetingClock, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveNoteTarget(ctx, m.ID, "OPS-13", "Ada", meetingClock); err != nil {
		t.Fatal(err)
	}
	if got := owing(); len(got) != 0 {
		t.Fatalf("owing for an issue withdrawn before it had notes = %v, want none", got)
	}
	if err := store.MarkNoteWithdrawalWritten(ctx, m.ID, "OPS-12", "meeting-1999-01-01"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("MarkNoteWithdrawalWritten of another document = %v, want sql.ErrNoRows", err)
	}
}

// TestNotesTime fails if a notes time does not read back as written, or a
// time in another form is read.
func TestNotesTime(t *testing.T) {
	for _, d := range []time.Duration{0, 59 * time.Second, time.Hour + 2*time.Minute + 3*time.Second, 11 * time.Hour} {
		if got, ok := ParseNotesTime(FormatNotesTime(d)); !ok || got != d {
			t.Errorf("ParseNotesTime(FormatNotesTime(%s)) = %s, %v", d, got, ok)
		}
	}
	if got := FormatNotesTime(-time.Second); got != "0:00:00" {
		t.Errorf("FormatNotesTime(-1s) = %q", got)
	}
	for _, bad := range []string{"", "12:30", "0:60:00", "1:2:03", "a:00:00", "0:00:00 "} {
		if _, ok := ParseNotesTime(bad); ok {
			t.Errorf("ParseNotesTime(%q) read a time", bad)
		}
	}
}
