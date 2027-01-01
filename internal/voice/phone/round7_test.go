package phone

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The tests of Sol's sixth review, lane A (round 7 of sjawhar/ghost-wispr
// #361, INFRA-10431): an undo acts only on the write Sami means; a first
// proposal tells apart the asks it could be on; and each ask a claim names
// is checked with its own verdict. The tests of a yes's timing are round
// 9's (gate_test.go). Their helpers start with r7.

// r7Again is the line the program says when it cannot tell that a yes
// began after the proposal's end.
const r7Again = "Say yes again to send it."

// r7Queued has Sami send two answers in at-once mode, each heard to its
// end, which wait in their undo time: w1 on the billing exporter rollout,
// then w2 on the nightly rollout checklist.
func r7Queued(t *testing.T) (c *Call, conv *fakeConv, f *Functions, w1, w2 string) {
	t.Helper()
	s := newPropStandIn()
	c, conv, f = propCallMode(t, s, PostAtOnce, QueueWait)
	r6Inbox(t, conv)
	propUtter(t, c, conv, "Answer the billing exporter rollout with option two.")
	conv.call("c2", "answer_ask", `{"ask":"a1","option":"2"}`)
	r1 := conv.answer(t, "c2")
	propHeard(t, c)
	propUtter(t, c, conv, "Answer the nightly rollout checklist with option one.")
	conv.call("c3", "answer_ask", `{"ask":"a2","option":"1"}`)
	r2 := conv.answer(t, "c3")
	propHeard(t, c)
	w1, w2 = actOf(r1), actOf(r2)
	waitFor(t, "both writes to wait in their undo time", func() bool { return f.ActState(w1) == StateQueued && f.ActState(w2) == StateQueued })
	return c, conv, f, w1, w2
}

// TestAPlainUndoNeverPassesTheNewestWrite fails if Sami's plain "Undo.",
// after his newest write was cancelled on the screen, cancels an older
// write still in its undo time (Sol's sixth review: the server's undo took
// the newest write still queued), or if the voice is not told that nothing
// was taken back. The control: with the newest write still queued, "Undo."
// cancels it, and the older one stays queued.
func TestAPlainUndoNeverPassesTheNewestWrite(t *testing.T) {
	for _, page := range []bool{true, false} {
		t.Run(fmt.Sprint("newest cancelled on the screen ", page), func(t *testing.T) {
			t.Parallel()
			c, conv, f, w1, w2 := r7Queued(t)
			if page {
				c.Undo(w2)
				waitFor(t, "the screen's undo to cancel "+w2, func() bool { return f.ActState(w2) == StateCancelled })
			}
			propUtter(t, c, conv, "Undo.")
			if !page {
				waitFor(t, "control: the undo to cancel the newest write", func() bool { return f.ActState(w2) == StateCancelled })
				if st := f.ActState(w1); st != StateQueued {
					t.Errorf("control: the older write %s is %s; want it still queued", w1, st)
				}
				return
			}
			time.Sleep(300 * time.Millisecond)
			if st := f.ActState(w1); st != StateQueued {
				t.Fatalf("a plain undo after the newest write %s was cancelled left the older %s %s; want it still queued", w2, w1, st)
			}
			waitFor(t, "the voice to be told nothing was taken back", func() bool { return conv.told("nothing was taken back") > 0 })
		})
	}
}

