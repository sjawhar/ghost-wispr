package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// meetingNow is when the rig's meeting runs: 2026-11-13, a Friday.
var meetingNow = time.Date(2026, 11, 13, 0, 12, 0, 0, time.UTC)

// meetingSession is the rig's recording session, named as the unit names
// one: by its start.
const meetingSession = "20261113000400"

type issueRecords struct {
	fakeRecords
	statuses map[string]string
}

func (r issueRecords) Issue(_ context.Context, key string) (*dispatch.Issue, error) {
	status, ok := r.statuses[key]
	if !ok {
		return nil, dispatch.ErrUnreachable
	}
	return &dispatch.Issue{Key: key, Status: status}, nil
}

type meetingRig struct {
	store   *storage.SQLiteStore
	set     *Set
	writer  *actWriter
	meeting storage.Meeting
}

// sessionMeeting is a store whose open meeting, opened a minute after at,
// holds recording session id, started at at. before, when set, runs on the
// store first: a session made while a meeting is open joins it.
func sessionMeeting(t *testing.T, id string, at time.Time, before ...func(*storage.SQLiteStore)) *storage.SQLiteStore {
	t.Helper()
	store, err := storage.NewSQLiteStore(t.TempDir() + "/meeting.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for _, f := range before {
		f(store)
	}
	if err := store.CreateSession(id, at); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OpenMeeting(t.Context(), at.Add(time.Minute), ""); err != nil {
		t.Fatal(err)
	}
	return store
}

func newMeetingRig(t *testing.T, records Records, keys ...string) *meetingRig {
	t.Helper()
	return newMeetingRigAfter(t, records, nil, keys...)
}

func newMeetingRigAfter(t *testing.T, records Records, before func(*meetingRig), keys ...string) *meetingRig {
	t.Helper()
	r := &meetingRig{writer: &actWriter{}}
	r.store = sessionMeeting(t, meetingSession, meetingNow.Add(-8*time.Minute), func(store *storage.SQLiteStore) {
		r.store = store
		if before != nil {
			before(r)
		}
	})
	m, err := r.store.MeetingForSession(t.Context(), meetingSession)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		if err := r.store.AddMeetingIssue(t.Context(), m.ID, key, storage.MeetingIssueEvent); err != nil {
			t.Fatal(err)
		}
	}
	if m, err = r.store.Meeting(t.Context(), m.ID); err != nil {
		t.Fatal(err)
	}
	r.meeting = m
	r.set = New(&Config{Store: r.store, Meetings: r.store, Writer: r.writer, Records: records, Clock: func() time.Time { return meetingNow }})
	return r
}

