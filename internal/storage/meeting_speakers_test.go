package storage

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// proposalMeeting is a store holding an ended meeting of session "live"
// (live segments of speakers 0, 1 and 2, its summary's map naming speaker 0
// Wen, speaker 2's line carrying the confirmed name Dana) and session
// "refined" (refined words of speakers 0 and 1, no names), both synced to
// Drive. It returns the meeting.
func proposalMeeting(t *testing.T, store *SQLiteStore) Meeting {
	t.Helper()
	m := openTestMeeting(t, store, meetingClock)
	voiceSession(t, store, "live", meetingClock.Add(time.Minute), meetingClock.Add(5*time.Minute), "", []transcribe.Segment{
		{Speaker: 0, Text: "Morning, all.", StartTime: 0, EndTime: 1},
		{Speaker: 1, Text: "I can take the load test.", StartTime: 1, EndTime: 2},
		{Speaker: 2, Text: "Sounds right.", StartTime: 2, EndTime: 3},
	}, `{"0":{"name":"Wen","confidence":"mentioned"}}`)
	if _, err := store.DB().Exec(`UPDATE segments SET speaker_name = 'Dana' WHERE session_id = 'live' AND speaker = 2`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Canonicalize("live"); err != nil {
		t.Fatal(err)
	}
	voiceSession(t, store, "refined", meetingClock.Add(6*time.Minute), meetingClock.Add(9*time.Minute), "r.mp3", nil, "{}")
	refineVoiceSession(t, store, "refined", []RefinedWord{
		{RecordingPath: "r.mp3", RecordingSHA256: "hr", Ordinal: 0, Text: "Ship", Speaker: 0, Start: 0, End: 0.3},
		{RecordingPath: "r.mp3", RecordingSHA256: "hr", Ordinal: 1, Text: "it.", Speaker: 0, Start: 0.3, End: 0.6},
		{RecordingPath: "r.mp3", RecordingSHA256: "hr", Ordinal: 2, Text: "Agreed.", Speaker: 1, Start: 2, End: 2.5},
	})
	if err := store.CloseMeeting(t.Context(), m.ID, meetingClock.Add(20*time.Minute), MeetingEndSilence); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET sync_status = ?, sync_state = ? WHERE id IN ('live', 'refined')`, SyncSynced, SyncStateSynced); err != nil {
		t.Fatal(err)
	}
	return readMeeting(t, store, m.ID)
}

func speakerNotes(proposals ...SpeakerProposal) *Notes {
	return &Notes{BottomLine: []string{"One.", "Two.", "Three."}, Speakers: proposals}
}

// speakerMapEntries reads session id's speaker map.
func speakerMapEntries(t *testing.T, store *SQLiteStore, id string) map[string]SpeakerMapEntry {
	t.Helper()
	var entries map[string]SpeakerMapEntry
	if err := json.Unmarshal([]byte(speakerMapOf(t, store, id)), &entries); err != nil {
		t.Fatalf("%s's speaker map does not parse: %v", id, err)
	}
	return entries
}

// namesOf is each segment and refined word of session id as "kind
// speaker:name", "?" after a proposed name.
func namesOf(t *testing.T, store *SQLiteStore, id string) []string {
	t.Helper()
	var names []string
	for _, row := range voiceRows(t, store, id) {
		name := row.name
		if row.proposed {
			name += "?"
		}
		names = append(names, strings.Fields(row.kept)[0]+" "+strconv.Itoa(row.speaker)+":"+name)
	}
	return names
}

func syncStatusOf(t *testing.T, store *SQLiteStore, id string) string {
	t.Helper()
	session, err := store.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	return session.SyncStatus
}

var priya = SpeakerProposal{
	Part: 1, Speaker: 1, Name: "Priya", HowNamed: NamedAttendeeNotes,
	Source: "dispatch://OPS-41/comment/c-1", Evidence: "Tomas's note gives Priya the load test, which this voice takes on.",
}

// TestStoreMeetingNotesProposesSpeakerNames fails if the speaker names a
// notes run proposes are not, in the same transaction as the notes: each
// member session's speaker map, with how each was named, its source and its
// evidence, in place of the map the session's summary gave; the proposed
// name of each of that speaker's segments and refined words, a confirmed name
// kept; the session's transcript under those names, owed again to Drive; and
// replaced, cleared or kept unchanged by the next version as it proposes. It
// also fails if a proposal for a part or a speaker the meeting does not have
// is kept, if the notes' own JSON holds a proposal (per-voice data, which
// R6 deletes, while the notes stay), or if stale notes change a name.
func TestStoreMeetingNotesProposesSpeakerNames(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := proposalMeeting(t, store)
	tomas := SpeakerProposal{Part: 2, Speaker: 0, Name: "Tomas", HowNamed: NamedMentioned, Evidence: "Called by name at 0:06:10."}

	if _, err := store.StoreMeetingNotes(ctx, m.ID, m.Generation, "", speakerNotes(
		priya, tomas,
		SpeakerProposal{Part: 1, Speaker: 2, Name: "Wen", HowNamed: NamedInferred, Evidence: "Answers the question put to Wen."},
		SpeakerProposal{Part: 3, Speaker: 0, Name: "Nobody", HowNamed: NamedInferred, Evidence: "No such part."},
		SpeakerProposal{Part: 1, Speaker: 7, Name: "Ghost", HowNamed: NamedInferred, Evidence: "No such speaker."},
	)); err != nil {
		t.Fatalf("StoreMeetingNotes: %v", err)
	}

	wantNames := map[string][]string{
		"live":    {"segment 0:", "segment 1:Priya?", "segment 2:Dana"},
		"refined": {"segment 0:Tomas?", "segment 1:", "word 0:Tomas?", "word 0:Tomas?", "word 1:"},
	}
	for id, want := range wantNames {
		if got := namesOf(t, store, id); !slices.Equal(got, want) {
			t.Errorf("%s's lines = %q, want %q", id, got, want)
		}
	}
	live := speakerMapEntries(t, store, "live")
	if len(live) != 2 || live["1"] != (SpeakerMapEntry{Name: "Priya", Confidence: NamedAttendeeNotes, Source: priya.Source, Evidence: priya.Evidence}) || live["2"].Name != "Wen" {
		t.Errorf("live's speaker map = %+v, want Priya for 1 with her source and evidence and Wen for 2, the summary's Wen for 0 and the unknown speaker 7 gone", live)
	}
	if refined := speakerMapEntries(t, store, "refined"); len(refined) != 1 || refined["0"].Name != "Tomas" || refined["0"].Evidence != tomas.Evidence {
		t.Errorf("refined's speaker map = %+v, want Tomas for 0 with his evidence", refined)
	}
	wantCanonical := map[string]string{
		"live":    "Speaker 0: Morning, all.\nPriya (proposed): I can take the load test.\nDana: Sounds right.\n",
		"refined": "Tomas (proposed): Ship it.\nSpeaker 1: Agreed.\n",
	}
	for id, want := range wantCanonical {
		if got := canonicalOf(t, store, id); got != want {
			t.Errorf("%s's canonical transcript = %q, want %q", id, got, want)
		}
		if got := syncStatusOf(t, store, id); got != SyncPending {
			t.Errorf("%s's sync status = %q, want %q: Drive's transcript lacks the names", id, got, SyncPending)
		}
	}
	if notes := readMeeting(t, store, m.ID).NotesJSON; strings.Contains(notes, "Priya") || strings.Contains(notes, "Tomas") {
		t.Errorf("the notes' JSON holds a proposed speaker name: %s", notes)
	}

	if _, err := store.DB().Exec(`UPDATE sessions SET sync_status = ?, sync_state = ? WHERE id IN ('live', 'refined')`, SyncSynced, SyncStateSynced); err != nil {
		t.Fatal(err)
	}
	moved := SpeakerProposal{Part: 1, Speaker: 1, Name: "Tomas", HowNamed: NamedInferred, Evidence: "Speaks for the load test team."}
	if _, err := store.StoreMeetingNotes(ctx, m.ID, m.Generation, "", speakerNotes(moved, SpeakerProposal{Part: 1, Speaker: 2, Name: "Wen", HowNamed: NamedInferred, Evidence: "Answers the question put to Wen."})); err != nil {
		t.Fatalf("StoreMeetingNotes, second version: %v", err)
	}
	wantNames = map[string][]string{
		"live":    {"segment 0:", "segment 1:Tomas?", "segment 2:Dana"},
		"refined": {"segment 0:", "segment 1:", "word 0:", "word 0:", "word 1:"},
	}
	for id, want := range wantNames {
		if got := namesOf(t, store, id); !slices.Equal(got, want) {
			t.Errorf("after the second version, %s's lines = %q, want %q", id, got, want)
		}
	}
	if got := speakerMapOf(t, store, "refined"); got != "{}" {
		t.Errorf("after the second version, refined's speaker map = %q, want {}", got)
	}
	if got := canonicalOf(t, store, "refined"); got != "Ship it. Agreed." {
		t.Errorf("after the second version, refined's canonical transcript = %q, want its refined words alone", got)
	}
	if got := syncStatusOf(t, store, "refined"); got != SyncPending {
		t.Errorf("after the second version, refined's sync status = %q, want %q", got, SyncPending)
	}

	before := namesOf(t, store, "live")
	if _, err := store.StoreMeetingNotes(ctx, m.ID, m.Generation+1, "", speakerNotes(priya)); !errors.Is(err, ErrMeetingNotesStale) {
		t.Fatalf("stale notes stored with %v, want ErrMeetingNotesStale", err)
	}
	if got := namesOf(t, store, "live"); !slices.Equal(got, before) {
		t.Errorf("stale notes changed live's lines to %q, want %q", got, before)
	}
}

// TestMeetingTranscriptAsksForNamesByNumber fails if the transcript a notes
// run reads labels a line by a name proposed for its speaker number rather
// than by the number (so the run could not propose that voice's name
// again), or drops the name, source and evidence of each proposal from the
// speaker names it lists; or labels by number a line whose number was erased
// or whose name is confirmed.
func TestMeetingTranscriptAsksForNamesByNumber(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := proposalMeeting(t, store)
	if _, err := store.StoreMeetingNotes(ctx, m.ID, m.Generation, "", speakerNotes(priya)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE segments SET speaker = -1 WHERE session_id = 'refined' AND speaker = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE segments SET speaker_name = 'Tomas', speaker_name_proposed = 1 WHERE session_id = 'refined' AND speaker = -1`); err != nil {
		t.Fatal(err)
	}
	text, err := store.MeetingTranscript(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"[0:01:00] Part 1, Speaker 0: Morning, all.",
		"[0:01:01] Part 1, Speaker 1: I can take the load test.",
		"[0:01:02] Part 1, Dana: Sounds right.",
		"[0:06:00] Part 2, Speaker 0: Ship it.",
		"[0:06:02] Part 2, Tomas (proposed): Agreed.",
	}
	if !slices.Equal(text.Lines, want) {
		t.Errorf("lines = %q, want %q", text.Lines, want)
	}
	wantSpeakers := []string{"Part 1: Speaker 1 may be Priya (attendee_notes, from dispatch://OPS-41/comment/c-1: Tomas's note gives Priya the load test, which this voice takes on.)"}
	if !slices.Equal(text.Speakers, wantSpeakers) {
		t.Errorf("speakers = %q, want %q", text.Speakers, wantSpeakers)
	}
}

