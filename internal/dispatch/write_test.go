package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

func TestWritesUseRoutesBodiesAndCurrentSession(t *testing.T) {
	fake, client := newFakeDispatch(t)
	id := "pi-session"
	client.SetActorSource(func() string { return id })
	actor := map[string]any{"kind": "session", "id": "pi-session"}
	var requests []struct {
		method, path string
		body         map[string]any
	}
	for _, path := range []string{"/api/v1/issues", "/api/v1/issues/ABC-1/comments", "/api/v1/issues/ABC-1/asks", "/api/v1/comments/comment-id", "/api/v1/asks/ask-id/resolve", "/api/v1/issues/ABC-1/messages", "/api/v1/issues/ABC-1/status-change"} {
		fake.routes[path] = func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode body: %v", err)
			}
			if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
				t.Errorf("authorization = %q", got)
			}
			requests = append(requests, struct {
				method, path string
				body         map[string]any
			}{r.Method, r.URL.Path, body})
			// Status codes as Dispatch's routes answer them (legion 3ffa7833).
			switch r.URL.Path {
			case "/api/v1/issues":
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"key":"ABC-2","assignee":null,"route":null,"advice":{}}`))
			case "/api/v1/issues/ABC-1/comments":
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"id":"comment-id","body":"comment","advice":{}}`))
			case "/api/v1/issues/ABC-1/asks":
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"id":"ask-id","asked_of":"ada@example.test","waiting_on_person":"ada@example.test","advice":{}}`))
			case "/api/v1/issues/ABC-1/messages":
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"id":"message-id","body":"reason","advice":{}}`))
			case "/api/v1/comments/comment-id":
				_, _ = w.Write([]byte(`{"id":"comment-id","body":"","deleted_at":"2026-12-09T00:00:00Z"}`))
			case "/api/v1/asks/ask-id/resolve":
				_, _ = w.Write([]byte(`{"id":"ask-id","state":"resolved","resolution":{"kind":"retracted"}}`))
			default:
				_, _ = w.Write([]byte(`{"issue":{"key":"ABC-1","status":"done"},"changed":true}`))
			}
		}
	}
	ctx := context.Background()
	issue, err := client.CreateIssue(ctx, NewIssue{Project: "ABC", Title: "title", Body: "body", Parent: "ABC-1", Actor: "wrong"})
	if err != nil {
		t.Fatal(err)
	}
	comment, err := client.Comment(ctx, "abc-1", "comment")
	if err != nil {
		t.Fatal(err)
	}
	ask, err := client.OpenAsk(ctx, "ABC-1", NewAsk{Text: "question", AskedOf: "ada@example.test", Actor: "wrong"})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.DeleteComment(ctx, "comment-id"); err != nil {
		t.Fatal(err)
	}
	if err := client.RetractAsk(ctx, "ask-id"); err != nil {
		t.Fatal(err)
	}
	if err := client.CloseIssue(ctx, "ABC-1", "reason"); err != nil {
		t.Fatal(err)
	}
	if issue.Key != "ABC-2" || issue.Link != "dispatch://ABC-2" || comment.ID != "comment-id" || comment.Link != "dispatch://ABC-1/comment/comment-id" || ask.ID != "ask-id" || ask.Link != "dispatch://ABC-1/ask/ask-id" {
		t.Fatalf("created = %+v %+v %+v", issue, comment, ask)
	}
	want := []struct {
		method, path string
		body         map[string]any
	}{
		{"POST", "/api/v1/issues", map[string]any{"project": "ABC", "title": "title", "spec": "body", "parent": "ABC-1", "unassigned": true, "actor": actor}},
		{"POST", "/api/v1/issues/ABC-1/comments", map[string]any{"body": "comment", "actor": actor}},
		{"POST", "/api/v1/issues/ABC-1/asks", map[string]any{"question": "question", "asked_of": "ada@example.test", "actor": actor}},
		{"DELETE", "/api/v1/comments/comment-id", map[string]any{"actor": actor}},
		{"POST", "/api/v1/asks/ask-id/resolve", map[string]any{"kind": "retracted", "reason": "undone in the room", "actor": actor}},
		{"POST", "/api/v1/issues/ABC-1/messages", map[string]any{"body": "reason", "actor": actor}},
		{"POST", "/api/v1/issues/ABC-1/status-change", map[string]any{"status": "done", "actor": actor}},
	}
	if !reflect.DeepEqual(requests, want) {
		t.Fatalf("requests = %#v, want %#v", requests, want)
	}
	id = "new-session"
	if _, err := client.Comment(ctx, "ABC-1", "next"); err != nil {
		t.Fatal(err)
	}
	if got := requests[len(requests)-1].body["actor"].(map[string]any)["id"]; got != "new-session" {
		t.Fatalf("actor id = %v", got)
	}
}

