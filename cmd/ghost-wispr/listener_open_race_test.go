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
// closes before any of its audio is read (INFRA-1027). Once the stream is
// open, no read of it runs while the unit moves out of listening, and none
// begins once it has moved.

// raceCapture is the listener's capture in openRaceRig: it notes each read
// with the unit's state as it begins, and its close, and reads 10 ms of
// silence.
type raceCapture struct{ r *openRaceRig }

func (c raceCapture) Read(pcm []int16) (int, error) {
	c.r.note("read in " + c.r.gate.micState().String())
	c.r.wait("read")
	time.Sleep(10 * time.Millisecond)
	clear(pcm)
	return len(pcm), nil
}

func (c raceCapture) Close() error {
	c.r.note("close")
	return nil
}

// openRaceRig runs the paused listener on its real link to the unit
// (pausedListenerConfig), with the real capture gate, persistent controls and
// capture device, in listening. The listener waits for release the first
// time it gets to hold: in the Jabra light write its open makes once it has
// found the unit listening ("light"), in the stream's open itself ("open"),
// in its check that the unit still listens, made once its stream is open,
// before a read ("want"), or in its first read ("read").
type openRaceRig struct {
	gate     *captureGate
	controls *persistentControls
	device   *captureDevice
	// ready is whether the listener can run; a test clears it to end the
	// stretch of listening as a Jabra detach does.
	ready atomic.Bool
	ring  atomic.Bool // the Jabra's ring shows Muted
	hold  string
	// failOpen makes the stream's open fail, as ALSA's does, once it has
	// passed hold.
	failOpen bool
	// armed says the next hold point reached waits; held closes once it
	// does, and release lets it go on.
	armed         atomic.Bool
	held, release chan struct{}
	// opened says the listener's stream has opened; unwanted, that the
	// listener has since found the unit not wanting it.
	opened, unwanted atomic.Bool
	mu               sync.Mutex
	events           []string
}

func startOpenRaceRig(t *testing.T, hold string, failOpen bool) *openRaceRig {
	t.Helper()
	r := &openRaceRig{hold: hold, failOpen: failOpen, held: make(chan struct{}), release: make(chan struct{})}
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
	r.controls.useListener(r.gate, func() {}, r.ready.Load, r.device)
	if err := r.controls.Pause(); err != nil {
		t.Fatal(err)
	}
	if got := r.gate.micState(); got != micListening {
		t.Fatalf("control: the rig starts in %v, want listening", got)
	}
	r.armed.Store(true)
	cfg := pausedListenerConfig(&pausedListenerUnit{
		capture: r.gate, controls: r.controls, device: r.device,
		warnings: newWarningsRegistry(), wake: func() {}, built: true,
		hooks: &server.ControlHooks{},
		openCapture: func() (local.Capture, error) {
			r.note("open in " + r.gate.micState().String())
			r.wait("open")
			if r.failOpen {
				r.note("open failed")
				return nil, errors.New("ALSA: open plughw:CARD=J75,DEV=0 for capture: Device or resource busy")
			}
			r.opened.Store(true)
			return raceCapture{r: r}, nil
		},
	})
	want := cfg.Want
	cfg.Want = func() (uint64, bool) {
		stretch, wanted := want()
		if r.opened.Load() {
			r.wait("want") // after the check, before the read
			if !wanted {
				r.unwanted.Store(true)
			}
		}
		return stretch, wanted
	}
	listener := local.NewListener(local.NewDetectorOf(&phraseSpotter{}, startVerifier{}), cfg)
	r.device.setListener(listener.Interrupt)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		listener.Run(ctx)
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

// wait holds the listener at point, the first time it gets there once armed,
// until release.
func (r *openRaceRig) wait(point string) {
	if r.hold == point && r.armed.CompareAndSwap(true, false) {
		close(r.held)
		<-r.release
	}
}

// awaitHeld waits for the listener to reach the rig's hold point.
func (r *openRaceRig) awaitHeld(t *testing.T) {
	t.Helper()
	select {
	case <-r.held:
	case <-time.After(testWait):
		t.Fatalf("the listener did not reach the held %s", r.hold)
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
// then show the state the unit is in, also after an open the close came
// during that then failed, which leaves no stream whose close writes it
// (Sol's review of #279). Control: with no change, the held open goes on, and
// the listener listens.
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
		name     string
		hold     string
		failOpen bool
		change   func(t *testing.T, r *openRaceRig)
		want     micState
	}{
		{"a close during the light settle", "light", false, closeMic, micClosed},
		{"a Jabra detach during the light settle", "light", false, func(t *testing.T, r *openRaceRig) {
			r.ready.Store(false)
			if err := r.controls.listenerChanged(); err != nil {
				t.Fatal(err)
			}
		}, micClosed},
		{"a resume during the light settle", "light", false, resume, micRecording},
		{"a close while the stream opens", "open", false, closeMic, micClosed},
		{"a close while the stream opens, and the open fails", "open", true, closeMic, micClosed},
		{"a resume while the stream opens", "open", false, resume, micRecording},
		{"control: no change during the light settle", "light", false, nil, micListening},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := startOpenRaceRig(t, tc.hold, tc.failOpen)
			r.awaitHeld(t)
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
				return countEvents(events, "close") >= countEvents(events, "open in ")-countEvents(events, "open failed")
			})
			events := r.noted()
			for _, e := range events {
				if e != "open in listening" && e != "close" && e != "open failed" {
					t.Fatalf("%s: the listener's stream %s once the unit was %v (events %v)", tc.name, e, tc.want, events)
				}
			}
			end := map[bool]string{false: "close", true: "open failed"}[tc.failOpen]
			if tc.hold == "open" && !slices.Equal(events, []string{"open in listening", end}) {
				t.Fatalf("control: the held stream's open and its end are %v, want it opened in listening, then %q", events, end)
			}
			waitForStates(t, "the Jabra's ring to show "+tc.want.String(), func() bool {
				return r.ring.Load() == (tc.want == micClosed)
			})
		})
	}
}