func (r *meetingRig) endedMeeting(t *testing.T, at time.Time, keys ...string) (storage.Meeting, string) {
	t.Helper()
	ctx := t.Context()
	session := at.UTC().Format("20060102150405")
	if err := r.store.CreateSession(session, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := r.store.EndSession(session, at.Add(20*time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	m, err := r.store.CreateMeetingOver(ctx, at, at.Add(30*time.Minute))
	if err != nil {
		t.Fatalf("CreateMeetingOver: %v", err)
	}
	for _, key := range keys {
		if err := r.store.AddMeetingIssue(ctx, m.ID, key, storage.MeetingIssueSpoken); err != nil {
			t.Fatal(err)
		}
	}
	return m, session
}

func (r *meetingRig) earlierMeeting(t *testing.T, at time.Time, keys []string, items ...storage.Item) map[string]int64 {
	t.Helper()
	ctx := t.Context()
	m, _ := r.endedMeeting(t, at, keys...)
	ids := map[string]int64{}
	for i := range items {
		it := items[i]
		filed := it.FiledKey
		it.FiledKey = ""
		id, err := r.store.RecordItem(ctx, m.ID, it)
		if err != nil {
			t.Fatalf("RecordItem(%q): %v", it.Text, err)
		}
		if filed != "" {
			if err := r.store.MarkFiled(ctx, id, filed); err != nil {
				t.Fatal(err)
			}
		}
		ids[it.Text] = id
	}
	return ids
}

func (r *meetingRig) notedMeeting(t *testing.T, at time.Time) (storage.Meeting, string) {
	t.Helper()
	ctx := t.Context()
	m, session := r.endedMeeting(t, at, "LINUX-2718")
	generation, err := r.store.StartMeetingNotes(ctx, m.ID)
	if err != nil {
		t.Fatalf("StartMeetingNotes: %v", err)
	}
	notes := &storage.Notes{
		BottomLine: []string{"The offsite is in March.", "Aditya orders the new chairs.", "The kitchen needs restocking."},
		Decisions:  []storage.NotesDecision{{Text: "Hold the offsite in March", Status: storage.DecisionAgreedDirection, Time: "0:05:00"}},
	}
	if _, err := r.store.StoreMeetingNotes(ctx, m.ID, generation, "Office planning", notes); err != nil {
		t.Fatalf("StoreMeetingNotes: %v", err)
	}
	if m, err = r.store.Meeting(ctx, m.ID); err != nil {
		t.Fatal(err)
	}
	if m.NotesVersion != 1 {
		t.Fatalf("control: the earlier meeting has notes version %d, want 1", m.NotesVersion)
	}
	return m, session
}

func (r *meetingRig) run(t *testing.T, name string, args any) Result {
	t.Helper()
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return r.set.Run(context.Background(), Call{ID: name + "-" + string(encoded), Name: name, Args: encoded, SessionID: meetingSession, Exchange: 1, At: meetingNow})
}

func (r *meetingRig) items(t *testing.T) []storage.Item {
	t.Helper()
	items, err := r.store.MeetingItems(t.Context(), r.meeting.ID)
	if err != nil {
		t.Fatal(err)
	}
	return items
}

type openItemsOutput struct {
	Today  string   `json:"today"`
	Issues []string `json:"issues"`
	Items  []struct {
		Kind        string `json:"kind"`
		Text        string `json:"text"`
		Status      string `json:"status"`
		Owner       string `json:"owner"`
		Due         string `json:"due"`
		PastDue     bool   `json:"past_due"`
		MeetingDate string `json:"meeting_date"`
		FiledKey    string `json:"filed_key"`
		FiledStatus string `json:"filed_status"`
	} `json:"items"`
	More int `json:"more"`
}

// TestStartTheMeetingReadsTheOpenItemsOfEarlierMeetingsPastDueFirst fails
// if the opening leaves out an open item of an earlier meeting on the
// meeting's issue, lists a closed one (a decision taken, an item whose issue
// is done, one of another issue's meeting), lists an item twice, or puts an
// item past its date after one that is not.
func TestStartTheMeetingReadsTheOpenItemsOfEarlierMeetingsPastDueFirst(t *testing.T) {
	first := time.Date(2026, 11, 5, 23, 0, 0, 0, time.UTC)
	r := newMeetingRigAfter(t, issueRecords{statuses: map[string]string{"LINUX-9": "done", "LINUX-10": "in_progress"}}, func(r *meetingRig) {
		r.earlierMeeting(t, first, []string{"LINUX-2718"},
			storage.Item{Kind: storage.ItemAction, Text: "Order the new chairs.", Owner: "Aditya", Due: "2026-11-20"},
			storage.Item{Kind: storage.ItemAction, Text: "Book the larger meeting room", Owner: "Jason", Due: "2026-11-10"},
		)
		r.earlierMeeting(t, first.Add(7*24*time.Hour-time.Hour), []string{"LINUX-2718"},
			storage.Item{Kind: storage.ItemAction, Text: "order the new chairs", Owner: "Aditya", Due: "2026-11-20"},
			storage.Item{Kind: storage.ItemAction, Text: "Draft the onboarding checklist", Owner: ""},
			storage.Item{Kind: storage.ItemQuestion, Text: "Who has the badge printer key?", Owner: "Aditya"},
			storage.Item{Kind: storage.ItemDecision, Text: "Hold the offsite in March", Status: storage.DecisionAgreedDirection},
			storage.Item{Kind: storage.ItemDecision, Text: "Move the standup to ten", Status: storage.DecisionOpen},
			storage.Item{Kind: storage.ItemAction, Text: "Pick the offsite venue", Owner: "Sami", Due: "2026-11-01", FiledKey: "LINUX-9"},
			storage.Item{Kind: storage.ItemAction, Text: "Restock the kitchen", Owner: "Nickolai", Due: "2026-11-11", FiledKey: "LINUX-10"},
		)
		r.earlierMeeting(t, first.Add(3*time.Hour), []string{"INFRA-1"},
			storage.Item{Kind: storage.ItemAction, Text: "Another issue's item", Owner: "Sami", Due: "2026-11-01"},
		)
	}, "LINUX-2718")

	result := r.run(t, "open_items", map[string]string{})
	if result.Status != StatusOK {
		t.Fatalf("open_items = %+v", result)
	}
	out := decodeToolOutput[openItemsOutput](t, result)
	var texts []string
	for _, it := range out.Items {
		texts = append(texts, it.Text)
	}
	want := []string{
		"Book the larger meeting room",
		"Restock the kitchen",
		"order the new chairs",
		"Draft the onboarding checklist",
		"Who has the badge printer key?",
		"Move the standup to ten",
	}
	if !slices.Equal(texts, want) {
		t.Fatalf("open items = %q, want %q", texts, want)
	}
	if !out.Items[0].PastDue || !out.Items[1].PastDue || out.Items[2].PastDue || out.Items[3].PastDue {
		t.Fatalf("past due = %v %v %v %v, want the first two only", out.Items[0].PastDue, out.Items[1].PastDue, out.Items[2].PastDue, out.Items[3].PastDue)
	}
	if out.Items[1].FiledKey != "LINUX-10" || out.Items[1].FiledStatus != "in_progress" {
		t.Fatalf("filed item = %+v, want LINUX-10 in progress", out.Items[1])
	}
	if out.Items[5].Kind != storage.ItemDecision || out.Items[5].Status != storage.DecisionOpen {
		t.Fatalf("open decision = %+v", out.Items[5])
	}
	if out.Items[2].MeetingDate != "2026-11-12" || out.Items[0].MeetingDate != "2026-11-05" {
		t.Fatalf("meeting dates = %q, %q; want the later meeting's row of a repeated item", out.Items[2].MeetingDate, out.Items[0].MeetingDate)
	}
	if out.Today != "2026-11-13 (Friday)" || !slices.Equal(out.Issues, []string{"LINUX-2718"}) {
		t.Fatalf("today %q issues %v", out.Today, out.Issues)
	}
}

// TestStartTheMeetingReadsEachItemFromItsLatestMeeting fails if an item is
// read as open from an earlier meeting when a later meeting decided it, or
// if an action item and an open question of one text hide each other.
func TestStartTheMeetingReadsEachItemFromItsLatestMeeting(t *testing.T) {
	first := time.Date(2026, 11, 5, 23, 0, 0, 0, time.UTC)
	r := newMeetingRigAfter(t, issueRecords{}, func(r *meetingRig) {
		r.earlierMeeting(t, first, []string{"LINUX-2718"},
			storage.Item{Kind: storage.ItemDecision, Text: "Move the standup to ten", Status: storage.DecisionOpen},
			storage.Item{Kind: storage.ItemDecision, Text: "Hold the offsite in March", Status: storage.DecisionOpen},
		)
		r.earlierMeeting(t, first.Add(24*time.Hour), []string{"LINUX-2718"},
			storage.Item{Kind: storage.ItemDecision, Text: "move the standup to ten.", Status: storage.DecisionDecided},
			storage.Item{Kind: storage.ItemAction, Text: "Restock the kitchen", Owner: "Jason"},
			storage.Item{Kind: storage.ItemQuestion, Text: "Restock the kitchen", Owner: "Aditya"},
		)
	}, "LINUX-2718")
	out := decodeToolOutput[openItemsOutput](t, r.run(t, "open_items", map[string]string{}))
	var got []string
	for _, it := range out.Items {
		got = append(got, it.Kind+": "+it.Text)
	}
	want := []string{"decision: Hold the offsite in March", "action: Restock the kitchen", "question: Restock the kitchen"}
	if !slices.Equal(got, want) {
		t.Fatalf("open items = %q, want %q", got, want)
	}
}

// TestStartTheMeetingKeepsAFiledItemDispatchDidNotAnswerFor fails if an item
// whose issue Dispatch did not read is dropped as if it were done.
func TestStartTheMeetingKeepsAFiledItemDispatchDidNotAnswerFor(t *testing.T) {
	r := newMeetingRigAfter(t, issueRecords{}, func(r *meetingRig) {
		r.earlierMeeting(t, time.Date(2026, 11, 5, 23, 0, 0, 0, time.UTC), []string{"LINUX-2718"},
			storage.Item{Kind: storage.ItemAction, Text: "Pick the offsite venue", Owner: "Sami", Due: "2026-11-01", FiledKey: "LINUX-9"})
	}, "LINUX-2718")
	out := decodeToolOutput[openItemsOutput](t, r.run(t, "open_items", map[string]string{}))
	if len(out.Items) != 1 || out.Items[0].FiledStatus != "unread" {
		t.Fatalf("items = %+v, want the filed item with its status unread", out.Items)
	}
}

// TestStartTheMeetingNamesTheIssueAsked fails if an issue the request names
// is not read when the meeting names none, or if a meeting with no issue is
// not refused with a question for the room.
func TestStartTheMeetingNamesTheIssueAsked(t *testing.T) {
	r := newMeetingRigAfter(t, issueRecords{}, func(r *meetingRig) {
		r.earlierMeeting(t, time.Date(2026, 11, 5, 23, 0, 0, 0, time.UTC), []string{"LINUX-2718"},
			storage.Item{Kind: storage.ItemAction, Text: "Pick the offsite venue", Owner: "Sami"})
	})
	if got := r.run(t, "open_items", map[string]string{}); got.Status != StatusRefused || !strings.Contains(got.Output, "names no issue") {
		t.Fatalf("open_items with no issue = %+v, want a refusal that asks which issue", got)
	}
	out := decodeToolOutput[openItemsOutput](t, r.run(t, "open_items", map[string]string{"issue": "linux-2718"}))
	if len(out.Items) != 1 || out.Items[0].Text != "Pick the offsite venue" {
		t.Fatalf("items of the named issue = %+v", out.Items)
	}
}

type transcriptOutput struct {
	Meeting string `json:"meeting"`
	Today   string `json:"today"`
	From    int    `json:"from"`
	Text    string `json:"text"`
	Next    int    `json:"next"`
	Items   []struct {
		Item    int64  `json:"item"`
		Kind    string `json:"kind"`
		Text    string `json:"text"`
		Status  string `json:"status"`
		Time    string `json:"time"`
		Settled bool   `json:"settled"`
	} `json:"items"`
}

// TestMeetingTranscriptReadsEveryPartOfTheMeeting fails if a session of the
// meeting is left out, a session outside it read, a line not timed from the
// meeting's start, or a recorded item not listed with its row.
func TestMeetingTranscriptReadsEveryPartOfTheMeeting(t *testing.T) {
	r := newMeetingRigAfter(t, nil, func(r *meetingRig) {
		if err := r.store.CreateSession("outside", meetingNow.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := r.store.AppendSegment("outside", transcribe.Segment{Speaker: 1, Text: "not this meeting", Timestamp: meetingNow.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		if err := r.store.EndSession("outside", meetingNow.Add(-50*time.Minute), "", ""); err != nil {
			t.Fatal(err)
		}
	}, "LINUX-2718")
	if err := r.store.AppendSegment(meetingSession, transcribe.Segment{Speaker: 1, Text: "we hold the offsite in March", Timestamp: meetingNow.Add(-6 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := r.store.EndSession(meetingSession, meetingNow.Add(-5*time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := r.store.CreateSession("second", meetingNow.Add(-4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := r.store.AppendSegment("second", transcribe.Segment{Speaker: 2, Text: "Aditya orders the chairs", Timestamp: meetingNow.Add(-3 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	said := meetingNow.Add(-6 * time.Minute)
	id, err := r.store.RecordItem(t.Context(), r.meeting.ID, storage.Item{Kind: storage.ItemDecision, Text: "Hold the offsite", Status: storage.DecisionAgreedDirection, SaidAt: &said})
	if err != nil {
		t.Fatal(err)
	}
	result := r.run(t, "meeting_transcript", map[string]string{})
	if result.Status != StatusOK {
		t.Fatalf("meeting_transcript = %+v", result)
	}
	out := decodeToolOutput[transcriptOutput](t, result)
	const want = "[0:02:00] Part 1, Speaker 1: we hold the offsite in March\n[0:05:00] Part 2, Speaker 2: Aditya orders the chairs"
	if out.Text != want || out.Next != 0 {
		t.Fatalf("text = %q with next %d, want %q and no next", out.Text, out.Next, want)
	}
	if len(out.Items) != 1 || out.Items[0].Item != id || out.Items[0].Time != "0:02:00" || out.Items[0].Status != storage.DecisionAgreedDirection {
		t.Fatalf("items = %+v, want item %d at 0:02:00", out.Items, id)
	}
	if out.Meeting != r.meeting.ID || out.Today != "2026-11-13 (Friday)" {
		t.Fatalf("meeting %q today %q", out.Meeting, out.Today)
	}
}

// TestMeetingTranscriptReadsALongMeetingPageByPage fails if a meeting longer
// than one page is not read from its start, if a page is larger than the
// bound, if reading on from each page's next does not give every line once
// and in order, if from past the transcript's end is not refused, or if the
// practices that record from the transcript do not read every page.
func TestMeetingTranscriptReadsALongMeetingPageByPage(t *testing.T) {
	r := newMeetingRig(t, nil, "LINUX-2718")
	start := meetingNow.Add(-7 * time.Minute)
	var said []string
	size := -1
	for i := range 700 {
		text := fmt.Sprintf("line %03d: %s", i, strings.Repeat("the chairs, the venue and the kitchen ", 4))
		if err := r.store.AppendSegment(meetingSession, transcribe.Segment{Speaker: 1, Text: text, Timestamp: start.Add(time.Duration(i) * time.Second)}); err != nil {
			t.Fatal(err)
		}
		said = append(said, strings.TrimSpace(text))
		size += 1 + len(said[i])
	}
	if size <= maxMeetingTranscript {
		t.Fatalf("control: the meeting's words, %d bytes, fit one page of %d", size, maxMeetingTranscript)
	}
	var lines []string
	pages, from := 0, 0
	for {
		pages++
		if pages > len(said) {
			t.Fatalf("meeting_transcript gave a next past %d pages", len(said))
		}
		args := map[string]int{}
		if from != 0 {
			args["from"] = from
		}
		result := r.run(t, "meeting_transcript", args)
		if result.Status != StatusOK {
			t.Fatalf("meeting_transcript from %d = %+v", from, result)
		}
		out := decodeToolOutput[transcriptOutput](t, result)
		if len(out.Text) > maxMeetingTranscript || out.From != from {
			t.Fatalf("page from %d holds %d bytes from line %d, want at most %d from line %d", from, len(out.Text), out.From, maxMeetingTranscript, from)
		}
		page := strings.Split(out.Text, "\n")
		if !strings.HasSuffix(page[0], said[len(lines)]) {
			t.Fatalf("the page from %d starts %q, want the line said %q", from, page[0], said[len(lines)])
		}
		lines = append(lines, page...)
		if out.Next == 0 {
			break
		}
		if out.Next != len(lines) {
			t.Fatalf("page from %d gives next %d after %d lines", from, out.Next, len(lines))
		}
		from = out.Next
	}
	if len(lines) != len(said) {
		t.Fatalf("the pages hold %d lines, want %d", len(lines), len(said))
	}
	for i := range said {
		if !strings.HasSuffix(lines[i], said[i]) {
			t.Fatalf("line %d of the pages = %q, want the line said %q", i, lines[i], said[i])
		}
	}
	if got := r.run(t, "meeting_transcript", map[string]int{"from": len(said) + 1}); got.Status != StatusRefused {
		t.Fatalf("meeting_transcript from past its end = %+v, want refused", got)
	}
	practices := 0
	for _, line := range Routing(r.set.Functions()) {
		if strings.HasPrefix(line, `"What have we decided?"`) || strings.HasPrefix(line, `"Wrap up"`) {
			practices++
			if !strings.Contains(line, readWholeTranscript) {
				t.Errorf("the practice %q does not read every page (%q)", line, readWholeTranscript)
			}
		}
	}
	if practices != 2 {
		t.Fatalf("found %d practices that read the transcript, want 2", practices)
	}
}

// TestRecordItemsKeepsEachItemAtItsTime fails if a decision is not kept
// with its status and its time in the meeting, if saying it again makes a
// second row, or if a wrong item is recorded or not refused.
func TestRecordItemsKeepsEachItemAtItsTime(t *testing.T) {
	r := newMeetingRig(t, nil, "LINUX-2718")
	var recorded []int64
	for _, item := range []map[string]string{
		{"kind": "decision", "text": "Hold the offsite in March", "status": "agreed direction", "time": "0:03:30"},
		{"kind": "action", "text": "Order the new chairs", "owner": "Aditya", "due": "2026-11-14"},
	} {
		result := r.run(t, "record_items", item)
		if result.Status != StatusOK {
			t.Fatalf("record_items %v = %+v", item, result)
		}
		recorded = append(recorded, decodeToolOutput[struct {
			Item int64 `json:"item"`
		}](t, result).Item)
	}
	items := r.items(t)
	if len(items) != 2 || recorded[0] != items[0].ID || recorded[1] != items[1].ID {
		t.Fatalf("recorded %v, rows %+v", recorded, items)
	}
	origin := meetingNow.Add(-8 * time.Minute)
	if items[0].Status != storage.DecisionAgreedDirection || items[0].SaidAt == nil || !items[0].SaidAt.Equal(origin.Add(3*time.Minute+30*time.Second)) {
		t.Fatalf("decision row = %+v, want agreed direction said at origin+3:30", items[0])
	}
	if got := r.run(t, "record_items", map[string]string{"kind": "decision", "text": "hold the offsite in march.", "status": "decided"}); got.Status != StatusOK {
		t.Fatalf("record again = %+v", got)
	}
	if items := r.items(t); len(items) != 2 || items[0].Status != storage.DecisionDecided || items[0].SaidAt == nil || !items[0].SaidAt.Equal(origin.Add(3*time.Minute+30*time.Second)) {
		t.Fatalf("after saying it again rows = %+v, want one row now decided, still at origin+3:30", items)
	}
	for name, bad := range map[string]map[string]string{
		"status":   {"kind": "decision", "text": "Move the standup", "status": "likely", "time": "0:04:00"},
		"date":     {"kind": "action", "text": "Restock the kitchen", "due": "Friday"},
		"time":     {"kind": "question", "text": "Who has the badge printer key?", "time": "12 minutes"},
		"kind":     {"kind": "risk", "text": "Parking"},
		"no text":  {"kind": "action", "text": " "},
		"question": {"kind": "question", "text": "Who has the badge printer key?", "status": "open"},
		"no time":  {"kind": "decision", "text": "Move the standup", "status": "decided"},
	} {
		if got := r.run(t, "record_items", bad); got.Status != StatusRefused {
			t.Errorf("%s: record_items = %+v, want refused", name, got)
		}
	}
	if items := r.items(t); len(items) != 2 {
		t.Fatalf("a refused item was recorded: %+v", items)
	}
}

// TestRecordItemsRefusesAnItemOfAnotherMeetingOrKind fails if record_items,
// given an item this meeting does not hold, or a recorded item as another
// kind, records anything or is not refused.
func TestRecordItemsRefusesAnItemOfAnotherMeetingOrKind(t *testing.T) {
	var other int64
	r := newMeetingRigAfter(t, nil, func(r *meetingRig) {
		other = r.earlierMeeting(t, time.Date(2026, 11, 5, 23, 0, 0, 0, time.UTC), nil, storage.Item{Kind: storage.ItemAction, Text: "Someone else's item"})["Someone else's item"]
	}, "LINUX-2718")
	decision, err := r.store.RecordItem(t.Context(), r.meeting.ID, storage.Item{Kind: storage.ItemDecision, Text: "Hold the offsite", Status: storage.DecisionDecided})
	if err != nil {
		t.Fatal(err)
	}
	for name, wrong := range map[string]map[string]any{
		"an unknown item":        {"item": 9999, "kind": "action", "text": "Restock the kitchen"},
		"another meeting's item": {"item": other, "kind": "action", "text": "Someone else's item"},
		"another kind":           {"item": decision, "kind": "action", "text": "Hold the offsite"},
	} {
		if got := r.run(t, "record_items", wrong); got.Status != StatusRefused {
			t.Errorf("%s: record_items = %+v, want refused", name, got)
		}
		if items := r.items(t); len(items) != 1 || items[0].Kind != storage.ItemDecision {
			t.Fatalf("%s: the refused item changed the rows: %+v", name, items)
		}
	}
	control := r.run(t, "record_items", map[string]any{"item": decision, "kind": "decision", "text": "Hold the offsite", "status": "disputed"})
	if items := r.items(t); control.Status != StatusOK || len(items) != 1 || items[0].Status != storage.DecisionDisputed {
		t.Fatalf("control: the decision named as a decision = %+v, rows %+v", control, items)
	}
}

// TestRecordItemsKeepsANewDecisionOnlyWithItsTime fails if a decision not
// recorded yet is kept without its time in the meeting, or if one already
// recorded, given again without a time, by its text or its item, is refused
// or loses its time.
func TestRecordItemsKeepsANewDecisionOnlyWithItsTime(t *testing.T) {
	r := newMeetingRig(t, nil, "LINUX-2718")
	decision := func(fields map[string]any) Result {
		t.Helper()
		item := map[string]any{"kind": "decision", "text": "Hold the offsite in March", "status": "decided"}
		maps.Copy(item, fields)
		return r.run(t, "record_items", item)
	}
	if got := decision(nil); got.Status != StatusRefused || !strings.Contains(got.Output, "time") {
		t.Fatalf("a new decision with no time = %+v, want refused for its time", got)
	}
	if items := r.items(t); len(items) != 0 {
		t.Fatalf("a decision with no time was recorded: %+v", items)
	}
	if got := decision(map[string]any{"time": "0:03:30"}); got.Status != StatusOK {
		t.Fatalf("control: the decision with its time = %+v", got)
	}
	id := r.items(t)[0].ID
	if got := decision(map[string]any{"text": "hold the offsite in march.", "status": "agreed direction"}); got.Status != StatusOK {
		t.Fatalf("the decision again by its text, with no time = %+v", got)
	}
	if got := decision(map[string]any{"item": id, "status": "disputed"}); got.Status != StatusOK {
		t.Fatalf("the decision again by its item, with no time = %+v", got)
	}
	saidAt := meetingNow.Add(-8*time.Minute + 3*time.Minute + 30*time.Second)
	if items := r.items(t); len(items) != 1 || items[0].Status != storage.DecisionDisputed || items[0].SaidAt == nil || !items[0].SaidAt.Equal(saidAt) {
		t.Fatalf("rows = %+v, want the one decision, disputed, still said at %s", items, saidAt)
	}
}

// TestSettleItemSettlesAnActionOnlyWithItsOwnerAndDate fails if an action
// item settles without a date, an open question's owner is not kept, a
// decision settles, or an item of another meeting is touched.
func TestSettleItemSettlesAnActionOnlyWithItsOwnerAndDate(t *testing.T) {
	var other int64
	r := newMeetingRigAfter(t, nil, func(r *meetingRig) {
		other = r.earlierMeeting(t, time.Date(2026, 11, 5, 23, 0, 0, 0, time.UTC), nil, storage.Item{Kind: storage.ItemAction, Text: "Someone else's item"})["Someone else's item"]
	}, "LINUX-2718")
	ctx := t.Context()
	action, err := r.store.RecordItem(ctx, r.meeting.ID, storage.Item{Kind: storage.ItemAction, Text: "Book the larger meeting room", Owner: "Jason"})
	if err != nil {
		t.Fatal(err)
	}
	question, err := r.store.RecordItem(ctx, r.meeting.ID, storage.Item{Kind: storage.ItemQuestion, Text: "Who has the badge printer key?"})
	if err != nil {
		t.Fatal(err)
	}
	decision, err := r.store.RecordItem(ctx, r.meeting.ID, storage.Item{Kind: storage.ItemDecision, Text: "Hold the offsite", Status: storage.DecisionDecided})
	if err != nil {
		t.Fatal(err)
	}

	if got := r.run(t, "settle_item", map[string]any{"item": action, "owner": "Jason"}); got.Status != StatusRefused {
		t.Fatalf("settle with no date = %+v, want refused", got)
	}
	if got := r.run(t, "settle_item", map[string]any{"item": action, "owner": "Jason", "due": "Friday"}); got.Status != StatusRefused {
		t.Fatalf("settle with a weekday = %+v, want refused", got)
	}
	if got := r.run(t, "settle_item", map[string]any{"item": action, "owner": "Jason", "due": "2026-11-20"}); got.Status != StatusOK {
		t.Fatalf("settle = %+v", got)
	}
	if got := r.run(t, "settle_item", map[string]any{"item": question, "owner": "Aditya"}); got.Status != StatusOK {
		t.Fatalf("settle a question's owner = %+v", got)
	}
	if got := r.run(t, "settle_item", map[string]any{"item": decision, "owner": "Jason", "due": "2026-11-20"}); got.Status != StatusRefused {
		t.Fatalf("settle a decision = %+v, want refused", got)
	}
	if got := r.run(t, "settle_item", map[string]any{"item": other, "owner": "Jason", "due": "2026-11-20"}); got.Status != StatusRefused {
		t.Fatalf("settle another meeting's item = %+v, want refused", got)
	}
	byID := map[int64]storage.Item{}
	for _, it := range r.items(t) {
		byID[it.ID] = it
	}
	if a := byID[action]; a.SettledAt == nil || a.Owner != "Jason" || a.Due != "2026-11-20" {
		t.Fatalf("action = %+v, want settled by Jason for 2026-11-20", a)
	}
	if q := byID[question]; q.Owner != "Aditya" || q.SettledAt != nil {
		t.Fatalf("question = %+v, want Aditya finding out, with no date", q)
	}
	if d := byID[decision]; d.SettledAt != nil {
		t.Fatalf("decision settled: %+v", d)
	}
}

// TestEndMeetingClosesTheMeetingAsItsWrapUp fails if the wrap-up's end does
// not close the meeting with the reason wrapup, or a second end is not a
// quiet success.
func TestEndMeetingClosesTheMeetingAsItsWrapUp(t *testing.T) {
	r := newMeetingRig(t, nil)
	if got := r.run(t, "end_meeting", map[string]string{}); got.Status != StatusOK {
		t.Fatalf("end_meeting = %+v", got)
	}
	m, err := r.store.Meeting(t.Context(), r.meeting.ID)
	if err != nil {
		t.Fatal(err)
	}
	if m.EndAt == nil || !m.EndAt.Equal(meetingNow) || m.EndReason != storage.MeetingEndWrapup {
		t.Fatalf("meeting = %+v, want ended now by its wrap-up", m)
	}
	if got := r.run(t, "end_meeting", map[string]string{}); got.Status != StatusOK {
		t.Fatalf("a second end_meeting = %+v", got)
	}
}

// TestMeetingFunctionsRefuseARecordingInNoMeeting fails if a function of
// the practices runs for a recording session no meeting holds.
func TestMeetingFunctionsRefuseARecordingInNoMeeting(t *testing.T) {
	r := newMeetingRig(t, nil, "LINUX-2718")
	if err := r.store.CreateTestSession("test", meetingNow); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"open_items", "meeting_transcript", "record_items", "settle_item", "end_meeting"} {
		got := r.set.Run(context.Background(), Call{ID: name, Name: name, Args: json.RawMessage(`{}`), SessionID: "test"})
		if got.Status != StatusRefused || !strings.Contains(got.Output, "no meeting") {
			t.Errorf("%s in no meeting = %+v, want refused", name, got)
		}
	}
}

func (r *meetingRig) settledItem(t *testing.T, text string) int64 {
	t.Helper()
	id, err := r.store.RecordItem(t.Context(), r.meeting.ID, storage.Item{Kind: storage.ItemAction, Text: text, Owner: "Aditya"})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.store.SettleItem(t.Context(), id, "Aditya", "2026-11-14", meetingNow); err != nil {
		t.Fatal(err)
	}
	return id
}

func (r *meetingRig) filedKey(t *testing.T, id int64) string {
	t.Helper()
	items := r.items(t)
	for i := range items {
		if items[i].ID == id {
			return items[i].FiledKey
		}
	}
	t.Fatalf("no item %d", id)
	return ""
}

func (r *meetingRig) using(meetings Meetings) {
	r.set = New(&Config{Store: r.store, Meetings: meetings, Writer: r.writer, Clock: func() time.Time { return meetingNow }})
}

// TestFileItemFilesASettledItemForItsOwner fails if a settled action item is
// not filed under the meeting's issue with its owner and date named and no
// assignee asked, if it is not marked filed, if an unsettled item or a
// filed one is filed, or if undo leaves it filed.
func TestFileItemFilesASettledItemForItsOwner(t *testing.T) {
	r := newMeetingRig(t, nil, "LINUX-2718")
	ctx := t.Context()
	settled := r.settledItem(t, "Order the new chairs")
	unsettled, err := r.store.RecordItem(ctx, r.meeting.ID, storage.Item{Kind: storage.ItemAction, Text: "Draft the onboarding checklist"})
	if err != nil {
		t.Fatal(err)
	}
	question, err := r.store.RecordItem(ctx, r.meeting.ID, storage.Item{Kind: storage.ItemQuestion, Text: "Who has the badge printer key?", Owner: "Aditya"})
	if err != nil {
		t.Fatal(err)
	}

	if got := r.run(t, "file_item", map[string]any{"item": unsettled, "requester": "Jason"}); got.Status != StatusRefused || !strings.Contains(got.Output, "not settled") {
		t.Fatalf("file an unsettled item = %+v, want refused", got)
	}
	if len(r.writer.issues) != 0 {
		t.Fatalf("an unsettled item was filed: %+v", r.writer.issues)
	}
	got := r.run(t, "file_item", map[string]any{"item": settled, "requester": "Jason"})
	if got.Status != StatusOK {
		t.Fatalf("file_item = %+v", got)
	}
	if len(r.writer.issues) != 1 {
		t.Fatalf("issues = %+v, want one", r.writer.issues)
	}
	issue := r.writer.issues[0]
	if issue.Project != "LINUX" || issue.Parent != "LINUX-2718" || issue.Title != "Order the new chairs" {
		t.Fatalf("issue = %+v, want under LINUX-2718 titled by the item", issue)
	}
	for _, want := range []string{"Owner: Aditya", "Due: 2026-11-14", "written by Ghost Wispr at the request of Jason, in the meeting of 2026-11-13"} {
		if !strings.Contains(issue.Body, want) {
			t.Errorf("body %q lacks %q", issue.Body, want)
		}
	}
	if key := r.filedKey(t, settled); key != "TEST-9" {
		t.Fatalf("item filed as %q, want TEST-9", key)
	}
	if again := r.run(t, "file_item", map[string]any{"item": settled, "requester": "Jason"}); again.Status != StatusRefused || len(r.writer.issues) != 1 {
		t.Fatalf("filing a filed item = %+v with %d issues, want refused", again, len(r.writer.issues))
	}
	if got := r.run(t, "file_item", map[string]any{"item": question, "requester": "Jason"}); got.Status != StatusOK || !strings.Contains(r.writer.issues[1].Body, "Aditya finds out") {
		t.Fatalf("file a question with its owner = %+v, issues %+v", got, r.writer.issues)
	}
	refused := r.run(t, "file_item", map[string]any{"item": unsettled, "requester": "Jason", "parent": "LINUX-1"})
	if refused.Status != StatusRefused || len(r.writer.issues) != 2 {
		t.Fatalf("an unsettled item with a parent = %+v, issues %+v; want refused", refused, r.writer.issues)
	}
	if undone := r.run(t, "undo", map[string]string{"act": "a1"}); undone.Status == StatusOK {
		t.Fatalf("undo of the refused act a1 = %+v", undone)
	}
	filedAct := decodeToolOutput[struct {
		Act string `json:"act"`
	}](t, got).Act
	if got := r.run(t, "undo", map[string]string{"act": filedAct}); got.Status != StatusOK {
		t.Fatalf("undo of %s = %+v", filedAct, got)
	}
	if len(r.writer.closed) != 1 || !strings.HasPrefix(r.writer.closed[0], "TEST-9|") {
		t.Fatalf("closed = %v, want the filed issue", r.writer.closed)
	}
	if key := r.filedKey(t, settled); key != "" {
		t.Fatalf("after undo the item is filed as %q, want not filed", key)
	}
	if key := r.filedKey(t, question); key != "TEST-9" {
		t.Fatalf("undo of another act changed the question's filing to %q", key)
	}
}

// TestFileItemWithNoIssueAsksWhere fails if an item of a meeting that names
// no issue is filed with no project or parent given.
func TestFileItemWithNoIssueAsksWhere(t *testing.T) {
	r := newMeetingRig(t, nil)
	id := r.settledItem(t, "Order the new chairs")
	if got := r.run(t, "file_item", map[string]any{"item": id}); got.Status != StatusRefused || len(r.writer.issues) != 0 {
		t.Fatalf("file with nowhere to file = %+v, issues %+v", got, r.writer.issues)
	}
	if got := r.run(t, "file_item", map[string]any{"item": id, "project": "LINUX"}); got.Status != StatusOK || len(r.writer.issues) != 1 || r.writer.issues[0].Project != "LINUX" || r.writer.issues[0].Parent != "" {
		t.Fatalf("file in a named project = %+v, issues %+v", got, r.writer.issues)
	}
}

// TestFileItemUnderARefusedParentFilesNothingElsewhere fails if file_item,
// when Dispatch refuses the meeting's issue as the parent, files the item
// anywhere else, marks it filed, or does not tell the voice and the record
// why it was not done. Its control files the item once Dispatch takes the
// parent.
func TestFileItemUnderARefusedParentFilesNothingElsewhere(t *testing.T) {
	r := newMeetingRig(t, nil, "LINUX-2718")
	r.writer.refuseParent = true
	id := r.settledItem(t, "Order the new chairs")
	got := r.run(t, "file_item", map[string]any{"item": id, "requester": "Jason"})
	if got.Status != StatusError || !strings.Contains(got.Output, "parent refused") {
		t.Fatalf("file_item under a refused parent = %+v, want an error that says the parent was refused", got)
	}
	if len(r.writer.issues) != 1 || r.writer.issues[0].Parent != "LINUX-2718" {
		t.Fatalf("issues = %+v, want only the one Dispatch refused under LINUX-2718", r.writer.issues)
	}
	if key := r.filedKey(t, id); key != "" {
		t.Fatalf("the item reads filed as %q, want not filed", key)
	}
	rows, err := r.store.VoiceItems(meetingSession)
	if err != nil || len(rows) != 1 || rows[0].Status != "error" || rows[0].Reason != dispatch.ErrParentRefused.Error() {
		t.Fatalf("record rows = %+v (%v), want the write failed with the parent refused", rows, err)
	}
	r.writer.refuseParent = false
	if got := r.run(t, "file_item", map[string]any{"item": id, "requester": "Sami"}); got.Status != StatusOK || len(r.writer.issues) != 2 || r.writer.issues[1].Parent != "LINUX-2718" {
		t.Fatalf("control: file_item once the parent is taken = %+v, issues %+v", got, r.writer.issues)
	}
}

// TestAMeetingActIsDatedByItsMeeting fails if file_item's text, or the
// request put_notes records, is dated by the day its recording session
// started rather than the day its meeting started, in a meeting that ran
// past midnight.
func TestAMeetingActIsDatedByItsMeeting(t *testing.T) {
	const first, late = "20261112234500", "20261113000400"
	store := sessionMeeting(t, first, time.Date(2026, 11, 12, 23, 45, 0, 0, time.UTC))
	if err := store.EndSession(first, time.Date(2026, 11, 12, 23, 59, 0, 0, time.UTC), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession(late, time.Date(2026, 11, 13, 0, 4, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	m, err := store.MeetingForSession(t.Context(), late)
	if err != nil || m.StartAt.UTC().Format(dueLayout) != "2026-11-12" {
		t.Fatalf("control: the late session's meeting = %+v (%v), want the one that started on 2026-11-12", m, err)
	}
	if err := store.AddMeetingIssue(t.Context(), m.ID, "LINUX-2718", storage.MeetingIssueEvent); err != nil {
		t.Fatal(err)
	}
	r := &meetingRig{store: store, writer: &actWriter{}, meeting: m}
	r.using(store)
	id := r.settledItem(t, "Order the new chairs")
	call := func(name, args string) Result {
		t.Helper()
		got := r.set.Run(context.Background(), Call{ID: name, Name: name, Args: json.RawMessage(args), SessionID: late, Exchange: 1, At: meetingNow})
		if got.Status != StatusOK {
			t.Fatalf("%s = %+v", name, got)
		}
		return got
	}
	call("file_item", fmt.Sprintf(`{"item":%d,"requester":"Jason"}`, id))
	body := r.writer.issues[0].Body
	if !strings.Contains(body, "Action item from the meeting of 2026-11-12") || !strings.HasSuffix(body, "written by Ghost Wispr at the request of Jason, in the meeting of 2026-11-12") {
		t.Fatalf("issue body %q, want it dated 2026-11-12 throughout", body)
	}
	call("put_notes", `{"issue":"SANDBOX-1","requester":"Jason"}`)
	rows, err := store.VoiceItems(late)
	if err != nil || len(rows) != 2 || !strings.HasSuffix(rows[1].Text, "written by Ghost Wispr at the request of Jason, in the meeting of 2026-11-12") {
		t.Fatalf("record rows = %+v (%v), want the notes request dated 2026-11-12", rows, err)
	}
}

// TestAMeetingActIsDatedByItsDayInTheOffice fails if file_item's text, the
// request put_notes records, or its notes' document is dated by the UTC day
// of a meeting that started at 21:00 in the office, the next day in UTC.
func TestAMeetingActIsDatedByItsDayInTheOffice(t *testing.T) {
	office, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	const session = "20261221050000"
	start := time.Date(2026, 12, 20, 21, 0, 0, 0, office).UTC()
	store := sessionMeeting(t, session, start)
	m, err := store.MeetingForSession(t.Context(), session)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AddMeetingIssue(t.Context(), m.ID, "LINUX-2718", storage.MeetingIssueEvent); err != nil {
		t.Fatal(err)
	}
	r := &meetingRig{store: store, writer: &actWriter{}, meeting: m}
	r.set = New(&Config{Store: store, Meetings: store, Writer: r.writer, Clock: func() time.Time { return start.Add(time.Hour) }, Zone: func() *time.Location { return office }})
	id := r.settledItem(t, "Order the new chairs")
	call := func(name, args string) {
		t.Helper()
		if got := r.set.Run(context.Background(), Call{ID: name, Name: name, Args: json.RawMessage(args), SessionID: session, Exchange: 1, At: start.Add(time.Hour)}); got.Status != StatusOK {
			t.Fatalf("%s = %+v", name, got)
		}
	}
	call("file_item", fmt.Sprintf(`{"item":%d,"requester":"Jason"}`, id))
	body := r.writer.issues[0].Body
	if !strings.Contains(body, "Action item from the meeting of 2026-12-20") || !strings.HasSuffix(body, "written by Ghost Wispr at the request of Jason, in the meeting of 2026-12-20") {
		t.Fatalf("issue body %q, want it dated 2026-12-20, the office's day, throughout", body)
	}
	call("put_notes", `{"issue":"SANDBOX-1","requester":"Jason"}`)
	rows, err := store.VoiceItems(session)
	if err != nil || len(rows) != 2 || !strings.HasSuffix(rows[1].Text, "written by Ghost Wispr at the request of Jason, in the meeting of 2026-12-20") {
		t.Fatalf("record rows = %+v (%v), want the notes request dated 2026-12-20", rows, err)
	}
	if targets := r.noteTargets(t, m.ID); len(targets) != 1 || targets[0].ArtifactSlug != "meeting-2026-12-20" {
		t.Fatalf("note targets = %+v, want the document meeting-2026-12-20", targets)
	}
}
type failingFilings struct {
	*storage.SQLiteStore
	markFails, unmarkFails bool
}

var errRecordLocked = errors.New("the meeting record is locked")

func (m *failingFilings) MarkFiled(ctx context.Context, itemID int64, key string) error {
	if m.markFails {
		return errRecordLocked
	}
	return m.SQLiteStore.MarkFiled(ctx, itemID, key)
}

func (m *failingFilings) UnmarkFiled(ctx context.Context, itemID int64, key string) error {
	if m.unmarkFails {
		return errRecordLocked
	}
	return m.SQLiteStore.UnmarkFiled(ctx, itemID, key)
}

// TestAFilingTheMeetingRecordDidNotKeepIsNotFiledAgain fails if, when the
// meeting record does not keep an item Dispatch filed, the voice is not
// told, a second file_item files the item again, or the filing is not
// recorded once the record takes it.
func TestAFilingTheMeetingRecordDidNotKeepIsNotFiledAgain(t *testing.T) {
	r := newMeetingRig(t, nil, "LINUX-2718")
	id := r.settledItem(t, "Order the new chairs")
	meetings := &failingFilings{SQLiteStore: r.store, markFails: true}
	r.using(meetings)
	if got := r.run(t, "file_item", map[string]any{"item": id, "requester": "Jason"}); got.Status != StatusOK || !strings.Contains(got.Output, "did not keep") {
		t.Fatalf("file_item = %+v, want it filed, and the voice told the record did not keep it", got)
	}
	if again := r.run(t, "file_item", map[string]any{"item": id}); again.Status != StatusRefused || !strings.Contains(again.Output, "TEST-9") || len(r.writer.issues) != 1 {
		t.Fatalf("file_item again = %+v with issues %+v, want refused as filed as TEST-9", again, r.writer.issues)
	}
	meetings.markFails = false
	if again := r.run(t, "file_item", map[string]any{"item": id, "requester": "Sami"}); again.Status != StatusRefused || len(r.writer.issues) != 1 {
		t.Fatalf("file_item once the record works = %+v with issues %+v, want refused", again, r.writer.issues)
	}
	if key := r.filedKey(t, id); key != "TEST-9" {
		t.Fatalf("the record holds the item filed as %q, want TEST-9 once it takes it", key)
	}
}

// TestAnUndoTheMeetingRecordDidNotKeepSaysSo fails if undo of a filed item
// reports success while the meeting record still holds the item filed, if
// a second undo closes the issue again, or if the item cannot be filed
// again once the record takes the change.
func TestAnUndoTheMeetingRecordDidNotKeepSaysSo(t *testing.T) {
	r := newMeetingRig(t, nil, "LINUX-2718")
	id := r.settledItem(t, "Order the new chairs")
	meetings := &failingFilings{SQLiteStore: r.store}
	r.using(meetings)
	act := decodeToolOutput[struct {
		Act string `json:"act"`
	}](t, r.run(t, "file_item", map[string]any{"item": id})).Act
	meetings.unmarkFails = true
	undo := r.run(t, "undo", map[string]string{"act": act})
	if undo.Status == StatusOK || !strings.Contains(undo.Output, "still holds") || len(r.writer.closed) != 1 {
		t.Fatalf("undo = %+v with closed %v, want the issue closed and the voice told the record still holds the item filed", undo, r.writer.closed)
	}
	if again := r.run(t, "undo", map[string]any{"act": act, "requester": "Jason"}); again.Status != StatusRefused || len(r.writer.closed) != 1 {
		t.Fatalf("a second undo = %+v with closed %v, want refused", again, r.writer.closed)
	}
	meetings.unmarkFails = false
	if refiled := r.run(t, "file_item", map[string]any{"item": id, "requester": "Jason"}); refiled.Status != StatusOK || len(r.writer.issues) != 2 {
		t.Fatalf("file_item once the record works = %+v with issues %+v, want it filed again", refiled, r.writer.issues)
	}
}

// TestAFilingTheRecordDidNotKeepSurvivesARestart fails if, after a restart
// (a function set new over the same store), an item whose MarkFiled failed
// once Dispatch filed it is filed again, or is not recorded as filed once
// the meeting record takes it.
func TestAFilingTheRecordDidNotKeepSurvivesARestart(t *testing.T) {
	r := newMeetingRig(t, nil, "LINUX-2718")
	id := r.settledItem(t, "Order the new chairs")
	meetings := &failingFilings{SQLiteStore: r.store, markFails: true}
	r.using(meetings)
	if got := r.run(t, "file_item", map[string]any{"item": id, "requester": "Jason"}); got.Status != StatusOK {
		t.Fatalf("file_item = %+v", got)
	}
	r.using(meetings)
	if again := r.run(t, "file_item", map[string]any{"item": id}); again.Status != StatusRefused || !strings.Contains(again.Output, "TEST-9") || len(r.writer.issues) != 1 {
		t.Fatalf("file_item after a restart = %+v with issues %+v, want refused as filed as TEST-9", again, r.writer.issues)
	}
	meetings.markFails = false
	r.using(meetings)
	if again := r.run(t, "file_item", map[string]any{"item": id, "requester": "Sami"}); again.Status != StatusRefused || len(r.writer.issues) != 1 {
		t.Fatalf("file_item after a restart, the record working = %+v with issues %+v, want refused", again, r.writer.issues)
	}
	if key := r.filedKey(t, id); key != "TEST-9" {
		t.Fatalf("the record holds the item filed as %q, want TEST-9 once it takes it", key)
	}
}

// TestAnUndoTheRecordDidNotKeepSurvivesARestart fails if, after a restart,
// an item whose filing undo closed while UnmarkFiled failed reads as done
// in a later meeting's opening, a second undo closes its issue again, or
// the item cannot be filed again once the meeting record takes the change.
func TestAnUndoTheRecordDidNotKeepSurvivesARestart(t *testing.T) {
	r := newMeetingRig(t, issueRecords{statuses: map[string]string{"TEST-9": "done"}}, "LINUX-2718")
	id := r.settledItem(t, "Order the new chairs")
	meetings := &failingFilings{SQLiteStore: r.store}
	r.using(meetings)
	act := decodeToolOutput[struct {
		Act string `json:"act"`
	}](t, r.run(t, "file_item", map[string]any{"item": id})).Act
	meetings.unmarkFails = true
	if undo := r.run(t, "undo", map[string]string{"act": act}); undo.Status == StatusOK || len(r.writer.closed) != 1 {
		t.Fatalf("undo = %+v with closed %v, want the issue closed and the undo not reported done", undo, r.writer.closed)
	}
	if key := r.filedKey(t, id); key != "TEST-9" {
		t.Fatalf("control: the record holds the item filed as %q, want TEST-9 still", key)
	}
	r.set = New(&Config{Store: r.store, Meetings: meetings, Writer: r.writer, Records: issueRecords{statuses: map[string]string{"TEST-9": "done"}}, Clock: func() time.Time { return meetingNow }})
	if again := r.run(t, "undo", map[string]any{"act": act, "requester": "Jason"}); again.Status != StatusRefused || len(r.writer.closed) != 1 {
		t.Fatalf("a second undo after a restart = %+v with closed %v, want refused", again, r.writer.closed)
	}
	next := r.laterMeeting(t)
	opening := r.set.Run(context.Background(), Call{ID: "open", Name: "open_items", Args: json.RawMessage(`{}`), SessionID: next, Exchange: 1, At: meetingNow.Add(time.Hour)})
	out := decodeToolOutput[openItemsOutput](t, opening)
	if len(out.Items) != 1 || out.Items[0].Text != "Order the new chairs" || out.Items[0].FiledKey != "" {
		t.Fatalf("the later meeting's opening = %+v (%+v), want the item open and not filed", out.Items, opening)
	}
	meetings.unmarkFails = false
	refiled := r.set.Run(context.Background(), Call{ID: "refile", Name: "file_item", Args: json.RawMessage(fmt.Sprintf(`{"item":%d}`, id)), SessionID: meetingSession, Exchange: 2, At: meetingNow})
	if refiled.Status != StatusOK || len(r.writer.issues) != 2 {
		t.Fatalf("file_item after a restart, the record working = %+v with issues %+v, want it filed again", refiled, r.writer.issues)
	}
}

func (r *meetingRig) laterMeeting(t *testing.T) string {
	t.Helper()
	ctx := t.Context()
	const next = "20261113010000"
	if err := r.store.CloseMeeting(ctx, r.meeting.ID, meetingNow, storage.MeetingEndWrapup); err != nil {
		t.Fatal(err)
	}
	if err := r.store.EndSession(meetingSession, meetingNow, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := r.store.CreateSession(next, meetingNow.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	later, err := r.store.OpenMeeting(ctx, meetingNow.Add(time.Hour+time.Minute), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.store.AddMeetingIssue(ctx, later.ID, "LINUX-2718", storage.MeetingIssueEvent); err != nil {
		t.Fatal(err)
	}
	return next
}

// TestAFilingTheRecordDidNotKeepIsReadInALaterOpening fails if a later
// meeting's opening, after a restart, reads an item whose MarkFiled failed
// as filed nowhere: it must read the issue Dispatch filed it as, and drop
// the item once that issue is done. Its control keeps the item while the
// issue is open, naming the issue.
func TestAFilingTheRecordDidNotKeepIsReadInALaterOpening(t *testing.T) {
	for _, status := range []string{"done", "in_progress"} {
		t.Run(status, func(t *testing.T) {
			records := issueRecords{statuses: map[string]string{"TEST-9": status}}
			r := newMeetingRig(t, records, "LINUX-2718")
			id := r.settledItem(t, "Order the new chairs")
			meetings := &failingFilings{SQLiteStore: r.store, markFails: true}
			r.using(meetings)
			if got := r.run(t, "file_item", map[string]any{"item": id}); got.Status != StatusOK {
				t.Fatalf("file_item = %+v", got)
			}
			next := r.laterMeeting(t)
			r.set = New(&Config{Store: r.store, Meetings: meetings, Writer: r.writer, Records: records, Clock: func() time.Time { return meetingNow }})
			out := decodeToolOutput[openItemsOutput](t, r.set.Run(context.Background(), Call{ID: "open", Name: "open_items", Args: json.RawMessage(`{}`), SessionID: next, Exchange: 1, At: meetingNow.Add(time.Hour)}))
			switch {
			case status == "done" && len(out.Items) != 0:
				t.Fatalf("the later meeting's opening = %+v, want the item dropped, its issue TEST-9 done", out.Items)
			case status != "done" && (len(out.Items) != 1 || out.Items[0].FiledKey != "TEST-9" || out.Items[0].FiledStatus != status):
				t.Fatalf("control: the later meeting's opening = %+v, want the item filed as TEST-9, %s", out.Items, status)
			}
		})
	}
}

// TestAFilingInAMergedRecordingSurvivesARestart fails if, once the recording
// that holds an item's filing is merged into another and the function set
// restarts, file_item files the item again though its MarkFiled failed: the
// filing is in the merged source's voice record.
func TestAFilingInAMergedRecordingSurvivesARestart(t *testing.T) {
	r := newMeetingRig(t, nil, "LINUX-2718")
	id := r.settledItem(t, "Order the new chairs")
	meetings := &failingFilings{SQLiteStore: r.store, markFails: true}
	r.using(meetings)
	if got := r.run(t, "file_item", map[string]any{"item": id}); got.Status != StatusOK {
		t.Fatalf("file_item = %+v", got)
	}
	if err := r.store.EndSession(meetingSession, meetingNow, "", ""); err != nil {
		t.Fatal(err)
	}
	const merged = "20261113000401"
	if err := r.store.MergeSessions(merged, []string{meetingSession}, meetingNow.Add(-8*time.Minute), meetingNow); err != nil {
		t.Fatal(err)
	}
	if m, err := r.store.MeetingForSession(t.Context(), merged); err != nil || m.ID != r.meeting.ID || slices.Contains(m.SessionIDs, meetingSession) {
		t.Fatalf("control: the merged recording's meeting = %+v (%v), want the rig's, holding the merge in place of its source", m, err)
	}
	r.using(meetings)
	again := r.set.Run(context.Background(), Call{ID: "again", Name: "file_item", Args: json.RawMessage(fmt.Sprintf(`{"item":%d}`, id)), SessionID: merged, Exchange: 1, At: meetingNow})
	if again.Status != StatusRefused || !strings.Contains(again.Output, "TEST-9") || len(r.writer.issues) != 1 {
		t.Fatalf("file_item in the merged recording after a restart = %+v with issues %+v, want refused as filed as TEST-9", again, r.writer.issues)
	}
}

// TestAFilingIsRecoveredInTheOrderItsActsHappened fails if, after a restart,
// recovery reads the recordings of a meeting one merge at a time rather than
// in the order their acts happened: recording B filed an item and undid it,
// then recording C filed it again, with the meeting record keeping neither,
// and C was merged with A, which began before B. file_item must then refuse
// the item as filed, not file it a third time.
func TestAFilingIsRecoveredInTheOrderItsActsHappened(t *testing.T) {
	r := newMeetingRig(t, nil, "LINUX-2718")
	ctx := t.Context()
	id := r.settledItem(t, "Order the new chairs")
	meetings := &failingFilings{SQLiteStore: r.store, markFails: true}
	r.using(meetings)
	const recordingB, recordingC, merged = "20261113000600", "20261113000800", "20261113000401"
	call := func(session, name, args string, at time.Time) Result {
		t.Helper()
		return r.set.Run(context.Background(), Call{ID: session + name + args, Name: name, Args: json.RawMessage(args), SessionID: session, Exchange: 1, At: at})
	}
	record := func(session string, start, end time.Time, acts func()) {
		t.Helper()
		if err := r.store.CreateSession(session, start); err != nil {
			t.Fatal(err)
		}
		acts()
		if err := r.store.EndSession(session, end, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.store.EndSession(meetingSession, meetingNow.Add(-7*time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	fileItem := fmt.Sprintf(`{"item":%d}`, id)
	record(recordingB, meetingNow.Add(-6*time.Minute), meetingNow.Add(-4*time.Minute), func() {
		if got := call(recordingB, "file_item", fileItem, meetingNow.Add(-5*time.Minute)); got.Status != StatusOK {
			t.Fatalf("B's file_item = %+v", got)
		}
		if got := call(recordingB, "undo", `{"act":"a1"}`, meetingNow.Add(-4*time.Minute-30*time.Second)); got.Status != StatusOK {
			t.Fatalf("B's undo = %+v", got)
		}
	})
	record(recordingC, meetingNow.Add(-3*time.Minute), meetingNow.Add(-time.Minute), func() {
		if got := call(recordingC, "file_item", fileItem, meetingNow.Add(-2*time.Minute)); got.Status != StatusOK {
			t.Fatalf("C's file_item = %+v", got)
		}
	})
	if err := r.store.MergeSessions(merged, []string{meetingSession, recordingC}, meetingNow.Add(-8*time.Minute), meetingNow.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if m, err := r.store.MeetingForSession(ctx, recordingB); err != nil || !slices.Equal(m.SessionIDs, []string{merged, recordingB}) {
		t.Fatalf("control: the meeting's recordings = %+v (%v), want the merge of A and C, then B", m.SessionIDs, err)
	}
	if key := r.filedKey(t, id); key != "" || len(r.writer.issues) != 2 {
		t.Fatalf("control: the record holds the item filed as %q with issues %+v, want none kept and two filed", key, r.writer.issues)
	}
	r.using(meetings)
	if again := call(recordingB, "file_item", fileItem, meetingNow); again.Status != StatusRefused || !strings.Contains(again.Output, "TEST-9") || len(r.writer.issues) != 2 {
		t.Fatalf("file_item after a restart = %+v with issues %+v, want refused as filed as TEST-9", again, r.writer.issues)
	}
}

// TestRecordItemsRefusesAnUntimedDecisionARenameMadeNew fails if
// record_items, given an untimed decision by the text a recorded one had
// before another call renamed it, records it as a new decision without its
// time.
func TestRecordItemsRefusesAnUntimedDecisionARenameMadeNew(t *testing.T) {
	r := newMeetingRig(t, nil, "LINUX-2718")
	said := meetingNow.Add(-6 * time.Minute)
	id, err := r.store.RecordItem(t.Context(), r.meeting.ID, storage.Item{Kind: storage.ItemDecision, Text: "Use the north room", Status: storage.DecisionDecided, SaidAt: &said})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.run(t, "record_items", map[string]any{"item": id, "kind": "decision", "text": "Use the east room", "status": "decided"}); got.Status != StatusOK {
		t.Fatalf("the rename = %+v", got)
	}
	got := r.run(t, "record_items", map[string]any{"kind": "decision", "text": "use the north room", "status": "proposed"})
	if got.Status != StatusRefused || !strings.Contains(got.Output, "time") {
		t.Fatalf("record_items = %+v, want refused for the new decision's time", got)
	}
	if items := r.items(t); len(items) != 1 || items[0].Text != "Use the east room" {
		t.Fatalf("rows = %+v, want only the renamed decision", items)
	}
}

type blockingMeetings struct {
	*storage.SQLiteStore
	entered chan struct{}
	release chan struct{}
}

func (m *blockingMeetings) MeetingForSession(ctx context.Context, sessionID string) (storage.Meeting, error) {
	m.entered <- struct{}{}
	select {
	case <-m.release:
	case <-ctx.Done():
		return storage.Meeting{}, ctx.Err()
	}
	return m.SQLiteStore.MeetingForSession(ctx, sessionID)
}

// TestAWriteReadsItsMeetingWithoutHoldingTheFunctionSet fails if file_item
// or put_notes reads its meeting while it holds the function set, so that
// another caller waits on the read, or if the voice cannot withdraw the call
// while it reads.
func TestAWriteReadsItsMeetingWithoutHoldingTheFunctionSet(t *testing.T) {
	for _, tc := range []struct{ name, args string }{
		{"file_item", `{"item":1}`},
		{"put_notes", `{"issue":"SANDBOX-1"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newMeetingRig(t, nil, "LINUX-2718")
			meetings := &blockingMeetings{SQLiteStore: r.store, entered: make(chan struct{}, 1), release: make(chan struct{})}
			var released sync.Once
			release := func() { released.Do(func() { close(meetings.release) }) }
			t.Cleanup(release)
			r.using(meetings)
			done := make(chan Result, 1)
			go func() {
				done <- r.set.Run(context.Background(), Call{ID: "write", Name: tc.name, Args: json.RawMessage(tc.args), SessionID: meetingSession, Exchange: 1})
			}()
			<-meetings.entered
			answered := make(chan bool, 1)
			go func() { answered <- r.set.Sending() }()
			select {
			case <-answered:
			case <-time.After(2 * time.Second):
				release()
				t.Fatal("the function set waited on the meeting read")
			}
			r.set.Cancel("write")
			select {
			case got := <-done:
				if got.Status != StatusCancelled {
					t.Fatalf("%s withdrawn while it read its meeting = %+v, want cancelled", tc.name, got)
				}
			case <-time.After(2 * time.Second):
				release()
				t.Fatalf("%s was not withdrawn while it read its meeting", tc.name)
			}
			rows, err := r.store.VoiceItems(meetingSession)
			if err != nil || len(rows) != 1 || rows[0].Status != "cancelled" || r.writer.writes() != 0 {
				t.Fatalf("record rows = %+v (%v), writes %d; want the call cancelled and nothing written", rows, err, r.writer.writes())
			}
		})
	}
}

func (r *meetingRig) noteTargets(t *testing.T, meetingID string) []storage.NoteTarget {
	t.Helper()
	targets, err := r.store.NoteTargets(t.Context(), meetingID)
	if err != nil {
		t.Fatal(err)
	}
	return targets
}

// TestPutNotesInAMeetingAsksForEachVersion fails if "put the notes on KEY"
// in a meeting writes to Dispatch, or does not record the issue, the
// document and who asked, for the notes run to write.
func TestPutNotesInAMeetingAsksForEachVersion(t *testing.T) {
	r := newMeetingRig(t, nil, "LINUX-2718")
	got := r.run(t, "put_notes", map[string]string{"issue": "sandbox-1", "requester": "Jason"})
	if got.Status != StatusOK {
		t.Fatalf("put_notes = %+v", got)
	}
	if r.writer.writes() != 0 {
		t.Fatalf("put_notes wrote to Dispatch: %+v", r.writer)
	}
	targets := r.noteTargets(t, r.meeting.ID)
	if len(targets) != 1 || targets[0].Key != "SANDBOX-1" || targets[0].ArtifactSlug != "meeting-2026-11-13" || targets[0].Requester != "Jason" || targets[0].WrittenVersion != 0 {
		t.Fatalf("note targets = %+v, want SANDBOX-1 as meeting-2026-11-13 asked by Jason", targets)
	}
	if !strings.Contains(got.Output, "SANDBOX-1 as document meeting-2026-11-13") {
		t.Fatalf("the voice is not told where the notes go: %s", got.Output)
	}
}

// TestPutNotesOfAnEarlierMeetingAsksTheNotesRun fails if put_notes for an
// earlier meeting, named by its id or by a session of it, writes to
// Dispatch itself rather than record the request, with its document and
// who asked, for the meeting's notes run; if asking again records a second
// request; if an unknown meeting is not refused; or if undo, once the notes
// run wrote the document, does not withdraw the request at its time and
// with who asked for the undo.
func TestPutNotesOfAnEarlierMeetingAsksTheNotesRun(t *testing.T) {
	var earlier storage.Meeting
	var session string
	r := newMeetingRigAfter(t, nil, func(r *meetingRig) {
		earlier, session = r.notedMeeting(t, time.Date(2026, 11, 5, 23, 0, 0, 0, time.UTC))
	}, "LINUX-2718")
	got := r.run(t, "put_notes", map[string]string{"issue": "INFRA-4592", "meeting": earlier.ID, "requester": "Sami"})
	if got.Status != StatusOK || r.writer.writes() != 0 {
		t.Fatalf("put_notes = %+v with writes %+v, want the request recorded and nothing written", got, r.writer)
	}
	targets := r.noteTargets(t, earlier.ID)
	if len(targets) != 1 || targets[0].Key != "INFRA-4592" || targets[0].ArtifactSlug != "meeting-2026-11-05" || targets[0].Requester != "Sami" || targets[0].WrittenVersion != 0 {
		t.Fatalf("targets = %+v, want INFRA-4592 as meeting-2026-11-05 asked by Sami", targets)
	}
	if !strings.Contains(got.Output, "INFRA-4592 as document meeting-2026-11-05") {
		t.Fatalf("the voice is not told where the notes go: %s", got.Output)
	}
	rows, err := r.store.VoiceItems(meetingSession)
	if err != nil || len(rows) != 1 || !strings.HasSuffix(rows[0].Text, "written by Ghost Wispr at the request of Sami, in the meeting of 2026-11-05") {
		t.Fatalf("record rows = %+v (%v), want the request with its line", rows, err)
	}
	if again := r.run(t, "put_notes", map[string]string{"issue": "INFRA-4592", "meeting": session, "requester": "Jason"}); again.Status != StatusOK || r.writer.writes() != 0 {
		t.Fatalf("asking again by the meeting's session = %+v, want the request as it was", again)
	}
	if targets := r.noteTargets(t, earlier.ID); len(targets) != 1 || targets[0].Requester != "Sami" {
		t.Fatalf("targets after asking again = %+v, want the first request only", targets)
	}
	if refused := r.run(t, "put_notes", map[string]string{"issue": "INFRA-4592", "meeting": "meeting-20260101T000000Z"}); refused.Status != StatusRefused {
		t.Fatalf("an unknown meeting = %+v, want refused", refused)
	}
	if err := r.store.MarkNoteWritten(t.Context(), earlier.ID, "INFRA-4592", "meeting-2026-11-05", 1); err != nil {
		t.Fatal(err)
	}
	undo := r.run(t, "undo", map[string]string{"act": "a1", "requester": "Aditya"})
	if undo.Status != StatusOK {
		t.Fatalf("undo once the notes run wrote the document = %+v, want the request withdrawn", undo)
	}
	if targets := r.noteTargets(t, earlier.ID); len(targets) != 1 || targets[0].WithdrawnAt == nil || !targets[0].WithdrawnAt.Equal(meetingNow) || targets[0].WithdrawnBy != "Aditya" || targets[0].WrittenVersion != 1 {
		t.Fatalf("targets after undo = %+v, want INFRA-4592 withdrawn by Aditya at %s, version 1 still written", targets, meetingNow)
	}
	undoable := slices.IndexFunc(r.set.Functions(), func(f Function) bool {
		return f.Name == "undo" && strings.Contains(string(f.Parameters), `"requester"`)
	})
	if undoable < 0 {
		t.Fatal("undo takes no requester, so a withdrawal cannot say who asked for it")
	}
}

// TestPutNotesAskedAgainAfterItsUndoIsANewRequest fails if put_notes, asked
// again for an issue whose request undo withdrew, is not a new request: the
// voice told where the notes go, and the one request for the issue active
// again, asked by who asked last.
func TestPutNotesAskedAgainAfterItsUndoIsANewRequest(t *testing.T) {
	r := newMeetingRig(t, nil, "LINUX-2718")
	if got := r.run(t, "put_notes", map[string]string{"issue": "SANDBOX-1", "requester": "Jason"}); got.Status != StatusOK {
		t.Fatalf("put_notes = %+v", got)
	}
	if got := r.run(t, "undo", map[string]string{"act": "a1", "requester": "Sami"}); got.Status != StatusOK {
		t.Fatalf("undo = %+v", got)
	}
	again := r.run(t, "put_notes", map[string]string{"issue": "SANDBOX-1", "requester": "Aditya"})
	if again.Status != StatusOK || !strings.Contains(again.Output, "SANDBOX-1 as document meeting-2026-11-13") {
		t.Fatalf("put_notes asked again = %+v, want the notes on SANDBOX-1 again", again)
	}
	if targets := r.noteTargets(t, r.meeting.ID); len(targets) != 1 || targets[0].WithdrawnAt != nil || targets[0].Requester != "Aditya" {
		t.Fatalf("targets = %+v, want the one request, active, asked by Aditya", targets)
	}
}

// TestPutNotesWithdrawnBeforeItIsReadBackIsNotDone fails if put_notes tells
// the voice the notes go on an issue when an undo of an earlier request
// withdrew them between its record and its read of it, or calls that a
// refusal of Dispatch's.
func TestPutNotesWithdrawnBeforeItIsReadBackIsNotDone(t *testing.T) {
	r := newMeetingRig(t, nil, "LINUX-2718")
	meetings := &stoppingMeetings{SQLiteStore: r.store}
	meetings.after = func() {
		if err := r.store.RemoveNoteTarget(context.Background(), r.meeting.ID, "SANDBOX-1", "Sami", meetingNow); err != nil {
			t.Error(err)
		}
	}
	r.using(meetings)
	got := r.run(t, "put_notes", map[string]string{"issue": "SANDBOX-1", "requester": "Jason"})
	if got.Status == StatusOK || !strings.Contains(got.Output, "taken off SANDBOX-1 at the request of Sami") || strings.Contains(got.Output, "Dispatch refused") {
		t.Fatalf("put_notes = %+v, want an error that Sami had the notes taken off SANDBOX-1, not a Dispatch refusal", got)
	}
}

type failingReadBack struct {
	*storage.SQLiteStore
	fails bool
}

func (m *failingReadBack) NoteTargets(ctx context.Context, meetingID string) ([]storage.NoteTarget, error) {
	if m.fails {
		return nil, errRecordLocked
	}
	return m.SQLiteStore.NoteTargets(ctx, meetingID)
}

// TestPutNotesWhoseReadBackFailsIsMadeAndUndoable fails if put_notes, once
// its request is recorded, reports the act failed because reading the
// request back failed, does not tell the voice the issue the notes go on,
// or leaves the act one undo cannot take back.
func TestPutNotesWhoseReadBackFailsIsMadeAndUndoable(t *testing.T) {
	r := newMeetingRig(t, nil, "LINUX-2718")
	meetings := &failingReadBack{SQLiteStore: r.store, fails: true}
	r.using(meetings)
	got := r.run(t, "put_notes", map[string]string{"issue": "SANDBOX-1", "requester": "Jason"})
	if got.Status != StatusOK || !strings.Contains(got.Output, "The notes go on SANDBOX-1") {
		t.Fatalf("put_notes = %+v, want the request made and the voice told the notes go on SANDBOX-1", got)
	}
	meetings.fails = false
	if undo := r.run(t, "undo", map[string]string{"act": "a1", "requester": "Sami"}); undo.Status != StatusOK {
		t.Fatalf("undo = %+v, want the request withdrawn", undo)
	}
	if targets := r.noteTargets(t, r.meeting.ID); len(targets) != 1 || targets[0].WithdrawnBy != "Sami" {
		t.Fatalf("targets = %+v, want SANDBOX-1 withdrawn by Sami", targets)
	}
}

type stoppingMeetings struct {
	*storage.SQLiteStore
	before, after func()
}

func (m *stoppingMeetings) AddNoteTarget(ctx context.Context, meetingID, key, requester string, at time.Time, zone *time.Location) error {
	if m.before != nil {
		m.before()
	}
	err := m.SQLiteStore.AddNoteTarget(ctx, meetingID, key, requester, at, zone)
	if m.after != nil {
		m.after()
	}
	return err
}

// TestNotesStoppedBeforeTheirRequestIsRecordedAskForNothing fails if a
// pause, or the voice's withdrawal of the call, before put_notes records
// its request leaves the request recorded, or if a pause once it is
// recorded takes it back, for this meeting's notes or an earlier one's. No
// case writes to Dispatch. The control lets it finish.
func TestNotesStoppedBeforeTheirRequestIsRecordedAskForNothing(t *testing.T) {
	for _, meeting := range []string{"this meeting", "an earlier meeting"} {
		for _, tc := range []struct {
			name, stop, when, status, reason string
			asked                            bool
		}{
			{"a pause before the request is recorded", "pause", "before", "cancelled", "paused", false},
			{"the voice withdraws the call before the request is recorded", "withdraw", "before", "cancelled", "", false},
			{"a pause once the request is recorded", "pause", "after", "ok", "", true},
			{"control: nothing stops it", "", "", "ok", "", true},
		} {
			t.Run(meeting+": "+tc.name, func(t *testing.T) {
				var earlier storage.Meeting
				r := newMeetingRigAfter(t, nil, func(r *meetingRig) {
					earlier, _ = r.notedMeeting(t, time.Date(2026, 11, 5, 23, 0, 0, 0, time.UTC))
				}, "LINUX-2718")
				args, notesOf := `{"issue":"INFRA-4592"}`, r.meeting.ID
				if meeting == "an earlier meeting" {
					args, notesOf = `{"issue":"INFRA-4592","meeting":"`+earlier.ID+`"}`, earlier.ID
				}
				ctx, pause := context.WithCancel(context.Background())
				t.Cleanup(pause)
				meetings := &stoppingMeetings{SQLiteStore: r.store}
				r.using(meetings)
				stop := map[string]func(){"pause": pause, "withdraw": func() { r.set.Cancel("notes") }}[tc.stop]
				if tc.when == "before" {
					meetings.before = stop
				} else {
					meetings.after = stop
				}
				got := r.set.Run(ctx, Call{ID: "notes", Name: "put_notes", Args: json.RawMessage(args), SessionID: meetingSession, Exchange: 1})
				rows, _ := r.store.VoiceItems(meetingSession)
				if len(rows) != 1 || rows[0].Status != tc.status || rows[0].Reason != tc.reason {
					t.Fatalf("result %+v, rows %+v: want the row %s (%s)", got, rows, tc.status, tc.reason)
				}
				if targets := r.noteTargets(t, notesOf); (len(targets) == 1) != tc.asked || len(targets) > 1 {
					t.Fatalf("requests recorded %+v, want one: %v", targets, tc.asked)
				}
				if r.writer.writes() != 0 {
					t.Fatalf("put_notes wrote to Dispatch: %+v", r.writer)
				}
			})
		}
	}
}
