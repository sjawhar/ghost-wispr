package gptlive

import (
	"reflect"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// replaySentence replays run 1's sentence "What is the weather in Paris right
// now?" with its exact loud frames and transcript times, in the order and at
// the stream counts they came, with silence before it to keep the fixture's
// primary clock, through 11,600 ms, 2 s of quiet past its last window. The
// session holds its audio from the start (a late answer).
func replaySentence(t *testing.T) ([]wireEvent, *eventLog, *session) {
	t.Helper()
	output := fastOutput(t, &propertyStream{})
	s, conn := openLifecycleSession(t, output, nil)
	log := logEvents(s)
	s.HoldAudio(true)
	var fragments []wireEvent
	for _, e := range loadWire(t, "run1") {
		if e.Kind == "text" {
			if e.StartMS != nil && e.EndMS != nil && *e.StartMS >= 4800 && *e.EndMS <= 6800 {
				fragments = append(fragments, e)
				conn.OutputTranscriptAt(e.Text, *e.StartMS, *e.EndMS, e.EventID)
			}
			continue
		}
		if e.Offset == nil || *e.Offset >= 11600*24 {
			break
		}
		pcm := make([]int16, e.Samples)
		if ms := *e.Offset / 24; ms >= 4800 && ms < 10000 {
			pcm = replayDelta(&e)
		}
		conn.OutputAudio(pcm)
	}
	log.barrier(t, conn, "after the sentence")
	return fragments, log, s
}

func recordedOutcomes(events []timedEvent) map[string]int64 {
	out := map[string]int64{}
	for i := range events {
		event := &events[i]
		if event.Kind != voice.TalkEventKind(9) {
			continue
		}
		v := reflect.ValueOf(event.TalkEvent)
		keys, outcome := v.FieldByName("Fragments"), v.FieldByName("Outcome")
		if !keys.IsValid() || !outcome.IsValid() {
			continue
		}
		for i := 0; i < keys.Len(); i++ {
			out[keys.Index(i).String()] = outcome.Int()
		}
	}
	return out
}

// sentenceWindows is each word's window in the session's transcript, from
// its run's decided anchor.
func sentenceWindows(t *testing.T, s *session) ([]Word, []Span) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	words := TranscriptWords(s.frags)
	runs := DeliveryRule.Runs(s.frags, words)
	windows := make([]Span, len(words))
	for _, run := range runs {
		anchor, ok := s.anchors[run.First]
		if !ok || anchor.Reason != "" {
			t.Fatalf("control: the sentence's run has no anchor: %+v", anchor)
		}
		for _, w := range run.Words {
			windows[w], _ = DeliveryRule.WordWindow(s.frags, words, w, anchor.A)
		}
	}
	return words, windows
}

func TestALateAnswerOnTheRecordedWireIsHeld(t *testing.T) {
	runParallel(t)
	fragments, log, s := replaySentence(t)
	if len(fragments) < 2 {
		t.Fatalf("fixture has only %d fragments", len(fragments))
	}
	events := log.wait(t, "held outcomes", 10*time.Second, func(events []timedEvent) bool {
		return len(recordedOutcomes(events)) >= len(fragments)
	})
	out := recordedOutcomes(events)
	for _, f := range fragments {
		if out[f.EventID] != 2 {
			t.Errorf("fragment %s outcome %d, want held", f.EventID, out[f.EventID])
		}
	}
	for _, turn := range s.Saved() {
		if turn.Role == "assistant" {
			t.Fatalf("held words entered Saved: %+v", turn)
		}
	}
}
