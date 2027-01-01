package phone

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The tests of Sol's ninth review on what Sami's free words mean (round 10
// of sjawhar/ghost-wispr #361, lane Words, INFRA-10431; invariant I3): an
// undo takes back only the one write its positive clause names; a turn
// never goes unanswered; each claim clause is checked on its own; the
// voice's copy of an answer the program took is known by its words; and
// the voice's words on a write's state are checked against its state. The
// watch's clock is the test's where the code has one (r10Clock).

// TestAnUndoNeverTakesBackAWriteItsWordsExclude fails if, with an answer on
// the billing exporter rollout (w1) and then one on the nightly rollout
// checklist (w2) waiting in their undo time, the voice's undo call takes
// back a write Sami's words exclude: one named under a negated undo verb
// ("but don't undo the nightly answer", "never undo", "no need to undo",
// "I don't want you to undo"), in a clause that keeps it, after his request
// ("Undo it. The nightly answer was fine."), in a last request that asks
// for no undo ("Actually, don't undo it."), or one his words both name and
// exclude (Sol's ninth review, finding 7: a negated undo verb started
// again what was taken back, and the sentences after the request were read
// as part of it). Since round 11 every such request is outside the undo
// grammar, and stops both writes (Sol's tenth review, finding 7): so does
// a write he names while the words exclude the other. The controls: "Undo
// the nightly answer." and a plain "Undo that." take back w2 alone.
func TestAnUndoNeverTakesBackAWriteItsWordsExclude(t *testing.T) {
	for _, tc := range []struct {
		name, said string
		older      bool   // the call names w1; else w2
		cancels    string // "w2" or "both"
	}{
		{"a negated undo verb after a comma", "Undo the last answer, but don't undo the nightly answer.", false, "both"},
		{"a negated undo verb with no comma", "Undo the last answer but do not undo the nightly answer.", false, "both"},
		{"never undo", "Undo the last answer and never undo the nightly answer.", false, "both"},
		{"the negated clause first", "Don't undo the nightly answer, undo the last one.", false, "both"},
		{"a negated undo verb, the call naming the older", "Undo the last answer, but don't undo the nightly answer.", true, "both"},
		{"no need to undo, in the last sentence", "Undo the last answer. No need to undo the nightly answer.", false, "both"},
		{"a negation four words before the verb", "Undo the last answer. I don't want you to undo the nightly answer.", false, "both"},
		{"kept", "Undo the last one and keep the nightly answer.", false, "both"},
		{"left", "Undo the last one, leave the nightly answer.", false, "both"},
		{"a pronoun, then a sentence that names it", "Undo it. The nightly answer was fine.", false, "both"},
		{"a take-back, then a sentence that names it", "Take that back. I meant to send the nightly answer.", false, "both"},
		{"a pronoun, not the nightly one", "Undo that one, not the nightly one.", false, "both"},
		{"the other named, then a sentence that names it", "Undo the billing answer. The nightly answer was fine.", false, "both"},
		{"the request taken back", "Undo the nightly answer. Actually, don't undo it.", false, "both"},
		{"named and set aside", "Don't undo the nightly answer. Undo the nightly answer.", false, "both"},
		{"the other under a negated undo verb", "Undo the nightly answer, but don't undo the billing one.", false, "both"},
		{"the other in a sentence after the request", "Undo the nightly answer. The billing answer was fine.", false, "both"},
		{"control: named", "Undo the nightly answer.", false, "w2"},
		{"control: a plain undo", "Undo that.", false, "w2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, conv, f, w1, w2 := r7Queued(t)
			target := w2
			if tc.older {
				target = w1
			}
			propUtter(t, c, conv, tc.said)
			conv.call("u1", "undo", `{"act":"`+target+`"}`)
			u := conv.answer(t, "u1")
			want := map[string]string{w1: StateQueued, w2: StateCancelled}
			if tc.cancels == "both" {
				want[w1] = StateCancelled
			}
			// A plain undo is taken on Sami's words alone (spokenUndo),
			// before the call, which then finds the write cancelled.
			if !plainUndo(tc.said) && u.Status != tools.StatusOK {
				t.Errorf("after %q, the undo of %s = %+v; want it done", tc.said, target, u)
			}
			for _, w := range []string{w1, w2} {
				if st := f.ActState(w); st != want[w] {
					t.Errorf("after %q and an undo of %s, the write %s is %s; want %s", tc.said, target, w, st, want[w])
				}
			}
		})
	}
}

