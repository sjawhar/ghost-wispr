package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/tts"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

type readbackSynth struct{ started chan struct{} }

func (s readbackSynth) Synthesize(_ context.Context, req tts.SpeechRequest) (*tts.SpeechResponse, error) {
	close(s.started)
	pcm := make([]byte, 4800*2)
	for i := 0; i < len(pcm); i += 2 {
		binary.LittleEndian.PutUint16(pcm[i:], 12000)
	}
	return &tts.SpeechResponse{Audio: pcm, Format: audio.AudioFormat{SampleRate: 24000, Channels: 1, Encoding: audio.EncodingPCM16}}, nil
}

type readbackStream struct {
	mu      sync.Mutex
	samples []int16
	started chan struct{}
	once    sync.Once
	gate    chan struct{}
}

func (s *readbackStream) Write(p []int16) error {
	s.once.Do(func() { close(s.started); <-s.gate })
	s.mu.Lock()
	s.samples = append(s.samples, p...)
	s.mu.Unlock()
	time.Sleep(time.Duration(len(p)) * time.Second / 24000)
	return nil
}
func (*readbackStream) Drop() (int, error)            { return 0, nil }
func (*readbackStream) Close() error                  { return nil }
func (*readbackStream) Delay() (time.Duration, error) { return 0, nil }

// Fails if Say waits for the previous owner's speech end, or returns before
// the sentence's samples have reached the stream.
func TestReadbackCompletesWithVoiceAlreadyQueued(t *testing.T) {
	runParallel(t)
	stream := &readbackStream{started: make(chan struct{}), gate: make(chan struct{})}
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return stream, 24000, nil }})
	t.Cleanup(func() { _ = out.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	voice := out.Begin(audio.InputVoice, "old voice")
	if err := voice.WriteAll(ctx, make([]byte, 9600), audio.AudioFormat{SampleRate: 24000, Channels: 1, Encoding: audio.EncodingPCM16}); err != nil {
		t.Fatal(err)
	}
	<-stream.started
	synthStarted := make(chan struct{})
	s := &readbackSpeaker{provider: readbackSynth{started: synthStarted}, output: out}
	done := make(chan error, 1)
	go func() { _, err := s.Say(ctx, "hello"); done <- err }()
	<-synthStarted
	close(stream.gate)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("readback did not finish behind queued voice")
	}
	stream.mu.Lock()
	defer stream.mu.Unlock()
	found := 0
	for _, sample := range stream.samples {
		if sample > 1000 {
			found++
		}
	}
	if found < 4500 {
		t.Fatalf("Say returned after %d of 4800 sentence samples", found)
	}
}

// bufferedReadbackStream models a device that accepts up to 150 ms ahead of
// its speaker. The last sentence sample's playback time is tracked separately
// from its Write return, so the regression detects an early Say return.
type bufferedReadbackStream struct {
	mu                      sync.Mutex
	capacity                time.Duration
	until, sentenceEnd      time.Time
	sentenceSamples         int
	accepted                chan struct{}
	first                   chan struct{}
	gate                    chan struct{}
	firstOnce, acceptedOnce sync.Once
}

func (s *bufferedReadbackStream) bufferDuration() time.Duration {
	if s.capacity == 0 {
		return 150 * time.Millisecond
	}
	return s.capacity
}
func (s *bufferedReadbackStream) BufferFrames() int {
	return int(s.bufferDuration() * 24000 / time.Second)
}
func (s *bufferedReadbackStream) Delay() (time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return max(time.Until(s.until), 0), nil
}
func (s *bufferedReadbackStream) Write(frame []int16) error {
	s.firstOnce.Do(func() {
		close(s.first)
		<-s.gate
		s.mu.Lock()
		s.until = time.Now().Add(s.bufferDuration())
		s.mu.Unlock()
	})
	duration := time.Duration(len(frame)) * time.Second / 24000
	for {
		s.mu.Lock()
		now := time.Now()
		if s.until.Before(now) {
			s.until = now
		}
		wait := s.until.Add(duration).Sub(now) - s.bufferDuration()
		if wait <= 0 {
			s.until = s.until.Add(duration)
			marked := 0
			for _, sample := range frame {
				if sample > 1000 {
					marked++
				}
			}
			s.sentenceSamples += marked
			if marked > 0 {
				s.sentenceEnd = s.until
			}
			if s.sentenceSamples >= 4800 {
				s.acceptedOnce.Do(func() { close(s.accepted) })
			}
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()
		time.Sleep(wait)
	}
}
func (s *bufferedReadbackStream) Drop() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	remaining := max(time.Until(s.until), 0)
	s.until = time.Now().Add(s.bufferDuration())
	return int(remaining * 24000 / time.Second), nil
}
func (*bufferedReadbackStream) Close() error { return nil }

