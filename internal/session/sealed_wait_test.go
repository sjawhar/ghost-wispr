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
	runParallel(t)
	want := []time.Duration{
		250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second,
		8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second, 30 * time.Second,
	}
	t.Run("sealed on the tenth call", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			store := newStoreMock()
			manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
			hook := &sealedHookIntervals{previous: time.Now(), sealedOn: len(want)}
			manager.SetSessionSealedHook(hook.hook)
			if got := manager.awaitSessionSealed(context.Background(), "sess-sealed-late", "end_session", startedForTest(t, store, "sess-sealed-late")); got != linesSealed {
				t.Fatalf("the wait ended with %d before the hook reported the lines sealed, with no stop; want linesSealed (%d)", got, linesSealed)
			}
			if got := hook.calls(); !slices.Equal(got, want) {
				t.Errorf("the hook was called again after waits of %v; want %v", got, want)
			}
		})
	})
	t.Run("the stop during a 30 s wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			store := newStoreMock()
			manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
			hook := &sealedHookIntervals{previous: time.Now()}
			manager.SetSessionSealedHook(hook.hook)
			ctx, stop := context.WithCancelCause(context.Background())
			waited := make(chan sealWait, 1)
			claim := startedForTest(t, store, "sess-never-sealed")
			go func() {
				waited <- manager.awaitSessionSealed(ctx, "sess-never-sealed", "end_session", claim)
			}()
			// Eight calls in, the wait is the 30 s one.
			for len(hook.calls()) < 8 {
				time.Sleep(time.Second)
			}
			synctest.Wait()
			stop(stopping.ErrStopped)
			synctest.Wait()
			select {
			case got := <-waited:
				if got != sealWaitEnded {
					t.Fatalf("the wait the stop ended reported %d; want sealWaitEnded (%d): the hook never reported the lines sealed, and no newer attempt began", got, sealWaitEnded)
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

// TestAnOvertakenAttemptCallsTheSealedHookNoMore fails if an attempt at a
// session's refinement that waits for the sealed hook goes on calling it
// once a newer attempt has started on the session's row (storage's
// StartRefinement took the number the older one's claim names; the wait reads
// the row before each call, D-4). The newer one waits for the hook itself,
// so the hook, which does real work, would be called by both. The waits run
// on the virtual clock of a synctest bubble: the older attempt waits from
// the start, the newer one from 5 s in, and the hook never reports the lines
// sealed. From then on every call is on the newer attempt's schedule, and
// the older attempt's wait has ended. The newer attempt's calls, and the
// stop that ends its wait, are the control that the hook still runs.
func TestAnOvertakenAttemptCallsTheSealedHookNoMore(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		const id = "sess-overtaken"
		store := newStoreMock()
		manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
		start := time.Now()
		var mu sync.Mutex
		var calls []time.Duration
		manager.SetSessionSealedHook(func(string) error {
			mu.Lock()
			defer mu.Unlock()
			calls = append(calls, time.Since(start))
			return errors.New("the last ranges could not be fixed")
		})
		// callsAfter are the hook's calls after from, each as its time
		// after from.
		callsAfter := func(from time.Duration) []time.Duration {
			mu.Lock()
			defer mu.Unlock()
			var after []time.Duration
			for _, at := range calls {
				if at > from {
					after = append(after, at-from)
				}
			}
			return after
		}
		ctx, stop := context.WithCancelCause(context.Background())
		defer stop(stopping.ErrStopped)

		older := startedForTest(t, store, id)
		olderWaited := make(chan sealWait, 1)
		go func() { olderWaited <- manager.awaitSessionSealed(ctx, id, "refine_session", older) }()
		const overtaken = 5 * time.Second
		time.Sleep(overtaken)
		synctest.Wait()
		if got := callsAfter(0); len(got) != 4 {
			t.Fatalf("control: before the newer attempt began the hook was called at %v; want the older attempt's 4 calls", got)
		}

		newer := startedForTest(t, store, id)
		newerWaited := make(chan sealWait, 1)
		go func() { newerWaited <- manager.awaitSessionSealed(ctx, id, "refine_session", newer) }()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		// The newer attempt's own calls after 250 ms, 500 ms, 1 s, 2 s and
		// 4 s of waiting. The older attempt's next call was due 2.75 s in.
		want := []time.Duration{250 * time.Millisecond, 750 * time.Millisecond, 1750 * time.Millisecond, 3750 * time.Millisecond, 7750 * time.Millisecond}
		if got := callsAfter(overtaken); !slices.Equal(got, want) {
			t.Errorf("after the newer attempt began, the hook was called at %v after it; want only the newer attempt's calls, %v", got, want)
		}
		select {
		case got := <-olderWaited:
			if got != sealWaitGaveWay {
				t.Errorf("the overtaken attempt's wait reported %d; want sealWaitGaveWay (%d)", got, sealWaitGaveWay)
			}
		default:
			t.Error("the overtaken attempt still waits for the sealed hook 10 s after a newer attempt began")
		}

		stop(stopping.ErrStopped)
		synctest.Wait()
		select {
		case got := <-newerWaited:
			if got != sealWaitEnded {
				t.Errorf("control: the newer attempt's wait, which the stop ended, reported %d; want sealWaitEnded (%d)", got, sealWaitEnded)
			}
		default:
			t.Error("control: the stop did not end the newer attempt's wait")
		}
	})
}
