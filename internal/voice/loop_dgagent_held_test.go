package voice_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
)

func TestAReplyGoesInWithUpdatePrompt(t *testing.T) {
	rec, light := &liveHeldRecord{}, &liveHeldLight{}
	r := newDGRig(t, func(r *dgRig) { r.rec, r.waiting = rec, light })
	c := r.wake("check the bridge")
	m := &envoy.Message{EventID: "reply-1", SourceSession: "agent-1", Text: "The bridge is ready."}
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the reply in UpdatePrompt", func() bool {
		return slices.ContainsFunc(c.got(dgagenttest.UpdatePrompt), func(f dgagenttest.Frame) bool {
			return strings.Contains(string(f.Raw), m.Text)
		})
	})
	if !rec.has(m.Text) || !light.lit() {
		t.Fatalf("held=%v light=%v", rec.has(m.Text), light.lit())
	}
}

// dgLateRig is a Deepgram conversation that got the result of a call after its
// exchange ended, so that what it says next is held.
func dgLateRig(t *testing.T) (*liveHeldRecord, *dgRig, *dgConn) {
	t.Helper()
	rec := &liveHeldRecord{}
	r := newDGRig(t, func(r *dgRig) { r.rec = rec })
	c := r.wake("check the bridge")
	c.call("fc_1")
	r.tools.waitRun(t)
	c.answer(t, "Let me check.")
	r.quietPastWork()
	waitUntil(t, "audio held after exchange", c.obs.held)
	r.tools.answer("fc_1")
	waitUntil(t, "function result", func() bool { return slices.Contains(c.responses(), "fc_1") })
	return rec, r, c
}

// TestAWakeDuringADeepgramLateReplyTellsTheNextSession fails if a wake that
// comes before Deepgram has sent all of a late reply's audio, so that the reply
// is not decided, opens a session that is not told its words, or not told that
// the voice may have been in the middle of them; or if the reply does not wait
// as a held result once decided. Its control is a reply decided before the wake.
func TestAWakeDuringADeepgramLateReplyTellsTheNextSession(t *testing.T) {
	for _, decided := range []bool{false, true} {
		t.Run(fmt.Sprintf("decided before the wake: %v", decided), func(t *testing.T) {
			rec, r, c := dgLateRig(t)
			said := c.obs.count(voice.Said)
			c.ConversationText("assistant", "The bridge is ready.")
			c.Samples(tone(100 * time.Millisecond))
			waitUntil(t, "late transcript", func() bool { return c.obs.count(voice.Said) > said })
			late := c.obs.saidAfter(said)
			if decided {
				c.AgentAudioDone()
				waitUntil(t, "the late reply decided", func() bool { return c.obs.outcomeOf(late) != 0 })
			}
			next := r.wake("go ahead")
			if got := c.obs.outcomeOf(late) != 0; got != decided {
				t.Fatalf("control: the late reply was decided by the wake: %v, want %v", got, decided)
			}
			settings := string(next.settings.Raw)
			if !strings.Contains(settings, "The bridge is ready.") {
				t.Errorf("the next session was not told the late reply: %s", settings)
			}
			if got := strings.Contains(settings, "You may have been in the middle"); got == decided {
				t.Errorf("the next session was told that the voice may not have finished: %v, want %v: %s", got, !decided, settings)
			}
			if !decided {
				c.AgentAudioDone()
				waitUntil(t, "the late reply decided", func() bool { return c.obs.outcomeOf(late) != 0 })
			}
			r.clock.Advance(time.Second)
			waitUntil(t, "the late reply decided held in the record", func() bool {
				rows, _ := rec.VoiceItems("sess-1")
				return slices.ContainsFunc(rows, func(row storage.VoiceItem) bool {
					return row.Text == "The bridge is ready." && row.Held && row.Status == storage.VoiceDeliveryHeld
				})
			})
		})
	}
}

// TestADeepgramReplyTheNextSessionSaidWaitsNoMore fails if a late reply that a
// wake gave the next session undecided, and that this session said to the room,
// waits as a held result again once the first session decides it held. Its
// control is a next session that said something else.
func TestADeepgramReplyTheNextSessionSaidWaitsNoMore(t *testing.T) {
	const reply = "The bridge is ready."
	for _, tc := range []struct {
		says  string
		waits bool
	}{{reply, false}, {"Nothing else happened today.", true}} {
		t.Run("the next session says "+tc.says, func(t *testing.T) {
			rec, r, c := dgLateRig(t)
			n := c.obs.count(voice.Said)
			c.ConversationText("assistant", reply)
			c.Samples(tone(100 * time.Millisecond))
			waitUntil(t, "late transcript", func() bool { return c.obs.count(voice.Said) > n })
			late := c.obs.saidAfter(n)
			next := r.wake("go ahead")
			r.clock.Advance(time.Second) // the next session's reply comes after the late one
			next.answer(t, tc.says)
			if got := next.obs.delivered(t, next.obs.saidAfter(0)); got != voice.OutcomeConfirmed {
				t.Fatalf("control: the next session's reply was decided %d, want heard", got)
			}
			if c.obs.outcomeOf(late) != 0 {
				t.Fatal("control: the late reply was decided before the next session said its own")
			}
			c.AgentAudioDone()
			if got := c.obs.delivered(t, late); got != voice.OutcomeHeld {
				t.Fatalf("control: the late reply was decided %d, want held", got)
			}
			r.clock.Advance(time.Second)
			row := func() (late storage.VoiceItem) {
				rows, _ := rec.VoiceItems("sess-1")
				for i := range rows {
					if rows[i].Text == reply && rows[i].Status == storage.VoiceDeliveryHeld {
						late = rows[i]
					}
				}
				return late
			}
			waitUntil(t, "the late reply's row decided, waiting as it should", func() bool {
				late := row()
				return late.ID != 0 && late.Held == tc.waits
			})
			time.Sleep(100 * time.Millisecond) // nothing changes it after
			if late := row(); late.Held != tc.waits {
				t.Fatalf("the late reply waits: %v, want %v", late.Held, tc.waits)
			}
		})
	}
}

func TestALateAnswerIsHeldAndPlaysOnGoAheadDeepgram(t *testing.T) {
	rec, r, c := dgLateRig(t)
	started := r.voiceStarts()
	n := c.obs.count(voice.Said)
	c.ConversationText("assistant", "The bridge is ready.")
	c.Samples(tone(100 * time.Millisecond))
	c.AgentAudioDone()
	waitUntil(t, "late transcript", func() bool { return c.obs.count(voice.Said) > n })
	waitUntil(t, "the loop to hold the late words", func() bool {
		return slices.ContainsFunc(c.got(dgagenttest.UpdatePrompt), func(f dgagenttest.Frame) bool {
			return strings.Contains(string(f.Raw), "The room has not heard this answer")
		})
	})
	r.clock.Advance(time.Second)
	waitUntil(t, "held late answer", func() bool { return rec.has("The bridge is ready.") })
	time.Sleep(300 * time.Millisecond)
	if r.voiceStarts() != started {
		t.Fatal("late answer played outside the exchange")
	}
	next := r.wake("go ahead")
	if !strings.Contains(string(next.settings.Raw), "The bridge is ready.") {
		t.Fatal("the next session was not seeded with the held answer")
	}
	next.answer(t, "The bridge is ready.")
	waitUntil(t, "answer plays after go ahead", func() bool { return r.voiceStarts() > started })
}