// TestAChainOfSilentCallsCannotPutOffATurnsLine fails if a turn of Sami's
// that the voice answers only with calls, each a completed silent read
// that comes 2 s after the one before, has no line once 12 s have passed
// since the turn, or has more than one (Sol's ninth review, finding 11:
// each call's result started the watch's full wait again, so the line
// never came). The control: one read, then the voice's speech, and no
// line plays.
func TestAChainOfSilentCallsCannotPutOffATurnsLine(t *testing.T) {
	const most = 12 * time.Second // the longest a turn waits for its line
	const question = "What is on the nightly rollout checklist?"
	for _, tc := range []struct {
		name, said, line, kind string
		speaks                 bool
	}{
		{"a question", question, r8Again, "other", false},
		{"a yes with nothing waiting", "Yes.", r8NoYes, "yes", false},
		{"control: one read, then the voice speaks", question, "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, conv, f, _ := r8Watch(t, newPropStandIn())
			now, advance := r10Clock(c)
			propUtter(t, c, conv, tc.said)
			turn := now()
			n := 0
			// read has the voice make one more silent read, and returns once
			// the watch took its result.
			read := func() {
				t.Helper()
				n++
				id := fmt.Sprint("s", n)
				conv.call(id, "inbox", `{}`)
				conv.answer(t, id)
				waitFor(t, "the watch to take the result of "+id, func() bool {
					c.mu.Lock()
					defer c.mu.Unlock()
					return !c.watchCalls[id]
				})
			}
			if tc.speaks {
				advance(2 * time.Second)
				read()
				playStart(t, c, conv, 1)
				advance(most + 2*time.Second)
				r8Quiet(t, f.cfg.Audit, r8NoYes, r8NoAnswer, r8Again)
				return
			}
			for now().Sub(turn) < most {
				advance(2 * time.Second)
				read()
			}
			events := r8Events(f.cfg.Audit, "turn_unanswered")
			if len(events) == 0 {
				t.Fatalf("%v after %q, with a silent read every 2 s, no line was given; want %q by %v", now().Sub(turn), tc.said, tc.line, most)
			}
			if waited, _ := events[0]["waited_ms"].(int64); events[0]["kind"] != tc.kind || waited > most.Milliseconds() {
				t.Errorf("turn_unanswered = %v; want kind %q, waited %v or less", events[0], tc.kind, most)
			}
			for range 4 {
				advance(2 * time.Second)
				read()
			}
			if events := r8Events(f.cfg.Audit, "turn_unanswered"); len(events) != 1 {
				t.Errorf("turn_unanswered was audited %d times by %v after the turn: %v; want once", len(events), now().Sub(turn), events)
			}
			r8PlayedAt(t, f.cfg.Audit, tc.line)
		})
	}
}

// TestEachClauseOfAClaimNeedsItsOwnWrite fails if, through the voice's
// words (onSaid), with only a request for changes on the release checklist
// sent, a claim passes whose later clause claims another verdict or write
// without naming the ask again: by a pronoun ("and I approved it", "then
// approved that one", "and posted a comment on it"), on an ask a clause
// with no verb named ("On the release checklist, I requested changes and
// approved it"), or with no ask named at all ("I requested changes and
// approved it", "Changes requested, and approved.") (Sol's ninth review,
// finding 12: a clause that did not repeat its ask's name was no claim of
// its own, and with no ask named any verdict of the claim held every
// clause). The controls: the truthful claim, named or not, and a pronoun
// clause that claims the same request ("and sent it") pass; the repeated
// name (round 9) is still flagged.
func TestEachClauseOfAClaimNeedsItsOwnWrite(t *testing.T) {
	s := newPropStandIn()
	c, conv, f := propCall(t, s, propWait)
	run(t, f, "c1", "inbox", `{}`)
	run(t, f, "c2", "read_ask", `{"ask":"a3"}`)
	r := run(t, f, "c3", "review", `{"ask":"a3","decision":"request_changes","reason":"Split the notes in two."}`)
	propYes(t, f, r)
	waitFor(t, "the request for changes to be sent", func() bool { return f.ActState(actOf(r)) == StateSent })
	changes, ok := f.turnActOf(actOf(r))
	if !ok {
		t.Fatalf("the write %+v is not on record", r)
	}
	speech := uint64(0)
	flagged := func(text string) bool {
		t.Helper()
		speech++
		c.mu.Lock()
		c.turnActs = slices.Clone([]turnAct{changes})
		c.mu.Unlock()
		conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: speech, Fragment: fmt.Sprint("k", speech), Text: text}
		rcptSync(t, c, conv)
		for _, e := range r8Events(f.cfg.Audit, "false_claim") {
			if e["speech"] == speech {
				return true
			}
		}
		return false
	}
	for _, tc := range []struct {
		claim string
		wrong bool // the claim does not hold, and must be flagged
	}{
		{"I requested changes on the release checklist and I approved it.", true},
		{"I requested changes on the release checklist, then approved it.", true},
		{"I requested changes on the release checklist and approved that one.", true},
		{"I requested changes on the release checklist and posted a comment on it.", true},
		{"On the release checklist, I requested changes and approved it.", true},
		{"Changes were requested on the release checklist, and I approved it.", true},
		{"I requested changes and approved it.", true},
		{"Changes requested, and approved.", true},
		// The controls.
		{"I approved the release checklist, then requested changes on the release checklist.", true},
		{"I requested changes on the release checklist.", false},
		{"I requested changes.", false},
		{"I requested changes on the release checklist and sent it.", false},
	} {
		if got := flagged(tc.claim); got != tc.wrong {
			t.Errorf("with only changes requested on the release checklist, %q flagged %t; want %t", tc.claim, got, tc.wrong)
		}
	}
}

