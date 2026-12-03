package voice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// The Concierge's model decides each turn (dispatch://INFRA-7162, R5 of
// dispatch://INFRA-4592): the Supervisor keeps only the floor commands, and
// hands every other turn to the Concierge, a follow-up with no question mark
// too, with what waits on the floor for the model to read.

// answerCount is how many turns the Concierge was handed.
func answerCount(c *fakeConcierge) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.turns)
}

// TestFloorCommandsStayInCode fails if a floor command reaches the
// Concierge, whose model would then decide it: "Wispr, stop", the go-ahead
// forms of #216 and #217, "Wispr, never mind", "Thanks, Wispr" and "Wispr,
// who has a hand up?" are the Supervisor's own, done at once and the same way
// every time. Each case counts the turns handed to Answer before and after
// the command.
func TestFloorCommandsStayInCode(t *testing.T) {
	for _, tc := range []struct {
		name string
		// run says the command, after setting up what it acts on, and
		// waits until it took effect; it returns the turns the Concierge
		// had before the command.
		run func(t *testing.T, r *rig, c *fakeConcierge) int
	}{
		{"Wispr, stop", func(t *testing.T, r *rig, c *fakeConcierge) int {
			sess := r.ask("what is happening?")
			waitSaid(t, sess)
			before := answerCount(c)
			r.heard("Wispr, stop.", true, true)
			eventually(t, "the exchange ended", func() bool { _, _, closed := sess.state(); return closed })
			return before
		}},
		{"Wispr, go ahead", func(t *testing.T, r *rig, c *fakeConcierge) int {
			holdAgentAnswer(t, r, c)
			r.heard("Wispr, go ahead.", true, true)
			if got := waitSaid(t, r.waitSession()); got != heldAgentAnswer {
				t.Fatalf("said %q, want the held answer", got)
			}
			return 0
		}},
		{"Whisper. / Go ahead.", func(t *testing.T, r *rig, c *fakeConcierge) int {
			holdAgentAnswer(t, r, c)
			r.heardBy("Whisper.", true, 0)
			r.waitSession()
			r.heardBy("Go ahead.", true, 0)
			if got := waitSaid(t, r.waitSession()); got != heldAgentAnswer {
				t.Fatalf("said %q, want the held answer", got)
			}
			return 0
		}},
		{"Yeah. LINUX, Whisper. Go ahead.", func(t *testing.T, r *rig, c *fakeConcierge) int {
			holdAgentAnswer(t, r, c)
			r.heardBy("Yeah. LINUX, Whisper. Go ahead.", true, 0)
			if got := waitSaid(t, r.waitSession()); got != heldAgentAnswer {
				t.Fatalf("said %q, want the held answer", got)
			}
			return 0
		}},
		{"Wispr, never mind", func(t *testing.T, r *rig, c *fakeConcierge) int {
			r.heard("Wispr, never mind.", true, true)
			eventually(t, "the never mind reached the questions", func() bool { return len(c.neverMindCalls()) == 1 })
			return 0
		}},
		{"Thanks, Wispr", func(t *testing.T, r *rig, c *fakeConcierge) int {
			sess := r.ask("what is happening?")
			waitSaid(t, sess)
			r.speaker.finish(audio.InputVoice)
			r.waitEvent("voice_spoken:sess-1")
			before := answerCount(c)
			r.heard("Thanks, Wispr.", true, true)
			eventually(t, "the exchange ended", func() bool { _, _, closed := sess.state(); return closed })
			return before
		}},
		{"Wispr, who has a hand up?", func(t *testing.T, r *rig, c *fakeConcierge) int {
			r.heard("Wispr, who has a hand up?", true, true)
			if got := waitSaid(t, r.waitSession()); got == "" {
				t.Fatal("the hands were not said")
			}
			return 0
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newFakeConcierge("The voice issue is in review.")
			r := newRigWith(t, c, func(cfg *SupervisorConfig, _ *rig) { cfg.FollowUpWait = time.Minute })
			before := tc.run(t, r, c)
			never(t, "the command reached the Concierge", 300*time.Millisecond, func() bool { return answerCount(c) != before })
		})
	}
}

