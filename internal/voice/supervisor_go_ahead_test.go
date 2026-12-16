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
	runParallel(t)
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
	runParallel(t)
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
	runParallel(t)
	c := newFakeConcierge()
	r := newRigWith(t, c, func(cfg *SupervisorConfig, r *rig) {
		v := drivingVoice{r.voice}
		cfg.Voice = func() (SupervisedVoice, error) { return v, nil }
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
	runParallel(t)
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
	runParallel(t)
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
	runParallel(t)
	c := newFakeConcierge()
	r := newRig(t, c)
	holdAgentAnswer(t, r, c)
	r.heardBy("Yeah. LINUX, Whisper. Go ahead.", true, 0)
	if got := waitSaid(t, r.waitSession()); got != heldAgentAnswer {
		t.Fatalf("said %q, want the held answer", got)
	}
}

// TestAGoAheadThatAsksWithNothingWaitingReachesTheConcierge fails if, on
// voice A with nothing waiting, "Wispr, go ahead and summarize ABC-12?" said
// as one call ends the exchange instead of handing the request to the
// Concierge, as the same words split across two results do
// (TestASplitGoAheadWithNothingWaitingKeepsTheRequest; dispatch://INFRA-6916).
// It runs with the call's interims, whose bare "Wispr, go ahead" must end
// nothing before the request comes, and as one final. The control is the
// bare "Wispr, go ahead." with nothing waiting, which opens no exchange and
// asks the Concierge nothing, as on main.
func TestAGoAheadThatAsksWithNothingWaitingReachesTheConcierge(t *testing.T) {
	runParallel(t)
	const said = "Wispr, go ahead and summarize ABC-12?"
	t.Run("with its interims", func(t *testing.T) {
		c := newFakeConcierge("ABC-12 ships tomorrow.")
		r := newRig(t, c)
		r.heard("Wispr,", false, false)
		wake := r.waitSession()
		r.heard("Wispr, go ahead", false, false)
		r.heard(said, true, true)
		if got := r.waitTurn(); !strings.Contains(got, "summarize ABC-12") {
			t.Fatalf("the Concierge got %q, want the request", got)
		}
		if _, _, closed := wake.state(); closed {
			t.Fatal("the call ended though nothing waited")
		}
	})
	t.Run("one final", func(t *testing.T) {
		c := newFakeConcierge("ABC-12 ships tomorrow.")
		r := newRig(t, c)
		r.heard(said, true, true)
		r.waitSession()
		if got := r.waitTurn(); !strings.Contains(got, "summarize ABC-12") {
			t.Fatalf("the Concierge got %q, want the request", got)
		}
	})
	t.Run("control: the bare go-ahead", func(t *testing.T) {
		c := newFakeConcierge()
		r := newRig(t, c)
		r.heard("Wispr, go ahead.", true, true)
		never(t, "a bare go-ahead with nothing waiting opened an exchange", 400*time.Millisecond, func() bool { return len(r.voice.opened) > 0 })
		select {
		case turn := <-c.asked:
			t.Fatalf("the Concierge was asked %q", turn)
		default:
		}
	})
}

// TestABareGoAheadInterimStartsNothing fails if, with nothing waiting, an
// interim "Wispr, go ahead" that asks nothing yet reads the record ahead for
// "go ahead" or, once TurnWait passes before its final, hands "go ahead" to
// the Concierge, which the bare final then cannot stop (Sol's review of
// #217). The control is the request it may become, which the Concierge gets.
func TestABareGoAheadInterimStartsNothing(t *testing.T) {
	runParallel(t)
	c := newFakeConcierge()
	r := newRig(t, c)
	r.heard("Wispr,", false, false)
	r.waitSession()
	r.heard("Wispr, go ahead", false, false)
	time.Sleep(2 * r.s.cfg.TurnWait) // past TurnWait, before the final
	for _, h := range c.heardCalls() {
		if strings.Contains(strings.ToLower(h.words), "go ahead") {
			t.Fatalf("the record was read ahead for %q", h.words)
		}
	}
	select {
	case turn := <-c.asked:
		t.Fatalf("the Concierge was asked %q before the call's final", turn)
	default:
	}
	r.heard("Wispr, go ahead and summarize ABC-12?", true, true)
	if got := r.waitTurn(); !strings.Contains(got, "summarize ABC-12") {
		t.Fatalf("control: the Concierge got %q, want the request", got)
	}
}

// TestAnInterimTheGoAheadReplacedIsNotAnswered fails if, with nothing
// waiting on voice A, the words of an interim a bare go-ahead interim
// replaced are handed to the Concierge once TurnWait passes: "go" from
// "Wispr, go", or a request the next interim took back (Sol's second review
// of #217). The real request, when its final comes, reaches the Concierge,
// and a bare final asks nothing.
func TestAnInterimTheGoAheadReplacedIsNotAnswered(t *testing.T) {
	runParallel(t)
	t.Run("a partial go-ahead", func(t *testing.T) {
		c := newFakeConcierge("ABC-12 ships tomorrow.")
		r := newRig(t, c)
		r.heard("Wispr, go", false, false)
		r.waitSession()
		r.heard("Wispr, go ahead", false, false)
		r.heard("Wispr, go ahead and", false, false)
		time.Sleep(2 * r.s.cfg.TurnWait)
		r.heard("Wispr, go ahead and summarize ABC-12?", true, true)
		if got := r.waitTurn(); !strings.Contains(got, "summarize ABC-12") {
			t.Fatalf("the Concierge got %q first, want the request", got)
		}
	})
	t.Run("a request taken back", func(t *testing.T) {
		c := newFakeConcierge()
		r := newRig(t, c)
		r.heard("Wispr, go ahead and summarize ABC-12", false, false)
		r.waitSession()
		r.heard("Wispr, go ahead", false, false)
		time.Sleep(2 * r.s.cfg.TurnWait)
		r.heard("Wispr, go ahead.", true, true)
		select {
		case turn := <-c.asked:
			t.Fatalf("the Concierge was asked %q, which the next interim took back", turn)
		case <-time.After(300 * time.Millisecond):
		}
	})
}

// TestAGoAheadWithPolitenessOrKeysIsNoRequest fails if, with nothing
// waiting, "Wispr, go ahead, please.", "Wispr, go ahead, ABC-12, please." or
// "Wispr, go ahead, ABC-12 and XYZ-34." opens an exchange or asks the
// Concierge: none asks for anything past the invitation (Sol's review of
// #217). A request with a number that names no project ("summarize 217") is
// one, and reaches the Concierge.
func TestAGoAheadWithPolitenessOrKeysIsNoRequest(t *testing.T) {
	runParallel(t)
	projects := func(cfg *SupervisorConfig, _ *rig) {
		cfg.ProjectKeys = func() []string { return []string{"ABC", "XYZ"} }
	}
	for _, said := range []string{"Wispr, go ahead, please.", "Wispr, go ahead, ABC-12, please.", "Wispr, go ahead, ABC-12 and XYZ-34."} {
		t.Run(said, func(t *testing.T) {
			c := newFakeConcierge()
			r := newRigWith(t, c, projects)
			r.heard(said, true, true)
			never(t, "an invitation with nothing waiting opened an exchange", 400*time.Millisecond, func() bool { return len(r.voice.opened) > 0 })
			select {
			case turn := <-c.asked:
				t.Fatalf("the Concierge was asked %q", turn)
			default:
			}
		})
	}
	for _, said := range []string{"Wispr, go ahead, summarize 217?", "Wispr, go on, explain 42?"} {
		t.Run(said, func(t *testing.T) {
			c := newFakeConcierge("Done.")
			r := newRigWith(t, c, projects)
			r.heard(said, true, true)
			r.waitSession()
			if got := r.waitTurn(); !strings.Contains(got, "2") {
				t.Fatalf("the Concierge got %q, want the request", got)
			}
		})
	}
}

// TestASplitGoAheadWithNothingWaitingKeepsTheRequest fails if "Whisper." and
// then "Go ahead and summarize ABC-12?" in a result of its own, with nothing
// waiting, ends the call instead of handing the request to the Concierge
// (Sol's second review of #216), on voice A or a driving voice.
func TestASplitGoAheadWithNothingWaitingKeepsTheRequest(t *testing.T) {
	runParallel(t)
	t.Run("voice A", func(t *testing.T) {
		c := newFakeConcierge("ABC-12 ships tomorrow.")
		r := newRig(t, c)
		r.heardBy("Whisper.", true, 0)
		wake := r.waitSession()
		r.heardBy("Go ahead and summarize ABC-12?", true, 0)
		if got := r.waitTurn(); !strings.Contains(got, "summarize ABC-12") {
			t.Fatalf("the Concierge got %q, want the request", got)
		}
		if _, _, closed := wake.state(); closed {
			t.Fatal("the call ended though nothing waited")
		}
	})
	t.Run("a driving voice", func(t *testing.T) {
		r := newDrivingRigWith(t, time.Minute, newFakeConcierge())
		r.heardBy("Whisper.", true, 0)
		wake := r.waitSession()
		r.heardBy("Go ahead and summarize ABC-12?", true, 0)
		eventually(t, "the request in the exchange", func() bool { return strings.Contains(wake.x.Room().Request, "summarize ABC-12") })
		if _, _, closed := wake.state(); closed {
			t.Fatal("the call ended though nothing waited")
		}
	})
}

// TestAGoAheadAfterAMisheardNameIsNoInvitation fails if "Go ahead.", after
// a wake the final took back ("Whisper networks are a problem."), speaks the
// held answer: the misheard-name hold admits only a question or a call
// (Sol's second review of #216). The control is the hold itself, and the
// exchange ending as misheard once TurnWait passes.
func TestAGoAheadAfterAMisheardNameIsNoInvitation(t *testing.T) {
	runParallel(t)
	c := newFakeConcierge()
	r := newRig(t, c)
	holdAgentAnswer(t, r, c)
	r.heardBy("Whisper,", false, 0)
	wake := r.waitSession()
	r.heardBy("Whisper networks are a problem.", true, 0)
	r.s.mu.Lock()
	held := r.s.ex != nil && r.s.ex.misheardHold
	r.s.mu.Unlock()
	if !held {
		t.Fatal("control: the final that took the name back put the exchange in no misheard-name hold")
	}
	r.heardBy("Go ahead.", true, 0)
	never(t, "a go-ahead after a misheard name spoke the held answer", 400*time.Millisecond, func() bool { return len(r.voice.opened) > 0 })
	eventually(t, "the misheard wake's exchange ended", func() bool { _, _, closed := wake.state(); return closed })
	if pendingCount(r) != 1 {
		t.Fatal("the held answer no longer waits")
	}
}

// TestReportedSpeechStopsNothing fails if "Tell Whisper, stop.", said about
// Wispr, stops an exchange that is answering (Sol's second review of #216).
// The control, "Whisper, stop.", stops it.
func TestReportedSpeechStopsNothing(t *testing.T) {
	runParallel(t)
	c := newFakeConcierge()
	c.hold = true
	r := newRig(t, c)
	sess := r.ask("what is the budget?")
	closed := func() bool { _, _, closed := sess.state(); return closed }
	r.heardBy("Tell Whisper, stop.", true, 0)
	never(t, "reported speech stopped the exchange", 300*time.Millisecond, closed)
	r.heardBy("Whisper, stop.", true, 0)
	eventually(t, "control: the call to stop stopped the exchange", closed)
}

// heardSaidAt is heard, a final or an interim, with each word captured at,
// 0.2 s apart, and the result arriving at at too, as a late result of
// earlier speech does.
func (r *rig) heardSaidAt(text string, final bool, at time.Time) {
	r.t.Helper()
	r.mu.Lock()
	closings, start := r.closings, r.start
	if final {
		r.start += 5
	}
	r.mu.Unlock()
	tr := transcriptOf(text, start, final, final, closings)
	tr.At = at
	for i := range tr.Words {
		tr.Words[i].At = at.Add(time.Duration(i) * 200 * time.Millisecond)
	}
	r.s.OnTranscript(&tr)
}

// TestALateBareInterimKeepsTheFollowUp fails if, on voice A with nothing
// waiting, a late interim "Wispr, go ahead" of the call voice A already
// answered, captured before that answer, takes the place of the follow-up
// question the room is asking: once TurnWait passes the exchange ends with no
// follow-up instead of answering it (Sol's third review of #217). The control
// is the same late result with words that ask, which the follow-up survives.
func TestALateBareInterimKeepsTheFollowUp(t *testing.T) {
	runParallel(t)
	const followUpQuestion = "And when will it ship?"
	for _, late := range []string{"Wispr, go ahead", "control: Wispr, go ahead and summarize ABC-12"} {
		t.Run(late, func(t *testing.T) {
			late = strings.TrimPrefix(late, "control: ")
			c := newFakeConcierge("ABC-12 is in review.")
			r := newRigWith(t, c, func(cfg *SupervisorConfig, _ *rig) { cfg.FollowUpWait = time.Minute })
			wakeAt := time.Now().Add(-5 * time.Second) // the call's words, all before its answer
			r.heardSaidAt("Wispr, go ahead and summarize ABC-12?", true, wakeAt)
			sess := r.waitSession()
			if got := r.waitTurn(); !strings.Contains(got, "summarize ABC-12") {
				t.Fatalf("control: the Concierge got %q, want the request", got)
			}
			waitSaid(t, sess)
			r.speaker.finish(audio.InputVoice)
			r.waitEvent("voice_spoken:sess-1")
			r.heard(followUpQuestion, false, false)
			r.heardSaidAt(late, false, wakeAt) // a late result of the call already answered
			if got := r.waitTurn(); got != followUpQuestion {
				t.Fatalf("the follow-up turn is %q, want %q", got, followUpQuestion)
			}
		})
	}
}

// TestAQuotedSplitGoAheadIsNoInvitation fails if a quoted "Go ahead." in a
// result of its own after "Whisper." speaks the held answer, whatever the
// mark: quoted words are a report, not a call (Sol's third and fourth reviews
// of #216).
func TestAQuotedSplitGoAheadIsNoInvitation(t *testing.T) {
	runParallel(t)
	for _, said := range []string{
		"“Go ahead.” is what she said.",
		"('Go ahead.') is what she said.",
		"’Go ahead.’ is what she said.",
		"＂Go ahead.＂ is what she said.",
	} {
		t.Run(said, func(t *testing.T) {
			c := newFakeConcierge()
			r := newRig(t, c)
			holdAgentAnswer(t, r, c)
			r.heardBy("Whisper.", true, 0)
			r.waitSession()
			r.heardBy(said, true, 0)
			never(t, "a quoted go-ahead spoke the held answer", 400*time.Millisecond, func() bool { return len(r.voice.opened) > 0 })
			if pendingCount(r) != 1 {
				t.Fatal("the held answer no longer waits")
			}
		})
	}
}

// TestAnOlderSplitResultIsNoInvitation fails if a late result of "Go
// ahead.", captured 5 s before the "Whisper." that opened the exchange,
// speaks the held answer: only words said after the name are its call (Sol's
// third review of #216). The control is the same result captured after the
// name, which speaks it.
func TestAnOlderSplitResultIsNoInvitation(t *testing.T) {
	runParallel(t)
	for _, drives := range []bool{false, true} {
		for _, after := range []bool{false, true} {
			name := map[bool]string{false: "voice A", true: "a driving voice"}[drives] + map[bool]string{false: "/said before the name", true: "/control: said after the name"}[after]
			t.Run(name, func(t *testing.T) {
				c := newFakeConcierge()
				var r *rig
				if drives {
					r = newDrivingRigWith(t, time.Minute, c)
				} else {
					r = newRig(t, c)
				}
				holdAgentAnswer(t, r, c)
				wakeAt := time.Now()
				r.heardSaidAt("Whisper.", true, wakeAt)
				r.waitSession()
				goAt := wakeAt.Add(-5 * time.Second)
				if after {
					goAt = wakeAt.Add(time.Second)
				}
				r.heardSaidAt("Go ahead.", true, goAt)
				spoke := func() bool { return len(r.voice.opened) > 0 }
				if after {
					eventually(t, "the held answer spoken", spoke)
					return
				}
				never(t, "an older result spoke the held answer", 400*time.Millisecond, spoke)
			})
		}
	}
}

// TestAHeldAnswerStopsWaitingAfterAnswerWait fails if a held answer nobody
// invites keeps the waiting light on past AnswerWait, as one did for 11
// minutes in the office on 2026-11-30 (dispatch://INFRA-6916), or is spoken
// on a "Wispr, go ahead" said after it dropped. The control holds the light
// on before AnswerWait has passed.
func TestAHeldAnswerStopsWaitingAfterAnswerWait(t *testing.T) {
	runParallel(t)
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
