package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/server"
)

// fakeStreamer is a capture device whose streams return the errors in errs,
// one each. Its fields are guarded by mu: the mic loop may Close it from
// another goroutine while Stream runs (streamUntilClosed), as micStreamer
// allows.
type fakeStreamer struct {
	mu         sync.Mutex
	errs       []error
	reopenErrs []error
	calls      int
	reopens    int
	closes     int
	stopped    bool
}

func (f *fakeStreamer) Stream(_ io.Writer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.stopped {
		return errors.New("microphone stopped")
	}
	if len(f.errs) == 0 {
		return nil
	}
	err := f.errs[0]
	f.errs = f.errs[1:]
	return err
}

func (f *fakeStreamer) Reopen() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reopens++
	if len(f.reopenErrs) == 0 {
		f.stopped = false
		return nil
	}
	err := f.reopenErrs[0]
	f.reopenErrs = f.reopenErrs[1:]
	if err == nil {
		f.stopped = false
	}
	return err
}

func (f *fakeStreamer) Start() error { return nil }

func (f *fakeStreamer) Open() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = false
	return nil
}

func (f *fakeStreamer) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closes++
	f.stopped = true
	return nil
}

func TestStreamMicWithRetryRetriesOverflow(t *testing.T) {
	streamer := &fakeStreamer{errs: []error{errors.New("Input overflowed"), nil}}
	var waits int
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	streamMicWithRetry(ctx, newCaptureGate(nil, nil, nil), streamer, bytes.NewBuffer(nil), func(_ time.Duration) {
		waits++
	}, func(string, ...any) {}, nil)

	if streamer.calls != 2 {
		t.Fatalf("expected 2 stream calls, got %d", streamer.calls)
	}
	if waits != 1 {
		t.Fatalf("expected 1 wait call, got %d", waits)
	}
	if streamer.reopens != 1 {
		t.Fatalf("expected 1 reopen call for overflow, got %d", streamer.reopens)
	}
}

func TestStreamMicWithRetryOverflowReopens(t *testing.T) {
	streamer := &fakeStreamer{errs: []error{errors.New("Input overflowed"), nil}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	streamMicWithRetry(ctx, newCaptureGate(nil, nil, nil), streamer, bytes.NewBuffer(nil), func(_ time.Duration) {}, func(string, ...any) {}, nil)

	if streamer.reopens != 1 {
		t.Fatalf("expected 1 reopen call for overflow, got %d", streamer.reopens)
	}
}

// TestStreamMicWithRetryRequiresRedBeforeEachReopen fails if either reconnect
// path starts microphone capture after the light refuses confirmation, or
// opens the closed device again without another confirmation. The device is
// closed before the wait and again when the light refuses; the loop then opens
// it again under a new confirmation instead of streaming the closed device.
func TestStreamMicWithRetryRequiresRedBeforeEachReopen(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "overflow", err: errors.New("Input overflowed")},
		{name: "device error", err: errors.New("device disconnected")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			capture := newCaptureGate(nil, nil, nil)
			var confirmations int
			capture.beforeMicStart = func() error {
				confirmations++
				if confirmations == 2 {
					cancel()
				}
				return errors.New("recording light stayed off")
			}
			streamer := &fakeStreamer{errs: []error{tc.err}}
			streamMicWithRetry(
				ctx,
				capture,
				streamer,
				bytes.NewBuffer(nil),
				func(time.Duration) {},
				func(string, ...any) {},
				nil,
			)
			if streamer.reopens != 0 {
				t.Fatalf("microphone reopened %d times after red confirmation failed", streamer.reopens)
			}
			if confirmations != 2 {
				t.Fatalf("red confirmations = %d, want 2", confirmations)
			}
			if streamer.closes != 2 {
				t.Fatalf("microphone closes after red confirmation failed = %d, want 2: the stream error and the refused reconnect each release the input device", streamer.closes)
			}
			if streamer.calls != 1 {
				t.Fatalf("stream calls = %d, want 1: a refused reconnect leaves the device closed, and the loop opens it again rather than stream it", streamer.calls)
			}
		})
	}
}

