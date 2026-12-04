package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

type blockingMessageStore struct {
	*storage.SQLiteStore
	entered chan struct{}
	release chan struct{}
}

//nolint:gocritic // The Store interface takes VoiceItem by value.
func (s *blockingMessageStore) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	if item.Kind == "message" {
		close(s.entered)
		<-s.release
	}
	return s.SQLiteStore.AddVoiceItem(item)
}

type raceAgentSession struct{ adapterSession }

func (s *raceAgentSession) Publish(context.Context, *envoy.PublishRequest) (envoy.PublishResult, error) {
	return envoy.PublishResult{EventID: "event-role", Holder: "worker", HolderState: envoy.StateLive}, nil
}

func TestAReplyBeforeItsMessageRowCommitsIsNakkedThenHeld(t *testing.T) {
	for _, role := range []bool{false, true} {
		name := "session"
		if role {
			name = "role"
		}
		t.Run(name, func(t *testing.T) {
			db := conciergeStore(t)
			if err := db.CreateSession("meeting", time.Now()); err != nil {
				t.Fatal(err)
			}
			store := &blockingMessageStore{SQLiteStore: db, entered: make(chan struct{}), release: make(chan struct{})}
			release := sync.OnceFunc(func() { close(store.release) })
			defer release()
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"role":"worker","holder":"worker","holder_state":"live"}`))
			}))
			defer hub.Close()
			listener, err := envoy.NewListener(hub.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			session := &raceAgentSession{adapterSession{id: "pi"}}
			agents := &unitAgents{lifetime: &envoyLifetime{run: &envoyRun{session: session}}, listener: listener}
			set := voiceFunctions(nil, store, nil, nil, agents, nil)
			loop := voice.NewLoop(&voice.LoopConfig{
				Tools: set, Recorder: store, Session: func() string { return "meeting" },
				Notice: func(context.Context, string, string, string) error { return nil },
			})
			defer loop.Close()
			target, event := "worker", "event-pi"
			if role {
				target, event = "role:worker", "event-role"
			}
			args, _ := json.Marshal(map[string]string{"target": target, "text": "Is it ready?"})
			done := make(chan tools.Result, 1)
			go func() {
				done <- set.Run(context.Background(), tools.Call{ID: "call", Name: "ask_agent", Args: args, SessionID: "meeting", Exchange: 1, At: time.Now()})
			}()
			select {
			case <-store.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("message did not reach store")
			}
			m := &envoy.Message{EventID: "reply", InReplyTo: event, SourceSession: "worker", Text: "Ready", IssuedAt: time.Now()}
			if err := loop.Deliver(context.Background(), m); err == nil {
				t.Fatal("reply acknowledged before its message committed")
			}
			release()
			if result := <-done; result.Status != tools.StatusOK {
				t.Fatalf("send status %s: %s", result.Status, result.Output)
			}
			if err := loop.Deliver(context.Background(), m); err != nil {
				t.Fatal(err)
			}
			rows, err := db.VoiceItems("meeting")
			if err != nil {
				t.Fatal(err)
			}
			var found bool
			for _, row := range rows {
				if row.Kind == "reply" && row.EventID == "reply" && row.Held && row.ReplyTo != nil {
					found = true
				}
			}
			if !found {
				t.Fatalf("reply not held and linked: %+v", rows)
			}
		})
	}
}
