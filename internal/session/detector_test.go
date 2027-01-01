package session

import (
	"sync/atomic"
	"testing"
	"time"
)

// TestDetectorSilenceTriggersSessionEnd fails if the silence timer does not
// run out, or if its callback is not given the session the timer was armed
// for.
func TestDetectorSilenceTriggersSessionEnd(t *testing.T) {
	detector := NewDetector(30 * time.Millisecond)

	done := make(chan string, 1)
	detector.OnSessionEnd(func(session string) {
		done <- session
	})

	detector.OnUtteranceEnd("armed")

	select {
	case session := <-done:
		if session != "armed" {
			t.Fatalf("the callback was given session %q, want the one the timer was armed for", session)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected session end callback to fire")
	}
}

func TestDetectorSpeechResetsTimer(t *testing.T) {
	detector := NewDetector(80 * time.Millisecond)

	var fired atomic.Int32
	detector.OnSessionEnd(func(string) {
		fired.Add(1)
	})

	detector.OnUtteranceEnd("")
	time.Sleep(20 * time.Millisecond)
	detector.OnSpeech()

	time.Sleep(100 * time.Millisecond)
	if fired.Load() != 0 {
		t.Fatalf("expected 0 callbacks after speech reset, got %d", fired.Load())
	}
}

func TestDetectorSupportsConfigurableTimeout(t *testing.T) {
	short := NewDetector(10 * time.Millisecond)
	long := NewDetector(80 * time.Millisecond)

	shortDone := make(chan struct{}, 1)
	longDone := make(chan struct{}, 1)

	short.OnSessionEnd(func(string) { shortDone <- struct{}{} })
	long.OnSessionEnd(func(string) { longDone <- struct{}{} })

	short.OnUtteranceEnd("")
	long.OnUtteranceEnd("")

	select {
	case <-shortDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected short detector callback")
	}

	select {
	case <-longDone:
		t.Fatal("long timeout should not fire yet")
	case <-time.After(20 * time.Millisecond):
	}

	select {
	case <-longDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected long detector callback")
	}
}

func TestDetector_SetTimeout(t *testing.T) {
	d := NewDetector(10 * time.Second) // Long timeout initially

	var called atomic.Int32
	d.OnSessionEnd(func(string) { called.Add(1) })

	// Update to very short timeout.
	d.SetTimeout(20 * time.Millisecond)

	// Trigger utterance end — should use new short timeout.
	d.OnUtteranceEnd("")

	<-time.After(200 * time.Millisecond)

	if called.Load() != 1 {
		t.Fatalf("expected callback to fire with new timeout, called=%d", called.Load())
	}
}

func TestDetector_SetTimeout_IgnoresZero(t *testing.T) {
	d := NewDetector(50 * time.Millisecond)
	d.SetTimeout(0) // Should be ignored

	var called atomic.Int32
	d.OnSessionEnd(func(string) { called.Add(1) })

	d.OnUtteranceEnd("")

	<-time.After(200 * time.Millisecond)

	if called.Load() != 1 {
		t.Fatalf("expected callback with original timeout, called=%d", called.Load())
	}
}
