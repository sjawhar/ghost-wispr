package dgagent

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The terminal cause is chosen where finish begins, before it claims the
// session's once: a loss that entered after a user's close began is that
// close's own end and reports no error, and one that entered before it
// carries its own cause, which ends the session if that call also claims
// the once.

// TestTheTerminalCauseIsChosenWhenFinishBegins fails if a lost connection's
// finish, the first to claim its session's once, keeps ErrDisconnected while
// a user's close has already begun, or loses it while none has. Each row
// ends a session of its own, so neither claims the once for the other, and
// the two rows differ only in the flag: each is the other's control. The
// flag is set here rather than by a Close, so this says what finish does
// with it and nothing about where Close publishes it;
// TestAnEnteringLossAfterCloseBeganReportsNoError drives that.
func TestTheTerminalCauseIsChosenWhenFinishBegins(t *testing.T) {
	for _, tc := range []struct {
		name    string
		closing bool
		want    error // nil for no error at all
	}{
		{"a close has begun", true, nil},
		{"no close has begun", false, ErrDisconnected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := open(t)
			s := o.conv.(*session)
			if tc.closing {
				s.closing.Store(true)
			}
			s.finish(fmt.Errorf("%w: %w", ErrDisconnected, errors.New("the connection ended")))
			events := drain(t, o.conv)
			if len(events) == 0 || events[len(events)-1].Kind != voice.Closed {
				t.Fatalf("the session's events are %+v, want Closed last", events)
			}
			closed := events[len(events)-1]
			errAt := slices.IndexFunc(events, func(e voice.TalkEvent) bool { return e.Kind == voice.Err })
			if tc.want == nil {
				if closed.Err != nil || errAt >= 0 {
					t.Fatalf("the session ended with %v, and event %d of %+v is an Err; want no error and no Err event",
						closed.Err, errAt, events)
				}
				return
			}
			if !errors.Is(closed.Err, tc.want) || errAt < 0 || !errors.Is(events[errAt].Err, tc.want) {
				t.Fatalf("the session ended with %v, its first Err event %d of %+v; want %v in both",
					closed.Err, errAt, events, tc.want)
			}
		})
	}
}

// TestAnEnteringLossAfterCloseBeganReportsNoError drives the one window the
// closing flag exists for, with no production hook: a loss that enters
// finish after Close published the flag and before Close's cancel, which is
// the window lost cannot judge for itself (it reads the session's context,
// session.go's lost). The test holds s.mu, so Close stops at endLocal's
// first statement with the flag stored and its deferred finish not yet
// started, and the loss claims the session's once with the flag set. The
// session must end with no error. A tree whose Close never publishes the
// flag fails here by name, at the wait for it.
func TestAnEnteringLossAfterCloseBeganReportsNoError(t *testing.T) {
	var logs lockedBuf
	o := openWith(t, Config{Logger: slog.New(slog.NewTextHandler(&logs, nil))},
		voice.Start{SessionID: "close-cause", Functions: []tools.Function{{Name: "dispatch_read"}}})
	s := o.conv.(*session)
	o.conn.ConversationText("assistant", "The reply the loss and the close meet.")
	o.conn.Samples(samplePattern(0x2201, OutputRate/10))
	o.conn.FunctionCallRequest(dgagenttest.Call{ID: "fc_cause", Name: "dispatch_read", Arguments: `{}`, ClientSide: true})
	eventually(t, "the reply and the call to reach the session", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.speeches) > 0 && len(s.calls) > 0
	})
	if n := s.Pending(); n != 1 {
		t.Fatalf("fixture: Pending() = %d, want the one client-side call", n)
	}

	s.mu.Lock()
	// Every exit from here releases s.mu, a failed wait included: a test
	// goroutine that ends holding it wedges the session's close in cleanup.
	unlock := sync.OnceFunc(s.mu.Unlock)
	defer unlock()
	closed := make(chan struct{})
	go func() { _ = s.Close(); close(closed) }()
	eventually(t, "Close to publish closing at its entry", func() bool { return s.closing.Load() })
	if s.ctx.Err() != nil {
		t.Fatal("fixture: the session's context had already ended, so the loss would choose nil itself and this drives nothing")
	}
	lost := make(chan struct{})
	go func() { s.lost(errors.New("the connection ended")); close(lost) }()
	// lost logs this line immediately before it calls finish, and Close
	// cannot reach its own deferred finish while this goroutine holds s.mu,
	// so the loss is the call that claims the once.
	eventually(t, "the loss to reach its finish", func() bool {
		return strings.Contains(logs.String(), "Voice Agent connection ended")
	})
	unlock()

	for _, w := range []struct {
		name string
		done <-chan struct{}
	}{{"Close", closed}, {"the loss's teardown", lost}} {
		select {
		case <-w.done:
		case <-time.After(testWait):
			t.Fatalf("%s did not return", w.name)
		}
	}
	events := drain(t, o.conv)
	for i := range events {
		if events[i].Kind == voice.Err {
			t.Fatalf("the session reported %+v; a loss entering finish after Close published closing is that close's own end", events[i])
		}
	}
	if len(events) == 0 || events[len(events)-1].Kind != voice.Closed {
		t.Fatalf("the session's events are %+v, want Closed last", events)
	}
	if err := events[len(events)-1].Err; err != nil {
		t.Fatalf("the session ended with %v, want no error", err)
	}
}
