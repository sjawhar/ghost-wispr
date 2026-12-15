package main

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/jabra"
	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

// TestALightCheckWhileTheDeviceIsBusyIsNotLost fails if a light check that
// finds another check holding the device is dropped: that one may have read
// the state before the change the second asks for, as when a press closes
// the microphone while the light is being written for the state before it,
// or the paused listener's stream closes just after a press's check read it
// open (TestJabraPressTogglesCaptureAndTheLight, CI run 44871794869). The
// ring then shows the old state until the next periodic check, 250 ms on the
// unit. Here the first check's light write is held while the press closes
// the microphone and asks for its check.
func TestALightCheckWhileTheDeviceIsBusyIsNotLost(t *testing.T) {
	var closed atomic.Bool // the microphone's closed state: the ring shows Muted
	d := newCaptureDevice(closed.Load)
	var (
		mu      sync.Mutex
		shown   bool
		hold    chan struct{} // set: the next write waits for it to close
		entered = make(chan struct{}, 1)
	)
	d.attach(func(on bool) error {
		mu.Lock()
		h := hold
		hold = nil
		mu.Unlock()
		if h != nil {
			entered <- struct{}{}
			<-h
		}
		mu.Lock()
		defer mu.Unlock()
		shown = on
		return nil
	})
	release := make(chan struct{})
	mu.Lock()
	hold = release
	mu.Unlock()
	d.mu.Lock()
	d.written = false // the light's state is not known, as after a Jabra report
	d.mu.Unlock()
	first := make(chan struct{})
	go func() { defer close(first); d.syncLight() }() // a check writes the light for recording
	<-entered
	closed.Store(true) // a press closes the microphone meanwhile
	d.syncLight()      // and asks for its check, which finds the device busy
	close(release)
	<-first
	mu.Lock()
	defer mu.Unlock()
	if !shown {
		t.Fatal("the ring shows unmuted in the closed state: the press's light check was dropped")
	}
}

// TestOwnOperationCoversTheJabraReportWindow fails if a press the kernel
// stamped during an operation on the capture device, or within
// jabraOwnMuteWindow after it (the Jabra's own report came 12-15 ms after its
// microphone stream closed), is not taken for the Jabra's own report, or if
// one stamped before the operation or after the window is. The close of a TTS
// playback stream counts as an operation: the trace did not test whether a
// playback close also makes the Jabra report Phone Mute.
func TestOwnOperationCoversTheJabraReportWindow(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(d *captureDevice, during func()) error
	}{
		{name: "close", run: func(d *captureDevice, during func()) error {
			return d.closeStream(func() error { during(); return nil })
		}},
		{name: "open", run: func(d *captureDevice, during func()) error {
			return d.openStream(func() (bool, error) { during(); return true, nil })
		}},
		{name: "PortAudio probe", run: func(d *captureDevice, during func()) error {
			return d.probe(func() error { during(); return nil })
		}},
		{name: "TTS playback close", run: func(d *captureDevice, during func()) error {
			d.playbackOpening()
			d.playbackClosing(func() error { during(); return nil })
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newCaptureDevice(func() bool { return true })
			before := jabra.MonotonicNow()
			if d.ownOperationAt(before) {
				t.Fatal("a press before any operation was taken for the Jabra's own report")
			}
			time.Sleep(time.Millisecond)
			inside := false
			if err := tc.run(d, func() { inside = d.ownOperationAt(jabra.MonotonicNow()) }); err != nil {
				t.Fatal(err)
			}
			ended := jabra.MonotonicNow()
			if !inside {
				t.Error("a press during the operation was taken for a person's tap")
			}
			if d.ownOperationAt(before) {
				t.Error("a press from before the operation was taken for the Jabra's own report")
			}
			if !d.ownOperationAt(ended + 15*time.Millisecond) {
				t.Error("a press 15 ms after the operation was taken for a person's tap")
			}
			if d.ownOperationAt(ended + jabraOwnMuteWindow + 5*time.Millisecond) {
				t.Errorf("a press past the %v window was taken for the Jabra's own report", jabraOwnMuteWindow)
			}
		})
	}
}

