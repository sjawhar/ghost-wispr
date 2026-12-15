package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

// The paused listener's stream opens only while the unit listens
// (captureDevice.openListener). The open checks that it does, writes the
// Jabra's light, waits jabraLightSettle for the light to reach the Jabra, then
// opens the stream. A move out of listening meanwhile must win: no stream
// opens once the unit has left listening, and one that was opening as it left
// closes before any of its audio is read (INFRA-1027).

// raceCapture is the listener's capture in openRaceRig: it notes each read
// with the unit's state then, and its close, and reads 10 ms of silence.
type raceCapture struct{ r *openRaceRig }

func (c raceCapture) Read(pcm []int16) (int, error) {
	c.r.note("read in " + c.r.gate.micState().String())
	time.Sleep(10 * time.Millisecond)
	clear(pcm)
	return len(pcm), nil
}

func (c raceCapture) Close() error {
	c.r.note("close")
	return nil
}

// openRaceRig runs the real listener wiring (runPausedListener) with the real
// capture gate, persistent controls and capture device, in listening. The
// listener's first open waits for release at hold: in the Jabra light write
// it makes once it has found the unit listening ("light"), or in the stream's
// open itself ("open").
type openRaceRig struct {
	gate     *captureGate
	controls *persistentControls
	device   *captureDevice
	// ready is whether the listener can run; a test clears it to end the
	// stretch of listening as a Jabra detach does.
	ready atomic.Bool
	ring  atomic.Bool // the Jabra's ring shows Muted
	hold  string
	// armed says the next hold point reached waits; held closes once it
	// does, and release lets it go on.
	armed         atomic.Bool
	held, release chan struct{}
	mu            sync.Mutex
	events        []string
}