// TestStreamMicWithRetryDoesNotStartWithoutRed fails if a resumed microphone
// opens after its red confirmation refuses capture.
func TestStreamMicWithRetryDoesNotStartWithoutRed(t *testing.T) {
	capture := newCaptureGate(nil, nil, nil)
	capture.Pause()
	mic := newScriptedMic()
	confirmed := make(chan struct{})
	capture.beforeMicStart = func() error {
		close(confirmed)
		return errors.New("recording light stayed off")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		streamMicWithRetry(ctx, capture, mic, bytes.NewBuffer(nil), func(time.Duration) {
			cancel()
		}, func(string, ...any) {}, nil)
	}()
	t.Cleanup(func() {
		cancel()
		close(mic.chunks)
		<-done
	})

	mic.expectEvents(t, "close")
	capture.Resume()
	select {
	case <-confirmed:
	case <-time.After(testWait):
		t.Fatal("timed out waiting for red confirmation")
	}
	select {
	case <-done:
	case <-time.After(testWait):
		t.Fatal("mic loop did not stop after refused red confirmation")
	}
	mic.expectNoEvents(t)
}

// TestStreamMicWithRetryReleasesRedHoldAfterEveryStart fails if successful
// Open or Reopen paths leave the matching confirmation hold set.
func TestStreamMicWithRetryReleasesRedHoldAfterEveryStart(t *testing.T) {
	t.Run("resume open", func(t *testing.T) {
		capture := newCaptureGate(nil, nil, nil)
		capture.Pause()
		mic := newScriptedMic()
		var afterCalls int
		ctx, cancel := context.WithCancel(context.Background())
		var closeChunks sync.Once
		stop := func() {
			cancel()
			closeChunks.Do(func() { close(mic.chunks) })
		}
		mic.onStream = stop
		capture.afterMicStart = func() { afterCalls++ }
		done := make(chan struct{})
		go func() {
			defer close(done)
			streamMicWithRetry(ctx, capture, mic, bytes.NewBuffer(nil), func(time.Duration) {}, func(string, ...any) {}, nil)
		}()
		t.Cleanup(func() {
			stop()
			<-done
		})

		mic.expectEvents(t, "close")
		capture.Resume()
		mic.expectEvents(t, "open")
		<-done
		if afterCalls != 1 {
			t.Fatalf("red-hold releases after Open = %d, want 1", afterCalls)
		}
	})

	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "overflow reopen", err: errors.New("Input overflowed")},
		{name: "device-error reopen", err: errors.New("device disconnected")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := newCaptureGate(nil, nil, nil)
			var afterCalls int
			capture.afterMicStart = func() { afterCalls++ }
			streamer := &fakeStreamer{errs: []error{tc.err, nil}}
			streamMicWithRetry(context.Background(), capture, streamer, bytes.NewBuffer(nil), func(time.Duration) {}, func(string, ...any) {}, nil)
			if afterCalls != 1 {
				t.Fatalf("red-hold releases after Reopen = %d, want 1", afterCalls)
			}
		})
	}
}

func TestStreamMicWithRetryRetriesDeviceError(t *testing.T) {
	streamer := &fakeStreamer{errs: []error{errors.New("device disconnected"), nil}}
	var waits []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	streamMicWithRetry(ctx, newCaptureGate(nil, nil, nil), streamer, bytes.NewBuffer(nil), func(d time.Duration) {
		waits = append(waits, d)
	}, func(string, ...any) {}, nil)

	if streamer.calls != 2 {
		t.Fatalf("expected 2 stream calls, got %d", streamer.calls)
	}
	if streamer.reopens != 1 {
		t.Fatalf("expected 1 reopen call, got %d", streamer.reopens)
	}
	if len(waits) != 1 || waits[0] != time.Second {
		t.Fatalf("expected 1 wait of 1s, got %v", waits)
	}
}

