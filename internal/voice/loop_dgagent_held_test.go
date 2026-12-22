package voice_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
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

func TestALateAnswerIsHeldAndPlaysOnGoAheadDeepgram(t *testing.T) {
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
