package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/llm"
)

// roomNamedIt is the review of a filing whose project the room named, for the
// tests of what a filing does.
func roomNamedIt(context.Context, *ProjectQuestion) (bool, error) { return true, nil }

// reviewedCall runs one file_issue call on a unit whose reviewer is review
// (nil: none), with what the room said, and returns what came of it.
func reviewedCall(t *testing.T, review func(context.Context, *ProjectQuestion) (bool, error), heard, args string) (Result, *actWriter, *actStore) {
	t.Helper()
	writer, store := &actWriter{}, &actStore{}
	set := New(&Config{Writer: writer, Store: store, NamesProject: review, Logf: t.Logf, ProjectKeys: func() []string { return []string{"GARDEN", "KITCHEN"} }})
	result := set.Run(context.Background(), Call{ID: "call-1", Name: "file_issue", Args: json.RawMessage(args), SessionID: "meeting-1", Exchange: 1,
		At: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Heard: heard})
	return result, writer, store
}

// A project the voice chose and the room did not name files nothing: the voice
// gets a refusal that sends it to the room, and the record keeps the attempt.
// The first case is the control: a review that lets it pass files the same
// guess. A unit with no review set files nothing.
func TestFileIssueInAProjectTheRoomDidNotNameIsRefused(t *testing.T) {
	const heard, guess = "Wispr, file an issue: the gate sticks.", `{"project":"garden","title":"The gate sticks"}`
	didNot := func(context.Context, *ProjectQuestion) (bool, error) { return false, nil }
	for _, tc := range []struct {
		name   string
		review func(context.Context, *ProjectQuestion) (bool, error)
		status Status
		filed  int
	}{
		{"control: the reviewer says the room named it", roomNamedIt, StatusOK, 1},
		{"the reviewer says it did not", didNot, StatusRefused, 0},
		{"no review is set", nil, StatusError, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, writer, store := reviewedCall(t, tc.review, heard, guess)
			if result.Status != tc.status || len(writer.issues) != tc.filed {
				t.Fatalf("result %+v, writes %+v; want status %s and %d issues", result, writer.issues, tc.status, tc.filed)
			}
			if len(store.rows) != 1 || store.rows[0].Status != string(tc.status) {
				t.Fatalf("record %+v; want one row with status %s", store.rows, tc.status)
			}
			if tc.status == StatusRefused && !strings.Contains(result.Output, "Ask the room") {
				t.Fatalf("the voice is told %s; want it sent to the room", result.Output)
			}
		})
	}
}

// With no answer from the reviewer nothing is filed, and the voice can say so.
// The other service's text is in the log alone: from "no access" the voice
// would tell the room that the project denied it.
func TestFileIssueFilesNothingWhenTheReviewFails(t *testing.T) {
	const vendor = "403: no access to this model"
	var logged []string
	writer, store := &actWriter{}, &actStore{}
	set := New(&Config{Writer: writer, Store: store,
		NamesProject: func(context.Context, *ProjectQuestion) (bool, error) { return true, errors.New(vendor) },
		Logf:         func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }})
	result := set.Run(context.Background(), Call{ID: "call-1", Name: "file_issue", Args: json.RawMessage(`{"project":"GARDEN","title":"The gate sticks"}`), SessionID: "meeting-1", Exchange: 1})
	if result.Status != StatusError || len(writer.issues) != 0 || !strings.Contains(result.Output, "nothing was filed") || strings.Contains(result.Output, vendor) {
		t.Fatalf("result %+v, writes %+v; want an error that says that nothing was filed, without the other service's text, and no write", result, writer.issues)
	}
	if len(store.rows) != 1 || store.rows[0].Status != string(StatusError) || store.rows[0].Reason == "" || strings.Contains(store.rows[0].Reason, vendor) {
		t.Fatalf("record %+v; want one error row with a reason, without the other service's text", store.rows)
	}
	if len(logged) != 1 || !strings.Contains(logged[0], vendor) {
		t.Fatalf("logged %q; want the other service's text once", logged)
	}
}

// The reviewer judges the room's words, the current keys, and the project and
// title that would be filed. A call the unit refuses anyway does not reach it.
func TestTheReviewerGetsWhatWouldBeFiled(t *testing.T) {
	const heard = "Wispr, file an issue in gardening: the gate sticks."
	for _, tc := range []struct {
		args string
		want *ProjectQuestion // nil: not asked
	}{
		{`{"project":" garden ","title":" The gate sticks "}`, &ProjectQuestion{Room: heard, Projects: []string{"GARDEN", "KITCHEN"}, Chosen: "GARDEN", Title: "The gate sticks"}},
		{`{"project":"SHED","title":"The gate sticks"}`, nil},
		{`{"project":"GARDEN","title":" "}`, nil},
		{`{"title":"The gate sticks"}`, nil},
	} {
		var asked []*ProjectQuestion
		result, writer, _ := reviewedCall(t, func(_ context.Context, q *ProjectQuestion) (bool, error) {
			asked = append(asked, q)
			return true, nil
		}, heard, tc.args)
		if tc.want == nil {
			if len(asked) != 0 || result.Status != StatusRefused {
				t.Errorf("%s: asked %+v, result %+v; want a refusal before the review", tc.args, asked, result)
			}
			continue
		}
		if len(asked) != 1 || asked[0].Room != tc.want.Room || !slices.Equal(asked[0].Projects, tc.want.Projects) || asked[0].Chosen != tc.want.Chosen || asked[0].Title != tc.want.Title {
			t.Errorf("%s: the reviewer was asked %+v; want %+v", tc.args, asked, tc.want)
		}
		if len(writer.issues) != 1 || writer.issues[0].Project != tc.want.Chosen || writer.issues[0].Title != tc.want.Title {
			t.Errorf("%s: filed %+v; want the project and title that were reviewed", tc.args, writer.issues)
		}
	}
}