func TestStreamMicWithRetryBacksOffOnReopenFailure(t *testing.T) {
	streamer := &fakeStreamer{
		errs:       []error{errors.New("ENODEV"), errors.New("ENODEV"), errors.New("ENODEV")},
		reopenErrs: []error{errors.New("no device"), errors.New("no device"), errors.New("no device")},
	}
	var waits []time.Duration
	waitCount := make(chan struct{}, 10)
	ctx, cancel := context.WithCancel(context.Background())

	go func() {
		for i := 0; i < 3; i++ {
			<-waitCount
		}
		cancel()
	}()

	streamMicWithRetry(ctx, newCaptureGate(nil, nil, nil), streamer, bytes.NewBuffer(nil), func(d time.Duration) {
		waits = append(waits, d)
		waitCount <- struct{}{}
	}, func(string, ...any) {}, nil)

	if waits[0] != time.Second {
		t.Fatalf("expected first wait 1s, got %v", waits[0])
	}
	if waits[1] != 2*time.Second {
		t.Fatalf("expected second wait 2s, got %v", waits[1])
	}
	if waits[2] != 4*time.Second {
		t.Fatalf("expected third wait 4s, got %v", waits[2])
	}
}

func TestStreamMicWithRetryResetsBackoffOnSuccessfulReopen(t *testing.T) {
	streamer := &fakeStreamer{
		errs:       []error{errors.New("err1"), errors.New("err2"), errors.New("err3"), nil},
		reopenErrs: []error{errors.New("no device"), nil, nil},
	}
	var waits []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	streamMicWithRetry(ctx, newCaptureGate(nil, nil, nil), streamer, bytes.NewBuffer(nil), func(d time.Duration) {
		waits = append(waits, d)
	}, func(string, ...any) {}, nil)

	// err1 → close, 1s wait, reopen fails → the closed device fails its stream
	// → close, 2s wait, reopen succeeds (reset) → err2 → 1s wait, reopen
	// succeeds → err3 → 1s wait, reopen succeeds → nil. The loop closes the
	// device before each wait, so a failed reopen leaves it closed.
	if len(waits) != 4 {
		t.Fatalf("expected 4 waits, got %d: %v", len(waits), waits)
	}
	if waits[0] != time.Second {
		t.Fatalf("expected first wait 1s, got %v", waits[0])
	}
	if waits[1] != 2*time.Second {
		t.Fatalf("expected second wait 2s, got %v", waits[1])
	}
	if waits[2] != time.Second || waits[3] != time.Second {
		t.Fatalf("expected the waits after a reopen that worked to be 1s (reset), got %v", waits[2:])
	}
}

