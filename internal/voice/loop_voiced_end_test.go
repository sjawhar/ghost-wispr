package voice

import (
	"slices"
	"testing"
	"time"
)

// voicedEnd speaks text, as the voice does, and ends the speech at t0, when
// the stream took its last voiced sample, its SpeechEnded arriving after:
// GPT-Live's arrives 2 s after that sample (Z). It returns t0.
func voicedEnd(t *testing.T, r *loopRig, c *fakeTalk, text string, after time.Duration) time.Time {
	t.Helper()
	id := c.nextSpeech()
	if !c.send(TalkEvent{Kind: SpeechStarted, Speech: id}) || !c.send(TalkEvent{Kind: Said, Text: text, Speech: id}) {
		t.Fatal("the loop did not take the speech")
	}
	t0 := r.clock.Now()
	r.clock.Advance(after)
	if !c.send(TalkEvent{Kind: SpeechEnded, Speech: id, At: t0}) {
		t.Fatal("the loop did not take the speech's end")
	}
	c.barrier(t)
	return t0
}

// advanceTo runs the clock to at.
func advanceTo(r *loopRig, at time.Time) {
	r.clock.Advance(at.Sub(r.clock.Now()))
}

// TestTheQuietWindowCountsFromTheLastVoicedSample fails if R5's 10 s of
// quiet count from when the voice's SpeechEnded arrives rather than from its
// At, when the stream took its last voiced sample: with SpeechEnded{At: t0}
// arriving at t0 + 2 s, the exchange ends at t0 + 10 s, with an exchange_end
// timing line, and a room utterance with no wake at t0 + 11 s opens nothing.
// The control, an utterance at t0 + 9 s, continues the exchange. On main the
// exchange ran to t0 + 12 s.
func TestTheQuietWindowCountsFromTheLastVoicedSample(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			c := r.wake("what is happening?")
			t0 := voicedEnd(t, r, c, "It is in review.", 2*time.Second)
			advanceTo(r, t0.Add(ExchangeQuietWait-100*time.Millisecond))
			c.barrier(t)
			if !r.exchangeOpen() {
				t.Fatal("control: the exchange ended before 10 s after the voice's last voiced sample")
			}
			advanceTo(r, t0.Add(ExchangeQuietWait+100*time.Millisecond))
			eventually(t, "the exchange to end 10 s after the voice's last voiced sample", func() bool { return !r.exchangeOpen() })
			ended := slices.IndexFunc(r.timingLines(), func(l timingLine) bool {
				return l.event == "exchange_end" && slices.Equal(l.kv, []any{"reason", "quiet"})
			})
			if ended < 0 {
				t.Errorf("timing lines %v, want exchange_end with reason quiet", r.timingEvents())
			}
			// The exchange's end mutes a kept session and closes one that lives
			// an exchange, whose events then end: no barrier can follow it there.
			// Wait for that end instead; OnTranscript decides under the loop's
			// lock whether a room utterance continues an exchange, so the check
			// after it needs none.
			if lc.keeps {
				eventually(t, "the input muted once the exchange ended", c.muted)
			} else {
				eventually(t, "the exchange's session to close", c.isClosed)
			}
			advanceTo(r, t0.Add(11*time.Second))
			r.hear("And when does it ship?", true)
			if r.exchangeOpen() {
				t.Error("a room utterance with no wake 11 s after the voice's last voiced sample continued the exchange")
			}
		})
		t.Run(lc.name+", control: an utterance at 9 s", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			c := r.wake("what is happening?")
			t0 := voicedEnd(t, r, c, "It is in review.", 2*time.Second)
			advanceTo(r, t0.Add(9*time.Second))
			r.hear("And when does it ship?", true)
			advanceTo(r, t0.Add(ExchangeQuietWait+100*time.Millisecond))
			c.barrier(t)
			if !r.exchangeOpen() {
				t.Error("a room utterance 9 s after the voice's last voiced sample did not continue the exchange")
			}
		})
	}
}