func TestEveryWriteRefusesWithoutSessionBeforeRequest(t *testing.T) {
	fake, client := newFakeDispatch(t)
	ctx := context.Background()
	calls := []func() error{
		func() error {
			_, e := client.CreateIssue(ctx, NewIssue{Project: "ABC", Title: "t", Actor: "pretender"})
			return e
		},
		func() error { _, e := client.Comment(ctx, "ABC-1", "x"); return e },
		func() error { _, e := client.OpenAsk(ctx, "ABC-1", NewAsk{Text: "x", Actor: "pretender"}); return e },
		func() error { return client.DeleteComment(ctx, "id") },
		func() error { return client.RetractAsk(ctx, "id") },
		func() error { return client.CloseIssue(ctx, "ABC-1", "x") },
		func() error { return client.Answer(ctx, false, "message-id", "", 1, "x") },
	}
	for _, source := range []func() string{nil, func() string { return "  " }} {
		client.SetActorSource(source)
		for i, call := range calls {
			if err := call(); !errors.Is(err, ErrNoActor) {
				t.Errorf("call %d: %v", i, err)
			}
		}
	}
	if len(fake.requests) != 0 {
		t.Fatalf("sent %d requests without an actor", len(fake.requests))
	}
}

func TestABodysPartyAddressIsWrittenInACodeSpan(t *testing.T) {
	fake, client := newFakeDispatch(t)
	client.SetActorSource(func() string { return "pi" })
	for _, path := range []string{"/api/v1/issues", "/api/v1/issues/ABC-1/comments", "/api/v1/issues/ABC-1/asks"} {
		fake.routes[path] = func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			field := "body"
			if r.URL.Path == "/api/v1/issues" {
				field = "spec"
			}
			if strings.HasSuffix(r.URL.Path, "/asks") {
				field = "question"
			}
			want := "Tell `dispatch://agent/s1` and `dispatch://role/reviewer` now."
			if body[field] != want {
				t.Errorf("%s = %q, want %q", field, body[field], want)
			}
			w.WriteHeader(http.StatusCreated)
			switch field {
			case "spec":
				_, _ = w.Write([]byte(`{"key":"ABC-2","assignee":null,"route":null}`))
			case "body":
				_, _ = w.Write([]byte(`{"id":"c","body":"comment"}`))
			default:
				_, _ = w.Write([]byte(`{"id":"a","waiting_on_person":"ada@example.test"}`))
			}
		}
	}
	body := "Tell dispatch://agent/s1 and dispatch://role/reviewer now."
	if _, err := client.CreateIssue(context.Background(), NewIssue{Project: "ABC", Title: "t", Body: body}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Comment(context.Background(), "ABC-1", body); err != nil {
		t.Fatal(err)
	}
	if _, err := client.OpenAsk(context.Background(), "ABC-1", NewAsk{Text: body, AskedOf: "ada@example.test"}); err != nil {
		t.Fatal(err)
	}
}

