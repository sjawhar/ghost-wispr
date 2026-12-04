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
	if len(got) != 2 || got[0].State != StateLive || got[1].State != StateUnresponsive || !got[0].LastSeen.Equal(time.UnixMilli(1795066288022)) {
		t.Fatalf("sessions = %+v", got)
	}
}

func TestRoleReadsLiveAndLapsedHolder(t *testing.T) {
	fake, server := newFakeListener(t)
	fake.answer("/v1/roles/wispr", http.StatusOK, `{"holder":"live","holder_state":"live","title":"Wispr","last_seen":1795066288022}`)
	fake.answer("/v1/roles/lapsed", http.StatusNotFound, `{"error":"no live holder","reason":"holder_lapsed","holder":"old","holder_state":"unresponsive","last_seen":1795066000000}`)
	listener, err := NewListener(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	live, err := listener.Role(context.Background(), "wispr")
	if err != nil || !live.Live() || live.Holder != "live" {
		t.Fatalf("live = %+v, %v", live, err)
	}
	lapsed, err := listener.Role(context.Background(), "lapsed")
	if err != nil || lapsed.Holder != "old" || lapsed.HolderState != StateUnresponsive || lapsed.Reason != "holder_lapsed" {
		t.Fatalf("lapsed = %+v, %v", lapsed, err)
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