// TestJabraStreamsOpenOnlyOnceTheLightHasSettled fails if a microphone or a
// playback stream opens, or the PortAudio scan, which opens streams on the
// Jabra, starts, less than jabraLightSettle after a light write. The kernel
// sends the light to the Jabra after the write returns, from a work queue, so
// a stream opened at once can be open when the light changes, and its next
// close would set off the Jabra's own Phone Mute.
func TestJabraStreamsOpenOnlyOnceTheLightHasSettled(t *testing.T) {
	for _, tc := range []struct {
		name string
		open func(d *captureDevice) time.Duration
	}{
		{name: "microphone", open: func(d *captureDevice) (openedAt time.Duration) {
			if err := d.openStream(func() (bool, error) { openedAt = jabra.MonotonicNow(); return true, nil }); err != nil {
				t.Fatal(err)
			}
			return openedAt
		}},
		{name: "TTS playback", open: func(d *captureDevice) time.Duration {
			d.playbackOpening()
			return jabra.MonotonicNow()
		}},
		{name: "PortAudio scan", open: func(d *captureDevice) (scannedAt time.Duration) {
			if err := d.probe(func() error { scannedAt = jabra.MonotonicNow(); return nil }); err != nil {
				t.Fatal(err)
			}
			return scannedAt
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newCaptureDevice(func() bool { return true })
			var mu sync.Mutex
			var writes []time.Duration
			detach := d.attach(func(bool) error {
				mu.Lock()
				defer mu.Unlock()
				writes = append(writes, jabra.MonotonicNow())
				return nil
			})
			t.Cleanup(detach)
			openedAt := tc.open(d)
			mu.Lock()
			defer mu.Unlock()
			var lastWrite time.Duration // the latest write before the open
			for _, w := range writes {
				if w <= openedAt && w > lastWrite {
					lastWrite = w
				}
			}
			if lastWrite == 0 {
				t.Fatal("control: no light was written before the open")
			}
			if gap := openedAt - lastWrite; gap < jabraLightSettle {
				t.Fatalf("the %s stream opened %v after a light write, want at least %v", tc.name, gap, jabraLightSettle)
			}
		})
	}
}