// TestAFollowUpWithNoQuestionMarkReachesTheModel fails if words said in the
// follow-up window with no question mark are dropped as side talk by the
// Supervisor, as before R5 of v37: the Concierge's model now decides whether
// they were for Wispr ("No. I meant DEF-16.", row 7 of the review of
// 2026-11-30). The turn is marked a follow-up.
func TestAFollowUpWithNoQuestionMarkReachesTheModel(t *testing.T) {
	const reply = "No. I meant DEF-16, and now you are flashing a green light at me."
	c := newFakeConcierge("The voice issue is in review.")
	r := newRigWith(t, c, func(cfg *SupervisorConfig, _ *rig) { cfg.FollowUpWait = time.Minute })
	sess := r.ask("what is happening?")
	waitSaid(t, sess)
	r.speaker.finish(audio.InputVoice)
	r.waitEvent("voice_spoken:sess-1")
	r.heard(reply, true, true)
	if got := r.waitTurn(); got != reply {
		t.Fatalf("follow-up turn %q, want %q", got, reply)
	}
	c.mu.Lock()
	x := c.exchanges[len(c.exchanges)-1]
	c.mu.Unlock()
	if !x.FollowUpTurn {
		t.Fatal("the follow-up was not marked a follow-up turn")
	}
}

// TestSideTalkTheModelEndsClosesTheFollowUpWindow fails if a follow-up the
// Concierge's model ended in silence (ErrSideTalk) speaks anything, keeps the
// exchange open, or was read for in Dispatch while it was said: a follow-up
// may be side talk, so nothing reads ahead for it.
func TestSideTalkTheModelEndsClosesTheFollowUpWindow(t *testing.T) {
	const sideTalk = "Okay, let's move on to the budget review next."
	c := newFakeConcierge("The voice issue is in review.")
	c.turnErrs = map[string]error{sideTalk: fmt.Errorf("concierge: %w", ErrSideTalk)}
	r := newRigWith(t, c, func(cfg *SupervisorConfig, _ *rig) { cfg.FollowUpWait = time.Minute })
	sess := r.ask("what is happening?")
	waitSaid(t, sess)
	r.speaker.finish(audio.InputVoice)
	r.waitEvent("voice_spoken:sess-1")
	r.heard(sideTalk, true, true)
	if got := r.waitTurn(); got != sideTalk {
		t.Fatalf("follow-up turn %q, want the side talk", got)
	}
	eventually(t, "the window closed on side talk", func() bool { _, _, closed := sess.state(); return closed })
	if said := sess.saysCopy(); len(said) != 1 {
		t.Fatalf("said %q, want the first answer alone", said)
	}
	for _, h := range c.heardCalls() {
		if h.words == sideTalk {
			t.Fatal("side talk was read for in Dispatch while it was said")
		}
	}
}

// TestADrivingVoicesFollowUpReachesTheModel fails if a driving voice's
// answer call on words with no question mark, said in the follow-up window,
// is answered with no words before the Concierge saw them; and if one the
// Concierge's model ends in silence gets words, or leaves the window open.
func TestADrivingVoicesFollowUpReachesTheModel(t *testing.T) {
	const said = "Okay, let's move on to the budget review next."
	for _, side := range []bool{false, true} {
		t.Run(map[bool]string{false: "the model answers", true: "the model ends it"}[side], func(t *testing.T) {
			c := newFakeConcierge("It ships tomorrow.")
			if side {
				c.turnErrs = map[string]error{said: fmt.Errorf("concierge: %w", ErrSideTalk)}
			}
			r := newDrivingRigWith(t, time.Minute, c)
			r.s.cfg.FollowUpWait = time.Minute
			r.heard("Wispr, what is happening?", true, true)
			sess := r.waitSession()
			speakAs(t, sess, "The issue is in review since this morning.")
			r.waitSpeaking()
			r.speaker.finish(audio.InputVoice)
			eventually(t, "the follow-up window opened", func() bool {
				r.s.mu.Lock()
				defer r.s.mu.Unlock()
				return r.s.ex != nil && r.s.ex.followUpTimer != nil
			})
			r.heard(said, true, true)
			out, err := sess.x.Tools.Run(t.Context(), ToolCall{ID: "d1", Name: AnswerTool, Args: json.RawMessage(`{}`)})
			if err != nil {
				t.Fatalf("the answer tool: %v", err)
			}
			var res AnswerResult
			if err := json.Unmarshal(out, &res); err != nil {
				t.Fatalf("the answer tool returned %s", out)
			}
			if got := r.waitTurn(); got != said {
				t.Fatalf("the Concierge got %q, want the follow-up", got)
			}
			if !side {
				if res.Say != "It ships tomorrow." {
					t.Fatalf("the follow-up got %+v, want the Concierge's answer", res)
				}
				return
			}
			if res.Say != "" {
				t.Fatalf("side talk got %+v, want no words", res)
			}
			eventually(t, "the window closed on side talk", func() bool { _, _, closed := sess.state(); return closed })
		})
	}
}

