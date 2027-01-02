package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
)

// readDispatch invokes the planned public method through an interface so the
// missing method produces the intended red test failure instead of a compiler
// failure before its contract exists.
func readDispatch(t *testing.T, client *Client, ref string) (Item, error) {
	t.Helper()
	reader, ok := any(client).(interface {
		Read(context.Context, string) (Item, error)
	})
	if !ok {
		t.Fatal("Client.Read is not implemented")
	}
	return reader.Read(context.Background(), ref)
}

func TestDispatchReadReadsEachReferenceKind(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.issue("ABC-1", `{
		"key":"ABC-1","title":"Voice work","status":"in_progress",
		"primary_artifact_id":"spec-id","artifacts":[{"id":"spec-id","slug":"spec-v2"},{"id":"design-id","slug":"design"}]
	}`)
	fake.routes["/api/v2/artifacts/spec-id"] = func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("include") {
		case "text,blocks":
			_, _ = w.Write([]byte(`{"id":"spec-id","markdown":"prefix the plan block suffix","blocks":[{"id":"plan","from":7,"to":21}]}`))
		case "text":
			_, _ = w.Write([]byte(`{"id":"spec-id","markdown":"current spec"}`))
		default:
			_, _ = w.Write([]byte(`{"id":"spec-id"}`))
		}
	}
	fake.answer("/api/v2/artifacts/design-id", `{"id":"design-id","markdown":"current design"}`)
	fake.answer("/api/v2/artifacts/spec-id/versions/7", `{"markdown":"pinned spec"}`)
	fake.answer("/api/v2/artifacts/design-id/versions/3", `{"markdown":"pinned design"}`)
	// A retired document is in no issue's own list, and a list by slug gives it.
	fake.documents("/api/v2/artifacts?issue=ABC-1", `{"id":"old-id","slug":"old-plan","name":"old-plan.md","retired":true,"markdown":"retired plan"}`)
	fake.answer("/api/v2/artifacts/old-id/versions/4", `{"markdown":"pinned retired plan"}`)
	// The list of a project also holds the documents of its issues.
	fake.documents("/api/v2/artifacts?project=OPS", `{"id":"issues-id","slug":"guide","name":"guide.md","markdown":"a guide of OPS-1"}`)
	// The name of one document is the slug of another: the slug is meant.
	fake.documents("/api/v2/artifacts?issue=none&project=OPS",
		`{"id":"other-id","slug":"guide-2","name":"guide","markdown":"another guide"}`,
		`{"id":"guide-id","slug":"guide","name":"guide.md","markdown":"current guide"}`)
	fake.answer("/api/v2/artifacts/guide-id/versions/2", `{"markdown":"pinned guide"}`)
	fake.answer("/api/v2/comments/issue-comment", `{"id":"issue-comment","body":"issue comment text","replies":[]}`)
	fake.answer("/api/v2/comments/project-comment", `{"id":"project-comment","body":"project comment text","replies":[]}`)
	fake.answer("/api/v2/asks/issue-ask", `{"id":"issue-ask","question":"issue ask text"}`)
	fake.answer("/api/v2/asks/project-ask", `{"id":"project-ask","question":"project ask text"}`)
	fake.answer("/api/v2/comments/message-1", `{"id":"message-1","body":"message text","reply_to":null,"replies":[{"id":"reply-1","body":"reply text"}]}`)
	fake.answer("/api/v2/comments/reply-1", `{"id":"reply-1","body":"reply text","reply_to":"message-1","replies":[]}`)

	for _, tc := range []struct {
		ref, wantText, wantTitle, wantStatus string
	}{
		{"dispatch://ABC-1", "", "Voice work", "in_progress"},
		{"dispatch://ABC-1/spec", "current spec", "Voice work", "in_progress"},
		{"dispatch://ABC-1/spec@v7", "pinned spec", "Voice work", "in_progress"},
		{"dispatch://ABC-1/spec#b-plan", "the plan block", "Voice work", "in_progress"},
		{"dispatch://ABC-1/artifact/design", "current design", "Voice work", "in_progress"},
		{"dispatch://ABC-1/artifact/design@v3", "pinned design", "Voice work", "in_progress"},
		{"dispatch://ABC-1/artifact/old-plan", "retired plan", "Voice work", "in_progress"},
		{"dispatch://ABC-1/artifact/old-plan@v4", "pinned retired plan", "Voice work", "in_progress"},
		{"dispatch://ABC-1/artifact/old-plan.md", "retired plan", "Voice work", "in_progress"},
		{"dispatch://ABC-1/comment/issue-comment", "issue comment text", "", ""},
		{"dispatch://ABC-1/ask/issue-ask", "issue ask text", "", ""},
		{"dispatch://ABC-1/message/message-1", "message text", "", ""},
		{"dispatch://ABC-1/message/reply-1", "reply text", "", ""},
		{"dispatch://OPS/artifact/guide", "current guide", "", ""},
		{"dispatch://OPS/artifact/guide@v2", "pinned guide", "", ""},
		{"dispatch://OPS/artifact/guide.md", "current guide", "", ""},
		{"dispatch://OPS/artifact/guide/comment/project-comment", "project comment text", "", ""},
		{"dispatch://OPS/artifact/guide/ask/project-ask", "project ask text", "", ""},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			item, err := readDispatch(t, client, tc.ref)
			if err != nil {
				t.Fatal(err)
			}
			if item.Ref != tc.ref || item.Text != tc.wantText || item.Title != tc.wantTitle || item.Status != tc.wantStatus {
				t.Errorf("Read(%q) = %+v, want ref %q, text %q, title %q, status %q", tc.ref, item, tc.ref, tc.wantText, tc.wantTitle, tc.wantStatus)
			}
		})
	}
}

