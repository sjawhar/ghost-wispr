package voice

import (
	"testing"
	"time"
)

func TestReplacementVoiceTakesTheNextWake(t *testing.T) {
	runParallel(t)
	for _, replace := range []bool{false, true} {
		name := "unchanged voice control"
		if replace {
			name = "replacement voice"
		}
		t.Run(name, func(t *testing.T) {
			selected := newFakeTalkVoice(true)
			r := newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) {
				cfg.Voice = func() (Voice, error) { return selected, nil }
			})
			r.hear("Wispr, first question?", true)
			first := <-selected.opened
			first.say(t, "First answer.")
			if replace {
				selected = newFakeTalkVoice(true)
			}
			// Selecting a new configuration must not end an exchange already open.
			if first.isClosed() || !r.exchangeOpen() {
				t.Fatal("configuration interrupted the open exchange")
			}
			r.quiet()
			eventually(t, "first exchange muted", first.muted)
			r.hear("Wispr, second question?", true)
			if replace {
				select {
				case second := <-selected.opened:
					if second == first {
						t.Fatal("replacement reused the old conversation")
					}
				case <-time.After(testWait):
					t.Fatal("replacement configuration never opened at the next wake")
				}
				eventually(t, "old configuration closed", first.isClosed)
			} else {
				eventually(t, "unchanged configuration unmuted", func() bool { return !first.muted() })
				select {
				case <-selected.opened:
					t.Fatal("unchanged configuration reopened")
				default:
				}
			}
		})
	}
}

func TestTheEngineChangesAtTheNextExchange(t *testing.T) {
	for _, keeps := range []bool{true, false} {
		name := "Deepgram to GPT-Live"
		if keeps {
			name = "GPT-Live to Deepgram"
		}
		t.Run(name, func(t *testing.T) {
			firstVoice := newFakeTalkVoice(keeps)
			secondVoice := newFakeTalkVoice(!keeps)
			selected := firstVoice
			r := newLoopRig(t, keeps, func(cfg *LoopConfig, _ *loopRig) {
				cfg.Voice = func() (Voice, error) { return selected, nil }
			})
			r.hear("Wispr, first question?", true)
			var first *fakeTalk
			select {
			case first = <-firstVoice.opened:
			case <-time.After(testWait):
				t.Fatal("first voice did not open")
			}
			first.say(t, "First answer.")
			selected = secondVoice
			if first.isClosed() || !r.exchangeOpen() {
				t.Fatal("changing engines interrupted the open exchange")
			}
			r.quiet()
			r.hear("Wispr, second question?", true)
			select {
			case second := <-secondVoice.opened:
				if second == first {
					t.Fatal("the next exchange reused the previous voice")
				}
				second.say(t, "Second answer.")
			case <-time.After(testWait):
				t.Fatal("the selected engine did not open at the next wake")
			}
			if firstVoice.calls() != 1 || secondVoice.calls() != 1 {
				t.Fatalf("opens: first %d, second %d; want one each", firstVoice.calls(), secondVoice.calls())
			}
		})
	}
}

func TestFirstLateSpeechWordsKeepTheStartingExchange(t *testing.T) {
	runParallel(t)
	for _, nextWake := range []bool{false, true} {
		name := "no next wake control"
		if nextWake {
			name = "next exchange already open"
		}
		t.Run(name, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			c := r.wake("first question?")
			c.setPending(1)
			c.send(TalkEvent{Kind: SpeechStarted, Speech: 456})
			c.send(TalkEvent{Kind: SpeechEnded, Speech: 456})
			c.barrier(t)
			r.l.mu.Lock()
			from, to := r.l.ex.heardFrom, r.l.ex.heardTo
			r.l.mu.Unlock()
			r.quietPastWork()
			if nextWake {
				r.hear("Wispr, second question?", true)
			}
			c.send(TalkEvent{Kind: Said, Speech: 456, Text: "First answer, arriving late."})
			c.barrier(t)
			r.clock.Advance(loopSaidSettle)
			if nextWake {
				r.quietPastWork()
			}
			eventually(t, "late words written", func() bool {
				for _, row := range r.rec.all() {
					if row.Kind != "said" {
						continue
					}
					if row.Exchange != 1 || row.HeardFrom == nil || row.HeardTo == nil || !row.HeardFrom.Equal(from) || !row.HeardTo.Equal(to) {
						t.Errorf("late speech attributed to exchange %d, span %v..%v; want exchange 1, %v..%v", row.Exchange, row.HeardFrom, row.HeardTo, from, to)
					}
					return true
				}
				return false
			})
		})
	}
}

func TestLocalHoldDoesNotWaitForNetworkQueue(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	c := r.wake("first question?")
	c.say(t, "First answer.")
	c.barrier(t)
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	r.l.mu.Lock()
	tk := r.l.ex.talk
	tk.ops.push(func() { close(entered); <-release })
	r.l.mu.Unlock()
	<-entered
	r.quiet()
	if r.exchangeOpen() {
		t.Fatal("quiet did not end the exchange")
	}
	if !c.isHeld() {
		t.Fatal("local audio remains unheld behind a stalled network operation")
	}
}
