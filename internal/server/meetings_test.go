package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// The sessions and meetings of the meeting route tests: sessions A and B on
// 10 November, C on 11 November.
const (
	meetingSessionA = "20261110100000"
	meetingSessionB = "20261110140000"
	meetingSessionC = "20261111090000"
)

var meetingDay = time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)

// meetingsStore is a unit's SQLite store holding the ended sessions A (10:00
// on 10 November), B (14:00 that day) and C (09:00 on 11 November), each
// one minute long, and no meeting.
func meetingsStore(t *testing.T) *storage.SQLiteStore {
	t.Helper()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for id, started := range map[string]time.Time{
		meetingSessionA: meetingDay.Add(10 * time.Hour),
		meetingSessionB: meetingDay.Add(14 * time.Hour),
		meetingSessionC: meetingDay.Add(33 * time.Hour),
	} {
		if err := store.CreateSession(id, started); err != nil {
			t.Fatal(err)
		}
		if err := store.AppendSegment(id, transcribe.Segment{Speaker: 0, Text: "We met.", EndTime: 2, Timestamp: started}); err != nil {
			t.Fatal(err)
		}
		if err := store.EndSession(id, started.Add(time.Minute), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

// meetingOver makes the meeting from start to end over the sessions in it,
// failing the test if it cannot.
func meetingOver(t *testing.T, store *storage.SQLiteStore, start, end time.Time) storage.Meeting {
	t.Helper()
	m, err := store.CreateMeetingOver(t.Context(), start, end)
	if err != nil {
		t.Fatalf("CreateMeetingOver(%s, %s): %v", start, end, err)
	}
	return m
}

// releaseNotes is the notes meetingWithNotes stores.
func releaseNotes() *storage.Notes {
	return &storage.Notes{
		Attendees:     []storage.NotesAttendee{{Name: "Ada", HowNamed: storage.NamedMentioned}},
		BottomLine:    []string{"The release moves to Friday.", "QA signs off on Thursday.", "The docs ship with it."},
		Decisions:     []storage.NotesDecision{{Text: "Ship on Friday", Status: storage.DecisionDecided, Time: "0:00:10"}},
		ActionItems:   []storage.NotesActionItem{{Text: "Write the release notes", Owner: "Ada", Due: "2026-11-12", Time: "0:00:20"}},
		OpenQuestions: []storage.NotesQuestion{{Text: "Who tells support", Time: "0:00:30"}},
		Topics:        []storage.NotesTopic{{Title: "Release", Body: "The date moved."}},
		Issues:        []string{"INFRA-12"},
	}
}

// meetingWithNotes makes the meeting over session A (09:55 to 11:00 on 10
// November), about INFRA-12 as said in it, stores releaseNotes as its first
// version, titled "Release planning", and records that Sami asked for its
// notes on INFRA-12.
func meetingWithNotes(t *testing.T, store *storage.SQLiteStore) storage.Meeting {
	t.Helper()
	ctx := t.Context()
	m := meetingOver(t, store, meetingDay.Add(9*time.Hour+55*time.Minute), meetingDay.Add(11*time.Hour))
	if err := store.AddMeetingIssue(ctx, m.ID, "INFRA-12", storage.MeetingIssueSpoken); err != nil {
		t.Fatalf("AddMeetingIssue: %v", err)
	}
	generation, err := store.StartMeetingNotes(ctx, m.ID)
	if err != nil {
		t.Fatalf("StartMeetingNotes: %v", err)
	}
	if version, err := store.StoreMeetingNotes(ctx, m.ID, generation, "Release planning", releaseNotes()); err != nil || version != 1 {
		t.Fatalf("StoreMeetingNotes = %d, %v; want version 1", version, err)
	}
	if err := store.AddNoteTarget(ctx, m.ID, "INFRA-12", "Sami", meetingDay.Add(10*time.Hour+30*time.Second)); err != nil {
		t.Fatalf("AddNoteTarget: %v", err)
	}
	return m
}

// serveMeetings serves one request with the handler the unit runs, as the
// Pi's own.
func serveMeetings(t *testing.T, store SessionStore, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	h, err := piHandler(testStaticFS(t), NewHub(), store, &ControlHooks{}, "", nil)
	if err != nil {
		t.Fatalf("Handler failed: %v", err)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(method, target, strings.NewReader(body)))
	return rr
}

// meetingBody is GET /api/meetings/{id}'s body, each field as sent.
type meetingBody map[string]json.RawMessage

func decodeMeetingBody(t *testing.T, rr *httptest.ResponseRecorder) meetingBody {
	t.Helper()
	var body meetingBody
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", rr.Body.String(), err)
	}
	return body
}

// field decodes field name of b into v, failing the test if b lacks it.
func (b meetingBody) field(t *testing.T, name string, v any) {
	t.Helper()
	raw, ok := b[name]
	if !ok {
		t.Fatalf("the body has no %s: %v", name, b)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("decode %s %s: %v", name, raw, err)
	}
}

// TestMeetingsListByDate fails if GET /api/meetings lists a meeting of
// another day than its date, leaves out one of that day, does not read
// today (UTC) without a date, or sends a meeting without its sessions and
// issues as storage.Meeting's JSON names them.
func TestMeetingsListByDate(t *testing.T) {
	store := meetingsStore(t)
	first := meetingWithNotes(t, store)
	second := meetingOver(t, store, meetingDay.Add(13*time.Hour+55*time.Minute), meetingDay.Add(15*time.Hour))
	meetingOver(t, store, meetingDay.Add(32*time.Hour+55*time.Minute), meetingDay.Add(34*time.Hour))

	rr := serveMeetings(t, store, http.MethodGet, "/api/meetings?date=2026-11-10", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/meetings?date=2026-11-10 = %d %s, want 200", rr.Code, rr.Body.String())
	}
	var listed []struct {
		ID         string                 `json:"id"`
		Title      string                 `json:"title"`
		SessionIDs []string               `json:"session_ids"`
		Issues     []storage.MeetingIssue `json:"issues"`
		Version    int                    `json:"notes_version"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode %q: %v", rr.Body.String(), err)
	}
	if len(listed) != 2 || listed[0].ID != first.ID || listed[1].ID != second.ID {
		t.Fatalf("meetings of 2026-11-10 = %+v, want %s then %s", listed, first.ID, second.ID)
	}
	if got := listed[0]; got.Title != "Release planning" || got.Version != 1 || !slices.Equal(got.SessionIDs, []string{meetingSessionA}) ||
		!slices.Equal(got.Issues, []storage.MeetingIssue{{Key: "INFRA-12", Source: storage.MeetingIssueSpoken}}) {
		t.Errorf("the first meeting = %+v, want Release planning, version 1, session A and INFRA-12 spoken", got)
	}
	if !slices.Equal(listed[1].SessionIDs, []string{meetingSessionB}) {
		t.Errorf("the second meeting's sessions = %v, want B", listed[1].SessionIDs)
	}

	today := time.Now().UTC().Truncate(time.Minute)
	const todaySession = "20991231000000"
	if err := store.CreateSession(todaySession, today); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession(todaySession, today.Add(time.Second), "", ""); err != nil {
		t.Fatal(err)
	}
	ofToday := meetingOver(t, store, today, today.Add(time.Minute))
	rr = serveMeetings(t, store, http.MethodGet, "/api/meetings", "")
	var todays []storage.Meeting
	if err := json.Unmarshal(rr.Body.Bytes(), &todays); err != nil {
		t.Fatalf("decode %q: %v", rr.Body.String(), err)
	}
	if rr.Code != http.StatusOK || len(todays) != 1 || todays[0].ID != ofToday.ID {
		t.Errorf("GET /api/meetings with no date = %d %+v, want 200 with today's %s alone", rr.Code, todays, ofToday.ID)
	}
}

// TestMeetingDetailServesTheNotesAsAnObject fails if GET
// /api/meetings/{id} does not send the meeting's fields, its notes as a JSON
// object (not a string), their markdown, its items and its note targets.
func TestMeetingDetailServesTheNotesAsAnObject(t *testing.T) {
	store := meetingsStore(t)
	m := meetingWithNotes(t, store)

	rr := serveMeetings(t, store, http.MethodGet, "/api/meetings/"+m.ID, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/meetings/%s = %d %s, want 200", m.ID, rr.Code, rr.Body.String())
	}
	body := decodeMeetingBody(t, rr)
	var id, title string
	var version int
	var sessions []string
	body.field(t, "id", &id)
	body.field(t, "title", &title)
	body.field(t, "notes_version", &version)
	body.field(t, "session_ids", &sessions)
	if id != m.ID || title != "Release planning" || version != 1 || !slices.Equal(sessions, []string{meetingSessionA}) {
		t.Errorf("meeting fields = %s %q version %d sessions %v; want %s, Release planning, 1, [A]", id, title, version, sessions, m.ID)
	}
	if _, ok := body["notes_json"]; ok {
		t.Error("the body has notes_json, the stored text, beside notes")
	}
	if notes := bytes.TrimSpace(body["notes"]); !bytes.HasPrefix(notes, []byte("{")) {
		t.Fatalf("notes = %s, want a JSON object", notes)
	}
	var notes storage.Notes
	body.field(t, "notes", &notes)
	if !slices.Equal(notes.BottomLine, []string{"The release moves to Friday.", "QA signs off on Thursday.", "The docs ship with it."}) ||
		!slices.Equal(notes.Issues, []string{"INFRA-12"}) {
		t.Errorf("notes = %+v, want releaseNotes' bottom line and INFRA-12", notes)
	}
	var markdown string
	body.field(t, "notes_markdown", &markdown)
	for _, want := range []string{"# Release planning\n", "## Bottom line\n\n- The release moves to Friday.\n", "Ada: Write the release notes, by 2026-11-12"} {
		if !strings.Contains(markdown, want) {
			t.Errorf("notes_markdown lacks %q:\n%s", want, markdown)
		}
	}
	var items []storage.Item
	body.field(t, "items", &items)
	var kinds []string
	for i := range items {
		kinds = append(kinds, items[i].Kind+": "+items[i].Text)
	}
	if want := []string{"decision: Ship on Friday", "action: Write the release notes", "question: Who tells support"}; !slices.Equal(kinds, want) {
		t.Errorf("items = %q, want %q", kinds, want)
	}
	if len(notes.ActionItems) != 1 || len(items) != 3 || notes.ActionItems[0].ItemID != items[1].ID {
		t.Errorf("the notes' action item = %+v, want the item row %+v", notes.ActionItems, items)
	}
	var targets []storage.NoteTarget
	body.field(t, "note_targets", &targets)
	if len(targets) != 1 || targets[0].Key != "INFRA-12" || targets[0].ArtifactSlug != "meeting-2026-11-10" || targets[0].Requester != "Sami" {
		t.Errorf("note_targets = %+v, want INFRA-12's meeting-2026-11-10, asked by Sami", targets)
	}
}

// TestAnEmptiedMeetingServesNullNotes fails if the version a deletion made
// by emptying a meeting's notes is served with the notes it emptied, or
// with notes that are not null, or with markdown that keeps their words.
func TestAnEmptiedMeetingServesNullNotes(t *testing.T) {
	store := meetingsStore(t)
	m := meetingWithNotes(t, store)
	if _, err := store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = ?`, meetingSessionA); err != nil {
		t.Fatalf("delete in session A: %v", err)
	}

	rr := serveMeetings(t, store, http.MethodGet, "/api/meetings/"+m.ID, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/meetings/%s = %d %s, want 200", m.ID, rr.Code, rr.Body.String())
	}
	body := decodeMeetingBody(t, rr)
	var version int
	body.field(t, "notes_version", &version)
	if version != 2 {
		t.Fatalf("control: notes_version after the deletion = %d, want 2", version)
	}
	if notes := string(bytes.TrimSpace(body["notes"])); notes != "null" {
		t.Errorf("notes of the emptied version = %s, want null", notes)
	}
	var markdown string
	body.field(t, "notes_markdown", &markdown)
	if strings.Contains(markdown, "Friday") || !strings.Contains(markdown, "a deletion emptied them") {
		t.Errorf("notes_markdown of the emptied version:\n%s\nwant it to say the notes were emptied, with none of their words", markdown)
	}
}

// TestAMeetingWithNoWordsLeftKeepsOnlySettledOrFiledItems fails if, once a
// meeting's every word is gone (its one session deleted) and the runner
// finds no words to make notes of, GET /api/meetings/{id} still lists an
// item that is neither settled nor filed, or drops one that is, or serves
// the settled one's text, which came from the deleted words, rather than
// storage.ItemTextRemoved with its owner and date; or if the meeting keeps
// the title the emptied notes gave it rather than a heading named by its
// date.
func TestAMeetingWithNoWordsLeftKeepsOnlySettledOrFiledItems(t *testing.T) {
	store := meetingsStore(t)
	ctx := t.Context()
	m := meetingWithNotes(t, store)
	items, err := store.MeetingItems(ctx, m.ID)
	if err != nil || len(items) != 3 || items[1].Kind != storage.ItemAction {
		t.Fatalf("control: the meeting's items = %+v, %v; want a decision, an action item and a question", items, err)
	}
	if err := store.SettleItem(ctx, items[1].ID, "Ada", "2026-11-12", meetingDay.Add(10*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DeleteSession(meetingSessionA, t.TempDir()); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	generation, err := store.StartMeetingNotes(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if text, err := store.MeetingTranscript(ctx, m.ID); err != nil || len(text.Lines) != 0 {
		t.Fatalf("control: the meeting's transcript = %q, %v; want no line", text.Lines, err)
	}
	if err := store.CompleteMeetingWithoutNotes(ctx, m.ID, generation); err != nil {
		t.Fatal(err)
	}

	rr := serveMeetings(t, store, http.MethodGet, "/api/meetings/"+m.ID, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/meetings/%s = %d %s, want 200", m.ID, rr.Code, rr.Body.String())
	}
	body := decodeMeetingBody(t, rr)
	var served []storage.Item
	body.field(t, "items", &served)
	if len(served) != 1 || served[0].ID != items[1].ID || served[0].SettledAt == nil ||
		served[0].Text != storage.ItemTextRemoved || served[0].Owner != "Ada" || served[0].Due != "2026-11-12" {
		t.Errorf("items of a meeting with no words = %+v, want the settled action item alone, its text removed, its owner and date kept", served)
	}
	if strings.Contains(rr.Body.String(), "release notes") {
		t.Errorf("a meeting with no words serves the deleted words of its settled item:\n%s", rr.Body.String())
	}
	var title, markdown string
	body.field(t, "title", &title)
	body.field(t, "notes_markdown", &markdown)
	if title != "" || !strings.HasPrefix(markdown, "# Meeting of 2026-11-10\n") {
		t.Errorf("title %q, notes_markdown:\n%s\nwant no title and a heading named by the meeting's date", title, markdown)
	}
}

// TestADeletionReachesTheTextOfSettledAndFiledItems fails if, after a
// deletion in a meeting, the model's input holds the text of an item from
// before it that is neither settled nor filed (its words may be the deleted
// ones), or lacks a settled or filed item it must match; or if GET
// /api/meetings/{id}, once the new version is stored, serves the old text
// of a filed item the new version does not give, rather than
// storage.ItemTextRemoved with its id and key, or does not serve a settled
// item under the text the new version gives it, with its owner and date.
func TestADeletionReachesTheTextOfSettledAndFiledItems(t *testing.T) {
	store := meetingsStore(t)
	ctx := t.Context()
	m := meetingWithNotes(t, store)
	items, err := store.MeetingItems(ctx, m.ID)
	if err != nil || len(items) != 3 || items[1].Kind != storage.ItemAction {
		t.Fatalf("control: the meeting's items = %+v, %v; want a decision, an action item and a question", items, err)
	}
	settled := items[1].ID
	if err := store.SettleItem(ctx, settled, "Ada", "2026-11-12", meetingDay.Add(10*time.Hour)); err != nil {
		t.Fatal(err)
	}
	filed, err := store.RecordItem(ctx, m.ID, storage.Item{Kind: storage.ItemAction, Text: "Book the launch room", Owner: "Ben"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkFiled(ctx, filed, "INFRA-13"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = ?`, meetingSessionA); err != nil {
		t.Fatalf("delete in session A: %v", err)
	}

	generation, err := store.StartMeetingNotes(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	text, err := store.MeetingTranscript(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	var given []string
	for i := range text.Items {
		given = append(given, text.Items[i].Text)
	}
	if want := []string{"Write the release notes", "Book the launch room"}; !slices.Equal(given, want) {
		t.Fatalf("the items the model is given after the deletion = %q, want the settled and filed ones alone, %q", given, want)
	}
	notes := &storage.Notes{
		BottomLine:  []string{"The release moves.", "QA signs off.", "The docs ship."},
		ActionItems: []storage.NotesActionItem{{ItemID: settled, Text: "Draft the release notes", Owner: "Ada", Time: "0:00:20"}},
	}
	if _, err := store.StoreMeetingNotes(ctx, m.ID, generation, "", notes); err != nil {
		t.Fatal(err)
	}

	rr := serveMeetings(t, store, http.MethodGet, "/api/meetings/"+m.ID, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/meetings/%s = %d %s, want 200", m.ID, rr.Code, rr.Body.String())
	}
	body := decodeMeetingBody(t, rr)
	var served []storage.Item
	body.field(t, "items", &served)
	type item struct {
		id                     int64
		text, owner, due, file string
		settled                bool
	}
	var got []item
	for i := range served {
		s := &served[i]
		got = append(got, item{s.ID, s.Text, s.Owner, s.Due, s.FiledKey, s.SettledAt != nil})
	}
	want := []item{
		{settled, "Draft the release notes", "Ada", "2026-11-12", "", true},
		{filed, storage.ItemTextRemoved, "Ben", "", "INFRA-13", false},
	}
	if !slices.Equal(got, want) {
		t.Errorf("items after the new version = %+v, want %+v", got, want)
	}
	for _, gone := range []string{"Book the launch room", "Write the release notes", "Ship on Friday", "Who tells support"} {
		if strings.Contains(rr.Body.String(), gone) {
			t.Errorf("the meeting serves %q, an item's text from before the deletion, which the new version does not give:\n%s", gone, rr.Body.String())
		}
	}
}

// TestMergingSessionsOfTwoMeetingsIsRefused fails if POST
// /api/sessions/merge merges sessions of two meetings, which would take one
// meeting's speech out of it, or refuses it with other than 409 and a
// sentence that names both meetings.
func TestMergingSessionsOfTwoMeetingsIsRefused(t *testing.T) {
	store := meetingsStore(t)
	first := meetingOver(t, store, meetingDay.Add(9*time.Hour+55*time.Minute), meetingDay.Add(11*time.Hour))
	second := meetingOver(t, store, meetingDay.Add(13*time.Hour+55*time.Minute), meetingDay.Add(15*time.Hour))

	rr := serveMeetings(t, store, http.MethodPost, "/api/sessions/merge", `{"session_ids": ["`+meetingSessionA+`", "`+meetingSessionB+`"]}`)
	refusal := rr.Body.String()
	if rr.Code != http.StatusConflict || !strings.Contains(refusal, first.ID) || !strings.Contains(refusal, second.ID) ||
		!strings.Contains(refusal, "belongs to meeting") || strings.Contains(refusal, "can no longer be merged") {
		t.Errorf("POST /api/sessions/merge of two meetings' sessions = %d %s, want 409 saying the sessions belong to meetings %s and %s", rr.Code, refusal, first.ID, second.ID)
	}
	for _, m := range []storage.Meeting{first, second} {
		if got, err := store.Meeting(t.Context(), m.ID); err != nil || !slices.Equal(got.SessionIDs, m.SessionIDs) {
			t.Errorf("meeting %s after the refused merge = %v, %v; want its sessions %v", m.ID, got.SessionIDs, err, m.SessionIDs)
		}
	}
}

// TestAnUnknownMeetingIsNotFound fails if GET /api/meetings/{id} of a
// meeting the unit does not have answers other than 404.
func TestAnUnknownMeetingIsNotFound(t *testing.T) {
	store := meetingsStore(t)
	meetingWithNotes(t, store)
	if rr := serveMeetings(t, store, http.MethodGet, "/api/meetings/meeting-20991231T000000Z", ""); rr.Code != http.StatusNotFound {
		t.Errorf("GET of an unknown meeting = %d %s, want 404", rr.Code, rr.Body.String())
	}
}

// TestPostMeetingsMakesAMeetingOverTheSessions fails if POST /api/meetings
// does not make the ended meeting over the sessions in its bounds and answer
// 201 with GET /api/meetings/{id}'s body; or if it makes one, or answers
// other than 409, 400 or 422, for bounds that overlap a meeting, a body
// that is not JSON or holds times that are not RFC3339, an end not after
// the start, or bounds that hold no session.
func TestPostMeetingsMakesAMeetingOverTheSessions(t *testing.T) {
	store := meetingsStore(t)
	existing := meetingOver(t, store, meetingDay.Add(13*time.Hour+55*time.Minute), meetingDay.Add(15*time.Hour))

	rr := serveMeetings(t, store, http.MethodPost, "/api/meetings", `{"start_at": "2026-11-10T09:55:00Z", "end_at": "2026-11-10T11:00:00Z"}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("POST /api/meetings = %d %s, want 201", rr.Code, rr.Body.String())
	}
	body := decodeMeetingBody(t, rr)
	var id, endAt, endReason, markdown string
	var sessions []string
	var items []storage.Item
	var targets []storage.NoteTarget
	body.field(t, "id", &id)
	body.field(t, "end_at", &endAt)
	body.field(t, "end_reason", &endReason)
	body.field(t, "session_ids", &sessions)
	body.field(t, "notes_markdown", &markdown)
	body.field(t, "items", &items)
	body.field(t, "note_targets", &targets)
	if id != "meeting-20261110T095500Z" || endAt != "2026-11-10T11:00:00Z" || endReason != "" || !slices.Equal(sessions, []string{meetingSessionA}) {
		t.Errorf("the meeting made = %s ending %s (%q) over %v; want meeting-20261110T095500Z ending 2026-11-10T11:00:00Z (\"\") over [A]", id, endAt, endReason, sessions)
	}
	if notes := string(bytes.TrimSpace(body["notes"])); notes != "null" || string(body["items"]) != "[]" || string(body["note_targets"]) != "[]" {
		t.Errorf("the new meeting's notes %s, items %s, note_targets %s; want null, [] and []", notes, body["items"], body["note_targets"])
	}
	if !strings.Contains(markdown, "not made yet") {
		t.Errorf("the new meeting's notes_markdown:\n%s\nwant it to say they are not made yet", markdown)
	}
	if m, err := store.Meeting(t.Context(), id); err != nil || !slices.Equal(m.SessionIDs, []string{meetingSessionA}) {
		t.Fatalf("the stored meeting %s = %+v, %v; want it over session A", id, m, err)
	}

	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{"the bounds of the meeting just made", `{"start_at": "2026-11-10T09:55:00Z", "end_at": "2026-11-10T11:00:00Z"}`, http.StatusConflict},
		{"bounds that overlap " + existing.ID, `{"start_at": "2026-11-10T14:30:00Z", "end_at": "2026-11-10T16:00:00Z"}`, http.StatusConflict},
		{"a body that is not JSON", `{"start_at": `, http.StatusBadRequest},
		{"a start that is not RFC3339", `{"start_at": "2026-11-11 08:55", "end_at": "2026-11-11T10:00:00Z"}`, http.StatusBadRequest},
		{"no end", `{"start_at": "2026-11-11T08:55:00Z"}`, http.StatusBadRequest},
		{"an end before the start", `{"start_at": "2026-11-11T10:00:00Z", "end_at": "2026-11-11T08:55:00Z"}`, http.StatusBadRequest},
		{"an end at the start", `{"start_at": "2026-11-11T08:55:00Z", "end_at": "2026-11-11T08:55:00Z"}`, http.StatusBadRequest},
		{"bounds that hold no session", `{"start_at": "2026-11-12T08:00:00Z", "end_at": "2026-11-12T10:00:00Z"}`, http.StatusUnprocessableEntity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if rr := serveMeetings(t, store, http.MethodPost, "/api/meetings", tc.body); rr.Code != tc.want {
				t.Errorf("POST /api/meetings %s = %d %s, want %d", tc.body, rr.Code, rr.Body.String(), tc.want)
			}
		})
	}
	for date, want := range map[string]int{"2026-11-10": 2, "2026-11-11": 0, "2026-11-12": 0} {
		if meetings, err := store.MeetingsByDate(t.Context(), date); err != nil || len(meetings) != want {
			t.Errorf("meetings of %s after the refusals = %d, %v; want %d", date, len(meetings), err, want)
		}
	}
}

// TestPostMeetingsTakesTheAPIsCredentials fails if POST /api/meetings makes
// a meeting for a request without the credential the API's writes take: the
// Basic auth token on a unit that sets one, or a principal the enforced
// authorization table admits. Each control sends the same request with the
// credential, which must make the meeting.
func TestPostMeetingsTakesTheAPIsCredentials(t *testing.T) {
	const bounds = `{"start_at": "2026-11-10T09:55:00Z", "end_at": "2026-11-10T11:00:00Z"}`
	for _, tc := range []struct {
		name    string
		handler func(t *testing.T, store SessionStore) http.Handler
		refused func() *http.Request
		allowed func() *http.Request
	}{
		{
			name: "the Basic auth token",
			handler: func(t *testing.T, store SessionStore) http.Handler {
				h, err := piHandler(testStaticFS(t), NewHub(), store, &ControlHooks{}, "write-secret", nil)
				if err != nil {
					t.Fatal(err)
				}
				return h
			},
			refused: func() *http.Request {
				return httptest.NewRequest(http.MethodPost, "/api/meetings", strings.NewReader(bounds))
			},
			allowed: func() *http.Request {
				r := httptest.NewRequest(http.MethodPost, "/api/meetings", strings.NewReader(bounds))
				r.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("ghost-wispr:write-secret")))
				return r
			},
		},
		{
			name: "the enforced authorization table",
			handler: func(t *testing.T, store SessionStore) http.Handler {
				keys := newKeyServer(t)
				hooks := &ControlHooks{Authorizer: NewAuthorizer(testTable(true), testAudience, keys.validator(t), discardLogger(), time.Now)}
				h, err := Handler(testStaticFS(t), NewHub(), store, hooks, "", nil)
				if err != nil {
					t.Fatal(err)
				}
				return h
			},
			refused: func() *http.Request {
				return viaServe(tailnetAddr).request(http.MethodPost, "/api/meetings", strings.NewReader(bounds))
			},
			allowed: func() *http.Request {
				return thePi().request(http.MethodPost, "/api/meetings", strings.NewReader(bounds))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := meetingsStore(t)
			h := tc.handler(t, store)
			if rec := serveRequest(h, tc.refused()); rec.Code != http.StatusUnauthorized {
				t.Errorf("POST /api/meetings without the credential = %d %s, want 401", rec.Code, rec.Body.String())
			}
			if meetings, err := store.MeetingsByDate(t.Context(), "2026-11-10"); err != nil || len(meetings) != 0 {
				t.Fatalf("meetings after the refused POST = %+v, %v; want none", meetings, err)
			}
			if rec := serveRequest(h, tc.allowed()); rec.Code != http.StatusCreated {
				t.Fatalf("control: POST /api/meetings with the credential = %d %s, want 201", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestTheSpeakerFilterFindsANameKeptOnTheSegments fails if the speaker
// filter of GET /api/search or GET /api/sessions/{id}/segments misses a
// segment whose name the segment keeps (speaker_name, any case) once the
// session's speaker numbers and names are erased, or keeps one of another
// name.
func TestTheSpeakerFilterFindsANameKeptOnTheSegments(t *testing.T) {
	const id = "20261110100000"
	store := &apiStoreStub{
		sessions: map[string]storage.Session{id: {ID: id, SpeakerNames: "{}"}},
		segments: map[string][]transcribe.Segment{id: {
			{Speaker: -1, SpeakerName: "Ben", Text: "The release moves."},
			{Speaker: -1, SpeakerName: "Ada", SpeakerNameProposed: true, Text: "Friday works."},
		}},
		searchResults: map[string][]storage.SearchResult{"release": {{SessionID: id}}},
	}

	rr := serveMeetings(t, store, http.MethodGet, "/api/sessions/"+id+"/segments?speaker=ben", "")
	var segments []transcribe.Segment
	if err := json.Unmarshal(rr.Body.Bytes(), &segments); err != nil {
		t.Fatalf("decode %q: %v", rr.Body.String(), err)
	}
	if rr.Code != http.StatusOK || len(segments) != 1 || segments[0].Text != "The release moves." {
		t.Errorf("segments of speaker ben = %d %+v, want Ben's one", rr.Code, segments)
	}
	for speaker, want := range map[string]int{"BEN": 1, "ada": 1, "Carol": 0} {
		rr = serveMeetings(t, store, http.MethodGet, "/api/search?q=release&speaker="+speaker, "")
		var results []storage.SearchResult
		if err := json.Unmarshal(rr.Body.Bytes(), &results); err != nil {
			t.Fatalf("decode %q: %v", rr.Body.String(), err)
		}
		if rr.Code != http.StatusOK || len(results) != want {
			t.Errorf("search of speaker %s = %d %+v, want %d results", speaker, rr.Code, results, want)
		}
	}
}

// TestOpenAPISpecDocumentsTheMeetings fails if the OpenAPI spec leaves out
// GET and POST /api/meetings or GET /api/meetings/{id}, or POST's 201 and
// its refusals; or if envoyPayloadSchema, which takes no field it does not
// name, refuses a meeting's summary_ready payload (C3), or requires a
// meeting field, which a session outside any meeting does not send.
func TestOpenAPISpecDocumentsTheMeetings(t *testing.T) {
	spec := OpenAPISpec()
	for _, op := range [][2]string{{"/api/meetings", "get"}, {"/api/meetings", "post"}, {"/api/meetings/{id}", "get"}} {
		if got, _ := dig(t, spec, "paths", op[0], op[1]).(map[string]any); got == nil {
			t.Errorf("%s %s is not in the OpenAPI spec", strings.ToUpper(op[1]), op[0])
		}
	}
	responses, _ := dig(t, spec, "paths", "/api/meetings", "post", "responses").(map[string]any)
	for _, code := range []string{"201", "400", "409", "422"} {
		if _, ok := responses[code]; !ok {
			t.Errorf("POST /api/meetings documents no %s", code)
		}
	}

	if envoyPayloadSchema["additionalProperties"] != false {
		t.Fatal("control: envoyPayloadSchema takes fields it does not name")
	}
	properties, _ := envoyPayloadSchema["properties"].(map[string]any)
	required, _ := envoyPayloadSchema["required"].([]string)
	// The fields of a meeting's summary_ready payload (C3), as the publisher
	// sends them for a meeting with a calendar event and a public_url.
	for _, field := range []string{
		"event_type", "payload_type", "session_id", "session_url", "started_at", "ended_at", "duration", "created_at", "version",
		"summary_model", "summary_preset", "meeting_id", "meeting_url", "event_id", "issues",
	} {
		schema, _ := properties[field].(map[string]any)
		if schema == nil || schema["type"] != "string" {
			t.Errorf("envoyPayloadSchema refuses a meeting's %s: %v", field, schema)
		}
	}
	for _, field := range []string{"meeting_id", "meeting_url", "event_id", "issues"} {
		if slices.Contains(required, field) {
			t.Errorf("envoyPayloadSchema requires %s, which a session outside any meeting does not send", field)
		}
	}
}