func TestAPinOnACommentIsRefusedNotAnsweredWithTheCurrentText(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.answer("/api/v2/comments/comment-1", `{"id":"comment-1","body":"the current comment"}`)
	_, err := readDispatch(t, client, "dispatch://ABC-1/comment/comment-1@v3")
	if err == nil {
		t.Fatal("a pinned comment was read as its current text")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "refus") {
		t.Fatalf("pinned comment error = %T %v, want a refusal", err, err)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "pin") {
		t.Errorf("pinned comment refusal = %q, want it to name the pin", err)
	}
	if len(fake.requests) != 0 {
		t.Errorf("pinned comment made %d HTTP requests, want none", len(fake.requests))
	}
}

// TestAnIDIsOnePartOfAnAddress: an id that holds a mark of an address would
// read another thing than the reference names.
func TestAnIDIsOnePartOfAnAddress(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.answer("/api/v2/comments/abc", `{"id":"abc","body":"another comment"}`)
	fake.answer("/api/v2/asks/abc", `{"id":"abc","question":"another question"}`)
	for _, ref := range []string{
		"dispatch://ABC-1/comment/abc%3Finclude=x", "dispatch://ABC-1/message/abc%3Finclude=x", "dispatch://ABC-1/ask/abc%3Finclude=x",
		"dispatch://OPS/artifact/guide/comment/abc%3Finclude=x", "dispatch://OPS/artifact/guide/ask/abc%3Finclude=x", "dispatch://ABC-1/comment/..",
	} {
		if item, err := readDispatch(t, client, ref); !IsRefused(err) {
			t.Errorf("Read(%q) = %+v, %v; want it refused", ref, item, err)
		}
	}
	if len(fake.requests) != 0 {
		t.Errorf("%d requests, want none", len(fake.requests))
	}
}

// TestADeletedCommentSaysSo: Dispatch answers a deleted comment with no words,
// which reads like one that says nothing.
func TestADeletedCommentSaysSo(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.answer("/api/v2/comments/gone", `{"id":"gone","body":"","deleted_at":"2027-01-01T10:00:00Z"}`)
	fake.answer("/api/v2/comments/there", `{"id":"there","body":"words","deleted_at":null}`)
	for ref, want := range map[string]string{"dispatch://ABC-1/comment/gone": "deleted", "dispatch://ABC-1/message/gone": "deleted", "dispatch://ABC-1/comment/there": ""} {
		if item, err := readDispatch(t, client, ref); err != nil || item.Status != want {
			t.Errorf("Read(%q) = %+v, %v; want the status %q", ref, item, err, want)
		}
	}
}

// TestADocumentIsFoundBehindManyOfItsFileName: Dispatch also gives a slug the
// documents that have it as their file name, page after page.
func TestADocumentIsFoundBehindManyOfItsFileName(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.routes["/api/v2/artifacts?issue=ABC-1"] = func(w http.ResponseWriter, r *http.Request) {
		answer := `{"items":[{"id":"1","slug":"plan-md-2","markdown":"other"}],"total":2,"next":"/api/v2/artifacts?issue=ABC-1&slug=plan-md&page_token=2"}`
		if r.URL.Query().Get("page_token") == "2" {
			answer = `{"items":[{"id":"2","slug":"plan-md","markdown":"the plan"}],"total":2,"next":null}`
		}
		_, _ = w.Write([]byte(answer))
	}
	if text, err := client.documentText(context.Background(), &reference{issue: "ABC-1", slug: "plan-md"}, ""); err != nil || text != "the plan" {
		t.Errorf("text = %q, %v; want the one document with that slug", text, err)
	}
}