// TestASpeechEndIsKeptWithinItsSpeech fails if a SpeechEnded's At moves the
// voice's last speech before its SpeechStarted arrived or past now, or if a
// zero At does not count from its arrival.
func TestASpeechEndIsKeptWithinItsSpeech(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name string
		at   func(started, now time.Time) time.Time
		// from is when the quiet counts from, after the speech started.
		from time.Duration
	}{
		{"before its start", func(started, _ time.Time) time.Time { return started.Add(-5 * time.Second) }, 0},
		{"after now", func(_, now time.Time) time.Time { return now.Add(time.Hour) }, 3 * time.Second},
		{"zero", func(time.Time, time.Time) time.Time { return time.Time{} }, 3 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			c := r.wake("what is happening?")
			id := c.nextSpeech()
			started := r.clock.Now()
			c.send(TalkEvent{Kind: SpeechStarted, Speech: id})
			c.send(TalkEvent{Kind: Said, Text: "It is in review.", Speech: id})
			r.clock.Advance(3 * time.Second)
			c.send(TalkEvent{Kind: SpeechEnded, Speech: id, At: tc.at(started, r.clock.Now())})
			c.barrier(t)
			advanceTo(r, started.Add(tc.from+ExchangeQuietWait-100*time.Millisecond))
			c.barrier(t)
			if !r.exchangeOpen() {
				t.Fatalf("the exchange ended before 10 s after %v into the speech", tc.from)
			}
			advanceTo(r, started.Add(tc.from+ExchangeQuietWait+100*time.Millisecond))
			eventually(t, "the exchange to end", func() bool { return !r.exchangeOpen() })
		})
	}
}

// TestTheEchoWindowCountsFromTheLastVoicedSample fails if the window in which
// room words that match the voice's count as its own echo (echoHold, 1.5 s)
// counts from when SpeechEnded arrives rather than from its At: words that
// match the voice's, captured at t0 + 2.5 s, with SpeechEnded{At: t0}
// arriving at t0 + 2 s, are room speech and keep the exchange open. The
// control, the same words captured at t0 + 1 s, inside the window, are the
// voice's own and do not. On main the window ran to t0 + 3.5 s.
func TestTheEchoWindowCountsFromTheLastVoicedSample(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name     string
		captured time.Duration // when the last of the room's words was captured, after t0
		room     bool
	}{
		{"captured at t0 + 2.5 s", 2500 * time.Millisecond, true},
		{"control: captured at t0 + 1 s", time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			c := r.wake("what is happening?")
			t0 := voicedEnd(t, r, c, "It is in review.", 2*time.Second)
			const words = "It is in review."
			// result captures its 4 words 0.2 s apart, the last 0.2 s before it
			// arrives.
			if arrive := t0.Add(tc.captured + 200*time.Millisecond); arrive.After(r.clock.Now()) {
				advanceTo(r, arrive)
				r.hear(words, true)
			} else {
				tr := r.result(words, true)
				shift := t0.Add(tc.captured).Sub(tr.Words[len(tr.Words)-1].At)
				for i := range tr.Words {
					tr.Words[i].At = tr.Words[i].At.Add(shift)
				}
				tr.From = tr.Words[0].At
				r.l.Heard(r.place(tr))
			}
			// Room speech at t0 + 2.7 s keeps the exchange to t0 + 12.7 s; with
			// none, its quiet counts from the voice's: t0 + 10 s (t0 + 12 s on
			// main).
			advanceTo(r, t0.Add(12300*time.Millisecond))
			c.barrier(t)
			if open := r.exchangeOpen(); open != tc.room {
				t.Errorf("the exchange open at t0 + 12.3 s = %t, want %t: words matching the voice's, captured at t0 + %v, room speech = %t", open, tc.room, tc.captured, tc.room)
			}
		})
	}
}
