package voice

import (
	"testing"
	"testing/synctest"
	"time"
)

// TestOnceAwaitedLetsLaterCallersGoWhenTheFirstPanics fails if a later call
// of onceAwaited's func waits forever, panics or runs f again once the first
// call of f has panicked: the first call closes its channel in a defer, so a
// panic reaches only the first caller.
func TestOnceAwaitedLetsLaterCallersGoWhenTheFirstPanics(t *testing.T) {
	runs := 0
	f := onceAwaited(func() {
		runs++
		panic("first")
	})
	got := func() (p any) {
		defer func() { p = recover() }()
		f()
		return nil
	}()
	if got != "first" {
		t.Fatalf("the first call's panic = %v, want first", got)
	}
	later := make(chan any, 1)
	go func() {
		defer func() { later <- recover() }()
		f()
	}()
	select {
	case p := <-later:
		if p != nil {
			t.Errorf("a later call panicked with %v, want it to return", p)
		}
	case <-time.After(testWait):
		t.Fatal("a later call still waits after the first call panicked")
	}
	if runs != 1 {
		t.Errorf("f ran %d times, want once", runs)
	}
}

// TestOnceAwaitedLaterCallersWaitDurablyForTheFirst fails if a later call
// returns before the first call of f has, or waits in a way a
// testing/synctest bubble does not count as blocked (a mutex, as
// sync.OnceFunc's): synctest.Wait then never returns, and the test hangs.
func TestOnceAwaitedLaterCallersWaitDurablyForTheFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		f := onceAwaited(func() { <-release })
		go f()
		synctest.Wait()
		returned := make(chan struct{})
		go func() {
			f()
			close(returned)
		}()
		synctest.Wait()
		select {
		case <-returned:
			t.Fatal("a later call returned before the first call of f had")
		default:
		}
		close(release)
		<-returned
	})
}
