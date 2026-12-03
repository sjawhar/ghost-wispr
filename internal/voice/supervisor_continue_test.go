package voice

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// A request that goes on across a pause reaches the Concierge whole
// (dispatch://INFRA-7162; row 8 of the review of 2026-11-30: "Whisper will
// double check me on all this." then, a second later, "Ask the architect from
// DEF-83 whether ..."). While voice A's answer has said nothing but its
// acknowledgement, a final of the room with no wake phrase cancels the answer
// and hands the joined turn to the Concierge again.

// continuingConcierge is a Concierge whose first Answer says its
// acknowledgement and then works until its context ends, as a model that
// searches does, and whose answer to the continued turn says lines.
func continuingConcierge(lines ...string) *fakeConcierge {
	c := newFakeConcierge(lines...)
	c.acks = []string{"Checking."}
	gate := make(chan struct{})
	c.afterAcks = gate
	c.onAnswer = func(x *Exchange) {
		if x.Continued {
			select {
			case <-gate:
			default:
				close(gate)
			}
		}
	}
	return c
}

// startPausedRequest opens an exchange with the first part of a request,
// waits until the Concierge said its acknowledgement, and then a pause: the
// rig's words carry no capture time, so the next result's arrival must come
// after the first's words, as a speaker's does after a pause.
func startPausedRequest(t *testing.T, r *rig) *fakeSession {
	t.Helper()
	r.heard("Wispr, will double check me on all this.", true, true)
	sess := r.waitSession()
	if got := r.waitTurn(); got != "will double check me on all this." {
		t.Fatalf("first turn %q", got)
	}
	if got := waitSaid(t, sess); got != "Checking." {
		t.Fatalf("said %q, want the acknowledgement", got)
	}
	time.Sleep(300 * time.Millisecond)
	return sess
}

func TestARequestThatGoesOnAfterThePauseReachesTheConciergeWhole(t *testing.T) {
	c := continuingConcierge("The tests run in the image.")
	r := newRig(t, c)
	sess := startPausedRequest(t, r)
	r.heard("Ask the agent on ABC-12 whether the tests run in the image.", true, true)
	want := "will double check me on all this. Ask the agent on ABC-12 whether the tests run in the image."
	if got := r.waitTurn(); got != want {
		t.Fatalf("continued turn %q, want %q", got, want)
	}
	c.mu.Lock()
	x := c.exchanges[len(c.exchanges)-1]
	c.mu.Unlock()
	if !x.Continued {
		t.Error("the continued turn is not marked Continued: the Concierge would acknowledge it again")
	}
	for {
		got := waitSaid(t, sess)
		if got == "The tests run in the image." {
			break
		}
		if got != "Checking." {
			t.Fatalf("said %q, want the continued turn's answer", got)
		}
	}
	never(t, "a third turn", 300*time.Millisecond, func() bool { return answerCount(c) > 2 })
}

// TestAContinuedTurnTheModelEndsIsSideTalk: the joined turn still goes to the
// model, which may end it in silence; nothing more is said, and the exchange
// closes.
func TestAContinuedTurnTheModelEndsIsSideTalk(t *testing.T) {
	c := continuingConcierge("never said")
	joined := "will double check me on all this. Anyway, let's look at the budget slides now."
	c.turnErrs = map[string]error{joined: ErrSideTalk}
	r := newRig(t, c)
	sess := startPausedRequest(t, r)
	r.heard("Anyway, let's look at the budget slides now.", true, true)
	if got := r.waitTurn(); got != joined {
		t.Fatalf("continued turn %q, want %q", got, joined)
	}
	eventually(t, "the exchange closed on side talk", func() bool { _, _, closed := sess.state(); return closed })
	for _, said := range sess.saysCopy() {
		if said == "never said" {
			t.Fatal("the side talk was answered")
		}
	}
}

