package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
		func() error { return client.Answer(ctx, "message-id", "", 1, "x") },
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
// Dispatch delivered does not reach the reply route of the comment the
// delivery names, with the attempt it answers, the target it was delivered
// for, and the unit's own session as the actor. Dispatch shows the answer in
// the writer's own thread, which is the only way back to a person who wrote to
// the voice through Dispatch (INFRA-9984). Dispatch ends the /api/v1 reply
// routes, and a direct message is a comment with the same id, whose replies
// route takes the target every time: an address stored before the target was
// kept names the unit's own session, the one Dispatch delivered it to.
func TestAnAnswerGoesToTheDeliveryItNames(t *testing.T) {
	const id = "730d61a9-1b8d-401b-b6c0-9c10dc12edde"
	const wantPath = "/api/v2/comments/" + id + "/replies"
	actor := map[string]any{"kind": "session", "id": "pi-session"}
	for _, tc := range []struct {
		name   string
		target string
		want   map[string]any
	}{
		{"a direct message", "session:pi-session",
			map[string]any{"body": "Nobody heard this.", "attempt": float64(2), "target": "session:pi-session", "actor": actor}},
		{"a direct message stored with no target", "",
			map[string]any{"body": "Nobody heard this.", "attempt": float64(2), "target": "session:pi-session", "actor": actor}},
		{"a comment that mentioned a role", "role:notes",
			map[string]any{"body": "Nobody heard this.", "attempt": float64(2), "target": "role:notes", "actor": actor}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, client := newFakeDispatch(t)
			client.SetActorSource(func() string { return "pi-session" })
			var body map[string]any
			fake.routes[wantPath] = func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"id":"reply-1"}`))
			}
			if err := client.Answer(context.Background(), id, tc.target, 2, "Nobody heard this."); err != nil {
				t.Fatal(err)
			}
			if request := fake.last(); request.Method != http.MethodPost || request.URL.EscapedPath() != wantPath {
				t.Fatalf("the answer went to %s %s, want POST %s", request.Method, request.URL.EscapedPath(), wantPath)
			}
			if !reflect.DeepEqual(body, tc.want) {
				t.Errorf("request %#v, want %#v", body, tc.want)
			}
		})
	}
}

// TestAnAnswerToAnIdThatIsNoSlugSendsNothing fails if an id that is no slug,
// or a target that names no session or role, reaches the server: the id goes
// in a path, the target in the path of the delivery's own reply route, and
// both come from a frame, which is not the unit's to trust.
func TestAnAnswerToAnIdThatIsNoSlugSendsNothing(t *testing.T) {
	fake, client := newFakeDispatch(t)
	client.SetActorSource(func() string { return "pi-session" })
	for _, id := range []string{"", "..", "../issues/ABC-1/comments", "a/b", "x..y", " 730d61a9"} {
		if err := client.Answer(context.Background(), id, "", 1, "Nobody heard this."); err == nil {
			t.Errorf("an answer to the id %q was sent", id)
		}
	}
	for _, target := range []string{"pi-session", "session:", "session:../x", "role:a/b", "agent:pi-session", "session:pi session", "role:x..y"} {
		if err := client.Answer(context.Background(), "730d61a9-1b8d-401b-b6c0-9c10dc12edde", target, 1, "Nobody heard this."); err == nil {
			t.Errorf("an answer for the target %q was sent", target)
		}
	}
	if len(fake.requests) != 0 {
		t.Fatalf("%d requests reached Dispatch for an id that is no slug or a target that is no route", len(fake.requests))
	}
}

// TestAnAnswerWhoseReplyRouteEndedGoesToTheDeliverysOwnRoute fails if an
// answer the comment's reply route refuses as ended (410, or a 404 NO_ROUTE)
// is not sent again, once, to the delivery's own reply route, POST
// /api/v2/deliveries/{comment id}:{target}/replies, with its words, attempt
// and actor and no target; or if an answer the comment's route refused for
// another reason is sent there too. The unit answers a held message hours
// after its delivery, so the address is built when the answer is sent, and
// the one it built may have ended by then. Neither request carries an
// Idempotency-Key, so the second cannot reuse the first's; Dispatch keeps
// the first answer to an attempt whatever the route (INFRA-9984).
func TestAnAnswerWhoseReplyRouteEndedGoesToTheDeliverysOwnRoute(t *testing.T) {
	const id = "730d61a9-1b8d-401b-b6c0-9c10dc12edde"
	actor := map[string]any{"kind": "session", "id": "pi-session"}
	commentRoute := "/api/v2/comments/" + id + "/replies"
	for _, tc := range []struct {
		name         string
		target       string
		status       int
		code         string
		deliveryPath string // "" : the answer goes to the comment's route alone
	}{
		{"the route ended (410 API_ROUTE_ENDED)", "session:pi-session", http.StatusGone, "API_ROUTE_ENDED", "/api/v2/deliveries/" + id + ":session:pi-session/replies"},
		{"the route is gone (404 NO_ROUTE)", "session:pi-session", http.StatusNotFound, "NO_ROUTE", "/api/v2/deliveries/" + id + ":session:pi-session/replies"},
		{"the v1 address is gone (410 API_V1_ENDED)", "session:pi-session", http.StatusGone, "API_V1_ENDED", "/api/v2/deliveries/" + id + ":session:pi-session/replies"},
		{"a role's mention, after the route ended", "role:notes", http.StatusGone, "API_ROUTE_ENDED", "/api/v2/deliveries/" + id + ":role:notes/replies"},
		{"an address stored with no target, after the route ended", "", http.StatusGone, "API_ROUTE_ENDED", "/api/v2/deliveries/" + id + ":session:pi-session/replies"},
		{"control: the comment is unknown (404 COMMENT_NOT_FOUND)", "session:pi-session", http.StatusNotFound, "COMMENT_NOT_FOUND", ""},
		{"control: a 410 that is not of the route (410 COMMENT_DELETED)", "session:pi-session", http.StatusGone, "COMMENT_DELETED", ""},
		{"control: Dispatch is busy (503)", "session:pi-session", http.StatusServiceUnavailable, "OVERLOADED", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, client := newFakeDispatch(t)
			client.SetActorSource(func() string { return "pi-session" })
			fake.routes[commentRoute] = func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprintf(w, `{"code":%q,"error":"refused"}`, tc.code)
			}
			var body map[string]any
			if tc.deliveryPath != "" {
				fake.routes[tc.deliveryPath] = func(w http.ResponseWriter, r *http.Request) {
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"id":"reply-1"}`))
				}
			}
			err := client.Answer(context.Background(), id, tc.target, 2, "Nobody heard this.")
			var paths []string
			for _, request := range fake.requests {
				paths = append(paths, request.Method+" "+request.URL.EscapedPath())
				if key := request.Header.Get("Idempotency-Key"); key != "" {
					t.Errorf("%s carried the Idempotency-Key %q, want none", request.URL.EscapedPath(), key)
				}
			}
			if tc.deliveryPath == "" {
				var refused *Refusal
				if !errors.As(err, &refused) || refused.Status != tc.status || refused.Code != tc.code {
					t.Errorf("Answer: %v, want the comment route's refusal %d %s", err, tc.status, tc.code)
				}
				if want := []string{"POST " + commentRoute}; !reflect.DeepEqual(paths, want) {
					t.Fatalf("requests %v, want %v", paths, want)
				}
				return
			}
			if err != nil {
				t.Fatalf("Answer: %v", err)
			}
			if want := []string{"POST " + commentRoute, "POST " + tc.deliveryPath}; !reflect.DeepEqual(paths, want) {
				t.Fatalf("requests %v, want %v", paths, want)
			}
			if want := map[string]any{"body": "Nobody heard this.", "attempt": float64(2), "actor": actor}; !reflect.DeepEqual(body, want) {
				t.Errorf("the delivery's route got %#v, want %#v", body, want)
			}
		})
	}
}

// TestAnAnswersWordsMentionNobody fails if an address of an agent or a role
// in the words of the voice's answer reaches Dispatch as a mention: Dispatch
// refuses a reply in a direct conversation that mentions somebody (400
// MENTION_INPUT) and stores nothing, so such an answer would never reach its
// writer. The address goes in a code span, as a comment's does
// (TestABodysPartyAddressIsWrittenInACodeSpan).
func TestAnAnswersWordsMentionNobody(t *testing.T) {
	const id = "730d61a9-1b8d-401b-b6c0-9c10dc12edde"
	fake, client := newFakeDispatch(t)
	client.SetActorSource(func() string { return "pi-session" })
	var body map[string]any
	fake.routes["/api/v2/comments/"+id+"/replies"] = func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"reply-1"}`))
	}
	if err := client.Answer(context.Background(), id, "session:pi-session", 1, "Ask dispatch://agent/notes-session or dispatch://role/notes instead."); err != nil {
		t.Fatal(err)
	}
	if want := "Ask `dispatch://agent/notes-session` or `dispatch://role/notes` instead."; body["body"] != want {
		t.Errorf("the answer says %q, want %q", body["body"], want)
	}
}
