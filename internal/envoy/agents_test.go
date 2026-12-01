package envoy

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

// The Concierge reaches any agent session Envoy lists, and any Envoy role
// (R7 of dispatch://INFRA-4592): it reads the session list and a role's
// holder, and publishes to a role with keep false.

// TestSessionsListsLiveAndUnresponsiveSessions fails if Sessions does not
// ask the listener for the unresponsive sessions too, with the title and
// directory filters it was given, or reads a row's state, title, directory,
// roles or last registration wrongly.
func TestSessionsListsLiveAndUnresponsiveSessions(t *testing.T) {
	fake, server := newFakeListener(t)
	var query string
	fake.mu.Lock()
	fake.answers["/v1/sessions"] = func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"session_id":"agent-7","state":"live","title":"Legion architect · ABC-12","dir":"/work/abc-12","roles":["legion-abc-architect"],"last_seen":1795066288022},
			{"session_id":"agent-8","state":"unresponsive","title":"Worker · ABC-13","dir":"/work/abc-13","roles":[],"last_seen":1795066000000}
		]`))
	}
	fake.mu.Unlock()
	listener, err := NewListener(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := listener.Sessions(context.Background(), "ABC", "/work")
	if err != nil {
		t.Fatalf("Sessions: %v", err)
	}
	if query != "dir=%2Fwork&include=unresponsive&title=ABC" {
		t.Errorf("the query = %q, want the filters and the unresponsive sessions", query)
	}
	if len(sessions) != 2 {
		t.Fatalf("sessions = %+v, want two", sessions)
	}
	first := sessions[0]
	if first.SessionID != "agent-7" || first.State != StateLive || first.Title != "Legion architect · ABC-12" || first.Dir != "/work/abc-12" ||
		len(first.Roles) != 1 || first.Roles[0] != "legion-abc-architect" || !first.LastSeen.Equal(time.UnixMilli(1795066288022)) {
		t.Errorf("the first session = %+v", first)
	}
	if sessions[1].State != StateUnresponsive {
		t.Errorf("the second session's state = %q, want unresponsive", sessions[1].State)
	}
}

// TestRoleReadsTheHolderOrItsAbsence fails if Role does not read a live
// holder from the 200, or a lapsed or missing holder from the 404 with its
// state and when it was last seen, as no error; or if a role name with a
// slash reaches the listener.
func TestRoleReadsTheHolderOrItsAbsence(t *testing.T) {
	fake, server := newFakeListener(t)
	fake.answer("/v1/roles/wispr-research", http.StatusOK, `{"role":"wispr-research","holder":"desk-1","holder_state":"live","title":"Research desk","last_seen":1795066288022}`)
	fake.answer("/v1/roles/legion-abc-controller", http.StatusNotFound, `{"error":"role legion-abc-controller has no live holder","reason":"holder_lapsed","holder":"ctl-1","holder_state":"unresponsive","last_seen":1795066000000,"claim_released":false}`)
	fake.answer("/v1/roles/nobody", http.StatusNotFound, `{"error":"role nobody is not held","reason":"unclaimed"}`)
	listener, err := NewListener(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	live, err := listener.Role(context.Background(), "wispr-research")
	if err != nil || live.Holder != "desk-1" || live.HolderState != StateLive || live.Title != "Research desk" || !live.LastSeen.Equal(time.UnixMilli(1795066288022)) {
		t.Errorf("Role(wispr-research) = %+v, %v", live, err)
	}
	lapsed, err := listener.Role(context.Background(), "legion-abc-controller")
	if err != nil || lapsed.Holder != "ctl-1" || lapsed.HolderState != StateUnresponsive || lapsed.Reason != "holder_lapsed" || !lapsed.LastSeen.Equal(time.UnixMilli(1795066000000)) {
		t.Errorf("Role of a lapsed holder = %+v, %v", lapsed, err)
	}
	none, err := listener.Role(context.Background(), "nobody")
	if err != nil || none.Holder != "" || none.HolderState != "" || none.Reason != "unclaimed" {
		t.Errorf("Role of an unclaimed role = %+v, %v", none, err)
	}
	if _, err := listener.Role(context.Background(), "a/b"); err == nil {
		t.Error("Role sent a role name with a slash in it")
	}
}

// TestPublishToARoleKeepsNothing fails if Publish does not send one message
// from this session to the role's topic with keep false, the reply it asks
// for, its idempotency key and what it supersedes; or if it reads the event
// id and the holder wrongly; or if a 404 for a role with no live holder is
// no ListenerError.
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
