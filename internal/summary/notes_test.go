package summary

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/jsonschema"
	"github.com/sjawhar/ghost-wispr/internal/llm"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

func meetingText() *storage.MeetingText {
	return &storage.MeetingText{
		Meeting: storage.Meeting{ID: "meeting-1", Issues: []storage.MeetingIssue{{Key: "LINUX-2718", Source: storage.MeetingIssueSpoken}}},
		Origin:  time.Date(2026, 11, 19, 23, 10, 0, 0, time.UTC),
		Lines: []string{
			"[0:00:05] Speaker 0: Wispr, this meeting is about LINUX-2718.",
			"[0:12:00] Speaker 1: We will try the canary rollout plan on billing and watch whether it holds at all.",
			"[0:20:00] Speaker 0: Aditya, you take the load test report, plan by tomorrow?",
		},
		Speakers: []string{"Speaker 0 may be Jason (mentioned)"},
		Items:    []storage.Item{{ID: 7, Kind: storage.ItemAction, Text: "Plan for the load-test report", Owner: "Aditya"}},
	}
}

const goodNotesAnswer = `{"title":"billing planning","attendees":[{"name":"Jason","how_named":"mentioned"}],
"bottom_line":["The team tries the canary-rollout plan on billing.","Aditya plans the load-test report.","Pager rotas need names."],
"decisions":[{"text":"Try the canary-rollout plan on billing","status":"agreed direction","time":"0:12:00"}],
"action_items":[{"item_id":7,"text":"Plan for the load-test report","owner":"Aditya","due":"2026-11-20","time":"0:20:00"}],
"open_questions":[],"topics":[{"title":"Canary rollout","body":"The plan is tried on billing first."}],"issues":["LINUX-2718"]}`

func notesSummarizer(t *testing.T, client llm.Client) *Summarizer {
	t.Helper()
	return New(config.Summarization{Model: "openai/gpt-notes", Presets: map[string]config.Preset{"default": {}}}, func(provider, model string) (llm.Client, error) {
		if provider != "openai" || model != "gpt-notes" {
			t.Fatalf("notes asked of %s/%s, want summarization.model", provider, model)
		}
		return client, nil
	})
}

// TestMeetingNotesAsksForTheNotesShape fails if a meeting's notes are not
// asked in NotesSchema from the timed transcript with the meeting's issues
// and known items (their ids), or if the answer's notes, title, item ids
// and model do not come back.
func TestMeetingNotesAsksForTheNotesShape(t *testing.T) {
	client := &mockLLMClient{response: goodNotesAnswer, reportedModel: "gpt-notes-2026"}
	got, err := notesSummarizer(t, client).MeetingNotes(context.Background(), meetingText())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(client.lastSchema, NotesSchema()) {
		t.Fatal("the notes were not asked in NotesSchema")
	}
	user := client.lastMessages[1].Content
	for _, want := range []string{"[0:12:00] Speaker 1:", "LINUX-2718", "id 7, action: Plan for the load-test report; owner Aditya", "Speaker 0 may be Jason", "2026-11-19 at 23:10 UTC"} {
		if !strings.Contains(user, want) {
			t.Errorf("the prompt lacks %q:\n%s", want, user)
		}
	}
	if got.Title != "billing planning" || got.Model != "gpt-notes-2026" || len(got.Notes.ActionItems) != 1 || got.Notes.ActionItems[0].ItemID != 7 ||
		got.Notes.Decisions[0].Status != storage.DecisionAgreedDirection || len(got.Notes.BottomLine) != 3 {
		t.Fatalf("result = %+v", got)
	}
}

// TestMeetingNotesAsksAgainForNotesThatQuote fails if notes that quote
// someone (the c-notes check's planted quote) or quote the transcript are
// taken, or if notes that keep doing so do not fail, or fail with an error
// that repeats the meeting's words.
func TestMeetingNotesAsksAgainForNotesThatQuote(t *testing.T) {
	planted := strings.Replace(goodNotesAnswer, `Pager rotas need names.`, `Jason said \"ship it Friday\".`, 1)
	copied := strings.Replace(goodNotesAnswer, `Try the canary-rollout plan on billing`, `We will try the canary rollout plan on billing and watch whether it holds`, 1)
	client := &mockLLMClient{jsonQueue: []mockJSONResult{{response: planted}, {response: copied}, {response: goodNotesAnswer}}}
	got, err := notesSummarizer(t, client).MeetingNotes(context.Background(), meetingText())
	if err != nil {
		t.Fatal(err)
	}
	if client.calls != 3 || got.Notes.BottomLine[2] != "Pager rotas need names." {
		t.Fatalf("after %d calls the notes are %+v; want the third, unquoted answer", client.calls, got.Notes)
	}

	always := &mockLLMClient{response: planted}
	_, err = notesSummarizer(t, always).MeetingNotes(context.Background(), meetingText())
	if err == nil || always.calls < 2 {
		t.Fatalf("notes that always quote: %v after %d calls; want a failure after asking again", err, always.calls)
	}
	if strings.Contains(err.Error(), "Friday") || strings.Contains(err.Error(), "ship") {
		t.Fatalf("the failure repeats the notes' words: %v", err)
	}
}

// TestNotesSchemaIsStrict fails if the notes' schema is one strict
// structured output refuses: an object that does not require each of its
// properties or allows others.
func TestNotesSchemaIsStrict(t *testing.T) {
	if !jsonschema.Strict(NotesSchema()) {
		t.Fatal("NotesSchema is not strict")
	}
}
