package tools

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

func TestRejectedAsksDoNotAppearAsPendingReplies(t *testing.T) {
	for _, mode := range []string{"validation", "rate-limit", "unreachable", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			store, err := storage.NewSQLiteStore(t.TempDir() + "/voice.db")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			if err := store.CreateSession("meeting-1", time.Now()); err != nil {
				t.Fatal(err)
			}
			agents := &agentFixture{}
			set := New(&Config{Store: store, Agents: agents, State: fakeState{}})
			if result := set.Run(context.Background(), agentCall("ask_agent", "worker", "delivered control", 100)); result.Status != StatusOK {
				t.Fatalf("delivered control: %+v", result)
			}
			read := func() []replyPending {
				t.Helper()
				result := runReadTool(t, set, "wispr_state", "meeting-1", map[string]string{})
				if result.Status != StatusOK {
					t.Fatalf("state: %+v", result)
				}
				return decodeToolOutput[struct {
					Pending []replyPending `json:"reply_pending"`
				}](t, result).Pending
			}
			if pending := read(); len(pending) != 1 || pending[0].EventID == "" || pending[0].Target != "worker" {
				t.Fatalf("delivered control absent: %+v", pending)
			}
			call := agentCall("ask_agent", "worker", "not delivered", 101)
			ctx := context.Background()
			want := StatusRefused
			switch mode {
			case "validation":
				call.Args = json.RawMessage(`{"target":"","text":"not delivered"}`)
			case "rate-limit":
				for i := range 5 {
					if result := set.Run(ctx, agentCall("tell_agent", "worker", "limit setup", 101)); result.Status != StatusOK {
						t.Fatalf("limit setup %d: %+v", i, result)
					}
				}
			case "unreachable":
				agents.err = &envoy.ListenerError{Status: 503}
				want = StatusUnreachable
			case "cancelled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
				want = StatusCancelled
			}
			if result := set.Run(ctx, call); result.Status != want {
				t.Fatalf("fault setup: %+v, want %s", result, want)
			}
			if pending := read(); len(pending) != 1 {
				t.Fatalf("unsent %s ask became reply_pending: %+v", mode, pending)
			}
		})
	}
}