func TestStreamMicWithRetryBroadcastsReconnectAndConnected(t *testing.T) {
	hub := server.NewHub()
	ch := hub.Subscribe()
	defer hub.Unsubscribe(ch)

	streamer := &fakeStreamer{errs: []error{errors.New("device disconnected"), nil}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	streamMicWithRetry(ctx, newCaptureGate(nil, nil, nil), streamer, bytes.NewBuffer(nil), func(time.Duration) {}, func(string, ...any) {}, hub)

	var statuses []string
	deadline := time.After(time.Second)
	for len(statuses) < 3 {
		select {
		case msg := <-ch:
			var payload map[string]any
			if err := json.Unmarshal(msg, &payload); err != nil {
				t.Fatalf("unmarshal failed: %v", err)
			}
			if payload["type"] != "component_status" || payload["component"] != "mic" {
				continue
			}
			status, ok := payload["status"].(string)
			if !ok {
				t.Fatalf("expected string status, got %#v", payload["status"])
			}
			statuses = append(statuses, status)
		case <-deadline:
			t.Fatalf("timeout waiting for mic status events, got %v", statuses)
		}
	}

	want := []string{"error", "reconnecting", "connected"}
	for i, status := range want {
		if statuses[i] != status {
			t.Fatalf("expected statuses %v, got %v", want, statuses)
		}
	}
}

func immediateAfter(time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	ch <- time.Now()
	return ch
}

func oneShotAfter() func(time.Duration) <-chan time.Time {
	fired := false
	return func(time.Duration) <-chan time.Time {
		if fired {
			return make(chan time.Time)
		}
		fired = true
		ch := make(chan time.Time, 1)
		ch <- time.Now()
		return ch
	}
}

// alreadyBooted is a booted channel for start-up that has sent its statuses.
func alreadyBooted() <-chan struct{} {
	booted := make(chan struct{})
	close(booted)
	return booted
}

// TestPausedStartOpensNoInputDeviceUntilResume fails if an instance that
// starts paused opens the input device before someone resumes it: an open
// capture stream holds the microphone, which a test instance on the Pi would
// then take from the recorder, although the pause means it must not record.
func TestPausedStartOpensNoInputDeviceUntilResume(t *testing.T) {
	capture := newCaptureGate(nil, nil, nil)
	capture.Pause()
	opened := make(chan bool, 4) // each attempt's atBoot
	var loops sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		if !joinMicLoops(&loops, testWait) {
			t.Error("microphone start-up still running after shutdown")
		}
	})

	deferred, _ := startMicrophone(ctx, &loops, capture, alreadyBooted(), func(atBoot bool) error {
		opened <- atBoot
		return nil
	}, func() { t.Error("the start-up retried, but no attempt failed") })
	select {
	case atBoot := <-opened:
		t.Fatalf("an instance started paused opened the input device before resume (atBoot=%t), want none until resume", atBoot)
	case <-time.After(50 * time.Millisecond):
	}
	if !deferred {
		t.Error("startMicrophone did not report that the start waits for resume, so the start-up status would not say the microphone is closed")
	}

	capture.Resume()
	select {
	case atBoot := <-opened:
		if atBoot {
			t.Error("the start after resume wrote the start-up status, which only the boot start may write")
		}
	case <-time.After(testWait):
		t.Fatal("resume did not open the input device")
	}
}

// TestUnpausedStartOpensTheInputDeviceAtOnce is the control: an instance that
// starts unpaused opens the input device before startMicrophone returns, and
// reports into the start-up status.
func TestUnpausedStartOpensTheInputDeviceAtOnce(t *testing.T) {
	var loops sync.WaitGroup
	var attempts []bool
	deferred, err := startMicrophone(context.Background(), &loops, newCaptureGate(nil, nil, nil), alreadyBooted(), func(atBoot bool) error {
		attempts = append(attempts, atBoot)
		return nil
	}, func() { t.Error("the start-up retried, but no attempt failed") })
	if deferred || err != nil || len(attempts) != 1 || !attempts[0] {
		t.Fatalf("unpaused start: deferred=%t err=%v attempts(atBoot)=%v, want deferred=false, no error and one boot attempt", deferred, err, attempts)
	}
	if !joinMicLoops(&loops, testWait) {
		t.Fatal("a start that succeeded left a start-up goroutine running")
	}
}

