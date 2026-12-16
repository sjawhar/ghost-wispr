package voice

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

type heldSoundDevice struct {
	wrote   chan struct{}
	once    sync.Once
	nonzero atomic.Int64
}

func (d *heldSoundDevice) Write(frame []int16) error {
	for _, sample := range frame {
		if sample != 0 {
			d.nonzero.Add(1)
			break
		}
	}
	d.once.Do(func() { close(d.wrote) })
	time.Sleep(time.Duration(len(frame)) * time.Second / 48000)
	return nil
}

func (*heldSoundDevice) Drop() (int, error) { return 0, nil }
func (*heldSoundDevice) Close() error       { return nil }

func TestSessionEndOrDeleteCancelsQueuedHeldSound(t *testing.T) {
	runParallel(t)
	for _, mode := range []string{"end", "delete"} {
		t.Run(mode, func(t *testing.T) {
			r, rec, light := heldRig(t)
			device := &heldSoundDevice{wrote: make(chan struct{})}
			opening, releaseOpen := make(chan struct{}), make(chan struct{})
			var release sync.Once
			var opened sync.Once
			t.Cleanup(func() { release.Do(func() { close(releaseOpen) }) })
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				opened.Do(func() { close(opening) })
				<-releaseOpen
				return device, 48000, nil
			}})
			t.Cleanup(func() { release.Do(func() { close(releaseOpen) }); _ = out.Close() })
			r.l.cfg.Output = out
			blocked := &blockedAnnouncementRecorder{heldRecorder: rec, entered: make(chan struct{}), release: make(chan struct{})}
			r.l.cfg.Recorder = blocked
			var releaseMarker sync.Once
			t.Cleanup(func() { releaseMarker.Do(func() { close(blocked.release) }) })
			done := make(chan error, 1)
			go func() { done <- r.l.Deliver(context.Background(), message()) }()
			select {
			case <-blocked.entered:
			case <-time.After(2 * time.Second):
				t.Fatal("control: marker did not block")
			}
			select {
			case <-opening:
			case <-time.After(2 * time.Second):
				t.Fatal("control: output did not start opening")
			}
			if !light.lit() {
				t.Fatal("control: held reply did not light")
			}
			if mode == "end" {
				r.l.SessionEnded("sess-1")
			} else {
				rec.eraseReplies()
				r.l.SessionsDeleted([]string{"sess-1"})
			}
			if light.lit() {
				t.Fatal("session end left its light on")
			}
			release.Do(func() { close(releaseOpen) })
			select {
			case <-device.wrote:
			case <-time.After(2 * time.Second):
				t.Fatal("control: output did not write after opening")
			}
			time.Sleep(150 * time.Millisecond)
			if n := device.nonzero.Load(); n != 0 {
				t.Fatalf("cancelled answer produced %d nonzero frames", n)
			}
			releaseMarker.Do(func() { close(blocked.release) })
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			drainRecord(t, r)
			r.startSession("sess-2")
			r.l.cfg.Recorder = rec
			m := message()
			m.EventID = "control-reply"
			if err := r.l.Deliver(context.Background(), m); err != nil {
				t.Fatal(err)
			}
			eventually(t, "control sound reaches the device", func() bool { return device.nonzero.Load() > 0 })
		})
	}
}
