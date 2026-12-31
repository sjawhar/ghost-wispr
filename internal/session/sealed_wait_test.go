package session

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/stopping"
)

// sealedHookIntervals is a sealed hook that records, on the virtual clock of
// a synctest bubble, the time between each of its calls and the one before
// (the first from start), and reports the lines sealed on its call number
// sealedOn, or never when sealedOn is 0.
type sealedHookIntervals struct {
	mu        sync.Mutex
	previous  time.Time
	intervals []time.Duration
	sealedOn  int
}

func (h *sealedHookIntervals) hook(string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	h.intervals = append(h.intervals, now.Sub(h.previous))
	h.previous = now
	if h.sealedOn != 0 && len(h.intervals) == h.sealedOn {
		return nil
	}
	return errors.New("the last ranges could not be fixed")
}

func (h *sealedHookIntervals) calls() []time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.intervals)
}

// TestTheSealedWaitCallsTheHookAtTheWaitsThePlanNames fails if a
// refinement that waits for the sealed hook calls it again at other waits
// than the plan's: 250 ms, doubling each time, up to 30 s. The waits run on
// the virtual clock of a synctest bubble, so the ten of them, which span
// about a minute and a half, take no real time. It breaks if the first wait
// changes, if the wait does not double, or if the doubling is not held at
// 30 s. The stop is the control the wait must still keep: it ends the wait
// with no further call of the hook, however long the wait has grown.
func TestTheSealedWaitCallsTheHookAtTheWaitsThePlanNames(t *testing.T) {
	want := []time.Duration{
		250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second,
		8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second, 30 * time.Second,
	}
	t.Run("sealed on the tenth call", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			manager := NewManager(newStoreMock(), nil, nil, nil, NewDetector(time.Hour), 0)
			hook := &sealedHookIntervals{previous: time.Now(), sealedOn: len(want)}
			manager.SetSessionSealedHook(hook.hook)
			if !manager.awaitSessionSealed(context.Background(), "sess-sealed-late", "end_session") {
				t.Fatal("the wait ended before the hook reported the lines sealed, with no stop")
			}
			if got := hook.calls(); !slices.Equal(got, want) {
				t.Errorf("the hook was called again after waits of %v; want %v", got, want)
			}
		})
	})
	t.Run("the stop during a 30 s wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			manager := NewManager(newStoreMock(), nil, nil, nil, NewDetector(time.Hour), 0)
			hook := &sealedHookIntervals{previous: time.Now()}
			manager.SetSessionSealedHook(hook.hook)
			ctx, stop := context.WithCancelCause(context.Background())
			waited := make(chan bool, 1)
			go func() { waited <- manager.awaitSessionSealed(ctx, "sess-never-sealed", "end_session") }()
			// Eight calls in, the wait is the 30 s one.
			for len(hook.calls()) < 8 {
				time.Sleep(time.Second)
			}
			synctest.Wait()
			stop(stopping.ErrStopped)
			synctest.Wait()
			select {
			case sealed := <-waited:
				if sealed {
					t.Fatal("the wait reported the lines sealed, which the hook never did")
				}
			default:
				t.Fatal("the stop did not end the wait at once")
			}
			time.Sleep(time.Hour)
			if got := hook.calls(); !slices.Equal(got, want[:8]) {
				t.Errorf("the hook was called after waits of %v by the end of an hour after the stop; want the eight calls before it, %v", got, want[:8])
			}
		})
	})
}
