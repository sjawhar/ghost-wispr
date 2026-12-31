package phone

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The tests of Sol's eighth review that hold under any confirm design
// (round 9 of sjawhar/ghost-wispr #361, INFRA-10431): an undo never takes
// back a write Sami's words set aside or one of two he named; a silent call
// leaves his turn to the watch; and a claim of two verdicts on one ask
// needs both.

// TestAnUndoThatSetsAWriteAsideNeverTakesItBack fails if, with an answer on
// the billing exporter rollout (w1) and then one on the nightly rollout
// checklist (w2) waiting in their undo time, the voice's undo call takes
// back a write Sami's words set aside ("not the nightly one", "but the
// nightly one"), or one of two writes he named in one request ("the
// billing one, no, the nightly one"), which may be a correction or a
// contrast (Sol's eighth review, high: the write whose own word he said
// last was taken, and its "not" ignored). "Undo the nightly answer, not
// the billing one." takes back w2 alone (by voice only the newest queued
// write is cancelled). The controls: "Undo the nightly one.", "No, undo
// the nightly one." and two requests in a row whose last names w2 take
// back w2.
func TestAnUndoThatSetsAWriteAsideNeverTakesItBack(t *testing.T) {
	for _, tc := range []struct {
		name, said string
		older      bool   // the call names w1; else w2
		cancels    string // "w1", "w2" or "" for none
	}{
		{"set aside with not", "Undo the billing answer, not the nightly one.", false, ""},
		{"set aside with but", "Undo everything but the nightly one.", false, ""},
		{"kept", "Undo the billing answer and keep the nightly one.", false, ""},
		{"two named", "Take back the billing one, no, the nightly one.", false, ""},
		{"two named, the call naming the older", "Take back the billing one, no, the nightly one.", true, ""},
		{"the one not set aside", "Undo the nightly answer, not the billing one.", false, "w2"},
		{"control: named", "Undo the nightly one.", false, "w2"},
		{"control: named after a no", "No, undo the nightly one.", false, "w2"},
		{"control: the last of two requests", "Take back the billing one. Take back the nightly one.", false, "w2"},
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
			want := map[string]string{w1: StateQueued, w2: StateQueued}
			switch tc.cancels {
			case "w1":
				want[w1] = StateCancelled
			case "w2":
				want[w2] = StateCancelled
			}
			if ok := u.Status == tools.StatusOK; ok != (tc.cancels != "") {
				t.Errorf("after %q, the undo of %s = %+v; want it done %t", tc.said, target, u, tc.cancels != "")
			}
			for _, w := range []string{w1, w2} {
				if st := f.ActState(w); st != want[w] {
					t.Errorf("after %q and an undo of %s, the write %s is %s; want %s", tc.said, target, w, st, want[w])
				}
			}
		})
	}
}

// TestATurnOnlyASilentCallFollowsIsAskedAgain fails if a turn of Sami's
// that the voice answers with a call and then no speech gets no "Say that
// again?" once the call's result was given (Sol's eighth review, medium:
// any call ended the watch, though Sami heard nothing). The control: the
// voice's speech begins after the call, and no line plays.
func TestATurnOnlyASilentCallFollowsIsAskedAgain(t *testing.T) {
	const asked = "What is on the nightly rollout checklist?"
	for _, speaks := range []bool{false, true} {
		t.Run(fmt.Sprint("the voice speaks after the call ", speaks), func(t *testing.T) {
			t.Parallel()
			c, conv, f, _ := r8Watch(t, newPropStandIn())
			propUtter(t, c, conv, asked)
			time.Sleep(2 * time.Second)
			conv.call("c1", "inbox", `{}`)
			conv.answer(t, "c1")
			answered := time.Now()
			if speaks {
				playStart(t, c, conv, 1)
				time.Sleep(r8Other + time.Second)
				r8Quiet(t, f.cfg.Audit, r8NoYes, r8NoAnswer, r8Again)
				return
			}
			// The watch starts again once the result is given, which is
			// just before the fake hands it over.
			if waited := r8PlayedAt(t, f.cfg.Audit, r8Again).Sub(answered); waited < r8Other-500*time.Millisecond {
				t.Errorf("the line %q began %v after the call's result; want about %v", r8Again, waited, r8Other)
			}
			r8Unanswered(t, f.cfg.Audit, "other")
		})
	}
}

// TestAClaimOfTwoVerdictsOnOneAskNeedsBoth fails if, through the voice's
// words (onSaid), "I approved the release checklist, then requested changes
// on the release checklist." passes when only changes were requested on it
// (Sol's eighth review, medium: each ask's verdicts were pooled, so one
// sent verdict held both clauses). The control: "I requested changes on
// the release checklist." passes.
func TestAClaimOfTwoVerdictsOnOneAskNeedsBoth(t *testing.T) {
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
	if !flagged("I approved the release checklist, then requested changes on the release checklist.") {
		t.Error("a claim of an approval and a request for changes on one ask passed when only changes were requested")
	}
	if flagged("I requested changes on the release checklist.") {
		t.Error("control: the claim of the request for changes that was sent was flagged")
	}
}
