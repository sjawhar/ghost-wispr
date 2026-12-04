package envoy

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestSessionsListsLiveAndUnresponsiveSessions(t *testing.T) {
	fake, server := newFakeListener(t)
	var query string
	fake.mu.Lock()
	fake.answers["/v1/sessions"] = func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"session_id":"live","state":"live","title":"Wispr","dir":"/x","roles":["wispr"],"last_seen":1795066288022},{"session_id":"slow","state":"unresponsive","title":"Wispr","dir":"/x","roles":[],"last_seen":1795066000000}]`))
	}
	fake.mu.Unlock()
	listener, err := NewListener(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	got, err := listener.Sessions(context.Background(), "Wispr", "/x")
	if err != nil {
		t.Fatal(err)
	}
	if query != "dir=%2Fx&include=unresponsive&title=Wispr" {
		t.Fatalf("query = %q", query)
	}
	if len(got) != 2 || got[0].SessionID != "live" || got[0].State != StateLive ||
		got[0].Title != "Wispr" || got[0].Dir != "/x" || len(got[0].Roles) != 1 || got[0].Roles[0] != "wispr" ||
		got[1].SessionID != "slow" || got[1].State != StateUnresponsive || !got[0].LastSeen.Equal(time.UnixMilli(1795066288022)) ||
		!got[1].LastSeen.Equal(time.UnixMilli(1795066000000)) {
		t.Fatalf("sessions = %+v", got)
	}
}

func TestRoleReadsLiveAndLapsedHolder(t *testing.T) {
	fake, server := newFakeListener(t)
	fake.answer("/v1/roles/wispr", http.StatusOK, `{"holder":"live","holder_state":"live","title":"Wispr","last_seen":1795066288022}`)
	fake.answer("/v1/roles/lapsed", http.StatusNotFound, `{"error":"no live holder","reason":"holder_lapsed","holder":"old","holder_state":"unresponsive","last_seen":1795066000000}`)
	fake.answer("/v1/roles/nobody", http.StatusNotFound, `{"error":"not held","reason":"unclaimed"}`)
	listener, err := NewListener(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	live, err := listener.Role(context.Background(), "wispr")
	if err != nil || !live.Live() || live.Holder != "live" || live.Title != "Wispr" || !live.LastSeen.Equal(time.UnixMilli(1795066288022)) {
		t.Fatalf("live = %+v, %v", live, err)
	}
	lapsed, err := listener.Role(context.Background(), "lapsed")
	if err != nil || lapsed.Holder != "old" || lapsed.HolderState != StateUnresponsive || lapsed.Reason != "holder_lapsed" || !lapsed.LastSeen.Equal(time.UnixMilli(1795066000000)) {
		t.Fatalf("lapsed = %+v, %v", lapsed, err)
	}
	none, err := listener.Role(context.Background(), "nobody")
	if err != nil || none.Holder != "" || none.HolderState != "" || none.Reason != "unclaimed" {
		t.Errorf("unclaimed = %+v, %v", none, err)
	}
	if _, err := listener.Role(context.Background(), "a/b"); err == nil {
		t.Error("role containing a slash was accepted")
	}
}

func TestPublishToRoleKeepsNothing(t *testing.T) {
	fake, server := newFakeListener(t)
	fake.answer("/v1/messages/publish", http.StatusOK, `{"event_id":"evt","holder":"live","holder_state":"live"}`)
	session := testSession(t, server, nil, nil)
	result, err := session.Publish(context.Background(), &PublishRequest{Role: "wispr", Message: "question", Reply: ReplyOptional, IdempotencyKey: "key", Supersedes: "old"})
	if err != nil || result.EventID != "evt" || result.Holder != "live" {
		t.Fatalf("publish = %+v, %v", result, err)
	}
	body := fake.lastBody(t, "/v1/messages/publish")
	if body["keep"] != false || body["expects_reply"] != "optional" || body["supersedes"] != "old" {
		t.Fatalf("body = %#v", body)
	}
	fake.answer("/v1/messages/publish", http.StatusNotFound, `{"error":"unclaimed","reason":"unclaimed"}`)
	_, err = session.Publish(context.Background(), &PublishRequest{Role: "wispr", Message: "x", IdempotencyKey: "next"})
	var listenerErr *ListenerError
	if !errors.As(err, &listenerErr) || listenerErr.Status != http.StatusNotFound || listenerErr.Reason != "unclaimed" {
		t.Fatalf("unclaimed = %v", err)
	}
}

// TestPublishToARoleKeepsNothing checks the complete role publish envelope.
func TestPublishToARoleKeepsNothing(t *testing.T) {
	fake, server := newFakeListener(t)
	fake.answer("/v1/messages/publish", http.StatusOK, `{"event_id":"evt-21","topic":"notifications.role.wispr-research","holder":"desk-1","holder_state":"live"}`)
	session := testSession(t, server, nil, nil)
	result, err := session.Publish(context.Background(), &PublishRequest{Role: "wispr-research", Message: "What changed?", IdempotencyKey: "key-3", Reply: ReplyOptional, Supersedes: "evt-20"})
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if result.EventID != "evt-21" || result.Holder != "desk-1" || result.HolderState != StateLive {
		t.Errorf("result = %+v", result)
	}
	body := fake.lastBody(t, "/v1/messages/publish")
	for field, want := range map[string]any{
		"source": "agent", "source_session": "pi-session-1", "topic": "notifications.role.wispr-research", "message": "What changed?",
		"idempotency_key": "key-3", "expects_reply": "optional", "keep": false, "supersedes": "evt-20",
	} {
		if body[field] != want {
			t.Errorf("publish %s = %#v, want %#v", field, body[field], want)
		}
	}
	fake.answer("/v1/messages/publish", http.StatusNotFound, `{"error":"role wispr-research has no live holder","reason":"unclaimed"}`)
	_, err = session.Publish(context.Background(), &PublishRequest{Role: "wispr-research", Message: "x", IdempotencyKey: "k"})
	var apiErr *ListenerError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound || apiErr.Reason != "unclaimed" {
		t.Fatalf("Publish to a role with no holder = %v, want the 404", err)
	}
	if _, err := session.Publish(context.Background(), &PublishRequest{Role: "a.b", Message: "x", IdempotencyKey: "k"}); err == nil {
		t.Error("Publish sent a role name no claim can carry")
	}
}

// TestAPublishHandedToAStoppedAgentNamesItAsTheHolder fails if a role
// publish that the listener hands to a stopped Legion agent, since no live
// session holds the role, does not name that agent as the session the
// message reached. Its answer names it in `recipient`, not `holder`
// (listenerwire.PublishResponse), and the agent's reply comes from it. The
// control: a delivered publish names its holder.
func TestAPublishHandedToAStoppedAgentNamesItAsTheHolder(t *testing.T) {
	fake, server := newFakeListener(t)
	fake.answer("/v1/messages/publish", http.StatusAccepted, `{"event_id":"evt-31","topic":"notifications.role.abc-architect","recipient":"agent-12"}`)
	session := testSession(t, server, nil, nil)
	result, err := session.Publish(context.Background(), &PublishRequest{Role: "abc-architect", Message: "x", IdempotencyKey: "k"})
	if err != nil || result.EventID != "evt-31" || result.Holder != "agent-12" {
		t.Fatalf("a handed-off publish = %+v, %v; want agent-12 as the session it reached", result, err)
	}
	fake.answer("/v1/messages/publish", http.StatusOK, `{"event_id":"evt-32","holder":"desk-1","holder_state":"live"}`)
	if result, err := session.Publish(context.Background(), &PublishRequest{Role: "abc-architect", Message: "y", IdempotencyKey: "k2"}); err != nil || result.Holder != "desk-1" {
		t.Fatalf("control: a delivered publish = %+v, %v; want desk-1", result, err)
	}
}

// TestSendTakesAnOptionalReply fails if a send that takes a reply when one
// comes does not say expects_reply "optional".
func TestSendTakesAnOptionalReply(t *testing.T) {
	fake, server := newFakeListener(t)
	fake.answer("/v1/messages/send", http.StatusOK, `{"event_id":"evt-9","recipient_state":"live","state":"connected"}`)
	session := testSession(t, server, nil, nil)
	if _, err := session.Send(context.Background(), &SendRequest{Target: "agent-7", Message: "FYI.", IdempotencyKey: "key-4", Reply: ReplyOptional}); err != nil {
		t.Fatal(err)
	}
	if body := fake.lastBody(t, "/v1/messages/send"); body["expects_reply"] != "optional" || body["urgency"] != "med" {
		t.Errorf("a notice that takes a reply = %v, want expects_reply optional and urgency med", body)
	}
}