// It runs alone, as on main: it reads the modeled 150 ms device 95 ms after
// the sentence reached it, and wants Say's end within 50 ms of the last
// sample's; beside other tests at load 34 the read came past the 150 ms
// (2026-12-15).
func TestReadbackWaitsForA150msDeviceWithQueuedVoice(t *testing.T) {
	stream := &bufferedReadbackStream{accepted: make(chan struct{}), first: make(chan struct{}), gate: make(chan struct{})}
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return stream, 24000, nil }})
	var release sync.Once
	releaseGate := func() { release.Do(func() { close(stream.gate) }) }
	t.Cleanup(func() { releaseGate(); _ = out.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	base := monoclock.Now()
	old := out.Begin(audio.InputVoice, "old voice")
	if err := old.WriteAll(ctx, make([]byte, 9600), audio.AudioFormat{SampleRate: 24000, Channels: 1, Encoding: audio.EncodingPCM16}); err != nil {
		t.Fatal(err)
	}
	<-stream.first
	oldDone := make(chan error, 1)
	go func() {
		oldDone <- old.WriteAll(ctx, make([]byte, 1920), audio.AudioFormat{SampleRate: 24000, Channels: 1, Encoding: audio.EncodingPCM16})
	}()
	synthStarted := make(chan struct{})
	speaker := &readbackSpeaker{provider: readbackSynth{started: synthStarted}, output: out}
	type result struct {
		ended monoclock.Stamp
		err   error
	}
	done := make(chan result, 1)
	go func() { ended, err := speaker.Say(ctx, "hello"); done <- result{ended, err} }()
	<-synthStarted
	select {
	case err := <-oldDone:
		if !errors.Is(err, audio.ErrCancelled) {
			t.Fatalf("control: old queued voice was not cancelled: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("old voice was not cancelled while the device was blocked")
	}
	releaseGate()
	select {
	case <-stream.accepted:
	case <-ctx.Done():
		t.Fatal("sentence never reached the device")
	}
	// The control proves the modeled device still holds sentence samples
	// beyond the old 80 ms assumption.
	time.Sleep(95 * time.Millisecond)
	stream.mu.Lock()
	due := stream.sentenceEnd
	count := stream.sentenceSamples
	stream.mu.Unlock()
	if count < 4800 || !time.Now().Before(due) {
		t.Fatalf("control: %d sentence samples, end %v is not pending", count, due)
	}
	select {
	case r := <-done:
		t.Fatalf("Say returned before the room heard the sentence: %+v", r)
	default:
	}
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatal(r.err)
		}
		if delta := r.ended.Wall.Sub(due); delta < 0 || delta > 50*time.Millisecond {
			t.Fatalf("window starts at %v, last frame at %v (difference %v)", r.ended, due, delta)
		}
		if r.ended.Mono == 0 || base.Mono == 0 {
			t.Fatal("audible end has no monotonic clock")
		}
		wallDelta := r.ended.Wall.Sub(base.Wall)
		monoDelta := time.Duration(r.ended.Mono - base.Mono)
		if difference := wallDelta - monoDelta; difference > 2*time.Millisecond || difference < -2*time.Millisecond {
			t.Fatalf("wall elapsed %v, monotonic elapsed %v", wallDelta, monoDelta)
		}
	case <-ctx.Done():
		t.Fatal("Say did not finish")
	}
}

func TestReadbackReturnsWhenItsPlaybackIsCancelled(t *testing.T) {
	runParallel(t)
	stream := &bufferedReadbackStream{accepted: make(chan struct{}), first: make(chan struct{}), gate: make(chan struct{})}
	close(stream.gate)
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return stream, 24000, nil }})
	t.Cleanup(func() { _ = out.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	speaker := &readbackSpeaker{provider: readbackSynth{started: make(chan struct{})}, output: out}
	done := make(chan error, 1)
	go func() { _, err := speaker.Say(ctx, "hello"); done <- err }()
	select {
	case <-stream.accepted:
	case <-ctx.Done():
		t.Fatal("readback did not reach the device")
	}
	time.Sleep(20 * time.Millisecond)
	out.Cancel(audio.InputVoice)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled sentence reported success")
		}
	case <-ctx.Done():
		t.Fatal("cancelled sentence did not return")
	}
}