// TestTheConciergeSeesWhatWaitsOnTheFloor fails if the Concierge cannot read
// a held answer, the light and the voice through its exchange (Floor), as
// "What did the architect have to say?" needs (row 3 of the review of
// 2026-11-30). It reads them on voice A and on a driving voice, which drives
// its own turn (DrivesTurn).
func TestTheConciergeSeesWhatWaitsOnTheFloor(t *testing.T) {
	for _, drives := range []bool{false, true} {
		t.Run(map[bool]string{false: "voice A", true: "a driving voice"}[drives], func(t *testing.T) {
			c := newFakeConcierge("ABC-12's agent said the notes go there once confirmed.")
			floors := make(chan Floor, 1)
			driving := make(chan bool, 1)
			c.onAnswer = func(x *Exchange) {
				if x.Floor == nil {
					floors <- Floor{}
				} else {
					floors <- x.Floor()
				}
				driving <- x.DrivesTurn
			}
			var r *rig
			if drives {
				r = newDrivingRigWith(t, time.Minute, c)
			} else {
				r = newRig(t, c)
			}
			holdAgentAnswer(t, r, c)
			r.heard("Wispr, what did the architect have to say?", true, true)
			sess := r.waitSession()
			if drives {
				if _, err := sess.x.Tools.Run(t.Context(), ToolCall{ID: "d1", Name: AnswerTool, Args: json.RawMessage(`{}`)}); err != nil {
					t.Fatalf("the answer tool: %v", err)
				}
			}
			var floor Floor
			select {
			case floor = <-floors:
			case <-time.After(testWait):
				t.Fatal("the Concierge got no turn")
			}
			if got := <-driving; got != drives {
				t.Fatalf("DrivesTurn = %v, want %v", got, drives)
			}
			want := Waiting{TaskID: "t1", IssueKey: "ABC-12", NeedsInvite: true}
			if !floor.Recording || floor.Engine != "fake" || len(floor.Waiting) != 1 {
				t.Fatalf("floor = %+v, want recording, the fake voice and the one held answer", floor)
			}
			got := floor.Waiting[0]
			if got.TaskID != want.TaskID || got.IssueKey != want.IssueKey || got.Hand || !got.NeedsInvite || got.Arrived.IsZero() || !got.Expires.After(got.Arrived) {
				t.Fatalf("waiting = %+v, want %+v, with its arrival and expiry", got, want)
			}
		})
	}
}

