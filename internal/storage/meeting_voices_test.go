package storage

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// voiceMapMark stands in a speaker map entry for the map's own bytes: it is
// in the map alone, never in a line's name, so a file that holds it holds a
// speaker map.
const voiceMapMark = "voice-map-mark-5b1f"

// voiceSession creates session id at at, which joins the meeting open then,
// with live segments segs, ends it at end with recording audio ("" for
// none), and gives it speaker map names.
func voiceSession(t *testing.T, store *SQLiteStore, id string, at, end time.Time, audio string, segs []transcribe.Segment, names string) {
	t.Helper()
	if err := store.CreateSession(id, at); err != nil {
		t.Fatal(err)
	}
	for i := range segs {
		segs[i].Timestamp = at.Add(time.Duration(segs[i].StartTime * float64(time.Second)))
		if err := store.AppendSegment(id, segs[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.EndSession(id, end, audio, ""); err != nil {
		t.Fatal(err)
	}
	setSpeakerMap(t, store, id, names)
}

// setSpeakerMap gives session id speaker map names, as a summary does.
func setSpeakerMap(t *testing.T, store *SQLiteStore, id, names string) {
	t.Helper()
	if _, err := store.DB().Exec(`UPDATE sessions SET speaker_names = ? WHERE id = ?`, names, id); err != nil {
		t.Fatal(err)
	}
}

// refineVoiceSession publishes words as session id's refinement.
func refineVoiceSession(t *testing.T, store *SQLiteStore, id string, words []RefinedWord) {
	t.Helper()
	if _, err := store.PublishRefinementAtGeneration(id, RefinedTranscript(words), "nova-3", words, BuildRefinedSegments(words), 0); err != nil {
		t.Fatalf("refine %s: %v", id, err)
	}
}

func canonicalOf(t *testing.T, store *SQLiteStore, id string) string {
	t.Helper()
	session, err := store.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	return session.CanonicalTranscript
}

func speakerMapOf(t *testing.T, store *SQLiteStore, id string) string {
	t.Helper()
	session, err := store.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	return session.SpeakerNames
}

// voiceRow is a segment or refined word of a session as the erase may
// change it: its speaker number and name, beside what it must keep.
type voiceRow struct {
	kept     string
	speaker  int
	name     string
	proposed bool
}

// voiceRows reads every segment and refined word of session id, in a fixed
// order.
func voiceRows(t *testing.T, store *SQLiteStore, id string) []voiceRow {
	t.Helper()
	var rows []voiceRow
	segments, err := getSegments(store.DB(), id)
	if err != nil {
		t.Fatal(err)
	}
	for i := range segments {
		s := &segments[i]
		rows = append(rows, voiceRow{
			kept:    fmt.Sprintf("segment %d %q at %s, %g-%g s, revision %d", s.ID, s.Text, s.Timestamp.Format(time.RFC3339Nano), s.StartTime, s.EndTime, s.TranscriptRevision),
			speaker: s.Speaker, name: s.SpeakerName, proposed: s.SpeakerNameProposed,
		})
	}
	var revision int
	if err := store.DB().QueryRow(`SELECT refined_revision FROM sessions WHERE id = ?`, id).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	words, err := refinedWords(store.DB(), id, revision)
	if err != nil {
		t.Fatal(err)
	}
	for i := range words {
		w := &words[i]
		rows = append(rows, voiceRow{
			kept:    fmt.Sprintf("word %d %q, %g-%g s", w.Ordinal, w.Text, w.Start, w.End),
			speaker: w.Speaker, name: w.SpeakerName, proposed: w.SpeakerNameProposed,
		})
	}
	return rows
}

// voiceMeeting is a store holding an ended meeting of sessions "a" (refined,
// its map naming speakers 0 and 1, not 2), "b" (live segments, its map naming
// speaker 0), and "c", the merge of "c1" (refined) and "c2" (live, no
// recording); a session "x" before it, outside any meeting; and a later
// meeting of session "y". Every one has speaker numbers and a speaker map; a
// refined session's is given after its refinement, which clears a member
// session's map, as its summary gives it after the refinement.
// It returns the store and the first meeting's end.
func voiceMeeting(t *testing.T, store *SQLiteStore) time.Time {
	t.Helper()
	ctx := t.Context()
	start := meetingClock
	sami := `{"0":{"name":"Sami","confidence":"mentioned"}}`

	voiceSession(t, store, "x", start.Add(-2*time.Hour), start.Add(-time.Hour), "", []transcribe.Segment{{Speaker: 0, Text: "Outside words.", StartTime: 0, EndTime: 1}}, sami)
	if _, _, err := store.Canonicalize("x"); err != nil {
		t.Fatal(err)
	}

	m := openTestMeeting(t, store, start)
	voiceSession(t, store, "a", start.Add(time.Minute), start.Add(10*time.Minute), "a.mp3", nil, "{}")
	refineVoiceSession(t, store, "a", []RefinedWord{
		{RecordingPath: "a.mp3", RecordingSHA256: "ha", Ordinal: 0, Text: "Hello", Speaker: 0, Start: 0, End: 0.3},
		{RecordingPath: "a.mp3", RecordingSHA256: "ha", Ordinal: 1, Text: "there.", Speaker: 0, Start: 0.3, End: 0.6},
		{RecordingPath: "a.mp3", RecordingSHA256: "ha", Ordinal: 2, Text: "We", Speaker: 1, Start: 1, End: 1.2},
		{RecordingPath: "a.mp3", RecordingSHA256: "ha", Ordinal: 3, Text: "ship", Speaker: 1, Start: 1.2, End: 1.4},
		{RecordingPath: "a.mp3", RecordingSHA256: "ha", Ordinal: 4, Text: "Friday.", Speaker: 1, Start: 1.4, End: 1.8},
		{RecordingPath: "a.mp3", RecordingSHA256: "ha", Ordinal: 5, Text: "Who", Speaker: 2, Start: 2.5, End: 2.7},
		{RecordingPath: "a.mp3", RecordingSHA256: "ha", Ordinal: 6, Text: "knows.", Speaker: 2, Start: 2.7, End: 3},
	})
	setSpeakerMap(t, store, "a", `{"0":{"name":"Sami","confidence":"mentioned"},"1":{"name":"Aditya","confidence":"inferred"}}`)
	voiceSession(t, store, "b", start.Add(2*time.Minute), start.Add(11*time.Minute), "", []transcribe.Segment{
		{Speaker: 0, Text: "Good morning.", StartTime: 0, EndTime: 1},
		{Speaker: 1, Text: "Morning.", StartTime: 1, EndTime: 2},
		{Speaker: -1, Text: "Coffee?", StartTime: 2, EndTime: 3},
	}, sami)
	if _, _, err := store.Canonicalize("b"); err != nil {
		t.Fatal(err)
	}
	voiceSession(t, store, "c2", start.Add(4*time.Minute), start.Add(12*time.Minute), "", []transcribe.Segment{{Speaker: 1, Text: "Sounds good.", StartTime: 0, EndTime: 1}}, "{}")
	voiceSession(t, store, "c1", start.Add(3*time.Minute), start.Add(12*time.Minute), "c1.mp3", nil, "{}")
	refineVoiceSession(t, store, "c1", []RefinedWord{
		{RecordingPath: "c1.mp3", RecordingSHA256: "hc", Ordinal: 0, Text: "Let's", Speaker: 0, Start: 0, End: 0.4},
		{RecordingPath: "c1.mp3", RecordingSHA256: "hc", Ordinal: 1, Text: "merge.", Speaker: 0, Start: 0.4, End: 0.9},
	})
	setSpeakerMap(t, store, "c1", `{"0":{"name":"Ben","confidence":"mentioned"}}`)
	if err := store.MergeSessions("c", []string{"c1", "c2"}, start.Add(3*time.Minute), start.Add(12*time.Minute)); err != nil {
		t.Fatal(err)
	}
	setSpeakerMap(t, store, "c", `{"0":{"name":"Ben","confidence":"mentioned"},"1":{"name":"Chloe","confidence":"inferred"}}`)
	if _, _, err := store.Canonicalize("c"); err != nil {
		t.Fatal(err)
	}
	end := start.Add(time.Hour)
	if err := store.CloseMeeting(ctx, m.ID, end, MeetingEndSilence); err != nil {
		t.Fatal(err)
	}

	later := openTestMeeting(t, store, end.Add(24*time.Hour))
	voiceSession(t, store, "y", end.Add(24*time.Hour+time.Minute), end.Add(25*time.Hour), "", []transcribe.Segment{{Speaker: 0, Text: "Later words.", StartTime: 0, EndTime: 1}}, sami)
	if _, _, err := store.Canonicalize("y"); err != nil {
		t.Fatal(err)
	}
	if err := store.CloseMeeting(ctx, later.ID, end.Add(26*time.Hour), MeetingEndWrapup); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "x"} {
		if err := store.StoreEvent(ctx, "live_transcript", `{"type":"live_transcript","session_id":"`+id+`","speaker":0,"text":"live words","start_time":0,"end_time":1}`); err != nil {
			t.Fatal(err)
		}
	}
	return end
}

func liveEventsOf(t *testing.T, store *SQLiteStore, id string) int {
	t.Helper()
	var n int
	if err := store.DB().QueryRow(`SELECT count(*) FROM mcp_events WHERE event_type = 'live_transcript' AND json_extract(payload, '$.session_id') = ?`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestEraseMeetingVoicesKeepsTheNamesAndDropsTheVoices fails if the erase
// of a meeting's per-voice data, 7 days after it ended, does not write each
// member session's transcript under its lines' names (a name the session's
// speaker map proposes, marked proposed, else "Unknown speaker"), leaves a
// speaker number or a speaker map in a member session or in a session merged
// into one, leaves a live transcript event of one (which holds its speaker
// number), or changes a word or a time; or if it erases a session outside
// the meeting, a meeting ended 6 days before, or a meeting that ended after
// before; or if a second erase changes anything; or if a "Delete text" after
// the erase, the rebuild of the refined segments from their words, or a
// summary's read of the transcript loses the other lines' names. The step
// that copies the names from the speaker map is the one its control removes.
func TestEraseMeetingVoicesKeepsTheNamesAndDropsTheVoices(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	end := voiceMeeting(t, store)

	members := []string{"a", "b", "c", "c1"}
	untouched := []string{"x", "y"}
	before := map[string][]voiceRow{}
	canonicalBefore := map[string]string{}
	for _, id := range append(slices.Clone(members), untouched...) {
		before[id] = voiceRows(t, store, id)
		canonicalBefore[id] = canonicalOf(t, store, id)
	}
	if got := canonicalBefore["a"]; got != "Hello there. We ship Friday. Who knows." {
		t.Fatalf("control: a's canonical transcript before the erase = %q, want the refined words alone", got)
	}
	for _, id := range members {
		if !slices.ContainsFunc(before[id], func(r voiceRow) bool { return r.speaker >= 0 }) {
			t.Fatalf("control: member %s has no speaker number before the erase: %+v", id, before[id])
		}
	}

	if erased, err := store.EraseMeetingVoices(ctx, end.Add(-time.Nanosecond)); err != nil || len(erased) != 0 {
		t.Fatalf("erase before the meeting's end = %v, %v; want nothing erased", erased, err)
	}
	erased, err := store.EraseMeetingVoices(ctx, end)
	if err != nil {
		t.Fatalf("EraseMeetingVoices: %v", err)
	}
	if !slices.Equal(erased, members) {
		t.Fatalf("erased sessions = %v, want %v", erased, members)
	}

	wantCanonical := map[string]string{
		"a": "Sami (proposed): Hello there.\nAditya (proposed): We ship Friday.\nUnknown speaker: Who knows.\n",
		"b": "Sami (proposed): Good morning.\nUnknown speaker: Morning.\nUnknown speaker: Coffee?\n",
		"c": "Chloe (proposed): Sounds good.\nBen (proposed): Let's merge.\n",
		// c1's segments are c's now: it keeps its words alone.
		"c1": canonicalBefore["c1"],
	}
	for _, id := range members {
		if got := canonicalOf(t, store, id); got != wantCanonical[id] {
			t.Errorf("%s's canonical transcript = %q, want %q", id, got, wantCanonical[id])
		}
		if got := speakerMapOf(t, store, id); got != "{}" {
			t.Errorf("%s's speaker map = %q, want {}", id, got)
		}
		after := voiceRows(t, store, id)
		if len(after) != len(before[id]) {
			t.Fatalf("%s has %d segments and words after the erase, want %d", id, len(after), len(before[id]))
		}
		for i := range after {
			if after[i].speaker != -1 {
				t.Errorf("%s: %s keeps speaker number %d", id, after[i].kept, after[i].speaker)
			}
			if after[i].kept != before[id][i].kept {
				t.Errorf("%s: %q became %q", id, before[id][i].kept, after[i].kept)
			}
		}
	}
	wantNames := map[string][]string{
		"a":  {"Sami", "Aditya", "", "Sami", "Sami", "Aditya", "Aditya", "Aditya", "", ""},
		"b":  {"Sami", "", ""},
		"c":  {"Chloe", "Ben"},
		"c1": {"Ben", "Ben"},
	}
	for id, want := range wantNames {
		var got []string
		for _, r := range voiceRows(t, store, id) {
			got = append(got, r.name)
			if r.name != "" && !r.proposed {
				t.Errorf("%s: %s's name %s is not marked proposed", id, r.kept, r.name)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s's names = %q, want %q", id, got, want)
		}
	}
	for _, id := range untouched {
		if got := voiceRows(t, store, id); !slices.Equal(got, before[id]) {
			t.Errorf("%s changed: %+v, was %+v", id, got, before[id])
		}
		if got := canonicalOf(t, store, id); got != canonicalBefore[id] {
			t.Errorf("%s's canonical transcript changed to %q", id, got)
		}
		if got := speakerMapOf(t, store, id); got == "{}" {
			t.Errorf("%s's speaker map was erased", id)
		}
	}
	if n := liveEventsOf(t, store, "a"); n != 0 {
		t.Errorf("a keeps %d live transcript events", n)
	}
	if n := liveEventsOf(t, store, "x"); n != 1 {
		t.Errorf("x has %d live transcript events, want its 1", n)
	}

	if again, err := store.EraseMeetingVoices(ctx, end); err != nil || len(again) != 0 {
		t.Fatalf("second erase = %v, %v; want nothing erased", again, err)
	}

	if _, labeled, _, err := store.CanonicalizeForSummary("a"); err != nil || labeled != wantCanonical["a"] {
		t.Errorf("a's transcript for a summary = %q, %v; want %q", labeled, err, wantCanonical["a"])
	}
	if got := canonicalOf(t, store, "a"); got != wantCanonical["a"] {
		t.Errorf("a's canonical transcript after a summary's read = %q, want %q", got, wantCanonical["a"])
	}
	if got, _, err := store.Canonicalize("b"); err != nil || got != wantCanonical["b"] {
		t.Errorf("b's canonical transcript made again = %q, %v; want %q", got, err, wantCanonical["b"])
	}

	session, err := store.GetSession("a")
	if err != nil {
		t.Fatal(err)
	}
	segments, err := store.GetSegments("a")
	if err != nil {
		t.Fatal(err)
	}
	if len(segments) != 3 || segments[1].Text != "We ship Friday." {
		t.Fatalf("a's segments = %+v, want its three lines", segments)
	}
	if err := store.DeleteRefinedSegmentText("a", segments[1].ID, session.RefinedRevision); err != nil {
		t.Fatalf("Delete text after the erase: %v", err)
	}
	afterDelete := "Sami (proposed): Hello there.\nUnknown speaker: Who knows.\n"
	if got := canonicalOf(t, store, "a"); got != afterDelete {
		t.Errorf("a's canonical transcript after Delete text = %q, want %q", got, afterDelete)
	}
	var names []string
	for _, r := range voiceRows(t, store, "a") {
		names = append(names, r.name)
	}
	if want := []string{"Sami", "", "Sami", "Sami", "", ""}; !slices.Equal(names, want) {
		t.Errorf("a's names after Delete text = %q, want %q", names, want)
	}
	if _, labeled, _, err := store.CanonicalizeForSummary("a"); err != nil || labeled != afterDelete {
		t.Errorf("a's transcript for a summary after Delete text = %q, %v; want %q", labeled, err, afterDelete)
	}
	if again, err := store.EraseMeetingVoices(ctx, end); err != nil || len(again) != 0 {
		t.Fatalf("erase after Delete text = %v, %v; want nothing erased", again, err)
	}
}

// TestBuildRefinedSegmentsSplitsAtANameChange fails if a rebuild of refined
// segments from their words, as a "Delete text" makes after the erase, puts
// two speakers' words in one segment once their speaker numbers are both
// erased (-1), or drops a word's name.
func TestBuildRefinedSegmentsSplitsAtANameChange(t *testing.T) {
	words := []RefinedWord{
		{RecordingPath: "r.mp3", RecordingSHA256: "h", Ordinal: 0, Text: "We", Speaker: -1, SpeakerName: "Sami", SpeakerNameProposed: true, Start: 0, End: 0.2},
		{RecordingPath: "r.mp3", RecordingSHA256: "h", Ordinal: 1, Text: "ship", Speaker: -1, SpeakerName: "Aditya", SpeakerNameProposed: true, Start: 0.2, End: 0.4},
		{RecordingPath: "r.mp3", RecordingSHA256: "h", Ordinal: 2, Text: "Friday", Speaker: -1, SpeakerName: "Aditya", Start: 0.4, End: 0.6},
		{RecordingPath: "r.mp3", RecordingSHA256: "h", Ordinal: 3, Text: "today", Speaker: -1, Start: 0.6, End: 0.8},
	}
	var got []string
	segments := BuildRefinedSegments(words)
	for i := range segments {
		s := &segments[i]
		got = append(got, (&transcribe.Segment{Speaker: s.Speaker, SpeakerName: s.SpeakerName, SpeakerNameProposed: s.SpeakerNameProposed, Text: s.Text}).SpeakerLine())
	}
	want := []string{"Sami (proposed): We", "Aditya (proposed): ship", "Aditya: Friday", "Unknown speaker: today"}
	if !slices.Equal(got, want) {
		t.Fatalf("segments = %q, want %q", got, want)
	}
}

// TestEraseMeetingVoicesErasesAnUnreadableSpeakerMap fails if a session
// whose speaker map does not parse keeps its speaker numbers or its map, or
// takes a name from it: a map that names nobody the erase can read is erased
// all the same, and its lines stay unnamed.
func TestEraseMeetingVoicesErasesAnUnreadableSpeakerMap(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	m := openTestMeeting(t, store, meetingClock)
	voiceSession(t, store, "broken", meetingClock.Add(time.Minute), meetingClock.Add(5*time.Minute), "", []transcribe.Segment{
		{Speaker: 0, Text: "We ship Friday.", StartTime: 0, EndTime: 1},
	}, `{"0":{"name":"Sami"`)
	if _, _, err := store.Canonicalize("broken"); err != nil {
		t.Fatal(err)
	}
	end := meetingClock.Add(time.Hour)
	if err := store.CloseMeeting(t.Context(), m.ID, end, MeetingEndWrapup); err != nil {
		t.Fatal(err)
	}
	if erased, err := store.EraseMeetingVoices(t.Context(), end); err != nil || !slices.Equal(erased, []string{"broken"}) {
		t.Fatalf("EraseMeetingVoices = %v, %v; want [broken]", erased, err)
	}
	if got := speakerMapOf(t, store, "broken"); got != "{}" {
		t.Errorf("speaker map = %q, want {}", got)
	}
	if got := voiceRows(t, store, "broken"); len(got) != 1 || got[0].speaker != -1 || got[0].name != "" {
		t.Errorf("segments = %+v, want one unnamed segment with speaker -1", got)
	}
	if got := canonicalOf(t, store, "broken"); got != "We ship Friday.\n" {
		t.Errorf("canonical transcript = %q, want the words alone", got)
	}
}

// TestALateRefinementOrSummaryRestoresNoVoice fails if a refinement or a
// summary that lands in a session after its meeting's voices were erased (it
// started before the erase, or a deletion's refinement ran after it) stores
// a speaker number or a speaker map, or loses a line's name: a word takes
// the name of the erased word or line it overlaps in the same recording. It
// also fails if a session the erase of an earlier head left unmarked is not
// held erased, or if a session whose voices are not erased (the control)
// does not store the refinement's numbers and the summary's map.
func TestALateRefinementOrSummaryRestoresNoVoice(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	const ada = `{"0":{"name":"Ada","confidence":"mentioned"}}`
	m := openTestMeeting(t, store, meetingClock)
	voiceSession(t, store, "live", meetingClock.Add(time.Minute), meetingClock.Add(5*time.Minute), "live.mp3", []transcribe.Segment{
		{Speaker: 0, Text: "We ship Friday.", StartTime: 0, EndTime: 1},
		{Speaker: 1, Text: "Friday works.", StartTime: 1, EndTime: 2},
	}, ada)
	voiceSession(t, store, "refined", meetingClock.Add(2*time.Minute), meetingClock.Add(6*time.Minute), "refined.mp3", nil, "{}")
	refineVoiceSession(t, store, "refined", []RefinedWord{
		{RecordingPath: "refined.mp3", RecordingSHA256: "hr", Ordinal: 0, Text: "Ben", Speaker: 0, Start: 0, End: 0.4},
		{RecordingPath: "refined.mp3", RecordingSHA256: "hr", Ordinal: 1, Text: "here.", Speaker: 0, Start: 0.4, End: 0.8},
		{RecordingPath: "refined.mp3", RecordingSHA256: "hr", Ordinal: 2, Text: "Hi.", Speaker: 1, Start: 1.5, End: 1.9},
	})
	setSpeakerMap(t, store, "refined", `{"0":{"name":"Ben","confidence":"mentioned"}}`)
	voiceSession(t, store, "unmarked", meetingClock.Add(3*time.Minute), meetingClock.Add(7*time.Minute), "unmarked.mp3", []transcribe.Segment{
		{Speaker: 0, Text: "Ada again.", StartTime: 0, EndTime: 1},
	}, ada)
	end := meetingClock.Add(time.Hour)
	if err := store.CloseMeeting(ctx, m.ID, end, MeetingEndWrapup); err != nil {
		t.Fatal(err)
	}
	later := openTestMeeting(t, store, end.Add(24*time.Hour))
	voiceSession(t, store, "control", end.Add(24*time.Hour+time.Minute), end.Add(25*time.Hour), "control.mp3", []transcribe.Segment{
		{Speaker: 0, Text: "Control words.", StartTime: 0, EndTime: 1},
	}, "{}")
	if err := store.CloseMeeting(ctx, later.ID, end.Add(26*time.Hour), MeetingEndWrapup); err != nil {
		t.Fatal(err)
	}
	if erased, err := store.EraseMeetingVoices(ctx, end); err != nil || !slices.Equal(erased, []string{"live", "refined", "unmarked"}) {
		t.Fatalf("erase = %v, %v; want [live refined unmarked]", erased, err)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET voices_erased = 0 WHERE id = 'unmarked'`); err != nil {
		t.Fatal(err)
	}
	if erased, err := store.EraseMeetingVoices(ctx, end); err != nil || len(erased) != 0 {
		t.Fatalf("the pass after an earlier head's erase = %v, %v; want nothing left to erase", erased, err)
	}
	type line struct {
		speaker  int
		name     string
		proposed bool
	}
	lines := func(id string) []line {
		t.Helper()
		var got []line
		for _, row := range voiceRows(t, store, id) {
			got = append(got, line{row.speaker, row.name, row.proposed})
		}
		return got
	}

	refineVoiceSession(t, store, "live", []RefinedWord{
		{RecordingPath: "live.mp3", RecordingSHA256: "hl", Ordinal: 0, Text: "We", Speaker: 0, Start: 0, End: 0.3},
		{RecordingPath: "live.mp3", RecordingSHA256: "hl", Ordinal: 1, Text: "ship", Speaker: 0, Start: 0.3, End: 0.6},
		{RecordingPath: "live.mp3", RecordingSHA256: "hl", Ordinal: 2, Text: "Friday.", Speaker: 0, Start: 0.6, End: 0.9},
		{RecordingPath: "live.mp3", RecordingSHA256: "hl", Ordinal: 3, Text: "Friday", Speaker: 1, Start: 1.2, End: 1.5},
		{RecordingPath: "live.mp3", RecordingSHA256: "hl", Ordinal: 4, Text: "works.", Speaker: 1, Start: 1.5, End: 1.9},
	})
	ada3, none2 := line{-1, "Ada", true}, line{-1, "", false}
	if got, want := lines("live"), []line{ada3, none2, ada3, ada3, ada3, none2, none2}; !slices.Equal(got, want) {
		t.Errorf("live's segments and words after a late refinement = %+v, want %+v", got, want)
	}
	if got, want := canonicalOf(t, store, "live"), "Ada (proposed): We ship Friday.\nUnknown speaker: Friday works.\n"; got != want {
		t.Errorf("live's canonical transcript after a late refinement = %q, want %q", got, want)
	}
	refineVoiceSession(t, store, "refined", []RefinedWord{
		{RecordingPath: "refined.mp3", RecordingSHA256: "hr", Ordinal: 0, Text: "Ben", Speaker: 1, Start: 0, End: 0.4},
		{RecordingPath: "refined.mp3", RecordingSHA256: "hr", Ordinal: 1, Text: "here.", Speaker: 1, Start: 0.4, End: 0.8},
		{RecordingPath: "refined.mp3", RecordingSHA256: "hr", Ordinal: 2, Text: "Hi.", Speaker: 0, Start: 1.5, End: 1.9},
	})
	ben := line{-1, "Ben", true}
	if got, want := lines("refined"), []line{ben, none2, ben, ben, none2}; !slices.Equal(got, want) {
		t.Errorf("refined's segments and words after a refinement with new numbers = %+v, want %+v", got, want)
	}
	refineVoiceSession(t, store, "unmarked", []RefinedWord{
		{RecordingPath: "unmarked.mp3", RecordingSHA256: "hu", Ordinal: 0, Text: "Ada again.", Speaker: 0, Start: 0, End: 1},
	})
	if got, want := lines("unmarked"), []line{ada3, ada3}; !slices.Equal(got, want) {
		t.Errorf("unmarked's segments and words after a late refinement = %+v, want %+v", got, want)
	}
	refineVoiceSession(t, store, "control", []RefinedWord{
		{RecordingPath: "control.mp3", RecordingSHA256: "hc", Ordinal: 0, Text: "Control words.", Speaker: 0, Start: 0, End: 1},
	})
	if got, want := lines("control"), []line{{0, "", false}, {0, "", false}}; !slices.Equal(got, want) {
		t.Errorf("control: a refinement of a session whose voices stay = %+v, want %+v", got, want)
	}
	for _, id := range []string{"live", "refined", "unmarked", "control"} {
		_, _, read, err := store.CanonicalizeForSummary(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.UpdateSummaryAtRead(id, "Release", "The release.", SummaryCompleted, "default", ada, "", read); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"live", "refined", "unmarked"} {
		if got := speakerMapOf(t, store, id); got != "{}" {
			t.Errorf("%s's speaker map after a late summary = %q, want {}", id, got)
		}
	}
	if got := speakerMapOf(t, store, "control"); got != ada {
		t.Errorf("control: the speaker map of a session whose voices stay = %q, want %q", got, ada)
	}
	if erased, err := store.EraseMeetingVoices(ctx, end); err != nil || len(erased) != 0 {
		t.Errorf("the pass after the late refinements and summaries = %v, %v; want nothing left to erase", erased, err)
	}
	if err := store.MergeSessions("merged", []string{"live", "unmarked"}, meetingClock.Add(time.Minute), meetingClock.Add(7*time.Minute)); err != nil {
		t.Fatal(err)
	}
	var mergedErased bool
	if err := store.DB().QueryRow(`SELECT voices_erased FROM sessions WHERE id = 'merged'`).Scan(&mergedErased); err != nil || !mergedErased {
		t.Errorf("the merge of two sessions whose voices are erased is marked erased = %v, %v; want true", mergedErased, err)
	}
}

// filesHold reports whether the database at path, its write-ahead log, or
// its pre-migration backup (with the backup's log and index), holds text,
// and which.
func filesHold(t *testing.T, path, text string) []string {
	t.Helper()
	var holders []string
	backup := preMigrationBackupPath(path)
	for _, file := range []string{path, path + "-wal", backup, backup + "-wal", backup + "-shm"} {
		contents, err := os.ReadFile(file)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(contents), text) {
			holders = append(holders, filepath.Base(file))
		}
	}
	return holders
}

// backupVoices reads session id's speaker numbers, names and speaker map in
// the pre-migration backup beside the database at path, and whether the
// backup's sessions table has column.
func backupVoices(t *testing.T, path, id, column string) (speakers []int, names []string, speakerMap string, hasColumn bool) {
	t.Helper()
	backup, err := sql.Open("sqlite", preMigrationBackupPath(path)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = backup.Close() }()
	rows, err := backup.Query(`SELECT speaker, speaker_name FROM segments WHERE session_id = ? ORDER BY id`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var speaker int
		var name string
		if err := rows.Scan(&speaker, &name); err != nil {
			t.Fatal(err)
		}
		speakers = append(speakers, speaker)
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := backup.QueryRow(`SELECT speaker_names FROM sessions WHERE id = ?`, id).Scan(&speakerMap); err != nil {
		t.Fatal(err)
	}
	if err := backup.QueryRow(`SELECT count(*) > 0 FROM pragma_table_info('sessions') WHERE name = ?`, column).Scan(&hasColumn); err != nil {
		t.Fatal(err)
	}
	return speakers, names, speakerMap, hasColumn
}

// TestEraseMeetingVoicesErasesTheLogAndTheBackup fails if the erase leaves
// a member session's speaker map in the database's write-ahead log or in the
// pre-migration backup, or leaves its speaker numbers in the backup: taken
// again when no migration ran at this start, scrubbed in place, keeping its
// older schema, when one did. The backup scrub copies the names as the erase
// does, and leaves the words of an unlabelled transcript as they are: one no
// run named, and an older refinement's, whose kept live lines carry a name,
// also while a retry of the refinement runs. The erase from the log and the
// backup after the commit is what its control removes.
func TestEraseMeetingVoicesErasesTheLogAndTheBackup(t *testing.T) {
	for _, tc := range []struct {
		name  string
		older bool
	}{{"backup of the same schema", false}, {"backup of an older schema", true}} {
		t.Run(tc.name, func(t *testing.T) {
			runParallel(t)
			path := filepath.Join(t.TempDir(), "ghost-wispr.db")
			store, err := openTestStore(path)
			if err != nil {
				t.Fatal(err)
			}
			m := openTestMeeting(t, store, meetingClock)
			voiceSession(t, store, "m", meetingClock.Add(time.Minute), meetingClock.Add(5*time.Minute), "", []transcribe.Segment{
				{Speaker: 0, Text: "We ship Friday.", StartTime: 0, EndTime: 1},
				{Speaker: 1, Text: "Agreed.", StartTime: 1, EndTime: 2},
			}, `{"0":{"name":"Sami","confidence":"`+voiceMapMark+`"}}`)
			if _, _, err := store.Canonicalize("m"); err != nil {
				t.Fatal(err)
			}
			// As a meeting's notes run names a voice: on its line, and in
			// the transcript, where an unnamed line keeps its speaker number.
			if _, err := store.DB().Exec(`UPDATE segments SET speaker_name = 'Sami', speaker_name_proposed = 1 WHERE session_id = 'm' AND speaker = 0`); err != nil {
				t.Fatal(err)
			}
			if _, err := store.DB().Exec(`UPDATE sessions SET canonical_transcript = ? WHERE id = 'm'`, "Sami (proposed): We ship Friday.\nSpeaker 1: Agreed.\n"); err != nil {
				t.Fatal(err)
			}
			// Words alone that read like a label, in a session no run named.
			voiceSession(t, store, "w", meetingClock.Add(6*time.Minute), meetingClock.Add(7*time.Minute), "", []transcribe.Segment{
				{Speaker: 0, Text: "Speaker 3: that is how the slide reads.", StartTime: 0, EndTime: 1},
			}, "{}")
			if _, _, err := store.Canonicalize("w"); err != nil {
				t.Fatal(err)
			}
			// Older refinements (refined_revision 0) whose words read like a
			// label: each transcript is the refined text, which a name a run
			// gives a kept live line does not label. A retry ("r") empties
			// the refined text and leaves the transcript as it is.
			for i, id := range []string{"o", "r"} {
				at := meetingClock.Add(time.Duration(8+2*i) * time.Minute)
				voiceSession(t, store, id, at, at.Add(time.Minute), id+".mp3", []transcribe.Segment{
					{Speaker: 0, Text: "That is how the slide reads.", StartTime: 0, EndTime: 1},
				}, "{}")
				if _, err := store.DB().Exec(`UPDATE sessions SET refined_transcript = 'Speaker 3: that is how the slide reads.', refinement_status = ? WHERE id = ?`, RefinementCompleted, id); err != nil {
					t.Fatal(err)
				}
				if _, err := store.DB().Exec(`UPDATE segments SET speaker_name = 'Sami', speaker_name_proposed = 1 WHERE session_id = ?`, id); err != nil {
					t.Fatal(err)
				}
				if older, _, err := store.Canonicalize(id); err != nil || older != "Speaker 3: that is how the slide reads." {
					t.Fatalf("control: %s's transcript = %q, %v; want its refined text", id, older, err)
				}
			}
			if _, claimed, err := store.ClaimRefinement("r", "r.mp3"); err != nil || !claimed {
				t.Fatalf("retry r's refinement: claimed %v, %v", claimed, err)
			}
			end := meetingClock.Add(time.Hour)
			if err := store.CloseMeeting(t.Context(), m.ID, end, MeetingEndWrapup); err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			if tc.older {
				old, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := old.Exec(`ALTER TABLE sessions DROP COLUMN drive_replace_error`); err != nil {
					t.Fatal(err)
				}
				if err := old.Close(); err != nil {
					t.Fatal(err)
				}
			}
			store, err = openTestStore(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			if holders := filesHold(t, path, voiceMapMark); !slices.Contains(holders, filepath.Base(preMigrationBackupPath(path))) {
				t.Fatalf("control: the backup does not hold the speaker map before the erase (held by %v)", holders)
			}
			if speakers, _, _, _ := backupVoices(t, path, "m", "drive_replace_error"); !slices.Equal(speakers, []int{0, 1}) {
				t.Fatalf("control: the backup's speaker numbers before the erase = %v, want [0 1]", speakers)
			}

			if erased, err := store.EraseMeetingVoices(t.Context(), end); err != nil || !slices.Equal(erased, []string{"m", "w", "o", "r"}) {
				t.Fatalf("EraseMeetingVoices = %v, %v; want [m w o r]", erased, err)
			}
			if holders := filesHold(t, path, voiceMapMark); len(holders) != 0 {
				t.Errorf("the speaker map is still in %v", holders)
			}
			speakers, names, speakerMap, hasColumn := backupVoices(t, path, "m", "drive_replace_error")
			if !slices.Equal(speakers, []int{-1, -1}) || speakerMap != "{}" {
				t.Errorf("the backup keeps speaker numbers %v and speaker map %q, want [-1 -1] and {}", speakers, speakerMap)
			}
			if !slices.Equal(names, []string{"Sami", ""}) {
				t.Errorf("the backup's names = %q, want [Sami ]", names)
			}
			if hasColumn == tc.older {
				t.Errorf("the backup has drive_replace_error = %v, want %v: an older backup keeps its schema", hasColumn, !tc.older)
			}
			backup, err := sql.Open("sqlite", preMigrationBackupPath(path)+"?mode=ro")
			if err != nil {
				t.Fatal(err)
			}
			var canonical, words string
			err = backup.QueryRow(`SELECT canonical_transcript FROM sessions WHERE id = 'm'`).Scan(&canonical)
			if err == nil {
				err = backup.QueryRow(`SELECT canonical_transcript FROM sessions WHERE id = 'w'`).Scan(&words)
			}
			older := map[string]string{}
			for _, id := range []string{"o", "r"} {
				if err == nil {
					var text string
					err = backup.QueryRow(`SELECT canonical_transcript FROM sessions WHERE id = ?`, id).Scan(&text)
					older[id] = text
				}
			}
			_ = backup.Close()
			if want := "Sami (proposed): We ship Friday.\nUnknown speaker: Agreed.\n"; err != nil || canonical != want {
				t.Errorf("the backup's canonical transcript = %q, %v; want %q, with no speaker number", canonical, err, want)
			}
			if want := "Speaker 3: that is how the slide reads.\n"; words != want {
				t.Errorf("the backup's unlabelled transcript = %q, want its words unchanged %q", words, want)
			}
			const olderWords = "Speaker 3: that is how the slide reads."
			for id, text := range older {
				want := olderWords
				if !tc.older {
					// A backup of the same schema is the database taken again.
					want = canonicalOf(t, store, id)
				}
				if text != want {
					t.Errorf("the backup's transcript of older refinement %s = %q, want %q", id, text, want)
				}
			}
			if got := canonicalOf(t, store, "o"); got != olderWords {
				t.Errorf("the transcript of older refinement o = %q, want its words unchanged %q", got, olderWords)
			}
			var owed int
			if err := store.DB().QueryRow(`SELECT count(*) FROM app_state WHERE key = ?`, owedEraseKey).Scan(&owed); err != nil || owed != 0 {
				t.Errorf("owed erase markers after the erase = %d, %v; want none", owed, err)
			}
		})
	}
}
