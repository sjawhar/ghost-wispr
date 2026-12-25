package gptlive_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
)

// traceLog collects what Config.Trace is given.
type traceLog struct {
	mu     sync.Mutex
	events []gptlive.TraceEvent
}

//nolint:gocritic // Config.Trace passes TraceEvent by value.
func (l *traceLog) add(event gptlive.TraceEvent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}

// wait returns the first n events once Trace has been given them; with
// deltas, the first n audio and transcript deltas, leaving out every other
// event.
func (l *traceLog) wait(t *testing.T, n int, deltas bool) []gptlive.TraceEvent {
	t.Helper()
	if !deltas {
		return l.waitKinds(t, n)
	}
	return l.waitKinds(t, n, gptlive.TraceAudio, gptlive.TraceTranscript)
}

// waitKinds returns the first n events of kinds (every kind when none is
// given) once Trace has been given them.
func (l *traceLog) waitKinds(t *testing.T, n int, kinds ...gptlive.TraceKind) []gptlive.TraceEvent {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for {
		l.mu.Lock()
		events := l.events
		if len(kinds) > 0 {
			events = slices.DeleteFunc(slices.Clone(events), func(e gptlive.TraceEvent) bool { return !slices.Contains(kinds, e.Kind) })
		}
		if len(events) >= n {
			got := slices.Clone(events[:n])
			l.mu.Unlock()
			return got
		}
		have := len(events)
		l.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("Trace was given %d events, want %d", have, n)
		}
		time.Sleep(time.Millisecond)
	}
}

func pcmBytes(samples []int16) []byte {
	out := make([]byte, 2*len(samples))
	for i, v := range samples {
		binary.LittleEndian.PutUint16(out[2*i:], uint16(v))
	}
	return out
}

// TestTraceGivesEveryDeltaOnThePrimaryClock fails if Config.Trace is not
// given each output audio delta, with its PCM and the primary stream's count
// of samples before it, and each output transcript delta, with its text,
// start_ms, end_ms, event_id and the count when it came; or if that count
// skips deltas the Output never got: the quiet before a speech and after D1
// closed it.
func TestTraceGivesEveryDeltaOnThePrimaryClock(t *testing.T) {
	gptlive.RunParallel(t)
	fixture := newFixture(t)
	log := &traceLog{}
	v, err := gptlive.New(&gptlive.Config{
		URL: fixture.server.URL(), Model: "gpt-live-1.1", BackendModel: "gpt-5.2", OpenBound: gptlivetest.NoOpenBound,
		Token: func(context.Context) (string, error) { return "access-token", nil },
		Trace: log.add,
	})
	if err != nil {
		t.Fatal(err)
	}
	opened := make(chan voice.Conversation, 1)
	go func() {
		c, err := v.Open(context.Background(), &voice.Start{SessionID: "trace", Audio: make(chan audio.Frame), Out: fixture.output})
		if err != nil {
			t.Error(err)
		}
		opened <- c
	}()
	conn := fixture.server.Connection(t)
	conn.Start(t)
	c := <-opened
	if c == nil {
		return
	}
	defer closeConversation(t, c)
	c.HoldAudio(false)

	const delta = 2400
	quiet := make([]int16, delta)
	loud := make([]int16, delta)
	for i := range loud {
		loud[i] = int16(8000 - 16000*(i%2))
	}
	conn.OutputAudio(quiet) // before any speech: the Output never gets it
	conn.OutputAudio(loud)
	conn.OutputTranscriptAt(" Paris", 200, 400, "event_1")
	for range 25 { // 2.5 s with no loud frame: D1 closes the speech
		conn.OutputAudio(quiet)
	}
	conn.OutputAudio(quiet) // after the speech: the Output never gets it
	conn.OutputTranscriptAt(".", 400, 600, "event_2")

	got := log.wait(t, 30, true)
	var n int64
	for i, event := range got {
		switch i {
		case 2, 29:
			want := map[int]struct {
				text, id   string
				start, end int64
			}{2: {" Paris", "event_1", 200, 400}, 29: {".", "event_2", 400, 600}}[i]
			if event.Kind != gptlive.TraceTranscript || event.Text != want.text || event.EventID != want.id ||
				event.StartMS == nil || *event.StartMS != want.start || event.EndMS == nil || *event.EndMS != want.end {
				t.Fatalf("event %d = %+v, want the transcript delta %+v", i, event, want)
			}
			if event.N != n {
				t.Fatalf("transcript delta %q came at n = %d, want %d: every delta before it counts", event.Text, event.N, n)
			}
		default:
			if event.Kind != gptlive.TraceAudio {
				t.Fatalf("event %d = %+v, want an audio delta", i, event)
			}
			if event.N != n {
				t.Fatalf("audio delta %d has n = %d before it, want %d: the primary clock counts every delta, zeros included", i, event.N, n)
			}
			want := quiet
			if i == 1 {
				want = loud
			}
			if !bytes.Equal(event.Audio, pcmBytes(want)) {
				t.Fatalf("audio delta %d's PCM is not the delta's", i)
			}
			n += int64(len(event.Audio) / 2)
		}
	}
}

