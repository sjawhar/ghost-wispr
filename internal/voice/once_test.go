package voice

import (
	"testing"
	"testing/synctest"
	"time"
)

// TestOnceLetsLaterCallersGoWhenTheFirstPanics fails if a later call of a
// Once's Do waits forever, panics or runs f again once the first call of f
// has panicked: the first call closes the channel in a defer, so a panic
// reaches only the first caller.
func TestOnceLetsLaterCallersGoWhenTheFirstPanics(t *testing.T) {
	runs := 0
	once := NewOnce()
	f := func() {
		once.Do(func() {
			runs++
			panic("first")
		})
	}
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

// TestOnceLaterCallersWaitDurablyForTheFirst fails if a later call of a
// Once's Do returns before the first call of f has, or waits in a way a
// testing/synctest bubble does not count as blocked (a mutex, as sync.Once's):
// synctest.Wait then never returns, and the test hangs.
func TestOnceLaterCallersWaitDurablyForTheFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		once := NewOnce()
		f := func() { once.Do(func() { <-release }) }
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