// TestTakeHeldTakesTheAnswerOffTheFloor fails if a held answer the
// Concierge took to speak in its own answer (TakeHeld) still lights the
// waiting light, is spoken again on "Wispr, go ahead", or is held again when
// its announcement comes a second time; if TakeHeld reports an answer that
// was not waiting, or one this answer took already; or if the answer, played
// to its end, is not recorded spoken once.
func TestTakeHeldTakesTheAnswerOffTheFloor(t *testing.T) {
	c := newFakeConcierge()
	held := &speakingHeldConcierge{fakeConcierge: c, said: make(chan error, 1), took: make(chan [2]bool, 1)}
	light := &fakeWaitingLight{}
	r := newRigWith(t, c, func(cfg *SupervisorConfig, _ *rig) { cfg.WaitingLight, cfg.Concierge = light, held })
	holdAnswer(t, r, light, "t1", heldAgentAnswer)
	r.heard("Wispr, what did the agent say?", true, true)
	sess := r.waitSession()
	if got := <-held.took; got != [2]bool{true, false} {
		t.Fatalf("TakeHeld = %v, want true and then false", got)
	}
	waitSaid(t, sess)
	eventually(t, "the waiting light off", func() bool { return !light.lit() })
	r.speaker.finish(audio.InputVoice)
	r.waitEvent("voice_spoken:sess-1")
	r.heard("Thanks, Wispr.", true, true)
	eventually(t, "the exchange ended", func() bool { _, _, closed := sess.state(); return closed })

	c.answers <- PendingAnswer{TaskID: "t1", SessionID: "sess-1", Text: heldAgentAnswer}
	never(t, "the answer taken was held again", 300*time.Millisecond, light.lit)
	r.heard("Wispr, go ahead.", true, true)
	never(t, "the answer taken was spoken again", 300*time.Millisecond, func() bool { return len(r.voice.opened) > 0 })
	if spoken := c.spokenIDs(); !slices.Equal(spoken, []string{"t1"}) {
		t.Fatalf("recorded spoken: %v, want t1 once, as its speech played to its end", spoken)
	}
}

// speakingHeldConcierge is the Concierge whose model calls speak_held on
// task t1 in its answer, as the real one does: it takes the answer
// (Exchange.TakeHeld) and says its text as a holder's answer. With took
// set, it takes the answer twice before it says it, and sends what each
// TakeHeld reported; with hold, its answer then works on until its context
// ends, as a model that goes on does; with exchanges set, it sends each
// exchange it answers.
type speakingHeldConcierge struct {
	*fakeConcierge
	said      chan error // the result of the answer's say
	took      chan [2]bool
	hold      bool
	exchanges chan *Exchange
}

func (c *speakingHeldConcierge) Answer(ctx context.Context, x *Exchange, turn string, say SayFunc) error {
	c.asked <- turn
	if c.exchanges != nil {
		c.exchanges <- x
	}
	answer := PendingAnswer{TaskID: "t1", SessionID: "sess-1", IssueKey: "ABC-12", Text: heldAgentAnswer}
	first := x.TakeHeld(answer)
	if c.took != nil {
		c.took <- [2]bool{first, x.TakeHeld(answer)}
	}
	err := say(ctx, heldAgentAnswer, Answer)
	c.said <- err
	if err == nil && c.hold {
		<-ctx.Done()
		return ctx.Err()
	}
	return err
}

// TestADropRetiresAHeldAnswerTheModelTook fails if a held answer the model
// took to speak (speak_held), and then dropped (drop_held) before it was
// heard, goes back on the floor when a stop cuts its speech early: the drop
// is for good (Sol's third review of #225, finding 5). The control: with no
// drop, the early stop puts it back.
func TestADropRetiresAHeldAnswerTheModelTook(t *testing.T) {
	for _, drop := range []bool{false, true} {
		t.Run(map[bool]string{false: "control: no drop", true: "dropped, then stopped"}[drop], func(t *testing.T) {
			c := newFakeConcierge()
			held := &speakingHeldConcierge{fakeConcierge: c, said: make(chan error, 1), hold: true, exchanges: make(chan *Exchange, 1)}
			r := newRigWith(t, c, func(cfg *SupervisorConfig, _ *rig) {
				cfg.Concierge, cfg.ReplayWindow, cfg.FollowUpWait = held, time.Minute, time.Minute
			})
			holdAgentAnswer(t, r, c)
			r.heard("Wispr, read the reply.", true, true)
			sess := r.waitSession()
			if got := waitSaid(t, sess); got != heldAgentAnswer {
				t.Fatalf("said %q, want the held answer", got)
			}
			if err := <-held.said; err != nil {
				t.Fatal(err)
			}
			x := <-held.exchanges
			r.waitSpeaking()
			if drop {
				if err := c.Dropped(t.Context(), "t1"); err != nil { // drop_held records it, then takes it off the floor
					t.Fatal(err)
				}
				x.DropHeld("t1")
			}
			if got := pendingCount(r); got != 0 {
				t.Fatalf("control: %d answers wait while the held answer plays", got)
			}
			r.heard("Wispr, stop.", true, true)
			eventually(t, "the stopped session to close", func() bool { _, _, closed := sess.state(); return closed })
			want := 1
			if drop {
				want = 0
			}
			never(t, "a different count on the floor", 300*time.Millisecond, func() bool { return pendingCount(r) != want })
			if spoken := c.spokenIDs(); len(spoken) != 0 {
				t.Errorf("the answer stopped early was recorded spoken: %v", spoken)
			}
		})
	}
}