func TestReadbackReturnsWhenContextEnds(t *testing.T) {
	runParallel(t)
	stream := &bufferedReadbackStream{accepted: make(chan struct{}), first: make(chan struct{}), gate: make(chan struct{})}
	close(stream.gate)
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return stream, 24000, nil }})
	t.Cleanup(func() { _ = out.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	speaker := &readbackSpeaker{provider: readbackSynth{started: make(chan struct{})}, output: out}
	done := make(chan error, 1)
	go func() { _, err := speaker.Say(ctx, "hello"); done <- err }()
	select {
	case <-stream.accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("readback did not reach the device")
	}
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled context reported success")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("context cancellation did not return")
	}
}

func TestReadbackReturnsWhenOutputCloses(t *testing.T) {
	runParallel(t)
	stream := &bufferedReadbackStream{accepted: make(chan struct{}), first: make(chan struct{}), gate: make(chan struct{})}
	close(stream.gate)
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return stream, 24000, nil }})
	t.Cleanup(func() { _ = out.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	speaker := &readbackSpeaker{provider: readbackSynth{started: make(chan struct{})}, output: out}
	done := make(chan error, 1)
	go func() { _, err := speaker.Say(ctx, "hello"); done <- err }()
	select {
	case <-stream.accepted:
	case <-ctx.Done():
		t.Fatal("readback did not reach the device")
	}
	time.Sleep(20 * time.Millisecond)
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("closed output reported success")
		}
	case <-ctx.Done():
		t.Fatal("closed output left Say waiting")
	}
}

type actReadbackSynth struct{ said chan string }

func (s *actReadbackSynth) Synthesize(_ context.Context, req tts.SpeechRequest) (*tts.SpeechResponse, error) {
	s.said <- req.Text
	pcm := make([]byte, 4800*2)
	for i := 0; i < len(pcm); i += 2 {
		binary.LittleEndian.PutUint16(pcm[i:], 12000)
	}
	return &tts.SpeechResponse{Audio: pcm, Format: audio.AudioFormat{SampleRate: 24000, Channels: 1, Encoding: audio.EncodingPCM16}}, nil
}