// TestTraceGivesEveryOtherServerEventAsItCame fails if Config.Trace is not
// given each server event but the output audio and transcript deltas, as
// its JSON came and with the primary stream's count when it came, in order
// with the deltas: those the session reads (session.started, a delegation
// and its response's end, an input transcript) and those it drops
// (session.usage.updated, info); or if a delta is given as one.
func TestTraceGivesEveryOtherServerEventAsItCame(t *testing.T) {
	gptlive.RunParallel(t)
	fixture := newFixture(t)
	log := &traceLog{}
	v, err := gptlive.New(&gptlive.Config{
		URL: fixture.server.URL(), Model: "gpt-live-1.1", BackendModel: "gpt-5.2", OpenBound: gptlivetest.NoOpenBound,
		Token: func(context.Context) (string, error) { return "access-token", nil },
		Trace: log.add,
	})
	if err != nil {
		t.Fatal(err)
	}
	opened := make(chan voice.Conversation, 1)
	go func() {
		c, err := v.Open(context.Background(), &voice.Start{SessionID: "trace", Audio: make(chan audio.Frame), Out: fixture.output})
		if err != nil {
			t.Error(err)
		}
		opened <- c
	}()
	conn := fixture.server.Connection(t)
	conn.Start(t)
	c := <-opened
	if c == nil {
		return
	}
	defer closeConversation(t, c)
	c.HoldAudio(false)

	quiet := make([]int16, 2400)
	conn.OutputAudio(quiet)
	conn.DelegationCreated("deleg_1", "resp_1")
	conn.OutputAudio(quiet)
	conn.OutputTranscriptAt(" Paris", 200, 400, "event_1")
	conn.ResponseCompleted("deleg_1")
	conn.InputTranscript("weather")
	conn.Send(map[string]any{"type": "session.usage.updated", "usage": map[string]any{"seconds": 12}, "context_window": map[string]any{"usage_ratio": 0.42}})
	conn.Send(map[string]any{"type": "info", "code": "notice", "message": "a notice"})

	type want struct {
		kind  gptlive.TraceKind
		n     int64
		event string // the server event's type, for TraceServer
	}
	wants := []want{
		{gptlive.TraceServer, 0, "session.started"},
		{gptlive.TraceAudio, 0, ""},
		{gptlive.TraceServer, 2400, "session.delegation.created"},
		{gptlive.TraceAudio, 2400, ""},
		{gptlive.TraceTranscript, 4800, ""},
		{gptlive.TraceServer, 4800, "response.event"},
		{gptlive.TraceServer, 4800, "session.input_transcript.delta"},
		{gptlive.TraceServer, 4800, "session.usage.updated"},
		{gptlive.TraceServer, 4800, "info"},
	}
	got := log.wait(t, len(wants), false)
	for i, w := range wants {
		e := got[i]
		if e.Kind != w.kind || e.N != w.n {
			t.Fatalf("event %d is kind %d at n = %d, want kind %d at n = %d", i, e.Kind, e.N, w.kind, w.n)
		}
		if w.kind != gptlive.TraceServer {
			if e.Event != nil {
				t.Fatalf("event %d, a delta, carries a server event: %s", i, e.Event)
			}
			continue
		}
		var wire map[string]any
		if err := json.Unmarshal(e.Event, &wire); err != nil {
			t.Fatalf("event %d's JSON %q: %v", i, e.Event, err)
		}
		if wire["type"] != w.event {
			t.Fatalf("event %d is %v, want %s", i, wire["type"], w.event)
		}
	}
	var usage struct {
		ContextWindow struct {
			UsageRatio float64 `json:"usage_ratio"`
		} `json:"context_window"`
	}
	if err := json.Unmarshal(got[7].Event, &usage); err != nil || usage.ContextWindow.UsageRatio != 0.42 {
		t.Fatalf("session.usage.updated came as %s, want its context_window.usage_ratio 0.42 as sent", got[7].Event)
	}
}

