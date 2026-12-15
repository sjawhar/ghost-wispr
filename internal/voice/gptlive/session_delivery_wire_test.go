package gptlive

import (
	"reflect"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// replaySentence uses the sentence's exact primary samples and transcript
// times, with silence before it to retain the fixture's primary clock.
func replaySentence(t *testing.T, held bool) ([]wireEvent, *eventLog, *session) {
	t.Helper()
	output, _ := newWireOutput(t)
	s, conn := openLifecycleSession(t, output, nil)
	log := logEvents(s)
	if held {
		s.HoldAudio(true)
	}
	events := loadWire(t, "run1")
	var fragments []wireEvent
	var playbackStart time.Time
	cut := false
	for _, e := range events {
		if e.Kind == "text" {
			if e.StartMS != nil && e.EndMS != nil && *e.StartMS >= 4800 && *e.EndMS <= 6800 {
				fragments = append(fragments, e)
				conn.OutputTranscriptAt(e.Text, *e.StartMS, *e.EndMS, e.EventID)
			}
			continue
		}
		if e.Offset == nil || *e.Offset >= 10000*24 {
			break
		}
		ms := *e.Offset / 24
		pcm := make([]int16, e.Samples)
		if ms >= 4800 {
			pcm = replayDelta(&e)
		}
		if !held && ms >= 5600 {
			if playbackStart.IsZero() {
				playbackStart = time.Now()
			}
			time.Sleep(time.Until(playbackStart.Add(time.Duration(ms-5600) * time.Millisecond)))
			if !cut && ms >= 7600 {
				log.barrier(t, conn, "before the act hold")
				s.HoldAudioMode(true, true)
				cut = true
			}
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

func TestAnActHoldCutsTheTailOfTheRecordedSentence(t *testing.T) {
	fragments, log, _ := replaySentence(t, false)
	const holdMS = int64(7600)
	var early, crossing []string
	for _, f := range fragments {
		start, end := *f.StartMS+deliveryWindowStartMS, *f.EndMS+deliveryWindowEndMS
		if end <= holdMS-400 {
			early = append(early, f.EventID)
		}
		if start < holdMS && end > holdMS {
			crossing = append(crossing, f.EventID)
		}
	}
	if len(early) < 2 || len(crossing) < 2 {
		t.Fatalf("fixture has %d safely early and %d crossing windows, want at least two of each", len(early), len(crossing))
	}
	events := log.wait(t, "all recorded sentence outcomes", 5*time.Second, func(events []timedEvent) bool {
		out := recordedOutcomes(events)
		for _, key := range append(append([]string(nil), early...), crossing...) {
			if _, ok := out[key]; !ok {
				return false
			}
		}
		return true
	})
	out := recordedOutcomes(events)
	for _, key := range early {
		if out[key] != 1 {
			t.Errorf("early fragment %s outcome %d, want confirmed", key, out[key])
		}
	}
	for _, key := range crossing {
		if out[key] != 3 {
			t.Errorf("crossing fragment %s outcome %d, want unknown", key, out[key])
		}
	}
}

func TestALateAnswerOnTheRecordedWireIsHeld(t *testing.T) {
	fragments, log, s := replaySentence(t, true)
	if len(fragments) < 2 {
		t.Fatalf("fixture has only %d fragments", len(fragments))
	}
	events := log.wait(t, "held outcomes", 5*time.Second, func(events []timedEvent) bool {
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
