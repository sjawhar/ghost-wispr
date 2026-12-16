package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// An already-audible sentence lets the runner complete without waiting ten seconds.
type pastReadback struct{ sentences chan string }

func (s pastReadback) Say(_ context.Context, text string) (monoclock.Stamp, error) {
	s.sentences <- text
	at := monoclock.Now()
	at.Wall = at.Wall.Add(-11 * time.Second)
	if at.Mono != 0 {
		at.Mono -= int64(11 * time.Second)
	}
	return at, nil
}

func TestAMessageIsUndoneOnAUnitWithNoToken(t *testing.T) {
	runParallel(t)
	store := conciergeStore(t)
	if err := store.CreateSession("meeting", time.Now()); err != nil {
		t.Fatal(err)
	}
	session := &adapterSession{id: "pi-1"}
	agents := &unitAgents{lifetime: &envoyLifetime{run: &envoyRun{session: session}}}
	speaker := pastReadback{sentences: make(chan string, 2)}
	set := voiceFunctions(nil, store, nil, nil, agents, speaker)
	set.SetActHooks(tools.ActHooks{Context: context.Background()})
	message := set.Run(context.Background(), tools.Call{ID: "send", Name: "tell_agent", Args: json.RawMessage(`{"target":"worker1","text":"The meeting starts now"}`), SessionID: "meeting", Exchange: 1})
	if message.Status != tools.StatusOK {
		t.Fatalf("send: %+v", message)
	}
	row, matched, err := store.VoiceItemByEvent("event-pi-1")
	if err != nil || !matched || row.Target != "worker1" || row.EventID != "event-pi-1" {
		t.Fatalf("reply lookup lost exact identity: %+v, %v, %v", row, matched, err)
	}
	if _, found, err := store.VoiceItemByEvent("event-pi-2"); err != nil || found {
		t.Fatalf("reply lookup false-positive control: %v, %v", found, err)
	}
	var sent struct {
		Act string `json:"act"`
	}
	if err := json.Unmarshal([]byte(message.Output), &sent); err != nil || sent.Act == "" {
		t.Fatalf("send result %q: %v", message.Output, err)
	}
	args, err := json.Marshal(map[string]string{"act": sent.Act})
	if err != nil {
		t.Fatal(err)
	}
	undo := set.Run(context.Background(), tools.Call{ID: "undo", Name: "undo", Args: args, SessionID: "meeting", Exchange: 1})
	if undo.Status != tools.StatusHeld {
		t.Fatalf("undo: %+v", undo)
	}
	for range 2 {
		select {
		case <-speaker.sentences:
		case <-time.After(3 * time.Second):
			t.Fatal("undo did not finish its read-back and outcome")
		}
	}
	sends := session.sends()
	if len(sends) != 2 || sends[1].Target != "worker1" || sends[1].Message != "Withdrawn: ignore my message event-pi-1" || sends[1].Reply != envoy.ReplyNone {
		t.Fatalf("sent messages = %+v", sends)
	}
	rows, err := store.VoiceItems("meeting")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range rows {
		if row.Name == "undo" && row.Status == string(tools.StatusOK) {
			found = true
		}
	}
	if !found {
		t.Fatalf("undo did not complete in record: %+v", rows)
	}
}

func TestVoiceDispatchWritesFollowCurrentEnvoySession(t *testing.T) {
	runParallel(t)
	actors := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/issues/ABC-1/comments" {
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		var body struct {
			Actor struct{ Kind, ID string }
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Actor.Kind != "session" {
			http.Error(w, "invalid actor", http.StatusBadRequest)
			return
		}
		actors <- body.Actor.ID
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"comment-1"}`))
	}))
	defer server.Close()
	client, err := dispatch.NewClient(server.URL, "token", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	lifetime := &envoyLifetime{}
	voiceFunctions(client, conciergeStore(t), nil, nil, &unitAgents{lifetime: lifetime}, nil)
	if _, err := client.Comment(context.Background(), "ABC-1", "before session"); !errors.Is(err, dispatch.ErrNoActor) {
		t.Fatalf("write without a session: %v", err)
	}
	for _, id := range []string{"first", "second"} {
		lifetime.mu.Lock()
		lifetime.run = &envoyRun{session: &adapterSession{id: id}}
		lifetime.mu.Unlock()
		if _, err := client.Comment(context.Background(), "ABC-1", "hello"); err != nil {
			t.Fatal(err)
		}
		if got := <-actors; got != id {
			t.Fatalf("actor = %q, want %q", got, id)
		}
	}
}

func TestVoiceWriteKeepsSuppliedProjectWhenTargetIsCanonicalized(t *testing.T) {
	runParallel(t)
	store := conciergeStore(t)
	if err := store.CreateSession("meeting", time.Now()); err != nil {
		t.Fatal(err)
	}
	client, err := dispatch.NewClient("http://localhost", "dispatch-token", http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	set := voiceFunctions(client, store, nil, nil, &unitAgents{lifetime: &envoyLifetime{}}, nil,
		voiceFunctionOptions{projectKeys: func() []string { return []string{"SMOKE"} }})
	result := set.Run(context.Background(), tools.Call{ID: "file", Name: "file_issue",
		Args:      json.RawMessage(`{"project":"Smoke","title":"check","body":"details"}`),
		SessionID: "meeting", Exchange: 1})
	if result.Status != tools.StatusHeld {
		t.Fatalf("file issue: %+v", result)
	}
	rows, err := store.VoiceItems("meeting")
	if err != nil || len(rows) != 1 {
		t.Fatalf("stored rows: %+v, %v", rows, err)
	}
	var args map[string]any
	if rows[0].Arguments == nil {
		t.Fatal("the supplied arguments were not recorded")
	}
	if err := json.Unmarshal([]byte(*rows[0].Arguments), &args); err != nil {
		t.Fatal(err)
	}
	if rows[0].Target != "SMOKE" || args["project"] != "Smoke" {
		t.Fatalf("normalized target %q, supplied arguments %#v", rows[0].Target, args)
	}
}