func startOpenRaceRig(t *testing.T, hold string) *openRaceRig {
	t.Helper()
	r := &openRaceRig{hold: hold, held: make(chan struct{}), release: make(chan struct{})}
	r.ready.Store(true)
	r.gate = newCaptureGate(nil, nil, nil)
	r.gate.beforeResumeRequest = func() error { return nil }
	r.gate.checkLightPattern = func() error { return nil }
	r.device = newCaptureDevice(r.gate.inClosedState)
	r.device.attach(func(on bool) error {
		r.wait("light")
		r.ring.Store(on)
		return nil
	})
	r.controls = newPersistentControls(&lockedPauseStore{}, r.gate.Pause, r.gate, nil)
	r.controls.useListener(r.gate, func() {}, r.ready.Load, r.device.closeListener)
	if err := r.controls.Pause(); err != nil {
		t.Fatal(err)
	}
	if got := r.gate.micState(); got != micListening {
		t.Fatalf("control: the rig starts in %v, want listening", got)
	}
	r.armed.Store(true)
	unit := &pausedListenerUnit{
		capture: r.gate, controls: r.controls, device: r.device,
		warnings: newWarningsRegistry(), wake: func() {}, built: true,
		hooks: &server.ControlHooks{},
		newDetector: func() (*local.Detector, error) {
			return local.NewDetectorOf(&phraseSpotter{}, startVerifier{}), nil
		},
		openCapture: func() (local.Capture, error) {
			r.note("open in " + r.gate.micState().String())
			r.wait("open")
			return raceCapture{r: r}, nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runPausedListener(ctx, unit, &atomic.Bool{}, func() {})
	}()
	t.Cleanup(func() {
		r.releaseOnce()
		cancel()
		select {
		case <-done:
		case <-time.After(testWait):
			t.Error("the listener did not stop")
		}
	})
	return r
}

// wait holds the listener's open at point, the first time it gets there once
// armed, until release.
func (r *openRaceRig) wait(point string) {
	if r.hold == point && r.armed.CompareAndSwap(true, false) {
		close(r.held)
		<-r.release
	}
}

func (r *openRaceRig) releaseOnce() {
	select {
	case <-r.release:
	default:
		close(r.release)
	}
}

func (r *openRaceRig) note(event string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *openRaceRig) noted() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

// countEvents reports how many events begin with prefix.
func countEvents(events []string, prefix string) int {
	n := 0
	for _, e := range events {
		if strings.HasPrefix(e, prefix) {
			n++
		}
	}
	return n
}

// TestALeaveFromListeningWinsOverTheListenersOpen fails if the paused
// listener's stream opens once the unit has left listening during the open's
// light settle, by POST /api/close or the Jabra's button, by a Jabra detach,
// or by a resume; or if a stream that was opening as the unit left listening
// is read once it has opened, or is not closed: a resume's closeListener then
// finds no stream counted open, and returns at once. The Jabra's ring must
// then show the state the unit is in. Control: with no change, the held open
// goes on, and the listener listens.
func TestALeaveFromListeningWinsOverTheListenersOpen(t *testing.T) {
	runParallel(t)
	closeMic := func(t *testing.T, r *openRaceRig) {
		if err := r.controls.Close(); err != nil {
			t.Fatal(err)
		}
	}
	resume := func(t *testing.T, r *openRaceRig) {
		if err := r.controls.Resume(); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		hold   string
		change func(t *testing.T, r *openRaceRig)
		want   micState
	}{
		{"a close during the light settle", "light", closeMic, micClosed},
		{"a Jabra detach during the light settle", "light", func(t *testing.T, r *openRaceRig) {
			r.ready.Store(false)
			if err := r.controls.listenerChanged(); err != nil {
				t.Fatal(err)
			}
		}, micClosed},
		{"a resume during the light settle", "light", resume, micRecording},
		{"a close while the stream opens", "open", closeMic, micClosed},
		{"a resume while the stream opens", "open", resume, micRecording},
		{"control: no change during the light settle", "light", nil, micListening},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := startOpenRaceRig(t, tc.hold)
			select {
			case <-r.held:
			case <-time.After(testWait):
				t.Fatalf("the listener's open did not reach the held %s", tc.hold)
			}
			if tc.change != nil {
				tc.change(t, r)
			}
			if got := r.gate.micState(); got != tc.want {
				t.Fatalf("control: the change left the unit %v, want %v", got, tc.want)
			}
			r.releaseOnce()
			// The open's operation on the capture device is over once the
			// device is free: the open holds it throughout.
			waitForStates(t, "the listener's open to end", func() bool {
				if !r.device.op.TryLock() {
					return false
				}
				r.device.op.Unlock()
				return true
			})
			if tc.want == micListening {
				waitForStates(t, "the listener to read in listening", func() bool {
					return slices.Contains(r.noted(), "read in listening")
				})
				return
			}
			waitForStates(t, "every listener stream that opened to close", func() bool {
				events := r.noted()
				return countEvents(events, "close") >= countEvents(events, "open in ")
			})
			events := r.noted()
			for _, e := range events {
				if e != "open in listening" && e != "close" {
					t.Fatalf("%s: the listener's stream %s once the unit was %v (events %v)", tc.name, e, tc.want, events)
				}
			}
			if tc.hold == "open" && !slices.Equal(events, []string{"open in listening", "close"}) {
				t.Fatalf("control: the held stream's open and close are %v, want it opened in listening and closed", events)
			}
			waitForStates(t, "the Jabra's ring to show "+tc.want.String(), func() bool {
				return r.ring.Load() == (tc.want == micClosed)
			})
		})
	}
}

// TestTheListenersOpenHandsBackNoStreamOnceItIsNotWanted fails if
// openListener returns a stream that finished opening after want turned
// false, as when the unit closes while ALSA opens the device, rather than
// closing it at once, counted closed, and refusing with local.ErrNotNow: the
// capture device itself keeps a closed unit's microphone closed, whatever its
// caller reads next. Control: a stream still wanted once open is handed back.
func TestTheListenersOpenHandsBackNoStreamOnceItIsNotWanted(t *testing.T) {
	for _, leave := range []bool{true, false} {
		var wanted atomic.Bool
		wanted.Store(true)
		d := newCaptureDevice(func() bool { return !wanted.Load() })
		var open atomic.Bool
		stream, err := d.openListener(wanted.Load, func() (local.Capture, error) {
			open.Store(true)
			if leave {
				wanted.Store(false) // the unit leaves listening as the stream opens
			}
			return flagCapture{&open}, nil
		})
		d.mu.Lock()
		listening := d.listening
		d.mu.Unlock()
		if !leave {
			if err != nil || stream == nil || !open.Load() || !listening {
				t.Fatalf("control: the wanted stream was not handed back (open %t, counted open %t, %v)", open.Load(), listening, err)
			}
			continue
		}
		if !errors.Is(err, local.ErrNotNow) || stream != nil || open.Load() || listening {
			t.Fatalf("the stream that opened as the unit left listening is open %t, counted open %t, handed back %t, and the open returned %v; want it closed, counted closed, with local.ErrNotNow", open.Load(), listening, stream != nil, err)
		}
	}
}