// The recorder's last words can come after the call. A no on the words so far is
// reviewed once more with those that came meanwhile, and no more often.
func TestANoIsReviewedAgainWithTheWordsThatCameMeanwhile(t *testing.T) {
	const cut, whole, longer = "Wispr, file an issue: the gate sticks. Put it", "Wispr, file an issue: the gate sticks. Put it in garden.", "Wispr, file an issue: the gate sticks. Put it in garden. Thanks."
	for _, tc := range []struct {
		name    string
		now     []string // what HeardNow gives, one a call; nil: no HeardNow
		namedIn string
		asked   []string
		status  Status
	}{
		{"the project came meanwhile", []string{whole}, whole, []string{cut, whole}, StatusOK},
		{"nothing came meanwhile", []string{cut}, whole, []string{cut}, StatusRefused},
		{"more comes after the second no", []string{whole, longer}, longer, []string{cut, whole}, StatusRefused},
		{"the words are the call's alone", nil, whole, []string{cut}, StatusRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked []string
			writer := &actWriter{}
			set := New(&Config{Writer: writer, Store: &actStore{}, NamesProject: func(_ context.Context, q *ProjectQuestion) (bool, error) {
				asked = append(asked, q.Room)
				return q.Room == tc.namedIn, nil
			}})
			call := Call{ID: "call-1", Name: "file_issue", Args: json.RawMessage(`{"project":"GARDEN","title":"The gate sticks"}`), SessionID: "meeting-1", Exchange: 1, Heard: cut}
			if now := tc.now; now != nil {
				call.HeardNow = func() string {
					text := now[0]
					now = now[1:]
					return text
				}
			}
			result := set.Run(context.Background(), call)
			if result.Status != tc.status || (len(writer.issues) == 1) != (tc.status == StatusOK) || !slices.Equal(asked, tc.asked) {
				t.Fatalf("result %+v, writes %+v, asked about %q; want status %s after %q", result, writer.issues, asked, tc.status, tc.asked)
			}
		})
	}
}

// A pause or a press of Mute during the review files nothing.
func TestFileIssueCancelledDuringTheReviewFilesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer, store := &actWriter{}, &actStore{}
	set := New(&Config{Writer: writer, Store: store, NamesProject: func(context.Context, *ProjectQuestion) (bool, error) {
		cancel()
		return true, nil
	}})
	result := set.Run(ctx, Call{ID: "call-1", Name: "file_issue", Args: json.RawMessage(`{"project":"GARDEN","title":"The gate sticks"}`), SessionID: "meeting-1", Exchange: 1})
	if result.Status != StatusCancelled || len(writer.issues) != 0 {
		t.Fatalf("result %+v, writes %+v; want a cancelled call and no write", result, writer.issues)
	}
}

// reviewClient answers every request with answer, and keeps what it was asked.
type reviewClient struct {
	llm.Client
	answer   string
	messages []llm.Message
}

func (c *reviewClient) CompleteJSON(_ context.Context, messages []llm.Message, _ map[string]any) (json.RawMessage, error) {
	c.messages = messages
	return json.RawMessage(c.answer), nil
}

// Only a clear yes is a yes: an answer with no verdict, or none at all, is an
// error, which files nothing.
func TestReviewProjectTakesOnlyAVerdict(t *testing.T) {
	q := &ProjectQuestion{Room: "Wispr, file an issue in garden: the gate sticks.", Projects: []string{"GARDEN"}, Chosen: "GARDEN", Title: "The gate sticks"}
	for _, tc := range []struct {
		answer    string
		named, ok bool
	}{
		{`{"evidence":"in garden","kind":"project","named":true}`, true, true},
		{`{"evidence":"on the garden shelf","kind":"place","named":true}`, false, true},
		{`{"evidence":"","kind":"none","named":false}`, false, true},
		{`{"evidence":"in garden","kind":"project"}`, false, false},
		{`yes`, false, false},
		{``, false, false},
	} {
		client := &reviewClient{answer: tc.answer}
		named, err := ReviewProject(context.Background(), client, q)
		if named != tc.named || (err == nil) != tc.ok {
			t.Errorf("answer %q: named %v, error %v; want named %v, ok %v", tc.answer, named, err, tc.named, tc.ok)
		}
		var sent ProjectQuestion
		if len(client.messages) != 2 || json.Unmarshal([]byte(client.messages[1].Content), &sent) != nil || sent.Room != q.Room || sent.Chosen != q.Chosen || sent.Title != q.Title || !slices.Equal(sent.Projects, q.Projects) {
			t.Errorf("the reviewer was sent %+v; want the question %+v", client.messages, q)
		}
	}
}