// TestASessionSummaryKeepsTheMeetingRunsNames fails if a session's summary,
// stored after its meeting's notes run, puts its own speaker map in place of
// the run's: the map with the run's evidence, or the empty map of a session
// in which the run named nobody. It also fails if a session outside any
// meeting, or in a meeting whose current notes are not made, does not take
// its summary's map; or if a summary stored with no read of the text it was
// made from (UpdateSummaryAtGeneration, as the repair of a stored summary
// stores one) changes any session's map.
func TestASessionSummaryKeepsTheMeetingRunsNames(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := proposalMeeting(t, store)
	voiceSession(t, store, "outside", meetingClock.Add(time.Hour), meetingClock.Add(70*time.Minute), "", []transcribe.Segment{
		{Speaker: 0, Text: "Later on.", StartTime: 0, EndTime: 1},
	}, "{}")
	if _, err := store.StoreMeetingNotes(ctx, m.ID, m.Generation, "", speakerNotes(priya)); err != nil {
		t.Fatal(err)
	}
	zed := `{"1":{"name":"Zed","confidence":"inferred"}}`
	summarize := func(id string) {
		t.Helper()
		_, _, read, err := store.CanonicalizeForSummary(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.UpdateSummaryAtRead(id, "Load test", "We planned the load test.", SummaryCompleted, "default", zed, "a-model", read); err != nil {
			t.Fatalf("UpdateSummaryAtRead(%s): %v", id, err)
		}
	}
	run := map[string]string{"live": speakerMapOf(t, store, "live"), "refined": speakerMapOf(t, store, "refined")}
	if run["refined"] != "{}" {
		t.Fatalf("control: the run named nobody in refined, whose map is %s", run["refined"])
	}
	for id, want := range run {
		summarize(id)
		session, err := store.GetSession(id)
		if err != nil {
			t.Fatal(err)
		}
		if session.SpeakerNames != want || session.Summary != "We planned the load test." {
			t.Errorf("after %s's summary, its map = %s and summary %q; want the run's map %s beside the new summary", id, session.SpeakerNames, session.Summary, want)
		}
	}

	summarize("outside")
	if got := speakerMapOf(t, store, "outside"); got != zed {
		t.Errorf("a session outside any meeting has map %s after its summary, want the summary's %s", got, zed)
	}
	if _, err := store.DB().Exec(`UPDATE meetings SET names_generation = -1 WHERE id = ?`, m.ID); err != nil {
		t.Fatal(err)
	}
	summarize("live")
	if got := speakerMapOf(t, store, "live"); got != zed {
		t.Errorf("in a meeting whose notes no naming run made, live has map %s after its summary, want the summary's %s", got, zed)
	}
	const uma = `{"0":{"name":"Uma","confidence":"mentioned"}}`
	for _, id := range []string{"live", "outside"} {
		generation, err := store.DeletionGeneration(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.UpdateSummaryAtGeneration(id, "Load test", "We planned the load test again.", SummaryCompleted, "default", uma, "a-model", generation); err != nil {
			t.Fatalf("UpdateSummaryAtGeneration(%s): %v", id, err)
		}
		if session, err := store.GetSession(id); err != nil || session.SpeakerNames != zed || session.Summary != "We planned the load test again." {
			t.Errorf("after a summary stored with no read, %s has map %s and summary %q (%v); want map %s beside the new summary", id, session.SpeakerNames, session.Summary, err, zed)
		}
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1, summary_generation = summary_generation + 1 WHERE id = 'refined'`); err != nil {
		t.Fatal(err)
	}
	summarize("refined")
	if got := speakerMapOf(t, store, "refined"); got != zed {
		t.Errorf("after a deletion emptied the meeting's notes, refined has map %s after its summary, want the summary's %s", got, zed)
	}
}

// TestARefinementOwesTheMeetingNewNames fails if a refinement of a member
// session, published after its meeting's notes, leaves the meeting at its
// generation, or leaves the session's speaker map: the refinement numbers the
// voices anew, so the names proposed for the old numbers must not reach the
// next run, and notes made before it must not be stored. It also fails if a
// summary made from the session's text before the refinement is stored after
// it, online or as a batch job's result, also when a read of the new numbers
// came between; or if one made from the new numbers is not stored with its
// map.
func TestARefinementOwesTheMeetingNewNames(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := proposalMeeting(t, store)
	tomas := SpeakerProposal{Part: 2, Speaker: 0, Name: "Tomas", HowNamed: NamedMentioned, Evidence: "Called by name at 0:06:10."}
	if _, err := store.StoreMeetingNotes(ctx, m.ID, m.Generation, "", speakerNotes(priya, tomas)); err != nil {
		t.Fatal(err)
	}
	claimOf := func() (SummaryRead, SummaryClaim) {
		t.Helper()
		_, _, read, err := store.CanonicalizeForSummary("refined")
		if err != nil {
			t.Fatal(err)
		}
		attempt, err := store.StartSummary("refined")
		if err != nil {
			t.Fatal(err)
		}
		return read, SummaryClaim{Generation: read.Generation, Revision: read.Revision, Attempt: attempt}
	}
	lateRead, lateClaim := claimOf()
	refineVoiceSession(t, store, "refined", []RefinedWord{
		{RecordingPath: "r.mp3", RecordingSHA256: "hr", Ordinal: 0, Text: "Ship", Speaker: 1, Start: 0, End: 0.3},
		{RecordingPath: "r.mp3", RecordingSHA256: "hr", Ordinal: 1, Text: "it.", Speaker: 1, Start: 0.3, End: 0.6},
		{RecordingPath: "r.mp3", RecordingSHA256: "hr", Ordinal: 2, Text: "Agreed.", Speaker: 0, Start: 2, End: 2.5},
	})
	after := readMeeting(t, store, m.ID)
	if after.Generation != m.Generation+1 || after.NotesStatus != NotesPending || after.NotesJSON != "" {
		t.Fatalf("after a member session's refinement the meeting is at generation %d, notes %s, %q; want generation %d and its notes owed again",
			after.Generation, after.NotesStatus, after.NotesJSON, m.Generation+1)
	}
	if got := speakerMapOf(t, store, "refined"); got != "{}" {
		t.Errorf("after its refinement, refined's speaker map = %s, want {}: its numbers are the old ones", got)
	}
	// A preset's test reads the new numbers before the late summaries store.
	if _, _, _, err := store.CanonicalizeForSummary("refined"); err != nil {
		t.Fatal(err)
	}
	summarize := func(names string, write func(names string) error) Session {
		t.Helper()
		if err := write(names); err != nil {
			t.Fatalf("store the summary: %v", err)
		}
		session, err := store.GetSession("refined")
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	online := func(read SummaryRead) func(string) error {
		return func(names string) error {
			return store.UpdateSummaryAtRead("refined", "Ship it", "We agreed to ship.", SummaryCompleted, "default", names, "a-model", read)
		}
	}
	batch := func(claim SummaryClaim) func(string) error {
		return func(names string) error {
			return store.UpdateSummaryAtClaim("refined", "Ship it", "We agreed to ship.", SummaryCompleted, "default", names, "a-model", claim)
		}
	}
	const wen = `{"0":{"name":"Wen","confidence":"mentioned"}}`
	for name, write := range map[string]func(string) error{"online": online(lateRead), "batch": batch(lateClaim)} {
		if err := write(wen); !errors.Is(err, ErrSummaryRevisionMoved) {
			t.Errorf("a summary made before refined's refinement (%s) stored with %v, want ErrSummaryRevisionMoved", name, err)
		}
		if got := speakerMapOf(t, store, "refined"); got != "{}" {
			t.Errorf("after a summary made before refined's refinement (%s), its map = %s, want {}", name, got)
		}
	}
	text, err := store.MeetingTranscript(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(text.Speakers, func(line string) bool {
		return strings.Contains(line, "may be Tomas") || strings.Contains(line, "may be Wen")
	}) {
		t.Errorf("the next run reads the old numbers' names: %q", text.Speakers)
	}
	if _, err := store.StoreMeetingNotes(ctx, m.ID, m.Generation, "", speakerNotes(priya)); !errors.Is(err, ErrMeetingNotesStale) {
		t.Fatalf("notes made before the refinement stored with %v, want ErrMeetingNotesStale", err)
	}
	freshRead, _ := claimOf()
	const yara = `{"1":{"name":"Yara","confidence":"mentioned"}}`
	if fresh := summarize(yara, online(freshRead)); fresh.SpeakerNames != yara {
		t.Errorf("a summary made from refined's new numbers left map %s, want its own %s", fresh.SpeakerNames, yara)
	}
	_, freshClaim := claimOf()
	const xan = `{"0":{"name":"Xan","confidence":"mentioned"}}`
	if fresh := summarize(xan, batch(freshClaim)); fresh.SpeakerNames != xan {
		t.Errorf("a batch job's summary of refined's new numbers left map %s, want its own %s", fresh.SpeakerNames, xan)
	}
}

// TestNotesDocuments fails if the documents Ghost Wispr writes a meeting's
// notes in on an issue are not each listed once, whichever meeting asked,
// or if one on another issue is.
func TestNotesDocuments(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	first := endedMeetingWith(t, store, "s1", "Hello.")
	second := openTestMeeting(t, store, meetingClock.Add(30*time.Minute))
	for _, target := range []struct {
		meeting, key string
	}{{first.ID, "OPS-41"}, {second.ID, "OPS-41"}, {second.ID, "OPS-9"}, {first.ID, "OPS-41"}} {
		if err := store.AddNoteTarget(ctx, target.meeting, target.key, "Priya", meetingClock); err != nil {
			t.Fatal(err)
		}
	}
	got, err := store.NotesDocuments(ctx, "ops-41")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"meeting-2026-11-19", "meeting-2026-11-19-2"}; !slices.Equal(got, want) {
		t.Errorf("NotesDocuments(OPS-41) = %q, want %q", got, want)
	}
}
