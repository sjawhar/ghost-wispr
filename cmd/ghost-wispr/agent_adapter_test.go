package main

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

type adapterSession struct {
	mu   sync.Mutex
	id   string
	sent []envoy.SendRequest
}

func (s *adapterSession) ID() string { return s.id }
func (s *adapterSession) Lookup(context.Context, string) (envoy.SessionInfo, error) {
	return envoy.SessionInfo{State: envoy.StateLive}, nil
}
func (s *adapterSession) Send(_ context.Context, r *envoy.SendRequest) (envoy.SendResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, *r)
	return envoy.SendResult{EventID: "event-" + s.id, RecipientState: envoy.StateLive}, nil
}
func (s *adapterSession) sends() []envoy.SendRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]envoy.SendRequest(nil), s.sent...)
}
func (*adapterSession) Publish(context.Context, *envoy.PublishRequest) (envoy.PublishResult, error) {
	return envoy.PublishResult{}, nil
}
func (*adapterSession) Close(context.Context) error { return nil }

func TestAskAgentSendsOnTheNewSessionAfterATurnOffAndOn(t *testing.T) {
	lifetime := &envoyLifetime{ctx: t.Context(), url: "http://127.0.0.1:1", store: conciergeStore(t), logger: discardLogger}
	first, second := &adapterSession{id: "first"}, &adapterSession{id: "second"}
	opened := make(chan *adapterSession, 2)
	original := openEnvoySession
	t.Cleanup(func() { lifetime.Stop(context.Background()); openEnvoySession = original })
	openEnvoySession = func(context.Context, *envoy.Listener, *envoy.SessionConfig) (envoySession, error) {
		s := first
		if len(opened) != 0 {
			s = second
		}
		opened <- s
		return s, nil
	}
	store := conciergeStore(t)
	if err := store.CreateSession("meeting", time.Now()); err != nil {
		t.Fatal(err)
	}
	set := voiceFunctions(nil, store, nil, nil, &unitAgents{lifetime: lifetime}, nil)
	lifetime.followEnabled(true)
	waitSession := func(want *adapterSession) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if lifetime.current() == want {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("Envoy session did not open")
	}
	waitSession(first)
	call := tools.Call{ID: "one", Name: "ask_agent", Args: json.RawMessage(`{"target":"worker","text":"Is it ready?"}`), SessionID: "meeting", Exchange: 1, At: time.Now()}
	if got := set.Run(context.Background(), call); got.Status != tools.StatusOK {
		t.Fatalf("first send: %+v", got)
	}
	lifetime.followEnabled(false)
	lifetime.followEnabled(true)
	waitSession(second)
	call.ID = "two"
	if got := set.Run(context.Background(), call); got.Status != tools.StatusOK {
		t.Fatalf("second send: %+v", got)
	}
	if len(first.sends()) != 1 || len(second.sends()) != 1 || second.sends()[0].Target != "worker" {
		t.Fatalf("first sends %v, second sends %v; want one request through each session", first.sends(), second.sends())
	}
}

func TestAskAgentIsUnreachableWhileNoSessionIsOpen(t *testing.T) {
	store := conciergeStore(t)
	if err := store.CreateSession("meeting", time.Now()); err != nil {
		t.Fatal(err)
	}
	set := voiceFunctions(nil, store, nil, nil, &unitAgents{lifetime: &envoyLifetime{}}, nil)
	result := set.Run(context.Background(), tools.Call{ID: "one", Name: "ask_agent", Args: json.RawMessage(`{"target":"worker","text":"Is it ready?"}`), SessionID: "meeting", Exchange: 1})
	if result.Status != tools.StatusUnreachable {
		t.Fatalf("status = %q, want unreachable", result.Status)
	}
	rows, err := store.VoiceItems("meeting")
	if err != nil || len(rows) != 1 || rows[0].Status != string(tools.StatusUnreachable) || rows[0].Arguments == nil || *rows[0].Arguments != `{"target":"worker","text":"Is it ready?"}` {
		t.Fatalf("unreachable message record = %+v, %v", rows, err)
	}
}

func TestNoticeRepliesWithoutAskingForAReply(t *testing.T) {
	s := &adapterSession{id: "one"}
	a := &unitAgents{lifetime: &envoyLifetime{run: &envoyRun{session: s}}}
	if err := a.notice(context.Background(), "worker", "event-1", "Nobody heard it"); err != nil {
		t.Fatal(err)
	}
	if len(s.sent) != 1 || s.sent[0].Target != "worker" || s.sent[0].InReplyTo != "event-1" || s.sent[0].Reply != envoy.ReplyNone || s.sent[0].Message != "Nobody heard it" || s.sent[0].IdempotencyKey == "" {
		t.Fatalf("notice = %+v", s.sent)
	}
}
