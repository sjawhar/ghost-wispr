package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

// recordBodies answers each path with its status and body, and records each
// request's method and JSON body by path.
func recordBodies(t *testing.T, fake *fakeDispatch, answers map[string]struct {
	status int
	body   string
},
) map[string]map[string]any {
	t.Helper()
	got := map[string]map[string]any{}
	for path, answer := range answers {
		fake.routes[path] = func(w http.ResponseWriter, r *http.Request) {
			body := map[string]any{"_method": r.Method}
			if r.Body != nil && r.Method != http.MethodGet {
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode the body of %s: %v", path, err)
				}
				body["_method"] = r.Method
			}
			got[path] = body
			w.WriteHeader(answer.status)
			_, _ = w.Write([]byte(answer.body))
		}
	}
	return got
}

// TestFollowUpWritesSendTheirFields fails if an issue's due date, an ask's
// options, a comment's new body or an issue's new title and date do not
// reach Dispatch's routes as its API names them, with the unit's session as
// the actor, or if a write that sets none of them sends one.
func TestFollowUpWritesSendTheirFields(t *testing.T) {
	fake, client := newFakeDispatch(t)
	client.SetActorSource(func() string { return "pi-session" })
	actor := map[string]any{"kind": "session", "id": "pi-session"}
	got := recordBodies(t, fake, map[string]struct {
		status int
		body   string
	}{
		"/api/v1/issues":              {http.StatusCreated, `{"key":"ABC-2","assignee":null,"route":null}`},
		"/api/v1/issues/ABC-1/asks":   {http.StatusCreated, `{"id":"ask-id","waiting_on_person":"ada@example.test"}`},
		"/api/v1/comments/comment-id": {http.StatusOK, `{"id":"comment-id"}`},
		"/api/v1/issues/ABC-2":        {http.StatusOK, `{"key":"ABC-2"}`},
	})
	ctx := context.Background()
	if _, err := client.CreateIssue(ctx, NewIssue{Project: "ABC", Title: "Write the plan", Body: "body", Parent: "ABC-1", DueDate: "2026-12-30"}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.OpenAsk(ctx, "ABC-1", NewAsk{Text: "Yours?", AskedOf: "ada@example.test", Options: []AskOption{{Label: "Yes, it's mine", Description: "files it"}, {Label: "Not mine"}}}); err != nil {
		t.Fatal(err)
	}
	if err := client.EditComment(ctx, "comment-id", "new body"); err != nil {
		t.Fatal(err)
	}
	if err := client.UpdateIssue(ctx, "abc-2", IssueUpdate{Title: "Write the new plan", DueDate: "2027-01-04"}); err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]any{
		"/api/v1/issues": {"_method": "POST", "project": "ABC", "title": "Write the plan", "spec": "body", "parent": "ABC-1", "unassigned": true, "due_date": "2026-12-30", "actor": actor},
		"/api/v1/issues/ABC-1/asks": {"_method": "POST", "question": "Yours?", "asked_of": "ada@example.test", "actor": actor,
			"options": []any{map[string]any{"label": "Yes, it's mine", "description": "files it"}, map[string]any{"label": "Not mine"}}},
		"/api/v1/comments/comment-id": {"_method": "PATCH", "body": "new body", "actor": actor},
		"/api/v1/issues/ABC-2":        {"_method": "PATCH", "title": "Write the new plan", "due_date": "2027-01-04", "actor": actor},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("requests = %#v\nwant %#v", got, want)
	}
	if err := client.UpdateIssue(ctx, "ABC-2", IssueUpdate{DueDate: "2027-01-05"}); err != nil {
		t.Fatal(err)
	}
	if _, titled := got["/api/v1/issues/ABC-2"]["title"]; titled {
		t.Fatalf("an update of the date alone sent a title: %#v", got["/api/v1/issues/ABC-2"])
	}
	if err := client.UpdateIssue(ctx, "ABC-2", IssueUpdate{}); err == nil {
		t.Fatal("an update that changes nothing was sent")
	}
	if err := client.EditComment(ctx, "../issues", "x"); err == nil {
		t.Fatal("a comment id that is no id reached a path")
	}
	if _, err := client.OpenAsk(ctx, "ABC-1", NewAsk{Text: "Yours?", AskedOf: "ada@example.test", Options: []AskOption{{Label: " "}}}); err == nil {
		t.Fatal("an option with no label was sent")
	}
}

// TestCreateIssueRefusedAsADuplicateNamesItsCandidates fails if Dispatch's
// 409 POSSIBLE_DUPLICATE does not come back as a refusal naming the open
// issues it found, best first, so the caller can take the one that already
// tracks the work.
func TestCreateIssueRefusedAsADuplicateNamesItsCandidates(t *testing.T) {
	fake, client := newFakeDispatch(t)
	client.SetActorSource(func() string { return "pi-session" })
	recordBodies(t, fake, map[string]struct {
		status int
		body   string
	}{
		"/api/v1/issues": {http.StatusConflict, `{"code":"POSSIBLE_DUPLICATE","error":"likely duplicate","candidates":[{"key":"ABC-7","title":"Write the plan","score":0.97},{"key":"ABC-3","title":"Plan","score":0.9}]}`},
	})
	_, err := client.CreateIssue(context.Background(), NewIssue{Project: "ABC", Title: "Write the plan", Body: "body"})
	var refusal *Refusal
	if !errors.As(err, &refusal) || refusal.Code != "POSSIBLE_DUPLICATE" || !reflect.DeepEqual(refusal.Candidates, []string{"ABC-7", "ABC-3"}) {
		t.Fatalf("CreateIssue = %v (%+v), want POSSIBLE_DUPLICATE naming ABC-7 then ABC-3", err, refusal)
	}
}