// TestTheInvitationSpeaksNoAnswerTheLedgerDropped fails if "Wispr, go
// ahead" speaks a held answer the ledger has as dropped: the invitation reads
// the ledger before it speaks one (Concierge.Holds; Sol's third review of
// #225, finding 5). The control: an answer not dropped is spoken.
func TestTheInvitationSpeaksNoAnswerTheLedgerDropped(t *testing.T) {
	for _, dropped := range []bool{false, true} {
		t.Run(map[bool]string{false: "control: not dropped", true: "dropped in the ledger"}[dropped], func(t *testing.T) {
			c := newFakeConcierge()
			r := newRig(t, c)
			holdAgentAnswer(t, r, c)
			if dropped {
				if err := c.Dropped(t.Context(), "t1"); err != nil {
					t.Fatal(err)
				}
			}
			r.heard("Wispr, go ahead.", true, true)
			if !dropped {
				if got := waitSaid(t, r.waitSession()); got != heldAgentAnswer {
					t.Fatalf("control: the invitation said %q, want the held answer", got)
				}
				return
			}
			never(t, "the dropped answer said", 400*time.Millisecond, func() bool {
				r.voice.mu.Lock()
				sessions := slices.Clone(r.voice.sessions)
				r.voice.mu.Unlock()
				for _, s := range sessions {
					if slices.Contains(s.saysCopy(), heldAgentAnswer) {
						return true
					}
				}
				return false
			})
		})
	}
}

// TestAHeldAnswerStoppedBeforeItsAnnouncementWaitsAgain fails if a held
// answer the model speaks before its announcement reached the floor (it read
// the answer in the ledger first) is lost when a stop cuts it early: it goes
// on the floor, unspoken, for "Wispr, go ahead", and its announcement, when
// it comes, finds it waiting and adds no second one (Sol's second review of
// #225, finding 13). The control: played to its end, it is heard, and its
// announcement adds nothing to the floor.
func TestAHeldAnswerStoppedBeforeItsAnnouncementWaitsAgain(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		t.Run(map[bool]string{false: "control: played to its end", true: "stopped early"}[stopped], func(t *testing.T) {
			c := newFakeConcierge()
			held := &speakingHeldConcierge{fakeConcierge: c, said: make(chan error, 1)}
			r := newRigWith(t, c, func(cfg *SupervisorConfig, _ *rig) {
				cfg.Concierge, cfg.ReplayWindow, cfg.FollowUpWait, cfg.IdleWait = held, time.Minute, time.Minute, 500*time.Millisecond
			})
			r.heard("Wispr, what did the agent say?", true, true)
			sess := r.waitSession()
			if got := waitSaid(t, sess); got != heldAgentAnswer {
				t.Fatalf("said %q, want the held answer", got)
			}
			if got := pendingCount(r); got != 0 {
				t.Fatalf("control: %d answers wait before the announcement, want none", got)
			}
			r.waitSpeaking()
			want := 0
			if stopped {
				want = 1
				r.heard("Wispr, stop.", true, true)
			} else {
				r.speaker.finish(audio.InputVoice)
				eventually(t, "the held answer heard", func() bool { return slices.Equal(c.spokenIDs(), []string{"t1"}) })
				r.heard("Thanks, Wispr.", true, true)
			}
			eventually(t, "the exchange to end", func() bool { _, _, closed := sess.state(); return closed })
			eventually(t, "what waits after it", func() bool { return pendingCount(r) == want })
			c.answers <- PendingAnswer{TaskID: "t1", SessionID: "sess-1", IssueKey: "ABC-12", Text: heldAgentAnswer}
			never(t, "a second entry for the answer, or the answer lost", 300*time.Millisecond, func() bool { return pendingCount(r) != want })
			if !stopped {
				return
			}
			if spoken := c.spokenIDs(); len(spoken) != 0 {
				t.Fatalf("the answer stopped early was recorded spoken: %v", spoken)
			}
			r.heard("Wispr, go ahead.", true, true)
			if got := waitSaid(t, r.waitSession()); got != heldAgentAnswer {
				t.Fatalf("the invitation said %q, want the held answer", got)
			}
		})
	}
}