func TestWriteRefusalsPreserveOnlyCodeAndMapParentRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, code, challenge string
		status                int
		parent                string
		parentRefused         bool
	}{
		{"architect", "DOCUMENT_WRITER_NOT_ARCHITECT", "", 403, "ABC-1", true},
		{"p0", "OAUTH_SCOPE_REQUIRED", `Bearer error="insufficient_scope", scope="p0"`, 403, "ABC-1", true},
		{"other scope", "OAUTH_SCOPE_REQUIRED", `Bearer error="insufficient_scope", scope="person"`, 403, "ABC-1", false},
		{"no parent", "OAUTH_SCOPE_REQUIRED", `Bearer error="insufficient_scope", scope="p0"`, 403, "", false},
		{"other", "CONFLICT", "", 409, "ABC-1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, client := newFakeDispatch(t)
			client.SetActorSource(func() string { return "pi" })
			fake.routes["/api/v1/issues"] = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("WWW-Authenticate", tc.challenge)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"code":"` + tc.code + `","error":"private words"}`))
			}
			_, err := client.CreateIssue(context.Background(), NewIssue{Project: "ABC", Title: "t", Parent: tc.parent})
			if tc.parentRefused {
				if !errors.Is(err, ErrParentRefused) {
					t.Fatalf("got %v", err)
				}
				return
			}
			var refusal *Refusal
			if !errors.As(err, &refusal) || refusal.Status != tc.status || refusal.Code != tc.code || strings.Contains(err.Error(), "private words") {
				t.Fatalf("got %#v", err)
			}
		})
	}
}

func TestCloseDoesNotChangeStatusWhenReasonPostFails(t *testing.T) {
	fake, client := newFakeDispatch(t)
	client.SetActorSource(func() string { return "pi" })
	fake.routes["/api/v1/issues/ABC-1/messages"] = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(403)
		_, _ = w.Write([]byte(`{"code":"DENIED"}`))
	}
	if err := client.CloseIssue(context.Background(), "ABC-1", "reason"); err == nil {
		t.Fatal("close succeeded")
	}
	if len(fake.requests) != 1 {
		t.Fatalf("requests = %d", len(fake.requests))
	}
}

func TestPartyAddressesStayInCodeWithExistingBackticksAndEscapes(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"already `dispatch://agent/s1`", "already ` ``dispatch://agent/s1`` `"},
		{"```text\ndispatch://role/reviewer\n```", "```text\n&#8203;````dispatch://role/reviewer````\n```"},
		{"- item\n  ```\ndispatch://agent/s1", "- item\n  ```\n&#8203;````dispatch://agent/s1````"},
		{"> parent\n> ```\ndispatch://role/reviewer", "> parent\n> ```\n&#8203;````dispatch://role/reviewer````"},
		{"> dispatch://agent/s1\n```unclosed", "> &#8203;````dispatch://agent/s1````\n```unclosed"},
		{"- dispatch://role/reviewer\n```unclosed", "- &#8203;````dispatch://role/reviewer````\n```unclosed"},
		{"`multi\nline dispatch://agent/s1\nspan`", "`multi\nline ``dispatch://agent/s1``\nspan`"},
		{"`unclosed dispatch://agent/s1", "`unclosed ``dispatch://agent/s1``"},
		{"dispatch://agent/s1`", "``dispatch://agent/s1`` `"},
		{"`code` dispatch://role/one and dispatch://agent/two", "`code` ``dispatch://role/one`` and ``dispatch://agent/two``"},
		{`before \dispatch://agent/s1`, "before \\ `dispatch://agent/s1`"},
		{"dispatch://role/one\u00a0dispatch://agent/two", "`dispatch://role/one`\u00a0`dispatch://agent/two`"},
		{"Nothing `special` here", "Nothing `special` here"},
	} {
		if got := quotePartyAddresses(tc.input); got != tc.want {
			t.Errorf("quotePartyAddresses(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestWriteRefusalsOnEveryRoute(t *testing.T) {
	fake, client := newFakeDispatch(t)
	client.SetActorSource(func() string { return "pi" })
	for _, path := range []string{"/api/v1/issues/ABC-1/comments", "/api/v1/issues/ABC-1/asks", "/api/v1/comments/c", "/api/v1/asks/a/resolve", "/api/v1/issues/ABC-1/messages"} {
		fake.routes[path] = func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"code":"DENIED","error":"private room words"}`))
		}
	}
	ctx := context.Background()
	calls := []func() error{
		func() error { _, err := client.Comment(ctx, "ABC-1", "body"); return err },
		func() error {
			_, err := client.OpenAsk(ctx, "ABC-1", NewAsk{Text: "question", AskedOf: "ada@example.test"})
			return err
		},
		func() error { return client.DeleteComment(ctx, "c") },
		func() error { return client.RetractAsk(ctx, "a") },
		func() error { return client.CloseIssue(ctx, "ABC-1", "reason") },
	}
	for i, call := range calls {
		err := call()
		var refusal *Refusal
		if !errors.As(err, &refusal) || refusal.Status != 403 || refusal.Code != "DENIED" || strings.Contains(err.Error(), "private room words") {
			t.Errorf("call %d: %#v", i, err)
		}
	}
}

func TestCloseSurfacesStatusRefusalAfterPostingReason(t *testing.T) {
	fake, client := newFakeDispatch(t)
	client.SetActorSource(func() string { return "pi" })
	fake.answer("/api/v1/issues/ABC-1/messages", `{}`)
	fake.routes["/api/v1/issues/ABC-1/status-change"] = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"code":"PARENT_STATUS_CONFLICT"}`))
	}
	err := client.CloseIssue(context.Background(), "ABC-1", "reason")
	var refusal *Refusal
	if !errors.As(err, &refusal) || refusal.Status != 409 || refusal.Code != "PARENT_STATUS_CONFLICT" || len(fake.requests) != 2 {
		t.Fatalf("error = %#v; requests = %d", err, len(fake.requests))
	}
}

