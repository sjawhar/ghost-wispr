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
// taken; if the model asked again is not told which fields failed, so it
// tends to repeat them; if that correction repeats the meeting's words; or
// if notes that keep quoting do not fail, or fail with an error that
// repeats the meeting's words.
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
	retold := client.lastMessages[len(client.lastMessages)-1]
	base := BuildNotesMessages(meetingText())
	if len(client.lastMessages) != len(base)+1 || retold.Role != "user" || !strings.Contains(retold.Content, "the notes quote") {
		t.Fatalf("the third call's messages end with %+v; want the prompt and one correction naming what failed", retold)
	}
	if strings.Contains(retold.Content, "watch whether it holds") || strings.Contains(retold.Content, "Friday") {
		t.Fatalf("the correction repeats the notes' words: %q", retold.Content)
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

// TestMeetingNotesTellsTheModelWhichSentenceQuoted fails if the model,
// asked again after notes that quote the transcript, is not told which
// sentence quoted: a model that restates that sentence only when told so
// would answer the same quote until the notes fail.
func TestMeetingNotesTellsTheModelWhichSentenceQuoted(t *testing.T) {
	copied := strings.Replace(goodNotesAnswer, `Try the canary-rollout plan on billing`, `We will try the canary rollout plan on billing and watch whether it holds`, 1)
	client := &mockLLMClient{jsonFor: func(messages []llm.Message) string {
		last := messages[len(messages)-1].Content
		if strings.Contains(last, "decision 1") && strings.Contains(last, "own words") {
			return goodNotesAnswer
		}
		return copied
	}}
	got, err := notesSummarizer(t, client).MeetingNotes(context.Background(), meetingText())
	if err != nil {
		t.Fatalf("notes from a model that restates the quoted sentence when told: %v after %d calls", err, client.calls)
	}
	if client.calls != 2 || got.Notes.Decisions[0].Text != "Try the canary-rollout plan on billing" {
		t.Fatalf("after %d calls the decisions are %+v; want the restated answer at the second call", client.calls, got.Notes.Decisions)
	}
}

// TestMeetingNotesAsksAgainForATitleThatQuotes fails if an answer whose
// title quotes someone or repeats the transcript is taken, or if answers
// that keep doing so do not fail, or fail with an error that repeats the
// meeting's words or does not name the title.
func TestMeetingNotesAsksAgainForATitleThatQuotes(t *testing.T) {
	marked := strings.Replace(goodNotesAnswer, `"title":"billing planning"`, `"title":"Jason said \"ship it Friday\""`, 1)
	copied := strings.Replace(goodNotesAnswer, `"title":"billing planning"`, `"title":"We will try the canary rollout plan on billing and watch"`, 1)
	client := &mockLLMClient{jsonQueue: []mockJSONResult{{response: marked}, {response: copied}, {response: goodNotesAnswer}}}
	got, err := notesSummarizer(t, client).MeetingNotes(context.Background(), meetingText())
	if err != nil {
		t.Fatal(err)
	}
	if client.calls != 3 || got.Title != "billing planning" {
		t.Fatalf("after %d calls the title is %q; want the third answer's, which quotes nobody", client.calls, got.Title)
	}

	always := &mockLLMClient{response: marked}
	_, err = notesSummarizer(t, always).MeetingNotes(context.Background(), meetingText())
	if err == nil || always.calls < 2 {
		t.Fatalf("a title that always quotes: %v after %d calls; want a failure after asking again", err, always.calls)
	}
	if !strings.Contains(err.Error(), "the title") {
		t.Errorf("a title that always quotes fails without naming the title: %v", err)
	}
	if strings.Contains(err.Error(), "Friday") || strings.Contains(err.Error(), "ship") {
		t.Fatalf("the failure repeats the title's words: %v", err)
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

// actionItemSchema is the schema of one action item in NotesSchema.
func actionItemSchema(t *testing.T) map[string]any {
	t.Helper()
	list, _ := NotesSchema()["properties"].(map[string]any)["action_items"].(map[string]any)
	item, _ := list["items"].(map[string]any)
	if item == nil {
		t.Fatal("NotesSchema has no action item")
	}
	return item
}

// TestNotesSchemaAsksForEachActionItemFieldTheModelWrites fails if the
// notes' schema leaves out a field of storage.NotesActionItem other than
// the settlement and filed key the store fills, such as the contact of an
// owner outside Theorem.
func TestNotesSchemaAsksForEachActionItemFieldTheModelWrites(t *testing.T) {
	properties, _ := actionItemSchema(t)["properties"].(map[string]any)
	fields := reflect.TypeFor[storage.NotesActionItem]()
	for i := range fields.NumField() {
		name, _, _ := strings.Cut(fields.Field(i).Tag.Get("json"), ",")
		if name == "settled" || name == "filed_key" {
			continue
		}
		if _, ok := properties[name]; !ok {
			t.Errorf("NotesSchema's action item does not ask for %q", name)
		}
	}
}

// TestTheNotesPromptExplainsEachActionItemField fails if the prompt's rule
// for action items does not say what one of the schema's action item
// fields holds (time has a rule of its own, for every list).
func TestTheNotesPromptExplainsEachActionItemField(t *testing.T) {
	rules := BuildNotesMessages(meetingText())[0].Content
	var line string
	for l := range strings.SplitSeq(rules, "\n") {
		if strings.HasPrefix(l, "- action_items:") {
			line = l
		}
	}
	properties, _ := actionItemSchema(t)["properties"].(map[string]any)
	for name := range properties {
		if name == "time" {
			if !strings.Contains(rules, "\n- time:") {
				t.Error("the prompt has no rule for time")
			}
			continue
		}
		if !strings.Contains(line, name) {
			t.Errorf("the prompt's rule for action items does not explain %q:\n%s", name, line)
		}
	}
}

// TestMeetingNotesTakeAnOutsideOwnersContact fails if the Theorem contact
// the model names for an owner outside Theorem does not reach the notes.
func TestMeetingNotesTakeAnOutsideOwnersContact(t *testing.T) {
	answer := strings.Replace(goodNotesAnswer, `"owner":"Aditya",`, `"owner":"Aditya","contact":"Priya",`, 1)
	got, err := notesSummarizer(t, &mockLLMClient{response: answer}).MeetingNotes(context.Background(), meetingText())
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Notes.ActionItems) != 1 || got.Notes.ActionItems[0].Contact != "Priya" || got.Notes.ActionItems[0].Owner != "Aditya" {
		t.Fatalf("action items = %+v, want Aditya's with contact Priya", got.Notes.ActionItems)
	}
}