// TestFloorCommandsDuringTheAcknowledgementAreNotJoined: "Wispr, stop",
// "Wispr, never mind" and "Wispr, go ahead" said while the answer has said
// only its acknowledgement stay floor commands, done in code: none of them is
// joined to the turn and handed to the Concierge.
func TestFloorCommandsDuringTheAcknowledgementAreNotJoined(t *testing.T) {
	for _, command := range []string{"Wispr, stop.", "Wispr, never mind.", "Wispr, go ahead."} {
		t.Run(command, func(t *testing.T) {
			c := continuingConcierge("The tests run in the image.")
			r := newRig(t, c)
			startPausedRequest(t, r)
			r.heard(command, true, true)
			never(t, "the command was joined to the turn", 400*time.Millisecond, func() bool { return answerCount(c) > 1 })
			if command == "Wispr, never mind." {
				eventually(t, "the never mind reached the questions", func() bool { return len(c.neverMindCalls()) == 1 })
			}
		})
	}
}

// TestAFinalAfterRealSpeechIsNotJoined: once the voice has begun to say what
// the Concierge found, its first fact's audio begun, the room's words are no
// longer the request going on: barge-in rules hold as before, and no second
// turn goes to the Concierge.
func TestAFinalAfterRealSpeechIsNotJoined(t *testing.T) {
	c := newFakeConcierge("ABC-12 is in review since this morning.")
	c.hold = true
	r := newRig(t, c)
	r.heard("Wispr, what about ABC-12?", true, true)
	sess := r.waitSession()
	r.waitTurn()
	if got := waitSaid(t, sess); !strings.HasPrefix(got, "ABC-12") {
		t.Fatalf("said %q", got)
	}
	eventually(t, "the fact's audio began", func() bool {
		r.s.mu.Lock()
		defer r.s.mu.Unlock()
		return r.s.ex != nil && r.s.ex.factDone
	})
	r.heard("Okay, and what about the budget review next week?", true, true)
	never(t, "a final after real speech was joined", 400*time.Millisecond, func() bool { return answerCount(c) > 1 })
}

// TestABackchannelDuringTheAcknowledgementIsNotJoined: "Yeah." said while the
// answer works is no part of the request.
func TestABackchannelDuringTheAcknowledgementIsNotJoined(t *testing.T) {
	c := continuingConcierge("The tests run in the image.")
	r := newRig(t, c)
	startPausedRequest(t, r)
	r.heard("Yeah.", true, true)
	never(t, "a backchannel was joined", 400*time.Millisecond, func() bool { return answerCount(c) > 1 })
}

// TestAJoinedTurnOfTwoPeopleKeepsEachFinal: when someone else goes on, the
// joined turn's finals keep each speaker's words apart, one a line, so the
// Concierge's model can tell who said what (Exchange.Finals, and Recent's
// speakers).
func TestAJoinedTurnOfTwoPeopleKeepsEachFinal(t *testing.T) {
	c := continuingConcierge("The tests run in the image.")
	r := newRig(t, c)
	startPausedRequest(t, r)
	tr := transcriptOf("Ask the agent on ABC-12 whether the tests run.", 50, true, true, 0)
	for i := range tr.Words {
		tr.Words[i].Speaker = 3
	}
	r.s.OnTranscript(&tr)
	r.waitTurn()
	c.mu.Lock()
	x := c.exchanges[len(c.exchanges)-1]
	c.mu.Unlock()
	lines := strings.Split(strings.TrimSpace(x.Finals), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[1], "Ask the agent") {
		t.Fatalf("the joined turn's finals = %q, want each final on its own line", x.Finals)
	}
	speakers := map[string]int{}
	for _, said := range x.Recent {
		speakers[said.Text] = said.Speaker
	}
	if speakers["Ask the agent on ABC-12 whether the tests run."] != 3 {
		t.Fatalf("recent = %+v, want the second speaker's words labelled 3", x.Recent)
	}
}