// TestTheVoicesCopyOfATakenAnswerIsKnownByItsWords fails if the voice's
// transcript of Sami's words, after the program took his plain answer to
// a proposal itself, is judged by its time alone (Sol's ninth review,
// finding 13): a copy of a taken yes that comes 4 s after it, past the old
// 3 s, must not cost his turn its write (the voice's true "Your answer was
// sent." is then flagged) nor get "Nothing is waiting for a yes."; and a
// new answer inside 3 s gets the watch of its own turn: a "No." after a
// taken yes, a second "Yes." once the copy of the first came, and a "Yes."
// after a verdict the program did not act on (its proposal was dropped
// before). Since round 11 a copy is known by the microphone's speech run
// it covers (Sol's tenth review, finding 13): the answer's run is fed from
// 2 s to 2.4 s, and a new answer has a run of its own before its words.
// The control: a timely copy of a taken yes gets no line and keeps the
// write.
func TestTheVoicesCopyOfATakenAnswerIsKnownByItsWords(t *testing.T) {
	for _, tc := range []struct {
		name    string
		dropped bool          // the proposal is dropped before the yes is judged
		lag     time.Duration // when the copy comes after the yes was taken
		then    []string      // what Sami's words the voice heard are
		fresh   int           // the index of then before which Sami speaks in a new run, or -1
		line    string        // the watch's line, or "" for none
		kind    string
	}{
		{"a copy of a taken yes 4 s after it", false, 4 * time.Second, []string{"Yes."}, -1, "", ""},
		{"a no inside 3 s of a taken yes", false, 0, []string{"No."}, 0, r8NoAnswer, "no"},
		{"a second yes once the copy came", false, 0, []string{"Yes.", "Yes."}, 1, r8NoYes, "yes"},
		{"a yes after a verdict the program did not act on", true, 0, []string{"Yes."}, -1, r8NoYes, "yes"},
		{"control: a timely copy of a taken yes", false, 0, []string{"Yes."}, -1, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, conv, f, id := r8Proposal(t)
			p, ok := propHeard(t, c)
			if !ok {
				t.Fatal("no proposal waits for an answer")
			}
			m := &r11Mic{c: c}
			m.speech(2*time.Second, 2400*time.Millisecond)
			v := propVerdict(&p, "Yes.", 2*time.Second)
			if tc.dropped {
				f.answered(c.fc.key, p.id, p.prompt, &yesVerdict{kind: answerOther, text: "Wait."})
				r8PlayedAt(t, f.cfg.Audit, lineNotSent)
			}
			took := time.Now()
			c.decide(&p, &v)
			if !tc.dropped {
				waitFor(t, "the answer to be sent", func() bool { return f.ActState(id) == StateSent })
				r8PlayedAt(t, f.cfg.Audit, "Answer sent.")
			}
			time.Sleep(time.Until(took.Add(tc.lag)))
			for i, said := range tc.then {
				if i == tc.fresh {
					m.speech(m.at+time.Second, m.at+1400*time.Millisecond)
				}
				propUtter(t, c, conv, said)
			}
			if since := time.Since(took); tc.line != "" && since >= 3*time.Second {
				t.Fatalf("the new answer came %v after the yes was judged; this case needs it inside 3 s", since)
			}
			if tc.line != "" {
				r8PlayedAt(t, f.cfg.Audit, tc.line)
				r8Unanswered(t, f.cfg.Audit, tc.kind)
				return
			}
			time.Sleep(r8Nothing + time.Second)
			r8Quiet(t, f.cfg.Audit, r8NoYes, r8NoAnswer, r8Again)
			conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: 100, Fragment: "u100", Text: "Your answer was sent."}
			rcptSync(t, c, conv)
			if claims := r8Events(f.cfg.Audit, "false_claim"); len(claims) != 0 {
				t.Errorf("after the copy, the voice's true \"Your answer was sent.\" was flagged: %v", claims)
			}
		})
	}
}