// TestMicLoopOrdersTheJabraLightAroundTheCaptureStream fails if the mic loop,
// through the capture device, changes the Jabra's light while the capture
// stream is open: on a pause it must close the stream, then light the Jabra;
// on a resume it must darken the Jabra, then open the stream.
func TestMicLoopOrdersTheJabraLightAroundTheCaptureStream(t *testing.T) {
	capture := newCaptureGate(nil, nil, nil)
	mic := newScriptedMic()
	device := newCaptureDevice(capture.IsPaused)
	detach := device.attach(func(on bool) error {
		if on {
			mic.events <- "light on"
		} else {
			mic.events <- "light off"
		}
		return nil
	})
	t.Cleanup(detach)
	mic.expectEvents(t, "light off")
	// The microphone opened at start-up, through the capture device.
	if err := device.openStream(func() (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
	mic.expectEvents(t, "light off")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		streamMicWithRetry(ctx, capture, orderedMic{micStreamer: mic, device: device}, io.Discard, func(time.Duration) {}, nopLogf, nil)
	}()
	t.Cleanup(func() {
		cancel()
		close(mic.chunks)
		<-done
	})
	mic.expectEvents(t, "stream")

	capture.Pause()
	mic.capture(t, []byte{1, 2})
	mic.expectEvents(t, "close", "light on")
	mic.expectNoEvents(t)

	capture.Resume()
	mic.expectEvents(t, "light off", "open", "stream")
}

// TestAPlaybackThatPanicsOnCloseHoldsNothingBack fails if a playback stream
// whose close panics (the speaker's audio.Output recovers from it) stays counted open, or
// its close stays an operation under way: every later resume would then wait
// for that playback for good, with readiness reporting resuming, and every
// Jabra tap that would resume would be taken for the Jabra's own report.
func TestAPlaybackThatPanicsOnCloseHoldsNothingBack(t *testing.T) {
	d := newCaptureDevice(func() bool { return false })
	d.playbackOpening()
	var ring atomic.Bool
	ring.Store(true) // the Jabra shows Muted; the light cannot be written during the playback
	detach := d.attach(func(on bool) error { ring.Store(on); return nil })
	t.Cleanup(detach)
	if !ring.Load() {
		t.Fatal("control: the light was written while a playback stream was open")
	}
	func() {
		defer func() { _ = recover() }()
		d.playbackClosing(func() error { panic("output stream close failed") })
	}()

	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	if !d.prepareLightForOpen(ctx, nil) {
		t.Fatal("a resume waited for a playback whose close panicked")
	}
	if ring.Load() {
		t.Fatal("the light was not written once the playback was gone")
	}
	if d.ownOperationAt(jabra.MonotonicNow() + time.Second) {
		t.Fatal("a tap a second from now is taken for the Jabra's own report: the panicked close is still under way")
	}
}

// TestEveryCaptureOperationClosesTheListenerFirst fails if a recording
// microphone open, the wait before one, or a PortAudio scan runs while the
// paused listener's stream is open, or if the listener opens while the
// recording microphone's stream is open: the capture device itself keeps the
// two apart, whatever path reaches it. The listener closes its stream from its
// own goroutine when asked (Interrupt), as the real one does.
func TestEveryCaptureOperationClosesTheListenerFirst(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(d *captureDevice, during func()) error
	}{
		{name: "open", run: func(d *captureDevice, during func()) error {
			return d.openStream(func() (bool, error) { during(); return false, nil })
		}},
		{name: "PortAudio probe", run: func(d *captureDevice, during func()) error {
			return d.probe(func() error { during(); return nil })
		}},
		{name: "the wait before an open", run: func(d *captureDevice, during func()) error {
			d.prepareLightForOpen(context.Background(), nil)
			during()
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newCaptureDevice(func() bool { return false })
			var open atomic.Bool
			d.setListener(func() {
				go func() { _ = d.closeListenerStream(func() error { open.Store(false); return nil }) }()
			})
			if _, err := d.openListener(func() bool { return true }, func() (local.Capture, error) { open.Store(true); return flagCapture{&open}, nil }); err != nil {
				t.Fatal(err)
			}
			ran := false
			if err := tc.run(d, func() {
				ran = true
				if open.Load() {
					t.Errorf("%s ran with the listener's stream open", tc.name)
				}
			}); err != nil {
				t.Fatal(err)
			}
			if !ran {
				t.Fatalf("control: the %s did not run", tc.name)
			}
		})
	}

	t.Run("the listener's open while recording", func(t *testing.T) {
		d := newCaptureDevice(func() bool { return false })
		if err := d.openStream(func() (bool, error) { return true, nil }); err != nil {
			t.Fatal(err)
		}
		var opened atomic.Bool
		_, err := d.openListener(func() bool { return true }, func() (local.Capture, error) { opened.Store(true); return flagCapture{&opened}, nil })
		if opened.Load() || err == nil {
			t.Fatalf("the listener opened (%t, %v) with the recording microphone's stream open", opened.Load(), err)
		}
		if err := d.closeStream(func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		if _, err := d.openListener(func() bool { return true }, func() (local.Capture, error) { opened.Store(true); return flagCapture{&opened}, nil }); err != nil || !opened.Load() {
			t.Fatalf("control: the listener did not open once the recording microphone closed (%v)", err)
		}
	})
}

// flagCapture is a listener capture that clears open when it closes. It
// reads nothing.
type flagCapture struct{ open *atomic.Bool }

func (flagCapture) Read([]int16) (int, error) { return 0, io.EOF }

func (c flagCapture) Close() error {
	c.open.Store(false)
	return nil
}