// TestALongContinuationHeardAsInterimsReachesTheConciergeWhole: a request
// that goes on for longer than the answer's bound (row 8 of the review of
// 2026-11-30: "Yeah. Ask the architect from DEF-83 whether ..." spoke
// for 13 s) has no final until it ends, so its interims, said while Wispr is
// quiet after its acknowledgement, stop the answer; the final then hands the
// joined turn. One interim word ("Ask") is not enough: a backchannel or a
// cough is no request going on.
func TestALongContinuationHeardAsInterimsReachesTheConciergeWhole(t *testing.T) {
	c := continuingConcierge("The tests run in the image.")
	r := newRig(t, c)
	startPausedRequest(t, r)
	r.speaker.finish(audio.InputVoice) // the acknowledgement played; Wispr is quiet
	r.heard("Yeah. Ask", false, false)
	never(t, "one interim word stopped the answer", 200*time.Millisecond, func() bool {
		r.s.mu.Lock()
		defer r.s.mu.Unlock()
		return r.s.ex != nil && r.s.ex.reopened
	})
	r.heard("Yeah. Ask the agent on ABC-12 whether", false, false)
	eventually(t, "the interims stopped the answer", func() bool {
		r.s.mu.Lock()
		defer r.s.mu.Unlock()
		return r.s.ex != nil && !r.s.ex.answering && r.s.ex.reopened
	})
	r.heard("Yeah. Ask the agent on ABC-12 whether the tests run in the image.", true, true)
	want := "will double check me on all this. Yeah. Ask the agent on ABC-12 whether the tests run in the image."
	if got := r.waitTurn(); got != want {
		t.Fatalf("continued turn %q, want %q", got, want)
	}
}

// TestAContinuationAfterAFinalThatShortenedItsInterimIsJoined fails if a
// request that goes on after a final which dropped its interim's last words
// is lost: the words handed over end where that final's words end, not where
// the interim it replaced guessed more (Sol's first review of #225, finding
// 3). The control: an interim that agrees with its final.
func TestAContinuationAfterAFinalThatShortenedItsInterimIsJoined(t *testing.T) {
	for _, shortened := range []bool{false, true} {
		name := "control: the interim agrees with the final"
		if shortened {
			name = "the final drops the interim's last words"
		}
		t.Run(name, func(t *testing.T) {
			c := continuingConcierge("The release is ready.")
			r := newRig(t, c)
			captured := time.Now().Add(-10 * time.Second)
			interim := "Wispr, check the release."
			if shortened {
				interim = "Wispr, check the release and the deployment status"
			}
			r.s.OnTranscript(timedResult(interim, 10, false, from(captured)))
			r.s.OnTranscript(timedResult("Wispr, check the release.", 10, true, from(captured)))
			sess := r.waitSession()
			if got := r.waitTurn(); got != "check the release." {
				t.Fatalf("first turn %q", got)
			}
			if got := waitSaid(t, sess); got != "Checking." {
				t.Fatalf("said %q, want the acknowledgement", got)
			}
			r.speaker.finish(audio.InputVoice)
			r.speaker.FlushSpeech()
			// The final's last word ends before 1 s from its first; the next
			// words begin at 1 s, inside what the longer interim guessed.
			r.s.OnTranscript(timedResult("Ask the agent on ABC-12 for its result.", 20, true, from(captured.Add(time.Second))))
			if got, want := r.waitTurn(), "check the release. Ask the agent on ABC-12 for its result."; got != want {
				t.Fatalf("continued turn %q, want %q", got, want)
			}
		})
	}
}

// synthesizingVoice opens fakeSessions whose first Fact waits, as voice A's
// does while it synthesises the text, until its context ends: no audio of it
// plays. synthesizing closes once it began.
type synthesizingVoice struct {
	*fakeVoice
	synthesizing chan struct{}
	once         sync.Once
}

func (v *synthesizingVoice) Open(ctx context.Context, x *Exchange) (Session, error) {
	sess, err := v.fakeVoice.Open(ctx, x)
	if err != nil {
		return nil, err
	}
	return &synthesizingSession{fakeSession: sess.(*fakeSession), v: v}, nil
}