// TestDeferredMicStartWaitsForTheStartUpStatus fails if a start that waits
// for resume, or a start-up retry, runs before start-up has sent its
// component statuses. A power-button resume can come during start-up; its
// start reports the microphone and Deepgram connected, and the start-up
// statuses sent after it (paused) would then stand for every page that
// connects later, while the unit records.
func TestDeferredMicStartWaitsForTheStartUpStatus(t *testing.T) {
	for _, tc := range []struct {
		name     string
		paused   bool
		startErr error
	}{
		{name: "resume during start-up", paused: true},
		{name: "retry after the boot start failed", startErr: errors.New("initialize portaudio: no device")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := newCaptureGate(nil, nil, nil)
			if tc.paused {
				capture.Pause()
			}
			ran := make(chan string, 4)
			booted := make(chan struct{})
			var loops sync.WaitGroup
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(func() {
				cancel()
				if !joinMicLoops(&loops, testWait) {
					t.Error("microphone start-up still running after shutdown")
				}
			})
			_, _ = startMicrophone(ctx, &loops, capture, booted, func(atBoot bool) error {
				if atBoot {
					return tc.startErr
				}
				ran <- "start"
				return nil
			}, func() { ran <- "retry" })
			capture.Resume()
			waitOpen(t, capture)
			select {
			case got := <-ran:
				t.Fatalf("the background %s ran before start-up sent its statuses", got)
			case <-time.After(50 * time.Millisecond):
			}

			close(booted)
			select {
			case <-ran:
			case <-time.After(testWait):
				t.Fatal("the background start-up did not run once start-up sent its statuses")
			}
		})
	}
}

// TestDeferredMicStartEndsTheResumeWindow fails if a paused start, run on
// resume, does not end the resume's resuming state once it has finished,
// whether it opened the microphone and connected Deepgram, or failed.
func TestDeferredMicStartEndsTheResumeWindow(t *testing.T) {
	for _, tc := range []struct {
		name     string
		startErr error
	}{
		{name: "started"},
		{name: "start failed", startErr: errors.New("microphone unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := newCaptureGate(nil, nil, nil)
			capture.Pause()
			var loops sync.WaitGroup
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(func() {
				cancel()
				if !joinMicLoops(&loops, testWait) {
					t.Error("microphone start-up still running after shutdown")
				}
			})
			_, _ = startMicrophone(ctx, &loops, capture, alreadyBooted(), func(bool) error { return tc.startErr }, func() {})
			capture.Resume()
			waitOpen(t, capture)
			waitMicHold(t, capture, "")
		})
	}
}

// TestBootMicStartEndsTheResumeWindow fails if a pause and a resume that land
// while the boot start runs leave capture resuming once that start has
// finished, whether it opened the microphone or failed: capture would report
// resuming for the stall limit, also while the unit records.
func TestBootMicStartEndsTheResumeWindow(t *testing.T) {
	for _, tc := range []struct {
		name     string
		startErr error
	}{
		{name: "started"},
		{name: "start failed", startErr: errors.New("microphone unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := newCaptureGate(nil, nil, nil)
			var loops sync.WaitGroup
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(func() {
				cancel()
				if !joinMicLoops(&loops, testWait) {
					t.Error("microphone start-up still running after shutdown")
				}
			})
			deferred, _ := startMicrophone(ctx, &loops, capture, alreadyBooted(), func(atBoot bool) error {
				if !atBoot {
					t.Error("a start ran after the boot start, which no pause cancelled")
				}
				capture.Pause() // during the boot scan
				capture.Resume()
				opened, stop := context.WithTimeout(ctx, testWait)
				defer stop()
				if !capture.waitResumed(opened) {
					t.Error("the gate did not open after the resume")
				}
				return tc.startErr
			}, func() {})
			if deferred {
				t.Fatal("the boot start was deferred, but the gate was open")
			}
			if got := capture.MicHold(); got != "" {
				t.Fatalf("mic hold once the boot start returned = %q, want none", got)
			}
		})
	}
}

// TestRetryMicStartupEndsTheResumeWindow fails if a start-up retry that runs
// after a resume does not end the resume's resuming state with its attempt,
// whether the attempt worked or failed.
func TestRetryMicStartupEndsTheResumeWindow(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "started"},
		{name: "failed", err: errors.New("microphone unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := newCaptureGate(nil, nil, nil)
			capture.Pause()
			capture.Resume()
			waitOpen(t, capture)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			retryMicStartup(ctx, time.Second, oneShotAfter(), capture, nil, func() error { return tc.err }, func(error) { cancel() }, nil)
			if got := capture.MicHold(); got != "" {
				t.Fatalf("mic hold after the retry's attempt = %q, want none", got)
			}
		})
	}
}