// TestAHeldAnswerPlayedToItsEndIsHeardWhileTheModelWorksOn fails if a held
// answer whose speech played to its end is recorded heard only when the
// Concierge's whole answer returns: the model works on after it, and a stop
// then, within ReplayWindow of the answer's start, puts the answer the room
// heard back on the floor, to be spoken twice (Sol's second review of #225,
// finding 5). It is heard once its own playback completes. With a second
// answer held that the model has not taken, only that one waits after the
// stop.
func TestAHeldAnswerPlayedToItsEndIsHeardWhileTheModelWorksOn(t *testing.T) {
	for _, second := range []bool{false, true} {
		t.Run(map[bool]string{false: "one held answer", true: "a second held answer waits"}[second], func(t *testing.T) {
			c := newFakeConcierge()
			held := &speakingHeldConcierge{fakeConcierge: c, said: make(chan error, 2), hold: true}
			r := newRigWith(t, c, func(cfg *SupervisorConfig, _ *rig) {
				cfg.Concierge, cfg.ReplayWindow, cfg.FollowUpWait = held, time.Minute, time.Minute
			})
			holdAgentAnswer(t, r, c)
			if second {
				c.answers <- PendingAnswer{TaskID: "t2", SessionID: "sess-1", IssueKey: "DEF-3", Text: "DEF-3 is ready."}
				r.waitEvent(EventAnswerReady + ":sess-1")
			}
			r.heard("Wispr, what did the agent say, and what is next?", true, true)
			sess := r.waitSession()
			if got := waitSaid(t, sess); got != heldAgentAnswer {
				t.Fatalf("said %q, want the held answer", got)
			}
			if err := <-held.said; err != nil {
				t.Fatal(err)
			}
			r.waitSpeaking()
			r.speaker.finish(audio.InputVoice)
			eventually(t, "the held answer heard once its speech played to its end", func() bool { return slices.Equal(c.spokenIDs(), []string{"t1"}) })
			r.heard("Wispr, stop.", true, true)
			eventually(t, "the stopped session to close", func() bool { _, _, closed := sess.state(); return closed })
			r.s.mu.Lock()
			var waiting []string
			for _, p := range r.s.pending {
				waiting = append(waiting, p.TaskID)
			}
			r.s.mu.Unlock()
			want := []string(nil)
			if second {
				want = []string{"t2"}
			}
			if !slices.Equal(waiting, want) {
				t.Fatalf("waiting after the stop: %q, want %q: an answer the room heard went back on the floor", waiting, want)
			}
		})
	}
}

// queuedVoice opens fakeSessions whose Say of a holder's answer returns as
// soon as its text is queued, before any of its audio plays, as a voice
// whose Say returns once a text is queued may: no audio of it plays here.
type queuedVoice struct{ *fakeVoice }

func (v queuedVoice) Open(ctx context.Context, x *Exchange) (Session, error) {
	sess, err := v.fakeVoice.Open(ctx, x)
	if err != nil {
		return nil, err
	}
	return queuedSession{sess.(*fakeSession)}, nil
}

type queuedSession struct{ *fakeSession }

