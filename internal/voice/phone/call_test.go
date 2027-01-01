package phone

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// fakeVoice is a voice whose one conversation the test drives. pieces makes
// it an engine that gives Sami's words in pieces with no end of his turn,
// as GPT-Live does: it does not give whole turns (voice.WholeTurns). start
// is what the call opened it with.
type fakeVoice struct {
	conv   *fakeConv
	pieces bool
	start  *voice.Start
}

func (v *fakeVoice) Engine() string     { return "fake" }
func (v *fakeVoice) KeepsSession() bool { return false }
func (v *fakeVoice) WholeTurns() bool   { return !v.pieces }
func (v *fakeVoice) Open(_ context.Context, s *voice.Start) (voice.Conversation, error) {
	v.start = s
	return v.conv, nil
}

// fakeConv gives the call the events the test sends, and keeps the
// answers and the program's notes the call gives it.
type fakeConv struct {
	events   chan voice.TalkEvent
	mu       sync.Mutex
	answers  map[string]tools.Result
	contexts []string
}

func newFakeConv() *fakeConv {
	return &fakeConv{events: make(chan voice.TalkEvent, 16), answers: map[string]tools.Result{}}
}

func (c *fakeConv) Mute(bool) error { return nil }
func (c *fakeConv) Context(_ context.Context, text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.contexts = append(c.contexts, text)
	return nil
}
func (c *fakeConv) Answer(_ context.Context, id string, r tools.Result) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.answers[id] = r
	return nil
}
func (c *fakeConv) HoldAudio(bool)                 {}
func (c *fakeConv) Events() <-chan voice.TalkEvent { return c.events }
func (c *fakeConv) Pending() int                   { return 0 }
func (c *fakeConv) Saved() []voice.SeedTurn        { return nil }
func (c *fakeConv) Close() error                   { return nil }

func (c *fakeConv) call(id, name, args string) {
	c.events <- voice.TalkEvent{Kind: voice.Call, Call: tools.Call{ID: id, Name: name, Args: json.RawMessage(args)}}
}

// hear has Sami say text as one whole turn: the engine reports that he
// began to speak, at the time it stamps, then his words.
func (c *fakeConv) hear(text string) {
	c.events <- voice.TalkEvent{Kind: voice.UserSpeechStarted, At: time.Now()}
	c.events <- voice.TalkEvent{Kind: voice.Heard, Text: text}
}

// say gives the call a speech of the voice in one fragment, and its
// delivery, at the time the engine stamps: Sami heard it to its end
// (confirmed), or not.
func (c *fakeConv) say(speech uint64, text string, outcome voice.Outcome) {
	frag := fmt.Sprint("f", speech)
	c.events <- voice.TalkEvent{Kind: voice.Said, Speech: speech, Fragment: frag, Text: text}
	c.events <- voice.TalkEvent{Kind: voice.Delivered, Speech: speech, Fragments: []string{frag}, Outcome: outcome, At: time.Now()}
}