type synthesizingSession struct {
	*fakeSession
	v *synthesizingVoice
}

func (s *synthesizingSession) Say(ctx context.Context, text string, mode SayMode) error {
	first := false
	if mode == Fact {
		s.v.once.Do(func() { first = true; close(s.v.synthesizing) })
	}
	if first {
		<-ctx.Done()
		return ctx.Err()
	}
	return s.fakeSession.Say(ctx, text, mode)
}

// TestARequestThatGoesOnBeforeTheFirstFactPlaysIsJoined fails if a request
// that goes on once the acknowledgement played, while the answer's first
// fact is still made and none of its audio has played, is dropped: the
// answer has said nothing but its acknowledgement to the room until its
// first fact's audio begins, so the joined turn goes to the Concierge (Sol's
// first review of #225, finding 2). The controls: only the acknowledgement
// played before; TestAFinalAfterRealSpeechIsNotJoined is the fact played.
func TestARequestThatGoesOnBeforeTheFirstFactPlaysIsJoined(t *testing.T) {
	c := newFakeConcierge("ABC-12 is in review.")
	c.acks = []string{"Checking."}
	var v *synthesizingVoice
	r := newRigWith(t, c, func(cfg *SupervisorConfig, r *rig) {
		v = &synthesizingVoice{fakeVoice: r.voice, synthesizing: make(chan struct{})}
		cfg.Voice = func() (Voice, error) { return v, nil }
	})
	captured := time.Now().Add(-10 * time.Second)
	r.s.OnTranscript(timedResult("Wispr, check the release.", 10, true, from(captured)))
	sess := r.waitSession()
	r.waitTurn()
	if got := waitSaid(t, sess); got != "Checking." {
		t.Fatalf("said %q, want the acknowledgement", got)
	}
	select {
	case <-v.synthesizing:
	case <-time.After(testWait):
		t.Fatal("control: the first fact was never made")
	}
	r.speaker.finish(audio.InputVoice)
	r.speaker.FlushSpeech()
	if got := sess.saysCopy(); len(got) != 1 || got[0] != "Checking." {
		t.Fatalf("control: before the request went on, the voice said %q, want the acknowledgement alone", got)
	}
	r.s.OnTranscript(timedResult("Ask the agent on ABC-12 for its result.", 20, true, from(captured.Add(2*time.Second))))
	if got, want := r.waitTurn(), "check the release. Ask the agent on ABC-12 for its result."; got != want {
		t.Fatalf("continued turn %q, want %q", got, want)
	}
}

// TestARequestThatGoesOnCutsTheAcknowledgement fails if a request that goes
// on while the acknowledgement still plays leaves its queued audio playing
// over the person: the turn opens again, and the voice is cut as a barge-in
// cuts it, not only the answer's model work (Sol's first review of #225,
// finding 4); the joined turn's answer then plays. The control: a
// backchannel ("Yeah.") cuts nothing.
func TestARequestThatGoesOnCutsTheAcknowledgement(t *testing.T) {
	c := continuingConcierge("The release is ready.")
	r := newRig(t, c)
	sess := startPausedRequest(t, r)
	r.waitSpeaking()
	started := speechStart(r)
	r.heard("Yeah.", false, false)
	never(t, "control: a backchannel cut the acknowledgement", 200*time.Millisecond, func() bool { return voiceCutAfter(r, started) })
	r.heard("Please wait.", false, false)
	eventually(t, "the acknowledgement's queued audio cut", func() bool { return voiceCutAfter(r, started) })
	eventually(t, "the voice interrupted", func() bool { interrupted, _, _ := sess.state(); return interrupted.After(started) })
	r.heard("Please wait. Ask the agent on ABC-12 for its result.", true, true)
	if got, want := r.waitTurn(), "will double check me on all this. Please wait. Ask the agent on ABC-12 for its result."; got != want {
		t.Fatalf("continued turn %q, want %q", got, want)
	}
	for {
		if got := waitSaid(t, sess); got == "The release is ready." {
			break
		}
	}
}
