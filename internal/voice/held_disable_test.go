package voice

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

type blockedReplyRecorder struct {
	*heldRecorder
	entered chan struct{}
	release chan struct{}
}

//nolint:gocritic // The Recorder interface takes VoiceItem by value.
func (r *blockedReplyRecorder) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	if item.Kind == "reply" {
		close(r.entered)
		<-r.release
	}
	return r.heldRecorder.AddVoiceItem(item)
}

func TestDeliveryCannotAnnounceAfterVoiceIsDisabled(t *testing.T) {
	r, rec, light := heldRig(t)
	var enabled atomic.Bool
	enabled.Store(true)
	r.l.cfg.Enabled = enabled.Load
	blocked := &blockedReplyRecorder{heldRecorder: rec, entered: make(chan struct{}), release: make(chan struct{})}
	r.l.cfg.Recorder = blocked
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(blocked.release) }) })
	done := make(chan error, 1)
	go func() { done <- r.l.Deliver(context.Background(), message()) }()
	select {
	case <-blocked.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("control: reply write did not start")
	}
	enabled.Store(false)
	r.l.EnabledChanged()
	release.Do(func() { close(blocked.release) })
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("delivery did not finish after the store was released")
	}
	if len(heldRows(rec)) != 1 {
		t.Fatal("the delivered result was not held")
	}
	if light.lit() {
		t.Fatal("the disabled voice restarted the waiting light")
	}
	// A mistakenly queued chime plays on a separate goroutine.
	time.Sleep(100 * time.Millisecond)
	if n := r.count("answer_chime"); n != 0 {
		t.Fatalf("the disabled voice restarted the answer sound %d times", n)
	}
}

func TestTurningVoiceOffExtinguishesHeldResult(t *testing.T) {
	r, rec, light := heldRig(t)
	var enabled atomic.Bool
	enabled.Store(true)
	r.l.cfg.Enabled = enabled.Load
	if err := r.l.Deliver(context.Background(), message()); err != nil {
		t.Fatal(err)
	}
	if !light.lit() {
		t.Fatal("control: held result did not light the indicator")
	}
	enabled.Store(false)
	r.l.EnabledChanged()
	if light.lit() {
		t.Fatal("turning voice off left the held-result indication on")
	}
	if len(heldRows(rec)) != 1 {
		t.Fatal("turning voice off removed the held result")
	}
}
