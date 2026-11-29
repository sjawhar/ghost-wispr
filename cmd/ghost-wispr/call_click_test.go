package main

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// clickStream is the speaker's stream in call-click's tests: a device at
// 48 kHz that plays in real time on a fake clock (each write moves the clock
// by its frame's length), and whose delay, while it runs, is the test's.
// Delay gives that delay only once the device holds its buffer, 80 ms, and
// has started, as ALSA's does; before, it fails. It keeps every sample
// written and the clock when the click's frame was written. No audio reaches
// a device.
type clickStream struct {
	delay time.Duration

	mu       sync.Mutex
	clock    time.Time
	device   string
	opens    int
	samples  []int16
	clickAt  time.Time // the clock when the first frame with sound came; zero before
	closed   bool
	closedAt int // samples written when it closed
}

const clickStreamRate = 48000

func (s *clickStream) open(device string) (audio.PlaybackStream, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.device = device
	s.opens++
	return s, clickStreamRate, nil
}

func (s *clickStream) now() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clock
}

func (s *clickStream) Write(frame []int16) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clickAt.IsZero() {
		for _, v := range frame {
			if v != 0 {
				s.clickAt = s.clock
				break
			}
		}
	}
	s.samples = append(s.samples, frame...)
	s.clock = s.clock.Add(time.Duration(len(frame)) * time.Second / clickStreamRate)
	return nil
}

func (s *clickStream) Delay() (time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.samples) < clickStreamRate*80/1000 {
		return 0, fmt.Errorf("the PCM does not run: it holds %d frames", len(s.samples))
	}
	return s.delay, nil
}

func (s *clickStream) Drop() (int, error) { return 0, nil }

func (s *clickStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed, s.closedAt = true, len(s.samples)
	return nil
}

// noDelayStream is a speaker stream that cannot tell its delay, as
// PortAudio's.
type noDelayStream struct{ closed bool }

func (s *noDelayStream) Write([]int16) error { return nil }
func (s *noDelayStream) Drop() (int, error)  { return 0, nil }
func (s *noDelayStream) Close() error        { s.closed = true; return nil }

// TestCallClickLogsItsPlayTimeFromTheALSADelay fails if ghost-wispr
// call-click, on a speaker whose delay is 37 ms, does not print one line,
// CALL-CLICK played_at_us=<Unix µs>, with the time of the click's write plus
// that delay; if the click is not that write's first sample, after at least
// 100 ms of silence (the quiet tools/callprobe's click finder needs before a
// click) and once the device runs; or if the stream closes before the click
// has left the speaker, its delay after the write, which a close would
// drop.
func TestCallClickLogsItsPlayTimeFromTheALSADelay(t *testing.T) {
	configPath := playSoundUnit(t, "speaker_enabled: true\nspeaker_device: J75\n")
	start := time.Date(2026, 11, 28, 15, 0, 0, 0, time.UTC)
	stream := &clickStream{delay: 37 * time.Millisecond, clock: start}
	var stdout, stderr cliOutput
	code := runCallClickCommand([]string{"call-click"}, configPath, stream.open, stream.now, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q; want 0", code, stderr.String())
	}
	if stream.opens != 1 || stream.device != "J75" || !stream.closed {
		t.Fatalf("the stream opened %d times on %q, closed %v; want once, on J75, and closed", stream.opens, stream.device, stream.closed)
	}
	first := -1
	for i, v := range stream.samples {
		if v != 0 {
			first = i
			break
		}
	}
	if first < 0 || stream.clickAt.IsZero() {
		t.Fatalf("%d samples written, all silent; want a click", len(stream.samples))
	}
	if lead := time.Duration(first) * time.Second / clickStreamRate; lead < 100*time.Millisecond {
		t.Errorf("the click came after %v of silence, want at least 100 ms", lead)
	}
	if at := stream.clickAt.Sub(start); time.Duration(first)*time.Second/clickStreamRate != at {
		t.Errorf("the click is not its write's first sample: sample %d, written at %v", first, at)
	}
	tail := time.Duration(stream.closedAt-first) * time.Second / clickStreamRate
	if tail < 37*time.Millisecond+10*time.Millisecond {
		t.Errorf("the stream closed %v after the click's first sample, before its delay of 37 ms and the click had played", tail)
	}
	want := fmt.Sprintf("CALL-CLICK played_at_us=%d\n", stream.clickAt.Add(37*time.Millisecond).UnixMicro())
	if got := stdout.String(); got != want {
		t.Errorf("printed %q, want %q: the click's write at %v plus the 37 ms delay", got, want, stream.clickAt.Sub(start))
	}
}

// TestCallClickRefusesWithoutASpeakerOrItsDelay fails if call-click opens
// the speaker for an argument it does not take, or does not answer it with
// its usage and exit 2; or if it prints a time, rather than exit 1 with why,
// with speaker_enabled false or on a stream that cannot tell its delay.
func TestCallClickRefusesWithoutASpeakerOrItsDelay(t *testing.T) {
	run := func(args []string, configPath string, open func(string) (audio.PlaybackStream, int, error), now func() time.Time) cliRun {
		var stdout, stderr cliOutput
		code := runCallClickCommand(args, configPath, open, now, &stdout, &stderr)
		return cliRun{stdout: stdout.String(), stderr: stderr.String(), code: code}
	}
	stream := &clickStream{delay: 37 * time.Millisecond}
	got := run([]string{"call-click", "now"}, playSoundUnit(t, "speaker_enabled: true\n"), stream.open, stream.now)
	if got.code != 2 || stream.opens != 0 || !strings.Contains(got.stderr, callClickUsage) || got.stdout != "" {
		t.Errorf("call-click now: exit %d, %d opens, stderr %q; want 2, none and %q", got.code, stream.opens, got.stderr, callClickUsage)
	}
	got = run([]string{"call-click"}, playSoundUnit(t, "speaker_enabled: false\n"), stream.open, stream.now)
	if got.code != 1 || stream.opens != 0 || !strings.Contains(got.stderr, "speaker_enabled is false") || got.stdout != "" {
		t.Errorf("speaker_enabled false: exit %d, %d opens, stderr %q; want 1, none and that speaker_enabled is false", got.code, stream.opens, got.stderr)
	}
	silent := &noDelayStream{}
	open := func(string) (audio.PlaybackStream, int, error) { return silent, clickStreamRate, nil }
	got = run([]string{"call-click"}, playSoundUnit(t, "speaker_enabled: true\n"), open, time.Now)
	if got.code != 1 || !silent.closed || !strings.Contains(got.stderr, "delay") || got.stdout != "" {
		t.Errorf("a stream with no delay: exit %d, closed %v, stderr %q, stdout %q; want 1, closed, why, and no time", got.code, silent.closed, got.stderr, got.stdout)
	}
}
