package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// TestADryPublishKeepsItsRecordingAndTheHoldersTitle fails if a dry publish
// to a role, or the role read it makes, is not kept under the recorder
// session it began in, which the report and the code check read a request's
// sends and lookups by; or if the send does not keep the holder's title from
// that read, which answered, as the evidence a title target is judged on.
func TestADryPublishKeepsItsRecordingAndTheHoldersTitle(t *testing.T) {
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/roles/wispr-research" {
			t.Errorf("the dry publish asked Envoy %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"role":"wispr-research","holder":"desk-1","holder_state":"live","title":"Research desk"}`))
	}))
	t.Cleanup(listener.Close)
	log := &replayLog{recording: func() string { return "S1" }}
	agents, err := newDryAgents(listener.URL, log)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agents.Publish(context.Background(), &envoy.PublishRequest{Role: "wispr-research", Message: "A notice.", Reply: envoy.ReplyOptional, IdempotencyKey: "k"}); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if len(log.sends) != 1 {
		t.Fatalf("sends %+v, want the one dry publish", log.sends)
	}
	if s := log.sends[0]; s.Recording != "S1" || s.Role != "wispr-research" || s.Target != "desk-1" || s.Title != "Research desk" || !s.TitleRead {
		t.Errorf("the send = %+v; want role wispr-research to desk-1, Research desk read, under S1", s)
	}
	if len(log.lookups) != 1 || log.lookups[0].Recording != "S1" {
		t.Errorf("the role read = %+v; want one, under S1", log.lookups)
	}
}
