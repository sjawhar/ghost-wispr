package gptlive

import (
	"encoding/base64"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
)

// toneDelta is n samples of a 440 Hz tone of amplitude amp at 24 kHz.
func toneDelta(n int, amp float64) []int16 {
	out := make([]int16, n)
	for i := range out {
		out[i] = int16(math.Round(amp * math.Cos(2*math.Pi*440*float64(i)/SampleRate)))
	}
	return out
}

// delta64 is samples as the wire's base64 PCM16 LE.
func delta64(samples []int16) string {
	return base64.StdEncoding.EncodeToString(pcmBytes(samples))
}

// untilHeard sends an input transcript as a barrier the session reads after
// everything sent before it, and returns every event it emitted up to that
// barrier's Heard.
func untilHeard(t *testing.T, s *session, conn *gptlivetest.Conn, barrier string) []voice.TalkEvent {
	t.Helper()
	conn.InputTranscript(barrier)
	var events []voice.TalkEvent
	deadline := time.After(5 * time.Second)
	for {
		select {
		case event, ok := <-s.Events():
			if !ok {
				t.Fatalf("events ended before the barrier %q", barrier)
			}
			if event.Kind == voice.Heard && event.Text == barrier {
				return events
			}
			events = append(events, event)
		case <-deadline:
			t.Fatalf("the barrier %q did not come", barrier)
			return nil
		}
	}
}

// saidSpeeches is the speech of each Said among events, by its text.
func saidSpeeches(events []voice.TalkEvent) map[string]uint64 {
	out := map[string]uint64{}
	for i := range events {
		if e := &events[i]; e.Kind == voice.Said {
			out[e.Text] = e.Speech
		}
	}
	return out
}

// TestHeldSpeechSplitsOnlyAfterZOfQuiet fails if held audio is cut into
// speeches by the time between its deltas' arrivals rather than by D1's rule
// on the primary stream: deltas 120 to 300 ms apart, as delivery jitter
// leaves them, are one speech, and so is one that follows 1.9 s with no loud
// frame; 2.1 s with no loud frame ends the speech, and the next held words
// are another's. On main, the 100 ms arrival-gap rule split at the first gap
// of 120 ms.
func TestHeldSpeechSplitsOnlyAfterZOfQuiet(t *testing.T) {
	runParallel(t)
	output := discardOutput(t)
	s, conn := openLifecycleSession(t, output, nil)
	s.HoldAudio(true)
	loud := toneDelta(2400, 3000)
	quiet := func(d time.Duration) {
		for range int(d / gptlivetest.StreamDelta) {
			conn.OutputAudio(make([]int16, 2400))
		}
	}
	for i, gap := range []time.Duration{0, 120 * time.Millisecond, 300 * time.Millisecond, 180 * time.Millisecond, 250 * time.Millisecond} {
		time.Sleep(gap)
		conn.OutputAudio(loud)
		conn.OutputTranscriptAt(fmt.Sprintf("part %d ", i), int64(i*100), int64((i+1)*100), fmt.Sprintf("part-%d", i))
	}
	quiet(1900 * time.Millisecond)
	conn.OutputAudio(loud)
	conn.OutputTranscriptAt("after 1.9 s ", 2400, 2500, "after-1.9")
	quiet(2100 * time.Millisecond)
	conn.OutputAudio(loud)
	conn.OutputTranscriptAt("after 2.1 s", 4600, 4700, "after-2.1")
	speeches := saidSpeeches(untilHeard(t, s, conn, "barrier"))
	first := speeches["part 0 "]
	if first == 0 {
		t.Fatalf("held words %v: none for the first part", speeches)
	}
	for _, text := range []string{"part 1 ", "part 2 ", "part 3 ", "part 4 ", "after 1.9 s "} {
		if got, ok := speeches[text]; !ok || got != first {
			t.Errorf("held words %q are speech %d (%t), want speech %d: no 2 s with no loud frame came before them", text, got, ok, first)
		}
	}
	if next := speeches["after 2.1 s"]; next == 0 || next == first {
		t.Errorf("held words after 2.1 s with no loud frame are speech %d, want a new one after %d", next, first)
	}
	for _, kind := range speechEdges(untilHeard(t, s, conn, "end barrier")) {
		t.Errorf("held speech emitted a speech event of kind %d", kind)
	}
}

// speechEdges is the kind of each SpeechStarted and SpeechEnded among events.
func speechEdges(events []voice.TalkEvent) []voice.TalkEventKind {
	var out []voice.TalkEventKind
	for i := range events {
		if k := events[i].Kind; k == voice.SpeechStarted || k == voice.SpeechEnded {
			out = append(out, k)
		}
	}
	return out
}