// TestWritesCarryTheIdempotencyKeyTheirContextGives fails if a write under
// WithIdempotencyKey does not send that key, so a write sent again after a
// lost answer would be made twice, or if a write without one sends any.
func TestWritesCarryTheIdempotencyKeyTheirContextGives(t *testing.T) {
	fake, client := newFakeDispatch(t)
	client.SetActorSource(func() string { return "pi-session" })
	var keys []string
	fake.routes["/api/v1/issues/ABC-1/comments"] = func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"comment-id"}`))
	}
	if _, err := client.Comment(WithIdempotencyKey(context.Background(), "5f1c0e8a-6a1e-4b9e-9b5a-0d8f3c2e7a11"), "ABC-1", "body"); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Comment(context.Background(), "ABC-1", "body"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(keys, []string{"5f1c0e8a-6a1e-4b9e-9b5a-0d8f3c2e7a11", ""}) {
		t.Fatalf("Idempotency-Key headers = %q, want the context's key, then none", keys)
	}
}

// TestAskReadsTheAnswerAndTheResolution fails if an ask's state, its
// recipient, the options its answer selected, its text and its time, or the
// kind of a resolution with no answer, are not read.
func TestAskReadsTheAnswerAndTheResolution(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.answer("/api/v1/asks/ask-1", `{"ask":{"id":"ask-1","state":"answered","waiting_on_person":"ada@example.test",
		"answer":{"id":"b4","user":"ada@example.test","selected":["Yes, it's mine"],"text":"By 2026-12-30.","at":"2026-12-21T10:00:00Z"},"resolution":null},"answers":[]}`)
	fake.answer("/api/v1/asks/ask-2", `{"ask":{"id":"ask-2","state":"resolved","waiting_on_person":"ada@example.test","answer":null,
		"resolution":{"kind":"declined","reason":"not now","actor":{"kind":"user","id":"ada@example.test"},"at":"2026-12-21T11:00:00Z"}}}`)
	answered, err := client.Ask(context.Background(), "ask-1")
	if err != nil {
		t.Fatal(err)
	}
	want := AskReply{State: "answered", WaitingOn: "ada@example.test", Answer: &AskAnswer{User: "ada@example.test", Selected: []string{"Yes, it's mine"}, Text: "By 2026-12-30.", At: time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)}}
	if !reflect.DeepEqual(answered, want) {
		t.Fatalf("Ask(ask-1) = %+v, want %+v", answered, want)
	}
	declined, err := client.Ask(context.Background(), "ask-2")
	if err != nil || declined.State != "resolved" || declined.Answer != nil || declined.ResolvedKind != "declined" {
		t.Fatalf("Ask(ask-2) = %+v, %v; want resolved, declined, no answer", declined, err)
	}
	if _, err := client.Ask(context.Background(), "ask-3"); !IsNotFound(err) {
		t.Fatalf("Ask of an unknown ask = %v, want a 404", err)
	}
	if _, err := client.Ask(context.Background(), "../issues"); err == nil {
		t.Fatal("an ask id that is no id reached a path")
	}
}

// TestAnAnswersMalformedTimeIsReportedWithoutItsText fails if an ask whose
// answer's "at" is no time is read as an answer, or if the error names the
// value instead of the field: the value can be the person's own words, and
// the error reaches the unit's log. The control is the same answer with a
// time, which reads.
func TestAnAnswersMalformedTimeIsReportedWithoutItsText(t *testing.T) {
	fake, client := newFakeDispatch(t)
	const words = "move the harbour picnic to the boathouse"
	fake.answer("/api/v1/asks/ask-1", `{"ask":{"state":"answered","answer":{"user":"lee@example.test","text":"Fine.","at":"`+words+`"}}}`)
	fake.answer("/api/v1/asks/ask-2", `{"ask":{"state":"answered","answer":{"user":"lee@example.test","text":"Fine.","at":"2026-12-21T10:00:00Z"}}}`)
	reply, err := client.Ask(context.Background(), "ask-1")
	if err == nil {
		t.Fatalf("Ask with a malformed answer time = %+v, want an error", reply)
	}
	if strings.Contains(err.Error(), "harbour") || !strings.Contains(err.Error(), `"at"`) {
		t.Fatalf("the error = %q; want it to name the field \"at\" and none of the value", err)
	}
	if control, err := client.Ask(context.Background(), "ask-2"); err != nil || control.Answer == nil || !control.Answer.At.Equal(time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("control: Ask with a time = %+v, %v; want the answer at 2026-12-21T10:00:00Z", control, err)
	}
}
