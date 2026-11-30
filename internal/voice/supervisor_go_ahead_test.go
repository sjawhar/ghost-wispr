package voice

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// heldAgentAnswer is an issue's agent's answer, held for "Wispr, go ahead",
// as the office's was on 2026-11-30 (dispatch://INFRA-6916).
const heldAgentAnswer = "I am the agent working ABC-12, and I will put the meeting's notes there once someone confirms."

// heardBy is heard with each word's speaker number as Deepgram gives it: a
// word past the end of speakers keeps speaker 0.
func (r *rig) heardBy(text string, final bool, speakers ...int) {
	r.t.Helper()
	r.mu.Lock()
	closings, start := r.closings, r.start
	if final {
		r.start += 5
	}
	r.mu.Unlock()
	tr := transcriptOf(text, start, final, final, closings)
	for i := range tr.Words {
		if i < len(speakers) {
			tr.Words[i].Speaker = speakers[i]
		}
	}
	r.s.OnTranscript(&tr)
}

// holdAgentAnswer hands r the held answer, which waits for "Wispr, go
// ahead": it says no asked time, as one a room word followed does.
func holdAgentAnswer(t *testing.T, r *rig, c *fakeConcierge) {
	t.Helper()
	c.answers <- PendingAnswer{TaskID: "t1", SessionID: "sess-1", IssueKey: "ABC-12", Text: heldAgentAnswer}
	r.waitEvent(EventAnswerReady + ":sess-1")
	never(t, "the held answer spoke with nobody inviting it", 300*time.Millisecond, func() bool { return len(r.voice.opened) > 0 })
}

// TestGoAheadAfterItsOwnInterimSpeaksTheAnswerOnADrivingVoice fails if
// "Wispr, go ahead", said as the office said it on 2026-11-30 to GPT-Live
// (voice B), does not speak the held answer: the interim "Whisper," opened a
// wake exchange of a voice that drives its own turn, and the final came with
// "go ahead." in another speaker's words (dispatch://INFRA-6916). Before the
// fix, the go-ahead left that exchange open and so spoke nothing, and the
// vendor took the call for a question.
func TestGoAheadAfterItsOwnInterimSpeaksTheAnswerOnADrivingVoice(t *testing.T) {
	c := newFakeConcierge()
	r := newDrivingRigWith(t, time.Minute, c)
	holdAgentAnswer(t, r, c)

	r.heardBy("Whisper,", false, 0)
	wake := r.waitSession()
	r.heardBy("Whisper, go ahead.", true, 0, 3, 3)
	answer := r.waitSession()
	if got := waitSaid(t, answer); got != heldAgentAnswer {
		t.Fatalf("said %q, want the held answer", got)
	}
	eventually(t, "the wake exchange ended", func() bool { _, _, closed := wake.state(); return closed })
	eventually(t, "nothing waits", func() bool { return pendingCount(r) == 0 })
}

// TestGoAheadCutsTheDelegationItsOwnInterimStarted fails if "Wispr, go
// ahead" does not speak the held answer when the driving voice delegated the
// call before the final came: GPT-Live sent its delegation 1.2 s after the
// interim "Whisper," and before the unit's transcript held
// "go ahead" (dispatch://INFRA-6916). The delegation's Concierge call must end
// with its exchange, and the held answer speak.
func TestGoAheadCutsTheDelegationItsOwnInterimStarted(t *testing.T) {
	c := newFakeConcierge()
	c.hold = true // the Concierge works on the delegation until its exchange ends
	r := newDrivingRigWith(t, time.Minute, c)
	holdAgentAnswer(t, r, c)

	r.heardBy("Whisper,", false, 0)
	wake := r.waitSession()
	r.waitEvent(EventExchangeStarted + ":sess-1")
	delegated := make(chan error, 1)
	go func() {
		_, err := wake.x.Tools.Run(t.Context(), ToolCall{ID: "item_1", Name: AnswerTool, Args: json.RawMessage(`{"question":"Whisper"}`)})
		delegated <- err
	}()
	r.waitTurn() // the delegation reached the Concierge
	r.heardBy("Whisper, go ahead.", true, 0, 3, 3)
	answer := r.waitSession()
	if got := waitSaid(t, answer); got != heldAgentAnswer {
		t.Fatalf("said %q, want the held answer", got)
	}
	select {
	case <-c.cancelled:
	case <-time.After(testWait):
		t.Fatal("the delegation's Concierge call did not end with its exchange")
	}
	select {
	case err := <-delegated:
		if err == nil {
			t.Fatal("the delegation answered, though the go-ahead ended its exchange")
		}
	case <-time.After(testWait):
		t.Fatal("the delegation did not return")
	}
	eventually(t, "the wake exchange ended", func() bool { _, _, closed := wake.state(); return closed })
}

// TestGoAheadInADrivingVoicesFollowUpSpeaksTheAnswer fails if "Wispr, go
// ahead", said in the follow-up window after a driving voice answered another
// question, does not speak the answer that waits: the README promises it
// speaks the held answer, and no exchange of a driving voice may hold it back.
func TestGoAheadInADrivingVoicesFollowUpSpeaksTheAnswer(t *testing.T) {
	c := newFakeConcierge()
	r := newRigWith(t, c, func(cfg *SupervisorConfig, r *rig) {
		v := drivingVoice{r.voice}
		cfg.Voice = func() (Voice, error) { return v, nil }
		cfg.IdleWait, cfg.FollowUpWait = time.Minute, time.Minute // neither ends the exchange first
	})
	r.heardBy("Whisper, what is happening with the budget?", true, 0)
	sess := r.waitSession()
	speakAs(t, sess, "I could not find that in Dispatch.")
	r.waitSpeaking()
	r.speaker.finish(audio.InputVoice) // the follow-up window opens
	holdAgentAnswer(t, r, c)
	if _, _, closed := sess.state(); closed {
		t.Fatal("control: the exchange ended before the go-ahead")
	}

	r.heardBy("Whisper, go ahead.", true, 0, 3, 3)
	answer := r.waitSession()
	if got := waitSaid(t, answer); got != heldAgentAnswer {
		t.Fatalf("said %q, want the held answer", got)
	}
	eventually(t, "the earlier exchange ended", func() bool { _, _, closed := sess.state(); return closed })
}