// TestRetryMicStartupWaitsForResume fails if a microphone start retry that
// comes due while capture is paused opens the input device before resume.
func TestRetryMicStartupWaitsForResume(t *testing.T) {
	capture := newCaptureGate(nil, nil, nil)
	capture.Pause()
	started := make(chan struct{}, 1)
	done := goDone(func() {
		retryMicStartup(context.Background(), time.Second, oneShotAfter(), capture, nil, func() error {
			started <- struct{}{}
			return nil
		}, nil, nil)
	})
	select {
	case <-started:
		t.Fatal("a retry due while capture is paused opened the input device before resume")
	case <-time.After(50 * time.Millisecond):
	}

	capture.Resume()
	select {
	case <-started:
	case <-time.After(testWait):
		t.Fatal("resume did not let the retry open the input device")
	}
	if !returnedWithin(done, testWait) {
		t.Fatal("retry still running after a start that succeeded")
	}
}

func TestRetryMicStartupRetriesUntilSuccess(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var retries int
	var attempts int
	var failures int
	succeeded := false
	errSequence := []error{errors.New("no mic"), nil}

	retryMicStartup(
		ctx,
		time.Second,
		immediateAfter,
		newCaptureGate(nil, nil, nil),
		func() { retries++ },
		func() error {
			attempts++
			err := errSequence[0]
			errSequence = errSequence[1:]
			return err
		},
		func(error) { failures++ },
		func() { succeeded = true },
	)

	if retries != 2 {
		t.Fatalf("expected 2 retry notifications, got %d", retries)
	}
	if attempts != 2 {
		t.Fatalf("expected 2 start attempts, got %d", attempts)
	}
	if failures != 1 {
		t.Fatalf("expected 1 failure callback, got %d", failures)
	}
	if !succeeded {
		t.Fatal("expected success callback")
	}
}

func TestRetryMicStartupStopsOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	var attempts int
	var failures int

	retryMicStartup(
		ctx,
		time.Second,
		oneShotAfter(),
		newCaptureGate(nil, nil, nil),
		nil,
		func() error {
			attempts++
			return errors.New("still unavailable")
		},
		func(error) {
			failures++
			cancel()
		},
		nil,
	)

	if attempts != 1 {
		t.Fatalf("expected 1 attempt before cancellation, got %d", attempts)
	}
	if failures != 1 {
		t.Fatalf("expected 1 failure callback before cancellation, got %d", failures)
	}
}

// Shutdown that arrives as the retry interval ends (both are ready together, or
// shutdown lands just after the tick) stops the retry before it starts the
// microphone: start re-initializes PortAudio and opens and starts a device,
// which must not happen once shutdown has begun.
func TestRetryMicStartupDoesNotStartTheMicAfterShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := false
	retryMicStartup(
		ctx,
		time.Second,
		oneShotAfter(),
		newCaptureGate(nil, nil, nil),
		cancel, // shutdown begins as the retry fires
		func() error {
			started = true
			return nil
		},
		nil,
		nil,
	)
	if started {
		t.Fatal("the microphone was started after shutdown began")
	}
}

