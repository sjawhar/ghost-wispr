package voice_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The raw model argument string, including malformed JSON, reaches SQLite and
// the API through the real GPT-Live session and voice loop.
func TestMalformedModelArgumentsSurviveTheLiveRecord(t *testing.T) {
	voice.RunParallel(t)
	const session = "20261202090000"
	const malformed = ` {"issue":"TEST-1","body":"safe malformed fragment with \u0065scapes`
	path := filepath.Join(t.TempDir(), "voice.db")
	store, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateSession(session, time.Now()); err != nil {
		t.Fatal(err)
	}
	set := tools.New(&tools.Config{Store: store, Writer: &liveActWriter{writes: make(chan struct{}, 1)}})
	r := newLiveRig(t, func(r *liveRig) {
		r.session = session
		r.starts[1] = session
		r.rec = store
		r.actTools = set
	})
	c := r.wake("file a comment")
	c.DelegationCreated("d1", "r1")
	c.FunctionCall("d1", "c1", "comment", json.RawMessage(malformed))
	c.waitFor(t, "refused malformed call", gptlivetest.ResponseItemCreate, 1)
	waitUntil(t, "malformed write record", func() bool {
		rows, e := store.VoiceItems(session)
		if e != nil {
			return false
		}
		for _, row := range rows {
			if row.Kind == "write" && row.Name == "comment" {
				return true
			}
		}
		return false
	})
	handler, err := server.Handler(fstest.MapFS{"index.html": {Data: []byte("test")}}, server.NewHub(), store, &server.ControlHooks{}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/api/sessions/"+session+"/voice-record", nil)
	request.RemoteAddr = "127.0.0.1:1234"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var page []struct {
		Writes []struct {
			Arguments string `json:"arguments"`
		} `json:"writes"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &page) != nil {
		t.Fatalf("API = %d %s", response.Code, response.Body.String())
	}
	var argument string
	for _, exchange := range page {
		for _, row := range exchange.Writes {
			argument = row.Arguments
		}
	}
	if argument != malformed {
		t.Fatalf("arguments = %q, want exact %q", argument, malformed)
	}
	wal, err := os.ReadFile(path + "-wal")
	if err != nil || !strings.Contains(string(wal), "safe malformed fragment") {
		t.Fatalf("WAL visibility control failed: %v", err)
	}
}

type recordIdentityAgents struct{}

func (recordIdentityAgents) ID() string { return "pi-1" }
func (recordIdentityAgents) Lookup(context.Context, string) (envoy.SessionInfo, error) {
	return envoy.SessionInfo{}, nil
}
func (recordIdentityAgents) Sessions(context.Context, string, string) ([]envoy.ListedSession, error) {
	return nil, nil
}
func (recordIdentityAgents) Role(context.Context, string) (envoy.RoleHolder, error) {
	return envoy.RoleHolder{}, nil
}
func (recordIdentityAgents) Send(context.Context, *envoy.SendRequest) (envoy.SendResult, error) {
	return envoy.SendResult{EventID: "event-1", RecipientState: envoy.StateLive}, nil
}
func (recordIdentityAgents) Publish(context.Context, *envoy.PublishRequest) (envoy.PublishResult, error) {
	return envoy.PublishResult{}, nil
}

func TestMessageReplyUsesExactRecordedEventIdentity(t *testing.T) {
	voice.RunParallel(t)
	const session = "20261202090000"
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateSession(session, time.Now()); err != nil {
		t.Fatal(err)
	}
	set := tools.New(&tools.Config{Store: store, Agents: recordIdentityAgents{}})
	r := newLiveRig(t, func(r *liveRig) {
		r.session = session
		r.starts[1] = session
		r.rec = store
		r.actTools = set
	})
	r.wake("ask the agent")
	const args = `{"target":"worker1","text":"check 1"}`
	result := set.Run(context.Background(), tools.Call{ID: "send", Name: "ask_agent", Args: json.RawMessage(args), SessionID: session, Exchange: 1})
	if result.Status != tools.StatusOK {
		t.Fatalf("send: %+v", result)
	}
	original, found, err := store.VoiceItemByEvent("event-1")
	if err != nil || !found || original.Target != "worker1" || original.Arguments == nil || *original.Arguments != args {
		t.Fatalf("message identity = %+v, %v, %v", original, found, err)
	}
	if _, found, err := store.VoiceItemByEvent("event-2"); err != nil || found {
		t.Fatalf("false-positive lookup: %v, %v", found, err)
	}
	reply := &envoy.Message{EventID: "reply-1", SourceSession: "worker1", InReplyTo: "event-1", Text: "ready"}
	if err := r.l.Deliver(context.Background(), reply); err != nil {
		t.Fatal(err)
	}
	rows, err := store.VoiceItems(session)
	if err != nil {
		t.Fatal(err)
	}
	found = false
	for _, row := range rows {
		if row.Kind == "reply" && row.EventID == "reply-1" && row.ReplyTo != nil && *row.ReplyTo == original.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("reply not attached to exact event-1 message: %+v", rows)
	}
}
