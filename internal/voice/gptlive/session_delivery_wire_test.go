package gptlive

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// sentenceHoldMS is when the act hold of TestAnActHoldCutsTheTailOfTheRecordedSentence
// starts on the primary clock: at 7,000 ms no word's window has ended yet,
// since the first word's window ends at 7,220 ms; at 7,600 ms three words'
// windows have ended and five cross the hold.
const sentenceHoldMS = 7600

// replaySentence replays run 1's sentence "What is the weather in Paris right
// now?" with its exact loud frames and transcript times, in the order and at
// the stream counts they came, with silence before it to keep the fixture's
// primary clock, through 11,600 ms, 2 s of quiet past its last window. Held,
// the session holds its audio from the start (a late answer); else an act
// hold starts at sentenceHoldMS, once the speech has settled what it got.
func replaySentence(t *testing.T, held bool) ([]wireEvent, *eventLog, *session) {
	t.Helper()
	output := fastOutput(t, &propertyStream{})
	s, conn := openLifecycleSession(t, output, nil)
	log := logEvents(s)
	if held {
		s.HoldAudio(true)
	}
	var fragments []wireEvent
	cut := false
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
		if !held && !cut && *e.Offset >= sentenceHoldMS*24 {
			log.barrier(t, conn, "before the act hold")
			s.mu.Lock()
			sp := s.current
			s.mu.Unlock()
			if sp != nil {
				sp.mu.Lock()
				count := sp.samples
				sp.mu.Unlock()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				err := sp.playback.WaitSettled(ctx, count)
				cancel()
				if err != nil {
					t.Fatalf("control: the speech did not settle before the hold: %v", err)
				}
			}
			s.HoldAudioMode(true, true)
			cut = true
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

// TestAnActHoldCutsTheTailOfTheRecordedSentence replays run 1's sentence with
// an act hold from sentenceHoldMS: each fragment whose words' windows all end
// before the hold is confirmed, each holding a word whose window crosses it
// is unknown, and none is held. Control: at least two of each.
func TestAnActHoldCutsTheTailOfTheRecordedSentence(t *testing.T) {
	fragments, log, s := replaySentence(t, false)
	events := log.wait(t, "all recorded sentence outcomes", 10*time.Second, func(events []timedEvent) bool {
		return len(recordedOutcomes(events)) >= len(fragments)
	})
	out := recordedOutcomes(events)
	words, windows := sentenceWindows(t, s)
	early, crossing := 0, 0
	for i := range fragments {
		ends, crosses := true, false
		for w := range words {
			for _, j := range words[w].Fragments {
				if j == i {
					ends = ends && windows[w].End <= sentenceHoldMS*24
					crosses = crosses || windows[w].Start < sentenceHoldMS*24 && windows[w].End > sentenceHoldMS*24
				}
			}
		}
		key := fragments[i].EventID
		switch {
		case ends:
			early++
			if out[key] != 1 {
				t.Errorf("fragment %q, its windows before the hold, outcome %d, want confirmed", fragments[i].Text, out[key])
			}
		case crosses:
			crossing++
			if out[key] != 3 {
				t.Errorf("fragment %q, a window across the hold, outcome %d, want unknown", fragments[i].Text, out[key])
			}
		}
		if out[key] == 2 {
			t.Errorf("fragment %q was held", fragments[i].Text)
		}
	}
	if early < 2 || crossing < 2 {
		t.Fatalf("control: %d fragments end before the hold and %d cross it, want at least two of each", early, crossing)
	}
}

func TestALateAnswerOnTheRecordedWireIsHeld(t *testing.T) {
	fragments, log, s := replaySentence(t, true)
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