func TestInvalidWritePathsDoNotSendRequests(t *testing.T) {
	fake, client := newFakeDispatch(t)
	client.SetActorSource(func() string { return "pi" })
	ctx := context.Background()
	calls := []func() error{
		func() error { _, err := client.Comment(ctx, "../ABC-1", "body"); return err },
		func() error {
			_, err := client.OpenAsk(ctx, "ABC-1/x", NewAsk{Text: "question", AskedOf: "ada@example.test"})
			return err
		},
		func() error { return client.DeleteComment(ctx, "../secret") },
		func() error { return client.RetractAsk(ctx, "a/b") },
		func() error { return client.CloseIssue(ctx, "ABC-1/other", "reason") },
	}
	for i, call := range calls {
		if err := call(); err == nil {
			t.Errorf("call %d succeeded", i)
		}
	}
	if len(fake.requests) != 0 {
		t.Fatalf("sent %d requests with invalid paths", len(fake.requests))
	}
}

func TestCloseRefusesTheStatusWriteIfTheSessionEndsAfterTheReason(t *testing.T) {
	fake, client := newFakeDispatch(t)
	var ended atomic.Bool
	client.SetActorSource(func() string {
		if ended.Load() {
			return ""
		}
		return "pi"
	})
	fake.routes["/api/v1/issues/ABC-1/messages"] = func(w http.ResponseWriter, _ *http.Request) {
		ended.Store(true)
		_, _ = w.Write([]byte(`{}`))
	}
	err := client.CloseIssue(context.Background(), "ABC-1", "reason")
	if !errors.Is(err, ErrNoActor) || len(fake.requests) != 1 {
		t.Fatalf("error = %v; requests = %d", err, len(fake.requests))
	}
}

func TestCreateWithoutParentDoesNotSendRouteOrParent(t *testing.T) {
	fake, client := newFakeDispatch(t)
	client.SetActorSource(func() string { return "pi" })
	fake.routes["/api/v1/issues"] = func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		for _, field := range []string{"parent", "route", "assignee", "messages"} {
			if _, ok := body[field]; ok {
				t.Errorf("unexpected %s in request", field)
			}
		}
		_, _ = w.Write([]byte(`{"key":"ABC-2","assignee":null,"route":null}`))
	}
	if _, err := client.CreateIssue(context.Background(), NewIssue{Project: "ABC", Title: "title"}); err != nil {
		t.Fatal(err)
	}
	if len(fake.requests) != 1 {
		t.Fatalf("requests = %d", len(fake.requests))
	}
}

