package dgagent

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// The terminal cause is chosen where finish begins, before it claims the
// session's once: a loss that entered after a user's close began is that
// close's own end and reports no error, and one that entered before it keeps
// its cause whichever end claims the once. This file names session.closing,
// so it does not build against a tree without the flag.

// TestTheTerminalCauseIsChosenWhenFinishBegins fails if a lost connection's
// finish, the first to claim its session's once, keeps ErrDisconnected while
// a user's close has already begun, or loses it while none has. Each row
// ends a session of its own, so neither claims the once for the other, and
// the two rows differ only in the flag: each is the other's control. The
// flag is set here rather than by a Close, so this says what finish does
// with it and nothing about where Close publishes it, which is a read of
// Close's first statements.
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