// TestNoListenerReadRunsOnceTheUnitHasLeftListening fails if a read of the
// paused listener's open stream begins once a move out of listening, by POST
// /api/close or the Jabra's button, or by a Jabra detach, has returned: the
// move came after the listener checked that the unit listens and before its
// read (Sol's review of #279), or during a read. It fails too if the move
// returns while a read runs, or with the stream still open (INFRA-1027).
// Control: with no change, the listener reads on, in listening.
func TestNoListenerReadRunsOnceTheUnitHasLeftListening(t *testing.T) {
	runParallel(t)
	closeMic := func(r *openRaceRig) error { return r.controls.Close() }
	detach := func(r *openRaceRig) error {
		r.ready.Store(false)
		return r.controls.listenerChanged()
	}
	for _, tc := range []struct {
		name  string
		hold  string
		leave func(r *openRaceRig) error
	}{
		{"a close between the read's check and the read", "want", closeMic},
		{"a Jabra detach between the read's check and the read", "want", detach},
		{"a close during a read", "read", closeMic},
		{"a Jabra detach during a read", "read", detach},
		{"control: no change between the read's check and the read", "want", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := startOpenRaceRig(t, tc.hold, false)
			r.awaitHeld(t)
			if tc.leave == nil {
				r.releaseOnce()
				waitForStates(t, "the listener to read in listening", func() bool {
					return slices.Contains(r.noted(), "read in listening")
				})
				return
			}
			left := make(chan error, 1)
			go func() {
				err := tc.leave(r)
				r.note("left")
				left <- err
			}()
			if tc.hold == "read" {
				select {
				case err := <-left:
					t.Fatalf("%s returned (%v) while the listener's read ran (events %v)", tc.name, err, r.noted())
				case <-time.After(200 * time.Millisecond):
				}
				r.releaseOnce()
			}
			select {
			case err := <-left:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(testWait):
				t.Fatalf("%s did not return", tc.name)
			}
			if got := r.gate.micState(); got != micClosed {
				t.Fatalf("control: %s left the unit %v, want closed", tc.name, got)
			}
			r.releaseOnce()
			waitForStates(t, "the listener to find the unit not listening", r.unwanted.Load)
			events := r.noted()
			leftAt := slices.Index(events, "left")
			for i, e := range events {
				if strings.HasPrefix(e, "read in ") && (e != "read in listening" || i > leftAt) {
					t.Fatalf("%s: a read of the listener's stream began in %s, after the move returned %t (events %v)", tc.name, strings.TrimPrefix(e, "read in "), i > leftAt, events)
				}
			}
			if closed := slices.Index(events, "close"); closed < 0 || closed > leftAt {
				t.Fatalf("%s returned with the listener's stream open (events %v)", tc.name, events)
			}
		})
	}
}

// unwantedCapture is a listener capture that notes each read that begins
// once its listener is no longer wanted, on unwantedRead, and reads silence.
type unwantedCapture struct {
	wanted       *atomic.Bool
	unwantedRead chan struct{}
}

func (c unwantedCapture) Read(pcm []int16) (int, error) {
	if !c.wanted.Load() {
		select {
		case c.unwantedRead <- struct{}{}:
		default:
		}
	}
	clear(pcm)
	return len(pcm), nil
}

func (unwantedCapture) Close() error { return nil }

// TestNoListenerReadBeginsWhileTheUnitLeavesListening fails if a read of the
// paused listener's stream begins while a move out of listening runs
// (captureDevice.leaveListening), after the move has made the stream
// unwanted, or if a read once the move has returned does not refuse with
// local.ErrNotNow: the move must keep reads out from its start to the
// stream's close, not only wait for the read under way when it was asked
// for (Sol's review of #279). The move here holds in its leave callback while
// the read is tried. Control: before the move, the stream reads.
func TestNoListenerReadBeginsWhileTheUnitLeavesListening(t *testing.T) {
	var wanted atomic.Bool
	wanted.Store(true)
	unwantedRead := make(chan struct{}, 1)
	d := newCaptureDevice(func() bool { return !wanted.Load() })
	stream, err := d.openListener(wanted.Load, func() (local.Capture, error) {
		return unwantedCapture{wanted: &wanted, unwantedRead: unwantedRead}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	pcm := make([]int16, 160)
	if n, err := stream.Read(pcm); err != nil || n != len(pcm) {
		t.Fatalf("control: the stream read %d samples, %v, before the move", n, err)
	}
	entered, release, left := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(left)
		d.leaveListening(func() bool {
			wanted.Store(false)
			close(entered)
			<-release
			return true
		})
	}()
	select {
	case <-entered:
	case <-time.After(testWait):
		t.Fatal("the move did not reach its leave callback")
	}
	readDone := make(chan error, 1)
	go func() {
		_, err := stream.Read(make([]int16, 160))
		readDone <- err
	}()
	readWhileLeaving := false
	select {
	case <-unwantedRead:
		readWhileLeaving = true
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case <-left:
	case <-time.After(testWait):
		t.Fatal("the move did not return")
	}
	if readWhileLeaving {
		t.Fatal("a read of the listener's stream began while the move out of listening ran")
	}
	select {
	case err := <-readDone:
		if !errors.Is(err, local.ErrNotNow) {
			t.Fatalf("the read tried during the move returned %v once the move had, want local.ErrNotNow", err)
		}
	case <-time.After(testWait):
		t.Fatal("the read tried during the move did not return")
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
