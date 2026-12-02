package dispatch

import (
	"context"
	"net/http"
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
	fake.answer("/api/v1/issues/ABC-1", `{
		"key":"ABC-1","title":"Voice work","status":"in_progress",
		"primary_artifact_id":"spec-id","artifacts":[{"id":"spec-id","slug":"spec-v2"}]
	}`)
	fake.answer("/api/v1/issues/ABC-1/artifacts/spec-v2/text", `{"markdown":"current spec"}`)
	fake.answer("/api/v1/issues/ABC-1/artifacts/design/text", `{"markdown":"current design"}`)
	fake.answer("/api/v1/issues/ABC-1/artifacts/spec-v2/versions/7", `{"markdown":"pinned spec"}`)
	fake.answer("/api/v1/issues/ABC-1/artifacts/design/versions/3", `{"markdown":"pinned design"}`)
	fake.answer("/api/v1/projects/OPS/artifacts/guide/text", `{"markdown":"current guide"}`)
	fake.answer("/api/v1/projects/OPS/artifacts/guide/versions/2", `{"markdown":"pinned guide"}`)
	fake.answer("/api/v1/comments/issue-comment", `{"comment":{"body":"issue comment text"}}`)
	fake.answer("/api/v1/comments/project-comment", `{"comment":{"body":"project comment text"}}`)
	fake.answer("/api/v1/asks/issue-ask", `{"ask":{"question":"issue ask text"}}`)
	fake.answer("/api/v1/asks/project-ask", `{"ask":{"question":"project ask text"}}`)
	fake.answer("/api/v1/messages/message-1", `{"message":{"id":"message-1","body":"message text"},"replies":[]}`)
	fake.answer("/api/v1/messages/reply-1", `{"message":{"id":"message-1","body":"message text"},"replies":[{"id":"reply-1","body":"reply text"}]}`)
	fake.routes["/api/v1/issues/ABC-1/artifacts/spec-v2/text"] = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("blocks") == "true" {
			_, _ = w.Write([]byte(`{"markdown":"prefix the plan block suffix","blocks":[{"id":"plan","from":7,"to":21}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"markdown":"current spec"}`))
	}

	for _, tc := range []struct {
		ref, wantText, wantTitle, wantStatus string
	}{
		{"dispatch://ABC-1", "", "Voice work", "in_progress"},
		{"dispatch://ABC-1/spec", "current spec", "Voice work", "in_progress"},
		{"dispatch://ABC-1/spec@v7", "pinned spec", "Voice work", "in_progress"},
		{"dispatch://ABC-1/spec#b-plan", "the plan block", "Voice work", "in_progress"},
		{"dispatch://ABC-1/artifact/design", "current design", "Voice work", "in_progress"},
		{"dispatch://ABC-1/artifact/design@v3", "pinned design", "Voice work", "in_progress"},
		{"dispatch://ABC-1/comment/issue-comment", "issue comment text", "", ""},
		{"dispatch://ABC-1/ask/issue-ask", "issue ask text", "", ""},
		{"dispatch://ABC-1/message/message-1", "message text", "", ""},
		{"dispatch://ABC-1/message/reply-1", "reply text", "", ""},
		{"dispatch://OPS/artifact/guide", "current guide", "", ""},
		{"dispatch://OPS/artifact/guide@v2", "pinned guide", "", ""},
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
	fake.answer("/api/v1/comments/comment-1", `{"text":"the current comment"}`)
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

func TestDispatchReadDecodesWrappedBodiesAndBlockOffsets(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.answer("/api/v1/issues/ABC-1", `{"key":"ABC-1","title":"Voice work","status":"in_progress","primary_artifact_id":"spec","artifacts":[{"id":"spec","slug":"spec"}]}`)
	fake.answer("/api/v1/issues/ABC-1/artifacts/spec/text", `{"markdown":"prefix block text suffix","blocks":[{"id":"plan","from":7,"to":17},{"id":"bad","from":-1,"to":100}]}`)
	fake.answer("/api/v1/issues/ABC-1/artifacts/spec/versions/7", `{"markdown":"pin block!","blocks":[{"id":"plan","from":0,"to":10}]}`)
	fake.answer("/api/v1/comments/comment-1", `{"comment":{"body":"comment body"}}`)
	fake.answer("/api/v1/asks/ask-1", `{"ask":{"question":"ask question"}}`)
	fake.answer("/api/v1/messages/message-1", `{"message":{"id":"message-1","body":"message body"},"replies":[]}`)
	fake.answer("/api/v1/messages/reply-1", `{"message":{"id":"message-1","body":"message body"},"replies":[{"id":"reply-1","body":"reply body"}]}`)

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
	fake.answer("/api/v1/comments/comment-1", `{"comment":{"body":"comment body"}}`)
	fake.answer("/api/v1/asks/ask-1", `{"ask":{"question":"ask question"}}`)
	fake.answer("/api/v1/messages/message-1", `{"message":{"id":"message-1","body":"message body"},"replies":[]}`)
	fake.answer("/api/v1/comments/project-comment", `{"comment":{"body":"project comment"}}`)
	fake.answer("/api/v1/asks/project-ask", `{"ask":{"question":"project ask"}}`)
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
	fake.answer("/api/v1/comments/comment-1", `{"comment":{"body":"current comment"}}`)
	_, err := readDispatch(t, client, "dispatch://OPS/artifact/guide@v2/comment/comment-1")
	if err == nil {
		t.Fatal("a project artifact pin read a current comment")
	}
	if len(fake.requests) != 0 {
		t.Errorf("pinned project artifact record made %d HTTP requests, want none", len(fake.requests))
	}
}

func TestDispatchReadIgnoresLegacyDocumentTextFields(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.answer("/api/v1/projects/OPS/artifacts/guide/text", `{"text":"legacy text","content":"legacy content"}`)
	item, err := readDispatch(t, client, "dispatch://OPS/artifact/guide")
	if err != nil {
		t.Fatal(err)
	}
	if item.Text != "" {
		t.Errorf("Read project artifact text = %q, want no legacy fallback", item.Text)
	}
}