func TestCreatedWritesRequireTheirReturnedIdentity(t *testing.T) {
	fake, client := newFakeDispatch(t)
	client.SetActorSource(func() string { return "pi" })
	fake.answer("/api/v1/issues", `{}`)
	fake.answer("/api/v1/issues/ABC-1/comments", `{"comment":{}}`)
	fake.answer("/api/v1/issues/ABC-1/asks", `{}`)
	ctx := context.Background()
	if _, err := client.CreateIssue(ctx, NewIssue{Project: "ABC", Title: "title"}); err == nil {
		t.Error("issue with no key succeeded")
	}
	if _, err := client.Comment(ctx, "ABC-1", "body"); err == nil {
		t.Error("comment with no id succeeded")
	}
	if _, err := client.OpenAsk(ctx, "ABC-1", NewAsk{Text: "question", AskedOf: "ada@example.test"}); err == nil {
		t.Error("ask with no id succeeded")
	}
}

// TestAnAnswerGoesToTheDeliveryItNames fails if the voice's answer to what
// Dispatch delivered does not reach that delivery's reply route, with the
// attempt it answers, the mention a comment's delivery named, and the unit's
// own session as the actor. Dispatch shows the answer under the message in
// the writer's own conversation, which is the only way back to a person who
// wrote to the voice through Dispatch (INFRA-9984).
func TestAnAnswerGoesToTheDeliveryItNames(t *testing.T) {
	const id = "730d61a9-1b8d-401b-b6c0-9c10dc12edde"
	actor := map[string]any{"kind": "session", "id": "pi-session"}
	for _, tc := range []struct {
		name     string
		comment  bool
		target   string
		wantPath string
		want     map[string]any
	}{
		{"a message", false, "", "/api/v1/messages/" + id + "/reply",
			map[string]any{"body": "Nobody heard this.", "attempt": float64(2), "actor": actor}},
		{"a comment that mentioned the session", true, "session:pi-session", "/api/v1/comments/" + id + "/reply",
			map[string]any{"body": "Nobody heard this.", "attempt": float64(2), "target": "session:pi-session", "actor": actor}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, client := newFakeDispatch(t)
			client.SetActorSource(func() string { return "pi-session" })
			var body map[string]any
			fake.routes[tc.wantPath] = func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"id":"reply-1"}`))
			}
			if err := client.Answer(context.Background(), tc.comment, id, tc.target, 2, "Nobody heard this."); err != nil {
				t.Fatal(err)
			}
			if path := fake.last().URL.EscapedPath(); path != tc.wantPath {
				t.Fatalf("the answer went to %s, want %s", path, tc.wantPath)
			}
			if !reflect.DeepEqual(body, tc.want) {
				t.Errorf("request %#v, want %#v", body, tc.want)
			}
		})
	}
}

// TestAnAnswerToAnIdThatIsNoSlugSendsNothing fails if an id that is no slug
// reaches the server in a path: the id comes from a frame, and a frame is
// not the unit's to trust.
func TestAnAnswerToAnIdThatIsNoSlugSendsNothing(t *testing.T) {
	fake, client := newFakeDispatch(t)
	client.SetActorSource(func() string { return "pi-session" })
	for _, id := range []string{"", "..", "../issues/ABC-1/comments", "a/b", "x..y", " 730d61a9"} {
		if err := client.Answer(context.Background(), false, id, "", 1, "Nobody heard this."); err == nil {
			t.Errorf("an answer to the id %q was sent", id)
		}
	}
	if len(fake.requests) != 0 {
		t.Fatalf("%d requests reached Dispatch for an id that is no slug", len(fake.requests))
	}
}