// The room says cancel 300 ms after its last sample but while Output still
// retains the sentence's history. The real runner must use the audible-end
// timestamp, not the later end-event delivery time.
func TestCancelAfterAudibleEndBeforeOutputEventCancelsAct(t *testing.T) {
	runParallel(t)
	// ctx is the exchange the act runs in, and ends only with the test. A
	// deadline on it would pause the act, or cancel the call before it ran,
	// once the setup ran long: the store's fsyncs on a busy disk took longer
	// than the 12 s this test once gave the whole run. Each wait has its own
	// bound, testWait from its start.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := conciergeStore(t)
	if err := store.CreateSession("meeting", time.Now()); err != nil {
		t.Fatal(err)
	}
	writes := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writes <- r.Method + " " + r.URL.Path
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"comment-1"}`))
	}))
	defer server.Close()
	client, err := dispatch.NewClient(server.URL, "test-token", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	stream := &bufferedReadbackStream{capacity: 1200 * time.Millisecond, accepted: make(chan struct{}), first: make(chan struct{}), gate: make(chan struct{})}
	close(stream.gate)
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return stream, 24000, nil }})
	t.Cleanup(func() { _ = out.Close() })
	// Keep the stream open so the end event waits for the full history,
	// leaving a visible gap after the sentence is audible.
	chime := out.Begin(audio.InputChime, nil)
	go func() {
		_ = chime.WriteAll(ctx, make([]byte, 24000*2*6), audio.AudioFormat{SampleRate: 24000, Channels: 1, Encoding: audio.EncodingPCM16})
	}()
	synth := &actReadbackSynth{said: make(chan string, 4)}
	speaker := &readbackSpeaker{provider: synth, output: out}
	told := make(chan string, 4)
	agents := &unitAgents{lifetime: &envoyLifetime{run: &envoyRun{session: &adapterSession{id: "pi"}}}}
	set := voiceFunctions(client, store, nil, nil, agents, speaker)
	set.SetActHooks(tools.ActHooks{Context: ctx, Tell: func(_ context.Context, text string) error { told <- text; return nil }})
	result := set.Run(ctx, tools.Call{ID: "call", Name: "comment", Args: json.RawMessage(`{"issue":"LINUX-1622","body":"message"}`), SessionID: "meeting", Exchange: 1})
	if result.Status != tools.StatusHeld {
		t.Fatalf("held result: %+v", result)
	}
	select {
	case <-synth.said:
	case <-time.After(testWait):
		t.Fatal("readback was not synthesized")
	}
	select {
	case <-stream.accepted:
	case <-time.After(testWait):
		t.Fatal("readback did not reach the device")
	}
	stream.mu.Lock()
	end := stream.sentenceEnd
	stream.mu.Unlock()
	if end.IsZero() {
		t.Fatal("control: no audible-end time")
	}
	wait := time.Until(end.Add(300 * time.Millisecond))
	if wait > 0 {
		time.Sleep(wait)
	}
	select {
	case text := <-told:
		t.Fatalf("control: end event arrived before cancel: %q", text)
	default:
	}
	set.Heard("cancel", end.Add(300*time.Millisecond))
	deadline := time.After(5 * time.Second)
	for {
		rows, err := store.VoiceItems("meeting")
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 1 && rows[0].Status == "cancelled" {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("cancellation was not recorded: %+v", rows)
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	select {
	case got := <-writes:
		t.Fatalf("cancelled act wrote %s", got)
	default:
	}
}

type unpositionedReadbackStream struct{ base *readbackStream }

func (s *unpositionedReadbackStream) Write(p []int16) error { return s.base.Write(p) }
func (s *unpositionedReadbackStream) Drop() (int, error)    { return s.base.Drop() }
func (s *unpositionedReadbackStream) Close() error          { return s.base.Close() }

func TestReadbackRefusesAnUnmeasurableAudibleEnd(t *testing.T) {
	runParallel(t)
	base := &readbackStream{started: make(chan struct{}), gate: make(chan struct{})}
	close(base.gate)
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return &unpositionedReadbackStream{base}, 24000, nil }})
	t.Cleanup(func() { _ = out.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	speaker := &readbackSpeaker{provider: readbackSynth{started: make(chan struct{})}, output: out}
	_, err := speaker.Say(ctx, "hello")
	if !errors.Is(err, tools.ErrNoAudibleEnd) {
		t.Fatalf("error %v, want no audible end", err)
	}
}

func TestAnUnmeasurableRealReadbackDoesNotWrite(t *testing.T) {
	runParallel(t)
	// ctx is the act's exchange, as in TestCancelAfterAudibleEndBeforeOutputEventCancelsAct:
	// no deadline, so a slow setup cannot cancel the call or pause the act.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := conciergeStore(t)
	if err := store.CreateSession("meeting", time.Now()); err != nil {
		t.Fatal(err)
	}
	writes := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writes <- struct{}{}; w.WriteHeader(http.StatusCreated) }))
	defer server.Close()
	client, err := dispatch.NewClient(server.URL, "test-token", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	base := &readbackStream{started: make(chan struct{}), gate: make(chan struct{})}
	close(base.gate)
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return &unpositionedReadbackStream{base}, 24000, nil }})
	t.Cleanup(func() { _ = out.Close() })
	speaker := &readbackSpeaker{provider: readbackSynth{started: make(chan struct{})}, output: out}
	sounds := make(chan struct{}, 1)
	agents := &unitAgents{lifetime: &envoyLifetime{run: &envoyRun{session: &adapterSession{id: "pi"}}}}
	set := voiceFunctions(client, store, nil, nil, agents, speaker)
	set.SetActHooks(tools.ActHooks{Context: ctx, ErrorSound: func(_, _ string) { sounds <- struct{}{} }})
	result := set.Run(ctx, tools.Call{ID: "call", Name: "comment", Args: json.RawMessage(`{"issue":"LINUX-1622","body":"message"}`), SessionID: "meeting", Exchange: 1})
	if result.Status != tools.StatusHeld {
		t.Fatal(result)
	}
	select {
	case <-sounds:
	case <-time.After(testWait):
		t.Fatal("error sound missing")
	}
	for deadline := time.Now().Add(testWait); set.Busy(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("runner remained busy")
		}
	}
	rows, err := store.VoiceItems("meeting")
	if err != nil || len(rows) != 1 || rows[0].Status != "error" || rows[0].Reason != "no_audible_end" {
		t.Fatalf("rows %+v, error %v", rows, err)
	}
	select {
	case <-writes:
		t.Fatal("unmeasurable readback wrote to Dispatch")
	default:
	}
}