// TestTraceGivesEveryGuardFiring fails if Config.Trace is not given each
// firing of G-b as the session counts it: the end of the loud frame it fired
// at, the gap from the latest text to that end, and the words it made unknown,
// a firing that made none included, which the "voice delivery guard" line
// leaves out; with the primary stream's count when it fired. The text " Paris"
// comes at n = 0 and loud audio follows without a break, so its word, its
// window still open, is undecided when the frame ending at 1,880 ms passes
// G-b's 1,860 ms: that firing makes it unknown, and the next frame's, at
// 1,900 ms, makes none.
func TestTraceGivesEveryGuardFiring(t *testing.T) {
	gptlive.RunParallel(t)
	fixture := newFixture(t)
	log := &traceLog{}
	v, err := gptlive.New(&gptlive.Config{
		URL: fixture.server.URL(), Model: "gpt-live-1.1", BackendModel: "gpt-5.2", OpenBound: gptlivetest.NoOpenBound,
		Token: func(context.Context) (string, error) { return "access-token", nil },
		Trace: log.add,
	})
	if err != nil {
		t.Fatal(err)
	}
	opened := make(chan voice.Conversation, 1)
	go func() {
		c, err := v.Open(context.Background(), &voice.Start{SessionID: "trace", Audio: make(chan audio.Frame), Out: fixture.output})
		if err != nil {
			t.Error(err)
		}
		opened <- c
	}()
	conn := fixture.server.Connection(t)
	conn.Start(t)
	c := <-opened
	if c == nil {
		return
	}
	defer closeConversation(t, c)
	c.HoldAudio(false)

	loud := make([]int16, 2400)
	for i := range loud {
		loud[i] = int16(8000 - 16000*(i%2))
	}
	conn.OutputTranscriptAt(" Paris", 0, 200, "event_1")
	for range 19 { // 1,900 ms of loud audio: frames end every 20 ms to 45,600
		conn.OutputAudio(loud)
	}

	got := log.waitKinds(t, 2, gptlive.TraceGuard)
	want := []gptlive.TraceEvent{
		{Kind: gptlive.TraceGuard, N: 45600, Guard: gptlive.GuardFiring{FrameEnd: 45120, GapMS: 1880, Words: 1}},
		{Kind: gptlive.TraceGuard, N: 45600, Guard: gptlive.GuardFiring{FrameEnd: 45600, GapMS: 1900, Words: 0}},
	}
	for i, w := range want {
		if e := got[i]; e.Kind != w.Kind || e.N != w.N || e.Guard != w.Guard {
			t.Errorf("G-b firing %d traced as %+v at n = %d, want %+v at n = %d", i, e.Guard, e.N, w.Guard, w.N)
		}
	}
}