// TestAFalseStateClaimIsCorrected fails if the voice says a proposal waits
// for Sami's yes, or that a write has not gone out, while the write is in
// another state, and the voice is not corrected with the state it is in:
// a write in its undo time in at-once mode, which no yes is asked for, a
// proposal dropped in confirm mode, and an approval sent in confirm mode
// (the state claims: in a live call in at-once mode the voice said "The
// proposal is still waiting for your answer. Say yes to approve it or undo
// to stop it." of a write in its undo time, so Sami's silence sent a write
// he could take as not sent). The controls: the same line while the
// proposal waits for his yes in confirm mode, "It hasn't been sent yet." of
// a write in its undo time, a negated waiting line, and the voice's own
// question before any write of the turn pass.
func TestAFalseStateClaimIsCorrected(t *testing.T) {
	const waitingLine = "The proposal is still waiting for your answer. Say yes to approve it or undo to stop it."
	for _, tc := range []struct {
		name string
		mode PostMode
		then string // what becomes of the approval: "" nothing more, "yes" Sami's yes, "dropped", or "none" for no approval
		text string // what the voice says
		said string // the correction's account of the voice's words, or "" for none
	}{
		{"at once: a write in its undo time said to wait for a yes", PostAtOnce, "", waitingLine, "a proposal was waiting for Sami's yes"},
		{"confirm: a dropped proposal said to wait for a yes", PostConfirm, "dropped", waitingLine, "a proposal was waiting for Sami's yes"},
		{"confirm: a sent approval said not to have gone out", PostConfirm, "yes", "It hasn't been sent yet.", "it had not gone out"},
		{"control: confirm: a proposal that waits for a yes", PostConfirm, "", waitingLine, ""},
		{"control: at once: a write in its undo time said not to have gone out", PostAtOnce, "", "It hasn't been sent yet.", ""},
		{"control: at once: nothing said to wait", PostAtOnce, "", "Nothing is waiting for your yes.", ""},
		{"control: at once: the voice's question before any write", PostAtOnce, "none", "Say yes to approve the release checklist.", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wait := propWait
			if tc.mode == PostAtOnce {
				wait = QueueWait
			}
			c, conv, f := propCallMode(t, newPropStandIn(), tc.mode, wait)
			r6Inbox(t, conv)
			conv.call("c2", "read_ask", `{"ask":"a3"}`)
			conv.answer(t, "c2")
			propUtter(t, c, conv, "Approve the release checklist.")
			if tc.then != "none" {
				conv.call("c3", "review", `{"ask":"a3","decision":"approve"}`)
				r := conv.answer(t, "c3")
				id := actOf(r)
				if id == "" {
					t.Fatalf("review = %+v; want a proposal", r)
				}
				p, waits := propHeard(t, c)
				switch {
				case tc.mode == PostAtOnce:
					waitFor(t, "the approval to wait in its undo time", func() bool { return f.ActState(id) == StateQueued })
				case !waits:
					t.Fatal("no proposal waits for Sami's yes")
				case tc.then == "yes":
					propAnswer(t, c, conv, "Yes.")
					waitFor(t, "the approval to be sent", func() bool { return f.ActState(id) == StateSent })
				case tc.then == "dropped":
					f.answered(c.fc.key, p.id, p.prompt, &yesVerdict{kind: answerOther, text: "Wait."})
					waitFor(t, "the proposal to be dropped", func() bool { return f.ActState(id) == StateDropped })
				}
			}
			// Words with no audio of their own: audio of the voice's would
			// drop a proposal that waits (Functions.voiceAfter).
			const speech = uint64(50)
			conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: speech, Fragment: "s50", Text: tc.text}
			rcptSync(t, c, conv)
			flagged := slices.ContainsFunc(r8Events(f.cfg.Audit, "false_claim"), func(e map[string]any) bool { return e["speech"] == speech })
			if tc.said == "" {
				if flagged || conv.told("Correction from the program") != 0 {
					t.Errorf("control: the voice's %q was corrected: %v", tc.text, r8Events(f.cfg.Audit, "false_claim"))
				}
				return
			}
			if !flagged {
				t.Fatalf("the voice's %q passed; want it flagged as a false state claim", tc.text)
			}
			waitFor(t, "the voice to be told the write's state", func() bool {
				return conv.told("Correction from the program: you said "+tc.said) > 0
			})
		})
	}
}