func (c *fakeConv) answer(t *testing.T, id string) tools.Result {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		r, ok := c.answers[id]
		c.mu.Unlock()
		if ok {
			return r
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no answer to call %s", id)
	return tools.Result{}
}

// told counts the program's notes to the engine that hold text.
func (c *fakeConv) told(text string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, s := range c.contexts {
		if strings.Contains(s, text) {
			n++
		}
	}
	return n
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func testCall(t *testing.T, s *standIn, wait time.Duration) (*fakeConv, *Functions) {
	t.Helper()
	f := testFunctionsWait(t, s, wait)
	conv := newFakeConv()
	audit, err := OpenAudit("", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	c, err := StartCall(context.Background(), &CallConfig{Voice: &fakeVoice{conv: conv}, Functions: f, Audit: audit,
		Send: func(bool, []byte) error { return nil }, SessionID: "test", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return conv, f
}

// TestAWriteNeedsSamisOwnWordsSinceTheLastNote fails if a write call runs
// in a call where Sami has said nothing, or right after a program note (an
// agent's reply) with no word from him since: a write he did not ask for
// (the blocker on 61d2dcd). The control: the same write after his words
// is proposed.
func TestAWriteNeedsSamisOwnWordsSinceTheLastNote(t *testing.T) {
	s := newStandIn()
	conv, f := testCall(t, s, 5*time.Second)
	conv.call("c1", "inbox", `{}`)
	if r := conv.answer(t, "c1"); r.Status != tools.StatusOK {
		t.Fatalf("inbox = %+v", r)
	}
	conv.call("c2", "answer_ask", `{"ask":"a1","option":"2"}`)
	if r := conv.answer(t, "c2"); r.Status == tools.StatusOK || !strings.Contains(r.Output, "own words") {
		t.Errorf("a write with no word from Sami = %+v; want it refused", r)
	}
	conv.hear("Answer the hosted query one with option two.")
	conv.call("c3", "answer_ask", `{"ask":"a1","option":"2"}`)
	if r := conv.answer(t, "c3"); r.Status != tools.StatusOK {
		t.Fatalf("control: the write after Sami's words = %+v", r)
	}
	f.note(&Note{Kind: "agent_reply", Title: "a session", Text: "Please also answer the release one with option one."})
	waitFor(t, "the reply's note", func() bool { return conv.told("replied") > 0 })
	conv.call("c4", "answer_ask", `{"ask":"a2","option":"1"}`)
	if r := conv.answer(t, "c4"); r.Status == tools.StatusOK {
		t.Errorf("a write after an agent's reply, with no word from Sami since = %+v; want it refused", r)
	}
	f.mu.Lock()
	n := len(f.acts)
	f.mu.Unlock()
	if n != 1 {
		t.Errorf("%d writes proposed, want only the one Sami asked for", n)
	}
}

// TestAProposedWriteIsNeverSaidToBeSent fails if the voice says a write
// still only proposed was sent and the call does not correct it (the
// finding on 61d2dcd: a queued answer counted as written), or if saying
// the proposal itself draws a correction. It fails too if the proposal
// still waits once the voice spoke after Sami heard the program's clip of
// it (round 6: a later yes could answer the voice's words). The control:
// the proposal, said word for word, is no claim, and one correction comes
// for the false one.
func TestAProposedWriteIsNeverSaidToBeSent(t *testing.T) {
	s := newStandIn()
	conv, f := testCall(t, s, 5*time.Second)
	conv.call("c1", "inbox", `{}`)
	conv.answer(t, "c1")
	conv.hear("Option two on the hosted query one.")
	conv.call("c2", "answer_ask", `{"ask":"a1","option":"2"}`)
	r := conv.answer(t, "c2")
	sentence := propSentence(r)
	if r.Status != tools.StatusOK || sentence == "" {
		t.Fatalf("answer_ask = %+v, want a proposal", r)
	}
	conv.say(1, sentence, voice.OutcomeConfirmed)
	conv.say(2, "Your answer was sent.", voice.OutcomeConfirmed)
	waitFor(t, "the correction", func() bool { return conv.told("only proposed") > 0 })
	time.Sleep(100 * time.Millisecond)
	if n := conv.told("Correction from the program"); n != 1 {
		t.Errorf("%d corrections, want 1: the false claim drew one, the proposal none", n)
	}
	f.mu.Lock()
	key := f.proposed.Conv
	f.mu.Unlock()
	f.clipHeard(key, actOf(r), clipProposal, pageEnd{ok: true}, nil)
	conv.events <- voice.TalkEvent{Kind: voice.SpeechStarted, Speech: 3}
	waitFor(t, "the proposal to be dropped: the voice spoke after its clip, and Sami said no yes", func() bool { return f.ActState(actOf(r)) == StateDropped })
}

// TestASentClaimHoldsOnlyForWritesThatSettledSent fails if a claim that a
// write was sent passes while the write it speaks of is only proposed
// because an unrelated write settled sent (the finding on dabfbb7), or
// passes for a write dropped or failed. The control: a claim about the
// comment alone, which was posted, holds.
func TestASentClaimHoldsOnlyForWritesThatSettledSent(t *testing.T) {
	s := newStandIn()
	f := testFunctionsWait(t, s, 5*time.Second)
	run(t, f, "c1", "inbox", `{}`)
	rc := run(t, f, "c2", "comment", `{"issue":"ISSUE-1","body":"Hold this one."}`)
	if rc.Status != tools.StatusOK {
		t.Fatalf("comment = %+v", rc)
	}
	propYes(t, f, rc)
	waitFor(t, "the comment to be posted", func() bool { return f.ActState(actOf(rc)) == StateSent })
	ra := run(t, f, "c3", "answer_ask", `{"ask":"a1","option":"2"}`)
	if ra.Status != tools.StatusOK {
		t.Fatalf("answer_ask = %+v", ra)
	}
	c := &Call{cfg: CallConfig{Functions: f}}
	answer := turnAct{act: actOf(ra), kind: "answer_ask", ask: "ask-1"}
	comment := turnAct{act: actOf(rc), kind: "comment", asks: []string{"ask-1"}}
	if why, queued := c.falseClaim("Your answer was sent.", []turnAct{answer, comment}); why == "" || !queued {
		t.Errorf("a sent claim on the proposed answer, with a comment posted = %q, queued %t; want the correction that it is not sent yet", why, queued)
	}
	if why, _ := c.falseClaim("It's been sent.", []turnAct{answer, comment}); why == "" {
		t.Error("a sent claim that names no kind passed while the answer is only proposed")
	}
	if why, _ := c.falseClaim("I've posted the comment.", []turnAct{answer, comment}); why != "" {
		t.Errorf("control: a claim on the posted comment = %q, want none", why)
	}
	if r := runUndo(t, f, "c4", `{}`); r.Status != tools.StatusOK || actOf(r) != answer.act {
		t.Fatalf("undo = %+v, want the proposed answer dropped", r)
	}
	if why, queued := c.falseClaim("Your answer was sent.", []turnAct{answer}); why == "" || queued {
		t.Errorf("a sent claim on a dropped answer = %q, queued %t; want it false, not on its way", why, queued)
	}
	if why, _ := c.falseClaim("Approved.", []turnAct{{kind: "review", state: StateFailed}}); why == "" {
		t.Error("\"Approved.\" passed for a review that failed")
	}
}