func TestStartMicMonitoringUsesRecorderWhenDownstreamMissing(t *testing.T) {
	recorder := audio.NewRecorder(t.TempDir())
	streamer := &fakeStreamer{}

	original := streamMicLoopStarter
	t.Cleanup(func() {
		streamMicLoopStarter = original
	})

	var capturedWriter io.Writer
	var capturedGate *captureGate
	streamMicLoopStarter = func(_ context.Context, _ *sync.WaitGroup, gotCapture *captureGate, gotStreamer micStreamer, writer io.Writer, _ func(time.Duration), _ func(string, ...any), _ *server.Hub) {
		if gotStreamer != streamer {
			t.Fatalf("expected streamer %p, got %p", streamer, gotStreamer)
		}
		capturedGate = gotCapture
		capturedWriter = writer
	}

	capture := newCaptureGate(nil, nil, nil)
	startMicMonitoring(context.Background(), &sync.WaitGroup{}, capture, streamer, recorder, nil, nil, func(time.Duration) {}, func(string, ...any) {}, nil)

	if capturedGate != capture {
		t.Fatal("mic loop did not get the app's capture gate, so pausing would not reach it")
	}
	if capturedWriter == nil {
		t.Fatal("expected monitoring writer to be created")
	}
	if _, err := capturedWriter.Write([]byte{1, 2, 3, 4}); err != nil {
		t.Fatalf("expected writer to accept audio bytes, got %v", err)
	}
}

// Every mic loop runs in the group shutdown waits for, so shutdown can wait
// for it to end before it stops the device and terminates PortAudio.
func TestMicLoopRunsInTheShutdownGroup(t *testing.T) {
	var loops sync.WaitGroup
	mic := newScriptedMic()
	ctx, cancel := context.WithCancel(context.Background())
	startMicMonitoring(ctx, &loops, newCaptureGate(nil, nil, nil), mic, audio.NewRecorder(t.TempDir()), nil, nil, func(time.Duration) {}, func(string, ...any) {}, nil)
	mic.expectEvents(t, "stream")

	if joinMicLoops(&loops, 50*time.Millisecond) {
		t.Error("shutdown would not wait for the running mic loop")
	}
	cancel()
	close(mic.chunks)
	if !joinMicLoops(&loops, testWait) {
		t.Fatal("mic loop not joined after shutdown")
	}
}

// GET /api/status reports the raw recordings the app keeps from a cache
// refreshed in the background (keptRecordings.census), so a stuck disk or a
// hung recording write cannot hang the status. The warning size is a tenth of
// the audio budget.
func TestRefreshKeptRawRecordings(t *testing.T) {
	runParallel(t)
	dir := t.TempDir()
	store := openKeptStore(t)
	started := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	keep := func(id string, size int) {
		t.Helper()
		if err := store.CreateSession(id, started); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RecoverStaleSessions(dir, ""); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, id+".pcm"), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	keep("20261106100000", 3000)
	kept := newKeptRecordings(store, audio.NewRecorder(dir), dir, nil, nil)
	var cache atomic.Pointer[server.KeptRawRecordings]
	ctx, cancel := context.WithCancel(context.Background())
	refreshed := goDone(func() {
		refreshKeptRawRecordings(ctx, directBackground{}, kept, func() int { return 10 }, &cache, 10*time.Millisecond)
	})
	t.Cleanup(func() {
		cancel()
		<-refreshed
	})
	waitCached := func(want server.KeptRawRecordings) {
		t.Helper()
		for deadline := time.Now().Add(testWait); ; time.Sleep(time.Millisecond) {
			if got := cache.Load(); got != nil && reflect.DeepEqual(*got, want) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("cached kept raw recordings = %+v, want %+v", cache.Load(), want)
			}
		}
	}

	waitCached(server.KeptRawRecordings{Count: 1, Bytes: 3000, Unsaved: 1, WarnBytes: 10 * 1024 * 1024 / 10})
	keep("20261106110000", 1000)
	waitCached(server.KeptRawRecordings{Count: 2, Bytes: 4000, Unsaved: 2, WarnBytes: 10 * 1024 * 1024 / 10})

	cancel()
	if !returnedWithin(refreshed, testWait) {
		t.Fatal("refresh still running after shutdown")
	}
}

