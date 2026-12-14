package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestTheRoomCanAskForFiftyActsInOneExchange: no number of acts is refused
// (dispatch://INFRA-7459/ask/7fa61516-6e3d-40a8-b965-ea76b88b9583). In one
// exchange, within one minute, the room asks for 50 comments and 50 agent
// messages, then undoes the 25th comment. The function set is wired as
// voiceFunctions wires it on the Pi: the Dispatch client reads and writes,
// Envoy is configured, and the record is the SQLite store.
func TestTheRoomCanAskForFiftyActsInOneExchange(t *testing.T) {
	var mu sync.Mutex
	var deleted []string
	comments := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/issues/SMOKE-134/comments":
			comments++
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"id":"comment-%d"}`, comments)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/comments/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v1/comments/")
			deleted = append(deleted, id)
			_, _ = fmt.Fprintf(w, `{"id":%q,"deleted_at":"2026-12-14T03:14:50Z"}`, id)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer server.Close()
	client, err := dispatch.NewClient(server.URL, "test-token", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	client.SetActorSource(func() string { return "pi-session" })
	store, err := storage.NewSQLiteStore(t.TempDir() + "/voice.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const session = "20261214031148"
	if err := store.CreateSession(session, time.Date(2026, 12, 14, 3, 11, 48, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 14, 3, 13, 0, 0, time.UTC)
	agents := &agentFixture{sendState: envoy.StateLive}
	set := New(&Config{Records: client, Writer: client, Agents: agents, Store: store, Clock: func() time.Time { return now }})
	ctx := context.Background()
	call := func(id, name, args string) Call {
		return Call{ID: id, Name: name, Args: json.RawMessage(args), SessionID: session, Exchange: 1, At: now}
	}
	perform := func(c Call) {
		t.Helper()
		if result := set.Run(ctx, c); result.Status != StatusHeld {
			t.Fatalf("%s: %+v, want held", c.ID, result)
		}
		a, ok := set.dequeueAct()
		if !ok {
			t.Fatalf("%s was not queued", c.ID)
		}
		created, err := set.executeAct(ctx, &a)
		if err != nil {
			t.Fatalf("%s: %v", c.ID, err)
		}
		set.setActRow(&a, string(StatusOK), created.Link, "")
	}
	for i := 1; i <= 50; i++ {
		now = now.Add(time.Second)
		perform(call(fmt.Sprintf("comment-%d", i), "comment", fmt.Sprintf(`{"issue":"SMOKE-134","body":"comment %d"}`, i)))
	}
	for i := 1; i <= 50; i++ {
		message := call(fmt.Sprintf("message-%d", i), "tell_agent", fmt.Sprintf(`{"target":"worker","text":"message %d"}`, i))
		if result := set.Run(ctx, message); result.Status != StatusOK {
			t.Fatalf("message %d: %+v, want sent", i, result)
		}
	}
	perform(call("undo", "undo", `{"act":"a25"}`))
	mu.Lock()
	defer mu.Unlock()
	if comments != 50 || len(agents.sends) != 50 || len(deleted) != 1 || deleted[0] != "comment-25" {
		t.Fatalf("wrote %d comments, sent %d messages and deleted %v; want 50, 50 and comment-25", comments, len(agents.sends), deleted)
	}
}