// TestGoAheadWithNothingWaitingLeavesADrivingVoicesExchange fails if "Wispr,
// go ahead" with no answer or hand waiting ends a driving voice's exchange,
// or leaves its words out of the exchange's request, the room's words a
// vendor's delegation answers (Sol's review of #216: GPT-Live's delegation
// waited for a request that never came): "Wispr, go ahead and ask the agent
// on ABC-12" is a request to it. The control is the same words with an answer
// waiting, which end the exchange.
func TestGoAheadWithNothingWaitingLeavesADrivingVoicesExchange(t *testing.T) {
	for _, waiting := range []bool{false, true} {
		name := "nothing waits"
		if waiting {
			name = "control: an answer waits"
		}
		t.Run(name, func(t *testing.T) {
			c := newFakeConcierge()
			r := newDrivingRigWith(t, time.Minute, c)
			if waiting {
				holdAgentAnswer(t, r, c)
			}
			r.heardBy("Whisper,", false, 0)
			wake := r.waitSession()
			r.heardBy("Whisper, go ahead and ask the agent on ABC-12.", true, 0)
			closed := func() bool { _, _, closed := wake.state(); return closed }
			if waiting {
				eventually(t, "the exchange ended for the answer that waits", closed)
				return
			}
			never(t, "the exchange ended with nothing waiting", 300*time.Millisecond, closed)
			if got := wake.x.Room().Request; !strings.Contains(got, "ask the agent on ABC-12") {
				t.Fatalf("the exchange's request is %q, want the call's words for the vendor's delegation", got)
			}
		})
	}
}

// TestGoAheadInItsOwnResultSpeaksTheAnswer fails if "Whisper." and then, in
// a result of its own, "Go ahead." does not speak the held answer, as in the
// office at 18:51Z on 2026-11-30, where the Concierge searched Dispatch for
// "ahead" (dispatch://INFRA-6916). It runs on voice A and on a driving voice.
func TestGoAheadInItsOwnResultSpeaksTheAnswer(t *testing.T) {
	for _, drives := range []bool{false, true} {
		t.Run(map[bool]string{false: "voice A", true: "a driving voice"}[drives], func(t *testing.T) {
			c := newFakeConcierge()
			var r *rig
			if drives {
				r = newDrivingRigWith(t, time.Minute, c)
			} else {
				r = newRig(t, c)
			}
			holdAgentAnswer(t, r, c)
			r.heardBy("Whisper.", true, 0)
			wake := r.waitSession()
			r.heardBy("Go ahead.", true, 0)
			if got := waitSaid(t, r.waitSession()); got != heldAgentAnswer {
				t.Fatalf("said %q, want the held answer", got)
			}
			eventually(t, "the wake exchange ended", func() bool { _, _, closed := wake.state(); return closed })
			select {
			case turn := <-c.asked:
				t.Fatalf("the Concierge was asked %q", turn)
			case <-time.After(200 * time.Millisecond):
			}
		})
	}
}

// TestGoAheadAfterANameInsideASentenceSpeaksTheAnswer fails if "Yeah.
// LINUX, Whisper. Go ahead.", one result in the office at 18:44Z on
// 2026-11-30, does not speak the held answer: the name is the sentence's
// second word, not its first (dispatch://INFRA-6916).
func TestGoAheadAfterANameInsideASentenceSpeaksTheAnswer(t *testing.T) {
	c := newFakeConcierge()
	r := newRig(t, c)
	holdAgentAnswer(t, r, c)
	r.heardBy("Yeah. LINUX, Whisper. Go ahead.", true, 0)
	if got := waitSaid(t, r.waitSession()); got != heldAgentAnswer {
		t.Fatalf("said %q, want the held answer", got)
	}
}

// TestAHeldAnswerStopsWaitingAfterAnswerWait fails if a held answer nobody
// invites keeps the waiting light on past AnswerWait, as one did for 11
// minutes in the office on 2026-11-30 (dispatch://INFRA-6916), or is spoken
// on a "Wispr, go ahead" said after it dropped. The control holds the light
// on before AnswerWait has passed.
func TestAHeldAnswerStopsWaitingAfterAnswerWait(t *testing.T) {
	c := newFakeConcierge()
	light := &fakeWaitingLight{}
	r := newRigWith(t, c, func(cfg *SupervisorConfig, _ *rig) {
		cfg.WaitingLight = light
		cfg.AnswerWait = 600 * time.Millisecond
	})
	holdAnswer(t, r, light, "t1", heldAgentAnswer)
	never(t, "control: the light went off before AnswerWait", 300*time.Millisecond, func() bool { return !light.lit() })
	eventually(t, "the light off once AnswerWait passed", func() bool { return !light.lit() && pendingCount(r) == 0 })
	r.heard("Wispr, go ahead.", true, true)
	never(t, "the dropped answer spoke", 400*time.Millisecond, func() bool { return len(r.voice.opened) > 0 })
}