// The kept raw recordings warning starts at a tenth of the audio budget. No
// budget wraps it: from 2^43 MB the budget in bytes went negative, so any
// kept recording raised the warning. With no budget (0) it warns at once:
// nothing removes kept recordings.
func TestKeptRawWarningSizeNeverWraps(t *testing.T) {
	runParallel(t)
	if strconv.IntSize < 64 {
		t.Skip("budgets past 2^31 MB need a 64-bit int")
	}
	// runPasses runs refreshKeptRawRecordings' first pass at once, through
	// directBackground, which runs it whatever the context, and returns once
	// the context has ended: on ended the call is that one pass, run here,
	// and the test waits for the pass, not for a time. Run in the background
	// under testWait, the store's migration came inside the wait, and on a
	// loaded machine it alone outran the bound. The pass only reads the
	// store, so one store serves every budget.
	kept := newKeptRecordings(openKeptStore(t), audio.NewRecorder(t.TempDir()), t.TempDir(), nil, nil)
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		budgetMB int64
		want     int64
	}{
		{budgetMB: 10, want: 10 * 1024 * 1024 / 10},
		{budgetMB: 1 << 40, want: (1 << 60) / 10},
		{budgetMB: 1 << 43, want: math.MaxInt64 / 10},
		{budgetMB: math.MaxInt64, want: math.MaxInt64 / 10},
		{budgetMB: 0, want: 0},
	} {
		var cache atomic.Pointer[server.KeptRawRecordings]
		refreshKeptRawRecordings(ended, directBackground{}, kept, func() int { return int(tc.budgetMB) }, &cache, time.Hour)
		got := cache.Load()
		if got == nil {
			t.Fatal("kept raw recordings never cached")
		}
		if got.WarnBytes != tc.want {
			t.Errorf("a %d MB budget warns from %d bytes, want %d", tc.budgetMB, got.WarnBytes, tc.want)
		}
	}
}

func TestParseStoredStructuredSummaryWithJSONStringSpeakers(t *testing.T) {
	raw := `{"title":"Nine-hour deadline task triage and QA alignment","summary":"## BLUF\nThe team is urgently prioritizing task unblocking.","speakers":"{\"0\":{\"name\":\"Santa\",\"confidence\":\"mentioned\"}}"}`

	title, summaryText, speakerNames, err := parseStoredStructuredSummary(raw)
	if err != nil {
		t.Fatalf("parseStoredStructuredSummary returned error: %v", err)
	}
	if title != "Nine-hour deadline task triage and QA alignment" {
		t.Fatalf("unexpected title: %q", title)
	}
	if summaryText != "## BLUF\nThe team is urgently prioritizing task unblocking." {
		t.Fatalf("unexpected summary: %q", summaryText)
	}

	var speakers map[string]repairSpeakerMetadata
	if err := json.Unmarshal([]byte(speakerNames), &speakers); err != nil {
		t.Fatalf("speaker names not valid JSON: %v", err)
	}
	if speakers["0"].Name != "Santa" || speakers["0"].Confidence != "mentioned" {
		t.Fatalf("unexpected speakers: %#v", speakers)
	}
}

func TestParseStoredStructuredSummaryWithObjectSpeakers(t *testing.T) {
	raw := `{"title":"Q2 roadmap alignment","summary":"## BLUF\nRoadmap aligned.","speakers":{"1":{"name":"Ben","confidence":"mentioned"}}}`

	title, summaryText, speakerNames, err := parseStoredStructuredSummary(raw)
	if err != nil {
		t.Fatalf("parseStoredStructuredSummary returned error: %v", err)
	}
	if title != "Q2 roadmap alignment" {
		t.Fatalf("unexpected title: %q", title)
	}
	if summaryText != "## BLUF\nRoadmap aligned." {
		t.Fatalf("unexpected summary: %q", summaryText)
	}
	if speakerNames != `{"1":{"name":"Ben","confidence":"mentioned"}}` {
		t.Fatalf("unexpected speakerNames: %s", speakerNames)
	}
}