func (s queuedSession) Say(ctx context.Context, text string, mode SayMode) error {
	if mode != Answer {
		return s.fakeSession.Say(ctx, text, mode)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.says = append(s.says, text)
	return nil
}

// TestAHeldAnswerAContinuationCutGoesBackOnTheFloor fails if a held answer
// the model gave the voice, whose audio had not begun when the asker went on
// with the request, is lost or recorded spoken: the continuation cuts the
// voice, so the answer goes back on the floor, unspoken, and the joined
// turn's answer can take it again.
func TestAHeldAnswerAContinuationCutGoesBackOnTheFloor(t *testing.T) {
	c := newFakeConcierge()
	held := &speakingHeldConcierge{fakeConcierge: c, said: make(chan error, 2), hold: true}
	r := newRigWith(t, c, func(cfg *SupervisorConfig, r *rig) {
		v := queuedVoice{r.voice}
		cfg.Voice = func() (Voice, error) { return v, nil }
		cfg.Concierge, cfg.ReplayWindow, cfg.FollowUpWait = held, time.Minute, time.Minute
	})
	holdAgentAnswer(t, r, c)
	captured := time.Now().Add(-10 * time.Second)
	r.s.OnTranscript(timedResult("Wispr, what did the agent say?", 10, true, from(captured)))
	r.waitSession()
	r.waitTurn()
	if err := <-held.said; err != nil {
		t.Fatalf("control: the voice did not take the held answer: %v", err)
	}
	if got := pendingCount(r); got != 0 {
		t.Fatalf("control: %d answers wait while the held answer is given to the voice, want none", got)
	}
	r.s.OnTranscript(timedResult("Then check the budget slides too.", 20, true, from(captured.Add(2*time.Second))))
	if got, want := r.waitTurn(), "what did the agent say? Then check the budget slides too."; got != want {
		t.Fatalf("continued turn %q, want %q", got, want)
	}
	if err := <-held.said; err != nil {
		t.Fatalf("the joined turn's answer could not say the held answer: %v", err)
	}
	if spoken := c.spokenIDs(); len(spoken) != 0 {
		t.Fatalf("the cut held answer was recorded spoken: %v", spoken)
	}
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	if ex := r.s.ex; ex == nil || len(ex.held) != 1 || ex.held[0].p == nil {
		t.Fatal("the joined turn's answer did not take the held answer back from the floor: the cut put it nowhere")
	}
}

// TestAHeldAnswerTheModelSpeaksKeepsTheFloorsLifecycle fails if a held
// answer the Concierge's model speaks in its own answer (speak_held) leaves
// the floor's lifecycle that "Wispr, go ahead" gives it (R11): it is marked
// spoken (Concierge.Spoken) only once its speech played to its end, or a
// stop came past ReplayWindow; a stop within ReplayWindow puts it back for
// "Wispr, go ahead", and a voice that failed to say it leaves it held,
// unspoken (Sol's first review of #225, finding 1). Each case runs on voice
// A and on a driving voice. The controls: the go-ahead's own stop within the
// window, an answer played to its end, and a stop past the window.
func TestAHeldAnswerTheModelSpeaksKeepsTheFloorsLifecycle(t *testing.T) {
	type ending int
	const (
		played ending = iota // its speech plays to its end
		stoppedEarly
		stoppedLate // past ReplayWindow
		unsaid      // voice A's synthesis fails; a driving voice never speaks it
	)
	for _, tc := range []struct {
		name        string
		model       bool // speak_held, else "Wispr, go ahead"
		drives      bool
		end         ending
		wantSpoken  bool
		wantWaiting bool
	}{
		{name: "control: the invitation, stopped early", end: stoppedEarly, wantWaiting: true},
		{name: "voice A, played to its end", model: true, end: played, wantSpoken: true},
		{name: "voice A, stopped early", model: true, end: stoppedEarly, wantWaiting: true},
		{name: "voice A, stopped past the window", model: true, end: stoppedLate, wantSpoken: true},
		{name: "voice A, its synthesis failed", model: true, end: unsaid, wantWaiting: true},
		{name: "a driving voice, played to its end", model: true, drives: true, end: played, wantSpoken: true},
		{name: "a driving voice, stopped early", model: true, drives: true, end: stoppedEarly, wantWaiting: true},
		{name: "a driving voice, stopped past the window", model: true, drives: true, end: stoppedLate, wantSpoken: true},
		{name: "a driving voice that never spoke it", model: true, drives: true, end: unsaid, wantWaiting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newFakeConcierge()
			held := &speakingHeldConcierge{fakeConcierge: c, said: make(chan error, 1)}
			window := time.Minute
			if tc.end == stoppedLate {
				window = 50 * time.Millisecond
			}
			r := newRigWith(t, c, func(cfg *SupervisorConfig, r *rig) {
				cfg.ReplayWindow, cfg.FollowUpWait, cfg.IdleWait = window, time.Minute, 500*time.Millisecond
				if tc.model {
					cfg.Concierge = held
				}
				if tc.drives {
					v := drivingVoice{r.voice}
					cfg.Voice = func() (Voice, error) { return v, nil }
				}
			})
			holdAgentAnswer(t, r, c)
			if tc.end == unsaid && !tc.drives {
				r.voice.failSays(errors.New("the voice made no audio"))
			}
			if tc.model {
				r.heard("Wispr, what did the agent say?", true, true)
			} else {
				r.heard("Wispr, go ahead.", true, true)
			}
			sess := r.waitSession()
			switch {
			case tc.drives:
				out, err := sess.x.Tools.Run(t.Context(), ToolCall{ID: "held", Name: AnswerTool, Args: json.RawMessage(`{}`)})
				if err != nil {
					t.Fatal(err)
				}
				var answer AnswerResult
				if err := json.Unmarshal(out, &answer); err != nil || answer.Say != heldAgentAnswer {
					t.Fatalf("the voice was given %q (%v), want the held answer", answer.Say, err)
				}
				if tc.end != unsaid {
					speakAs(t, sess, answer.Say)
				}
			case tc.end == unsaid:
				if err := <-held.said; err == nil {
					t.Fatal("control: the voice's say did not fail")
				}
			default:
				if got := waitSaid(t, sess); got != heldAgentAnswer {
					t.Fatalf("said %q, want the held answer", got)
				}
			}
			switch tc.end {
			case played:
				r.waitSpeaking()
				r.speaker.finish(audio.InputVoice)
			case stoppedEarly, stoppedLate:
				r.waitSpeaking()
				if tc.end == stoppedLate {
					time.Sleep(4 * window)
				}
				r.heard("Wispr, stop.", true, true)
				eventually(t, "the stopped session to close", func() bool { _, _, closed := sess.state(); return closed })
			case unsaid:
				eventually(t, "the exchange to end", func() bool { _, _, closed := sess.state(); return closed })
			}
			if tc.wantSpoken {
				eventually(t, "the held answer recorded spoken", func() bool { return slices.Equal(c.spokenIDs(), []string{"t1"}) })
			} else {
				never(t, "the held answer recorded spoken", 300*time.Millisecond, func() bool { return len(c.spokenIDs()) > 0 })
			}
			if tc.wantWaiting {
				eventually(t, "the held answer back on the floor", func() bool { return pendingCount(r) == 1 })
				r.voice.failSays(nil)
				r.heard("Wispr, go ahead.", true, true)
				if got := waitSaid(t, r.waitSession()); got != heldAgentAnswer {
					t.Fatalf("the invitation said %q, want the held answer again", got)
				}
			} else if got := pendingCount(r); got != 0 {
				t.Fatalf("%d answers wait after the held answer was heard, want none", got)
			}
		})
	}
}

// TestAVoiceCanCallOnlyTheAnswerTool fails if a voice's call of any tool
// but answer reaches the Concierge: every turn goes through Answer, where the
// Concierge's model chooses the tools (R5).
func TestAVoiceCanCallOnlyTheAnswerTool(t *testing.T) {
	c := newFakeConcierge()
	r := newDrivingRigWith(t, time.Minute, c)
	r.heard("Wispr, what is happening?", true, true)
	sess := r.waitSession()
	out, err := sess.x.Tools.Run(t.Context(), ToolCall{ID: "d1", Name: "search_issues", Args: json.RawMessage(`{"query":"voice"}`)})
	if err == nil || !errors.Is(err, errNoSuchTool) {
		t.Fatalf("search_issues = %s, %v; want errNoSuchTool", out, err)
	}
	if slices.ContainsFunc(c.heardCalls(), func(h heardCall) bool { return h.words == "voice" }) || answerCount(c) != 0 {
		t.Fatal("the tool call reached the Concierge")
	}
}
