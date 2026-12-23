package summary

import (
	"bytes"
	"context"
	"log/slog"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/jsonschema"
	"github.com/sjawhar/ghost-wispr/internal/logging"
)

func organizerReply() *OrganizerReply {
	return &OrganizerReply{
		Organizer: "Mara",
		Today:     time.Date(2027, 1, 6, 9, 30, 0, 0, time.FixedZone("Office", -8*60*60)),
		Items: []OrganizerItem{
			{Number: 1, Text: "Send the signed order form", Owner: "Dana"},
			{Number: 2, Text: "Book the review room"},
			{Number: 3, Text: "Draft the venue contract"},
		},
		Text: "Priya follows up with Dana on 1 by Friday. I'll book the room. Lee can draft the contract.",
	}
}

const goodOrganizerAnswer = `{"assignments":[{"number":1,"person":"Priya","due":"2027-01-08"},{"number":2,"person":"Mara","due":""},{"number":3,"person":"Lee","due":""}]}`

// TestReadOrganizerReplyAsksWithTheItemsAndTheReply fails if the reply is
// not read by the summarization model in the reply's schema, from a prompt
// holding each listed item with its number and outside owner, the
// organizer's name, the day with its weekday and its time zone, and the
// reply; or if the model's assignments do not come back.
func TestReadOrganizerReplyAsksWithTheItemsAndTheReply(t *testing.T) {
	client := &mockLLMClient{response: goodOrganizerAnswer}
	r := organizerReply()
	got, err := notesSummarizer(t, client).ReadOrganizerReply(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(client.lastSchema, organizerReplySchema()) {
		t.Fatal("the reply was not read in organizerReplySchema")
	}
	user := client.lastMessages[len(client.lastMessages)-1].Content
	want := []string{r.Text, r.Organizer, r.Today.Format("2006-01-02"), r.Today.Weekday().String(), r.Today.Location().String()}
	for _, it := range r.Items {
		want = append(want, it.Text)
	}
	for _, w := range want {
		if !strings.Contains(user, w) {
			t.Errorf("the prompt lacks %q:\n%s", w, user)
		}
	}
	for _, it := range r.Items {
		if line := lineWith(user, it.Text); !strings.HasPrefix(line, strconv.Itoa(it.Number)+". ") || !strings.Contains(line, it.Owner) {
			t.Errorf("the prompt lists item %d as %q, want its number first and its outside owner when it has one", it.Number, line)
		}
	}
	if wantAssignments := []Assignment{{1, "Priya", "2027-01-08"}, {2, "Mara", ""}, {3, "Lee", ""}}; !reflect.DeepEqual(got, wantAssignments) {
		t.Fatalf("assignments = %+v, want %+v", got, wantAssignments)
	}
}

// lineWith is the line of text that holds s, "" when none does.
func lineWith(text, s string) string {
	for line := range strings.SplitSeq(text, "\n") {
		if strings.Contains(line, s) {
			return line
		}
	}
	return ""
}

// TestReadOrganizerReplyDropsWhatTheReplyDidNotGive fails if an assignment
// to an item the ask did not list, with no person, or for an item already
// assigned is kept; if a date that is no YYYY-MM-DD day is kept; or if
// "me" is not the organizer.
func TestReadOrganizerReplyDropsWhatTheReplyDidNotGive(t *testing.T) {
	client := &mockLLMClient{response: `{"assignments":[
		{"number":1,"person":"Priya","due":"2027-01-08"},
		{"number":7,"person":"Omar","due":"2027-01-08"},
		{"number":2,"person":"  ","due":"2027-01-09"},
		{"number":3,"person":"Lee","due":"Friday"},
		{"number":1,"person":"Omar","due":""},
		{"number":2,"person":"me","due":"2027-02-30"}]}`}
	got, err := notesSummarizer(t, client).ReadOrganizerReply(context.Background(), organizerReply())
	if err != nil {
		t.Fatal(err)
	}
	if want := []Assignment{{1, "Priya", "2027-01-08"}, {3, "Lee", ""}, {2, "Mara", ""}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("assignments = %+v, want %+v", got, want)
	}
}

// TestReadOrganizerReplyAsksAgainForABrokenAnswer fails if an answer that
// does not parse is taken or not asked again, or if a reading that keeps
// failing does not fail, or repeats the reply's words in its error or log.
func TestReadOrganizerReplyAsksAgainForABrokenAnswer(t *testing.T) {
	broken := `{"assignments":[{"number":1,"person":"Priya","due":"2027-01-`
	client := &mockLLMClient{jsonQueue: []mockJSONResult{{response: broken}, {response: goodOrganizerAnswer}}}
	got, err := notesSummarizer(t, client).ReadOrganizerReply(context.Background(), organizerReply())
	if err != nil {
		t.Fatal(err)
	}
	if client.calls != 2 || len(got) != 3 {
		t.Fatalf("after %d calls the assignments are %+v; want the second, whole answer", client.calls, got)
	}

	var logs bytes.Buffer
	ctx, cancel := context.WithTimeout(logging.ContextWithLogger(context.Background(), logging.New(&logs, slog.LevelDebug)), 2*time.Second)
	defer cancel()
	always := &mockLLMClient{response: broken}
	_, err = notesSummarizer(t, always).ReadOrganizerReply(ctx, organizerReply())
	if err == nil || always.calls < 2 {
		t.Fatalf("an answer that never parses: %v after %d calls; want a failure after asking again", err, always.calls)
	}
	if !strings.Contains(logs.String(), "asking again") {
		t.Fatalf("no line says the reading is asked again:\n%s", logs.String())
	}
	for _, word := range []string{"Priya", "Dana", "order form", "contract"} {
		if strings.Contains(err.Error(), word) || strings.Contains(logs.String(), word) {
			t.Fatalf("the failure or the log repeats %q: %v\n%s", word, err, logs.String())
		}
	}
}

// TestReadOrganizerReplyAsksNothingOfAnEmptyReply fails if a reply with no
// words is put to the model, which could only invent assignments for it.
func TestReadOrganizerReplyAsksNothingOfAnEmptyReply(t *testing.T) {
	client := &mockLLMClient{response: goodOrganizerAnswer}
	r := organizerReply()
	r.Text = " \n "
	got, err := notesSummarizer(t, client).ReadOrganizerReply(context.Background(), r)
	if err != nil || len(got) != 0 || client.calls != 0 {
		t.Fatalf("an empty reply = %+v, %v after %d calls; want nothing, asking nobody", got, err, client.calls)
	}
}

// TestOrganizerReplySchemaIsStrict fails if the reply's schema is one
// strict structured output refuses.
func TestOrganizerReplySchemaIsStrict(t *testing.T) {
	if !jsonschema.Strict(organizerReplySchema()) {
		t.Fatal("organizerReplySchema is not strict")
	}
}