func TestDispatchReadRefusesAnotherScheme(t *testing.T) {
	_, err := readDispatch(t, newClientForInvalidRead(t), "https://dispatch.example/issues/ABC-1")
	if err == nil {
		t.Fatal("an https reference was accepted")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "refus") {
		t.Fatalf("https reference error = %T %v, want a refusal", err, err)
	}
	if !strings.Contains(err.Error(), "dispatch://") || !strings.Contains(err.Error(), "comment") || !strings.Contains(err.Error(), "artifact") || !strings.Contains(err.Error(), "#b-") || !strings.Contains(err.Error(), "@v") || !strings.Contains(err.Error(), "PROJECT/artifact/name/comment/id") || !strings.Contains(err.Error(), "PROJECT/artifact/name/ask/id") {
		t.Errorf("reference refusal = %q, want every accepted reference family", err)
	}
}

func newClientForInvalidRead(t *testing.T) *Client {
	t.Helper()
	_, client := newFakeDispatch(t)
	return client
}

func TestDispatchReadDecodesBodiesAndBlockOffsets(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.issue("ABC-1", `{"key":"ABC-1","title":"Voice work","status":"in_progress","primary_artifact_id":"spec","artifacts":[{"id":"spec","slug":"spec"}]}`)
	fake.answer("/api/v2/artifacts/spec", `{"id":"spec","markdown":"prefix block text suffix","blocks":[{"id":"plan","from":7,"to":17},{"id":"bad","from":-1,"to":100}]}`)
	fake.answer("/api/v2/artifacts/spec/versions/7", `{"markdown":"pin block!","blocks":[{"id":"plan","from":0,"to":10}]}`)
	fake.answer("/api/v2/comments/comment-1", `{"id":"comment-1","body":"comment body"}`)
	fake.answer("/api/v2/asks/ask-1", `{"id":"ask-1","question":"ask question"}`)
	fake.answer("/api/v2/comments/message-1", `{"id":"message-1","body":"message body","replies":[]}`)
	fake.answer("/api/v2/comments/reply-1", `{"id":"reply-1","body":"reply body","reply_to":"message-1","replies":[]}`)

	for _, tc := range []struct {
		ref, want string
	}{
		{"dispatch://ABC-1/comment/comment-1", "comment body"},
		{"dispatch://ABC-1/ask/ask-1", "ask question"},
		{"dispatch://ABC-1/message/message-1", "message body"},
		{"dispatch://ABC-1/message/reply-1", "reply body"},
		{"dispatch://ABC-1/spec#b-plan", "block text"},
		{"dispatch://ABC-1/spec@v7#b-plan", "pin block!"},
	} {
		item, err := readDispatch(t, client, tc.ref)
		if err != nil {
			t.Errorf("Read(%q): %v", tc.ref, err)
			continue
		}
		if item.Text != tc.want {
			t.Errorf("Read(%q) text = %q, want %q", tc.ref, item.Text, tc.want)
		}
	}
	_, err := readDispatch(t, client, "dispatch://ABC-1/spec#b-bad")
	if err == nil || !strings.Contains(err.Error(), "offset") {
		t.Errorf("invalid block offsets error = %v, want an offset refusal", err)
	}
}

func TestDispatchReadAllowsUnpinnedBlocksOnRecords(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.answer("/api/v2/comments/comment-1", `{"id":"comment-1","body":"comment body"}`)
	fake.answer("/api/v2/asks/ask-1", `{"id":"ask-1","question":"ask question"}`)
	fake.answer("/api/v2/comments/message-1", `{"id":"message-1","body":"message body","replies":[]}`)
	fake.answer("/api/v2/comments/project-comment", `{"id":"project-comment","body":"project comment"}`)
	fake.answer("/api/v2/asks/project-ask", `{"id":"project-ask","question":"project ask"}`)
	for _, tc := range []struct {
		ref, want string
	}{
		{"dispatch://ABC-1/comment/comment-1#b-note", "comment body"},
		{"dispatch://ABC-1/ask/ask-1#b-note", "ask question"},
		{"dispatch://ABC-1/message/message-1#b-note", "message body"},
		{"dispatch://OPS/artifact/guide/comment/project-comment#b-note", "project comment"},
		{"dispatch://OPS/artifact/guide/ask/project-ask#b-note", "project ask"},
	} {
		item, err := readDispatch(t, client, tc.ref)
		if err != nil || item.Text != tc.want {
			t.Errorf("Read(%q) = %+v, %v; want %q", tc.ref, item, err, tc.want)
		}
	}
}

