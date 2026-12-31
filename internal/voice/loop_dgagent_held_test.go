package voice_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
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
// exchange ended, so that what it says next is held. change, if set, changes the
// rig before the loop starts.
func dgLateRig(t *testing.T, change ...func(*dgRig)) (*liveHeldRecord, *dgRig, *dgConn) {
	t.Helper()
	rec := &liveHeldRecord{}
	r := newDGRig(t, func(r *dgRig) {
		r.rec = rec
		for _, f := range change {
			f(r)
		}
	})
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

// TestAWakeTellsDeepgramWhatOneReadOfTheRecordHolds fails if the Settings that
// Deepgram receives at a wake, which opens a session for each exchange, do not
// end the History with the late reply that waits, or say that results wait when
// none does; if they say that the voice may have been in the middle of a reply
// that was decided, or do not of one that was not; if they say that the room
// heard anything; or if any of it comes from one more read of the record, which
// can say something else. Each think model's prompt is checked. It fails too
// unless the wake writes one timing line that says whether it told Deepgram of
// held results, and how many.
func TestAWakeTellsDeepgramWhatOneReadOfTheRecordHolds(t *testing.T) {
	const reply = "The bridge is ready."
	for _, tc := range []struct {
		name  string
		cut   bool // the wake comes before the reply is decided
		heard bool // the room heard the next session say the reply before the wake
	}{
		{"a reply is held", false, false},
		{"the wake cuts the reply", true, false},
		{"nothing is held", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &changingRecord{asIs: 1}
			rows, r, c := dgLateRig(t, func(r *dgRig) { rec.Recorder, r.rec = r.rec, rec })
			said := c.obs.count(voice.Said)
			c.ConversationText("assistant", reply)
			c.Samples(tone(100 * time.Millisecond))
			waitUntil(t, "late transcript", func() bool { return c.obs.count(voice.Said) > said })
			if !tc.cut {
				c.AgentAudioDone()
				if got := c.obs.delivered(t, c.obs.saidAfter(said)); got != voice.OutcomeHeld {
					t.Fatalf("control: the late reply was decided %d, want held", got)
				}
				r.clock.Advance(time.Second)
				waitUntil(t, "the late reply in the record", func() bool { return rows.has(reply) })
			}
			if tc.heard {
				next := r.wake("go ahead")
				next.answer(t, reply)
				if got := next.obs.delivered(t, next.obs.saidAfter(0)); got != voice.OutcomeConfirmed {
					t.Fatalf("control: the next session's reply was decided %d, want heard", got)
				}
				r.clock.Advance(voice.ExchangeQuietWait + 100*time.Millisecond)
				waitUntil(t, "no held result once the room heard the reply", func() bool { return !rows.has(reply) })
			}
			rec.armed.Store(true)
			lines := len(r.wakeTold())
			settings := r.wake("anything else").settings
			last := ""
			for _, message := range settings.Agent.Context.Messages {
				last = message.Content
				if claimsHeard(last) {
					t.Errorf("the History that Deepgram received says %q: the record cannot show that the room heard all it said", last)
				}
			}
			if !tc.heard && last != reply {
				t.Errorf("the History that Deepgram received ends with %q, want the late reply %q", last, reply)
			}
			if len(settings.Agent.Think) == 0 {
				t.Fatal("control: Deepgram received no prompt")
			}
			for _, think := range settings.Agent.Think {
				if got := strings.Contains(think.Prompt, "results the room has not heard"); got == tc.heard {
					t.Errorf("Deepgram received a prompt that says results wait: %v, want %v: %s", got, !tc.heard, think.Prompt)
				}
				if got := strings.Contains(think.Prompt, "in the middle"); got != tc.cut {
					t.Errorf("Deepgram received a prompt that says that the voice may have been in the middle: %v, want %v: %s", got, tc.cut, think.Prompt)
				}
				if claimsHeard(think.Prompt) {
					t.Errorf("Deepgram received the prompt %q: the record cannot show that the room heard all it said", think.Prompt)
				}
			}
			if strings.Contains(string(settings.Raw), changedTo) {
				t.Errorf("Deepgram received %q, which came after the wake read the record: %s", changedTo, settings.Raw)
			}
			held := 1
			if tc.heard {
				held = 0
			}
			waitUntil(t, "the wake's line of what it told Deepgram", func() bool { return len(r.wakeTold()) > lines })
			if got, want := r.wakeTold()[lines:], []string{wakeToldLine(config.VoiceEngineDGAgent, held)}; !slices.Equal(got, want) {
				t.Errorf("the wake wrote the wake_told lines %q, want %q", got, want)
			}
			rec.readAsIs(t)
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

// stateTools is heldTools with the unit's own wispr_state.
type stateTools struct {
	*heldTools
	state *tools.Set
}

func (f stateTools) Functions() []tools.Function {
	return append(f.heldTools.Functions(), f.state.Functions()...)
}

//nolint:gocritic // hugeParam: Tools.Run's contract passes the call by value.
func (f stateTools) Run(ctx context.Context, c tools.Call) tools.Result {
	if c.Name == "wispr_state" {
		return f.state.Run(ctx, c)
	}
	return f.heldTools.Run(ctx, c)
}

// TestTheEndOfADeepgramReplyWaitsAfterTheRoomHeardItsStart fails if what
// Deepgram goes on to say of a late reply, once the room heard its start from
// the next session, does not wait: the Settings of the session after that hold
// it, and so does the record once the reply is decided. The start gets its row
// at the wake that opens the next session, or at that session's wispr_state
// call. The start is most of the reply, so that a judgement of the whole reply
// would end it. Its control is a next session that says something else: the
// whole reply waits.
func TestTheEndOfADeepgramReplyWaitsAfterTheRoomHeardItsStart(t *testing.T) {
	const start, end = "Apple banana cherry dragon eagle falcon.", "Grape hammer island."
	for _, tc := range []struct {
		name string
		call bool
		says string
	}{
		{"a wake writes the start", false, start},
		{"a wispr_state call writes the start", true, start},
		{"the next session says something else", false, "Nothing else happened today."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, r, old := dgLateRig(t, func(r *dgRig) {
				r.functions = stateTools{heldTools: r.tools, state: voice.WisprState(r.rec)}
			})
			say := func(text string) (fragment string) {
				n := old.obs.count(voice.Said)
				old.ConversationText("assistant", text)
				old.Samples(tone(100 * time.Millisecond))
				waitUntil(t, "the late reply's "+text, func() bool { return old.obs.count(voice.Said) > n })
				return old.obs.saidAfter(n)
			}
			var next *dgConn
			var first string
			if tc.call {
				next = r.wake("go ahead")
				first = say(start)
				next.FunctionCallRequest(dgagenttest.Call{ID: "state", Name: "wispr_state", Arguments: "{}", ClientSide: true})
				waitUntil(t, "wispr_state answered", func() bool { return slices.Contains(next.responses(), "state") })
				if answer := string(next.got(dgagenttest.FunctionCallResponse)[0].Raw); !strings.Contains(answer, start) {
					t.Fatalf("control: wispr_state answered %s, want the start of the reply as a held result", answer)
				}
			} else {
				first = say(start)
				next = r.wake("go ahead")
			}
			if !rec.has(start) {
				t.Fatal("control: the start of the reply does not wait before the room hears anything")
			}
			r.clock.Advance(time.Second) // what the next session says comes after the start
			next.answer(t, tc.says)
			if got := next.obs.delivered(t, next.obs.saidAfter(0)); got != voice.OutcomeConfirmed {
				t.Fatalf("control: the next session's reply was decided %d, want heard", got)
			}
			waits := start + " " + end // Deepgram's session puts a space between its sentences
			if tc.says == start {
				waits = end
				waitUntil(t, "the start of the reply to wait no more", func() bool { return !rec.has(start) })
			}
			r.clock.Advance(time.Second)
			last := say(end)
			if old.obs.outcomeOf(first) != 0 || old.obs.outcomeOf(last) != 0 {
				t.Fatal("control: the late reply was decided before all of it came")
			}
			r.quietPastWork() // the next session's exchange ends, also while the session still counts its call as work
			waitUntil(t, "the end of the next session's exchange", func() bool { return next.closed() || next.obs.held() })
			waitUntil(t, "the end of the reply in the record", func() bool {
				rows, _ := rec.VoiceItems("sess-1")
				return slices.ContainsFunc(rows, func(row storage.VoiceItem) bool { return strings.Contains(row.Text, end) })
			})
			told := ""
			for _, message := range r.wake("anything else").settings.Agent.Context.Messages {
				told = message.Content
			}
			if told != waits {
				t.Errorf("the History that the session after received ends with %q, want %q", told, waits)
			}
			old.AgentAudioDone()
			for _, fragment := range []string{first, last} {
				if got := old.obs.delivered(t, fragment); got != voice.OutcomeHeld {
					t.Fatalf("control: the late reply was decided %d, want held", got)
				}
			}
			r.clock.Advance(time.Second)
			waitUntil(t, "the late reply decided in the record", func() bool {
				text := ""
				items, _ := rec.VoiceItems("sess-1")
				for i := range items {
					if items[i].Kind == "said" && items[i].Status == storage.VoiceDeliveryHeld {
						text += items[i].Text
					}
				}
				return text == start+" "+end
			})
			waitUntil(t, "what waits of the decided reply", func() bool { return rec.has(waits) })
			time.Sleep(100 * time.Millisecond) // nothing changes it after
			if !rec.has(waits) {
				t.Errorf("once the reply is decided, %q does not wait", waits)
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