// TestTextOnlyHeldAnswerKeepsAFreshOwner fails if held text after a speech
// whose transcript was bounded joins that speech, or if a held answer with no
// audio yet changes owner before its audio begins.
func TestTextOnlyHeldAnswerKeepsAFreshOwner(t *testing.T) {
	runParallel(t)
	output := discardOutput(t)
	s, _ := openLifecycleSession(t, output, nil)
	old := speechOwners.Add(1)
	s.mu.Lock()
	s.current = &speech{id: old, transcriptBounded: true, done: make(chan struct{}), playback: output.Begin(audio.InputVoice, old)}
	s.mu.Unlock()
	s.HoldAudio(true)
	s.said(&serverEvent{Delta: "fresh answer prefix"})
	s.mu.Lock()
	first := s.heldSpeech
	later := s.heldSpeechLocked()
	s.mu.Unlock()
	if first == 0 || first == old {
		t.Fatalf("text-only owner=%d, old=%d; want a fresh owner", first, old)
	}
	if later != first {
		t.Fatalf("text-only owner changed from %d to %d before its audio began", first, later)
	}
}

// TestHeldTailKeepsItsSpeechUntilZOfQuiet fails if the held tail of a speech
// whose transcript was bounded does not stay that speech's until 2 s with no
// loud frame end it, or if the fresh answer's text does not keep its own
// owner, which the answer's first loud audio after that tail then takes: a
// tail must not release the next delegation (observeSpeechLocked), nor the
// answer start a speech of its own apart from its text. A separate answer
// after another 2 s with no loud frame is a new speech.
func TestHeldTailKeepsItsSpeechUntilZOfQuiet(t *testing.T) {
	runParallel(t)
	output := discardOutput(t)
	s, _ := openLifecycleSession(t, output, nil)
	loud, zeros := delta64(toneDelta(2400, 3000)), delta64(make([]int16, 2400))
	s.outputAudio(loud)
	s.mu.Lock()
	if s.current == nil {
		s.mu.Unlock()
		t.Fatal("control: a loud delta opened no speech")
	}
	old := s.current.id
	s.current.transcriptBounded = true
	s.mu.Unlock()
	s.HoldAudio(true)
	s.said(&serverEvent{Delta: "fresh answer prefix"})
	state := func() (seg, held uint64, open bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.segID, s.heldSpeech, s.seg.open
	}
	_, fresh, _ := state()
	if fresh == 0 || fresh == old {
		t.Fatalf("fresh text owner %d, want one apart from the bounded speech %d", fresh, old)
	}
	for i := range 3 {
		s.outputAudio(loud)
		if seg, held, open := state(); seg != old || held != fresh || !open {
			t.Fatalf("held tail delta %d: speech %d (open %t), text owner %d; want the tail in %d and the text in %d", i, seg, open, held, old, fresh)
		}
	}
	for range speechQuiet / 2400 {
		s.outputAudio(zeros)
	}
	if _, _, open := state(); open {
		t.Fatal("2 s with no loud frame did not end the held tail")
	}
	s.outputAudio(loud)
	if seg, held, _ := state(); seg != fresh || held != fresh {
		t.Fatalf("the answer's first loud audio opened speech %d (text owner %d), want its text's %d", seg, held, fresh)
	}
	for range speechQuiet / 2400 {
		s.outputAudio(zeros)
	}
	s.outputAudio(loud)
	if seg, held, _ := state(); seg == 0 || seg == fresh || seg == old || held != seg {
		t.Fatalf("a separate answer after 2 s with no loud frame opened speech %d (text owner %d), want a new one", seg, held)
	}
}

func TestBoundedTranscriptKeepsItsContinuingPlaybackOwner(t *testing.T) {
	runParallel(t)
	output, _ := newWireOutput(t)
	s, conn := openLifecycleSession(t, output, nil)
	log := logEvents(s)
	conn.DelegationCreated("work", "response")
	conn.OutputAudio(toneDelta(2400, 3000))
	events := log.wait(t, "the first speech", 5*time.Second, func(events []timedEvent) bool {
		return len(ofKind(events, voice.SpeechStarted)) == 1
	})
	owner := ofKind(events, voice.SpeechStarted)[0].Speech
	conn.ResponseCompleted("work")
	log.barrier(t, conn, "bounded")
	s.mu.Lock()
	bounded := s.current != nil && s.current.transcriptBounded
	s.mu.Unlock()
	if !bounded {
		t.Fatal("control: the continuing speech was not transcript-bounded")
	}
	conn.OutputTranscriptAt("continuation", 100, 200, "continuation")
	log.barrier(t, conn, "text before the next audio")
	var provisional uint64
	for _, event := range log.of(voice.Said) {
		if event.Text == "continuation" {
			provisional = event.Speech
		}
	}
	if provisional != owner {
		t.Fatalf("provisional speech = %d, continuing playback owner = %d", provisional, owner)
	}
	conn.OutputAudio(toneDelta(2400, 3000))
	log.barrier(t, conn, "continuing audio")
	s.mu.Lock()
	current := s.current
	s.mu.Unlock()
	if current == nil || current.id != owner {
		t.Fatalf("the uninterrupted audio no longer uses playback owner %d", owner)
	}
}