func TestAPinOnAProjectArtifactRecordIsRefused(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.answer("/api/v2/comments/comment-1", `{"id":"comment-1","body":"current comment"}`)
	_, err := readDispatch(t, client, "dispatch://OPS/artifact/guide@v2/comment/comment-1")
	if err == nil {
		t.Fatal("a project artifact pin read a current comment")
	}
	if len(fake.requests) != 0 {
		t.Errorf("pinned project artifact record made %d HTTP requests, want none", len(fake.requests))
	}
}

// TestDispatchReadRefusesWhatHasNoText: a file has no markdown, and a list by
// a slug that no document has is empty. Either would otherwise read as a
// document with no words. Members of other names are no text either.
func TestDispatchReadRefusesWhatHasNoText(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.documents("/api/v2/artifacts?issue=none&project=OPS", `{"id":"file-id","slug":"photo","kind":"file","text":"other text","content":"other content"}`)
	for ref, want := range map[string]error{
		"dispatch://OPS/artifact/photo": ErrNoText,
		"dispatch://OPS/artifact/none":  ErrNoDocument,
	} {
		if item, err := readDispatch(t, client, ref); !errors.Is(err, want) {
			t.Errorf("Read(%q) = %+v, %v; want %v", ref, item, err, want)
		}
	}
}

// TestACommentIsReadInBothForms: releases of Dispatch differ in the members
// resolved and deliveries of a comment. Its words, and the status that the
// voice reads, are the same in both.
func TestACommentIsReadInBothForms(t *testing.T) {
	fake, client := newFakeDispatch(t)
	recorded, err := os.ReadFile("testdata/v2/comment.json")
	if err != nil {
		t.Fatal(err)
	}
	var later map[string]any
	if err := json.Unmarshal(recorded, &later); err != nil {
		t.Fatal(err)
	}
	delete(later, "resolved")
	later["state"] = "open"
	later["deliveries"] = []any{map[string]any{"id": "c:agent", "target": "dispatch://agent/a", "attempts": []any{map[string]any{"attempt": 1, "state": "sent"}}}}
	changed, err := json.Marshal(later)
	if err != nil {
		t.Fatal(err)
	}
	for form, body := range map[string]string{"today": string(recorded), "later": string(changed)} {
		fake.answer("/api/v2/comments/c-1", body)
		item, err := readDispatch(t, client, "dispatch://ABC-1/comment/c-1")
		if want := (Item{Kind: "comment", Ref: "dispatch://ABC-1/comment/c-1", Text: "text 4"}); err != nil || item != want {
			t.Errorf("%s = %+v, %v; want %+v", form, item, err, want)
		}
	}
}

// TestAnAskIsReadWithItsChoicesAndAnswer reads an ask that production
// answered.
func TestAnAskIsReadWithItsChoicesAndAnswer(t *testing.T) {
	fake, client := newFakeDispatch(t)
	recorded, err := os.ReadFile("testdata/v2/ask.json")
	if err != nil {
		t.Fatal(err)
	}
	fake.answer("/api/v2/asks/a-1", string(recorded))
	item, err := readDispatch(t, client, "dispatch://ABC-1/ask/a-1")
	if err != nil {
		t.Fatal(err)
	}
	if item.Status != "answered" || !strings.HasPrefix(item.Text, "text 4\nOptions: [") || !strings.Contains(item.Text, `"label": "text 6"`) || !strings.Contains(item.Text, "\nAnswer: {") {
		t.Errorf("ask = %+v, want its question, its options and its answer", item)
	}
}

// TestAnAnswerWithNoItemIsAnError: a comment or an ask inside a member, where
// the program reads it at the top, would read as one with no words.
func TestAnAnswerWithNoItemIsAnError(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.answer("/api/v2/comments/c-1", `{"comment":{"id":"c-1","body":"words"}}`)
	fake.answer("/api/v2/asks/a-1", `{"ask":{"id":"a-1","question":"words"}}`)
	for _, ref := range []string{"dispatch://ABC-1/comment/c-1", "dispatch://ABC-1/message/c-1", "dispatch://ABC-1/ask/a-1"} {
		if item, err := readDispatch(t, client, ref); err == nil {
			t.Errorf("Read(%q) = %+v, want an error", ref, item)
		}
	}
}