// TestANamedUndoTakesBackOnlyTheWriteSamiNamed fails if "Take back the
// billing one." cancels the newest write, the one on the nightly rollout
// checklist, when the voice's undo call names that write or names none
// (Sol's sixth review: a named undo trusted the call's arguments). Since
// round 11 the words take back the billing write they name when the call
// names none, and are refused when it names the other (Sol's tenth review,
// finding 7). The control: "Take back the nightly one." with the same call
// cancels it.
func TestANamedUndoTakesBackOnlyTheWriteSamiNamed(t *testing.T) {
	for _, names := range []bool{true, false} {
		t.Run(fmt.Sprint("the call names the newest write ", names), func(t *testing.T) {
			t.Parallel()
			c, conv, f, w1, w2 := r7Queued(t)
			args := `{}`
			if names {
				args = `{"act":"` + w2 + `"}`
			}
			propUtter(t, c, conv, "Take back the billing one.")
			conv.call("u1", "undo", args)
			if u := conv.answer(t, "u1"); (u.Status == tools.StatusOK) == names || f.ActState(w2) != StateQueued {
				t.Errorf("Sami named the billing write, and the undo %s = %+v left the nightly one %s; want it done %t and the nightly one still queued", args, u, f.ActState(w2), !names)
			}
			want := StateCancelled
			if names {
				want = StateQueued
			}
			if st := f.ActState(w1); st != want {
				t.Errorf("the billing write %s is %s; want %s", w1, st, want)
			}
			propUtter(t, c, conv, "Take back the nightly one.")
			conv.call("u2", "undo", args)
			if u := conv.answer(t, "u2"); u.Status != tools.StatusOK || f.ActState(w2) != StateCancelled {
				t.Errorf("control: Sami named the nightly write, and the undo %s = %+v left it %s; want it cancelled", args, u, f.ActState(w2))
			}
		})
	}
}

// r7First is the result of answer_ask with option one on ask ref, on a
// first read of the stand-in's asks and asks: no proposal was made before.
func r7First(t *testing.T, ref string, asks ...Ask) tools.Result {
	t.Helper()
	s := newPropStandIn()
	r6Asks(s, asks...)
	f := testFunctionsMode(t, s, PostConfirm, propWait)
	run(t, f, "c1", "inbox", `{}`)
	return run(t, f, "c2", "answer_ask", `{"ask":"`+ref+`","option":"1"}`)
}

// TestAFirstProposalTellsTwoAsksApart fails if the first proposal on one of
// two asks of one issue whose questions share their first twelve words
// sounds the same as a first proposal on the other, holding none of the
// words that tell them apart (Sol's sixth review: only earlier proposals
// were compared, and the question was cut to its first twelve words), or
// if an ask that cannot be told apart from another within the cap is
// proposed instead of refused. The controls: one word changed inside the
// twelve, both are proposed and sound different; and the other ask of the
// pair that cannot be told apart is proposed, as its own words tell it
// apart.
func TestAFirstProposalTellsTwoAsksApart(t *testing.T) {
	const (
		deploy   = "After looking at the migration test and the report from the staging cluster, should we deploy?"
		rollBack = "After looking at the migration test and the report from the staging database, should we roll back?"
		team     = "After looking at the migration test and the report from the staging team on the cluster, should we deploy?"
	)
	pair := func(t *testing.T, a, b, wordA, wordB string) {
		t.Helper()
		asks := []Ask{r6YesNo("ask-q1", a), r6YesNo("ask-q2", b)}
		first, second := propSentence(r7First(t, "a5", asks...)), propSentence(r7First(t, "a6", asks...))
		if first == "" || second == "" {
			t.Fatalf("the first proposals are %q and %q; want both proposed", first, second)
		}
		if !strings.Contains(first, wordA) || !strings.Contains(second, wordB) {
			t.Errorf("the first proposals %q and %q do not hold %q and %q, the words that tell their asks apart", first, second, wordA, wordB)
		}
		if slices.Equal(r6Content(first), r6Content(second)) {
			t.Errorf("the first proposals on two asks sound the same: %q", first)
		}
	}
	t.Run("a common prefix of twelve words", func(t *testing.T) {
		t.Parallel()
		pair(t, deploy, rollBack, "cluster", "database")
	})
	t.Run("control: one word changed inside the twelve", func(t *testing.T) {
		t.Parallel()
		pair(t, deploy, strings.Replace(rollBack, "migration", "schema", 1), "migration", "schema")
	})
	t.Run("asks that cannot be told apart within the cap", func(t *testing.T) {
		t.Parallel()
		asks := []Ask{r6YesNo("ask-q1", deploy), r6YesNo("ask-q3", team)}
		if r := r7First(t, "a5", asks...); r.Status == tools.StatusOK || propSentence(r) != "" || !strings.Contains(r.Output, "Dispatch") {
			t.Errorf("the deploy ask, whose words after the twelve all are in the other ask's question = %+v; want it refused, sending Sami to Dispatch", r)
		}
		if r := r7First(t, "a6", asks...); propSentence(r) == "" || !strings.Contains(propSentence(r), "team") {
			t.Errorf("control: the other ask = %+v; want it proposed, named by its words from %q", r, "team")
		}
	})
}

// TestADocumentNameTheWordsDropIsRefused fails if a review whose document's
// name holds a mark that the word match drops ("C++ guide.md": the voice
// can say "C guide" and match every word) is proposed (Sol's sixth review).
// The control: the same approval with its name in words is proposed.
func TestADocumentNameTheWordsDropIsRefused(t *testing.T) {
	for _, doc := range []string{"C++ guide.md", "cpp-guide.md"} {
		t.Run(doc, func(t *testing.T) {
			t.Parallel()
			s := newPropStandIn()
			r6Asks(s, Ask{ID: "ask-guide", IssueKey: "APP-9", Issue: &IssueRef{Key: "APP-9", Title: "Style guide for the mobile app"}, Kind: "approval",
				Question: "Approve the style guide?", WaitingOn: "human", State: "open", EditedAt: new("2026-12-30T06:00:00Z"),
				Approval: &Approval{ArtifactID: "doc-guide", Name: doc, Version: 2, RequestedVersion: 2}})
			f := testFunctionsMode(t, s, PostConfirm, propWait)
			run(t, f, "c1", "inbox", `{}`)
			run(t, f, "c2", "read_ask", `{"ask":"a5"}`)
			r := run(t, f, "c3", "review", `{"ask":"a5","decision":"approve"}`)
			if strings.Contains(doc, "+") {
				if r.Status == tools.StatusOK || propSentence(r) != "" || !strings.Contains(r.Output, "Dispatch") {
					t.Errorf("a review of %q = %+v; want it refused, sending Sami to Dispatch", doc, r)
				}
				return
			}
			if propSentence(r) == "" {
				t.Errorf("control: a review of %q = %+v; want it proposed", doc, r)
			}
		})
	}
}

// TestEachNamedAskIsCheckedWithItsOwnVerdict fails if "I approved the
// release checklist and requested changes on the rollback plan." passes
// when changes were requested on the release checklist and the rollback
// plan was approved (Sol's sixth review: the verdicts of a claim were
// pooled across the asks it names). The control: the claim that pairs each
// ask with its own verdict passes.
func TestEachNamedAskIsCheckedWithItsOwnVerdict(t *testing.T) {
	s := newPropStandIn()
	c, _, f := propCall(t, s, propWait)
	run(t, f, "c1", "inbox", `{}`)
	run(t, f, "c2", "read_ask", `{"ask":"a3"}`)
	run(t, f, "c3", "read_ask", `{"ask":"a4"}`)
	changes := run(t, f, "c4", "review", `{"ask":"a3","decision":"request_changes","reason":"Split the notes in two."}`)
	propYes(t, f, changes)
	waitFor(t, "the request for changes to be sent", func() bool { return f.ActState(actOf(changes)) == StateSent })
	approve := run(t, f, "c5", "review", `{"ask":"a4","decision":"approve"}`)
	propYes(t, f, approve)
	waitFor(t, "the approval to be sent", func() bool { return f.ActState(actOf(approve)) == StateSent })
	a, okA := f.turnActOf(actOf(changes))
	b, okB := f.turnActOf(actOf(approve))
	if !okA || !okB {
		t.Fatal("the reviews are not on record")
	}
	acts := []turnAct{a, b}
	if why, _ := c.falseClaim("I approved the release checklist and requested changes on the rollback plan.", acts); why == "" {
		t.Error("a claim that swapped the two verdicts passed")
	}
	if why, _ := c.falseClaim("I requested changes on the release checklist and approved the rollback plan.", acts); why != "" {
		t.Errorf("control: the claim with each ask's own verdict = %q, want no correction", why)
	}
}
