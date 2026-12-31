package phone

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The tests of Sol's sixth review, lane A (round 7 of sjawhar/ghost-wispr
// #361, INFRA-10431): a yes commits only when its onset, by the engine's
// own time, came after the proposal's end and the window; an undo acts
// only on the write Sami means; a first proposal tells apart the asks it
// could be on; a cut prefix is decided by its own delivery; and each ask a
// claim names is checked with its own verdict. Their helpers start with
// r7.

// r7Again is the line the program says when it cannot tell that a yes
// began after the proposal's end.
const r7Again = "Say yes again to send it."

// TestAYesThatMayHaveBegunBeforeTheEndAsksAgain fails if a plain yes whose
// speech run, in the page's microphone audio, did not begin the audio
// window (300 ms) after the page reported it played the proposal's last
// loud audio commits it or drops it (Sol's seventh review: the engine's
// report that Sami began to speak comes any time after he began, so a yes
// begun in the proposal's tail, reported late, committed it): a run begun
// before that end, a run begun inside the window, no run, a run whose
// frames paused after the end, and a run begun before a loud tail ended
// must each leave the proposal waiting while the program says "Say yes
// again to send it." through its outcome lines, though the engine reports
// each turn began 950 ms after the delivery. Then a second yes whose run
// began 500 ms after that line's last loud audio, inside the line's echo
// window, must commit it. The control: a run begun 350 ms after the end
// commits on the first yes, though the engine reports it 300 ms late,
// inside the old 900 ms window; no line plays, and the onset audit holds
// the end, the run and the window.
func TestAYesThatMayHaveBegunBeforeTheEndAsksAgain(t *testing.T) {
	const ms = time.Millisecond
	for _, tc := range []struct {
		name   string
		before bool          // the run begins 60 ms before the end
		at     time.Duration // else it begins this long after the end, for 400 ms (0: no run)
		hold   bool          // the microphone sends nothing from the end to 600 ms after it
		loud   bool          // the speech is loud for 500 ms after the end
		asks   bool
	}{
		{name: "a run begun 60 ms before the end", before: true, asks: true},
		{name: "a run begun 250 ms after the end, inside the window", at: 250 * ms, asks: true},
		{name: "no run", asks: true},
		{name: "a run whose frames paused after the end", at: 350 * ms, hold: true, asks: true},
		{name: "a run begun before a loud tail ended", at: 350 * ms, loud: true, asks: true},
		{name: "control: a run begun 350 ms after the end", at: 350 * ms},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := outFunctions(t, outMade(t))
			c, conv, pg := r7cCall(t, f)
			m := r7cListen(t, c)
			var run, spoke time.Time
			play := r7cPlay{loudTail: tc.loud}
			if tc.before {
				play.beforeEnd = func() {
					s0 := time.Now()
					run, spoke = s0.Add(40*ms), s0.Add(440*ms)
					m.say(t, run, 400*ms)
					time.Sleep(time.Until(s0.Add(100 * ms)))
				}
			}
			play.atEnd = func(e1 time.Time) {
				if tc.hold {
					m.hold(e1.Add(600 * ms))
				}
				if tc.at > 0 {
					run, spoke = e1.Add(tc.at), e1.Add(tc.at+400*ms)
					m.say(t, run, 400*ms)
				}
			}
			id, e0, e1, delivered := r7cProposal(t, c, conv, pg, f, play)
			engine := delivered.Add(950 * ms)
			if !tc.asks {
				engine = run.Add(300 * ms)
			}
			second := m.when(r7cPlayed(c, r7cQueued(c)+r7cLine), 500*ms, 400*ms)
			r7cYes(t, c, conv, engine, spoke)
			if !tc.asks {
				waitFor(t, "control: the yes to send the answer", func() bool { return f.ActState(id) == StateSent })
				if n := len(outEvents(f.cfg.Audit, "outcome_played", r7Again)); n != 0 {
					t.Errorf("control: the line %q played %d times after a yes the window after the end", r7Again, n)
				}
				var onset map[string]any
				for _, e := range f.cfg.Audit.Events() {
					if e.Event == "onset" && e.Fields["text"] == "Yes." {
						onset = e.Fields
					}
				}
				end, _ := onset["end"].(time.Time)
				start, _ := onset["run_start"].(time.Time)
				at, _ := onset["engine_at"].(time.Time)
				switch {
				case end.Before(e0) || end.After(e1):
					t.Errorf("control: the onset audit's end is %v; want the page's report, between %v and %v (%v)", end, e0, e1, onset)
				case start.Sub(end) < 300*ms || start.Sub(run).Abs() > 100*ms:
					t.Errorf("control: the run starts %v after the end, %v from Sami's speech; want 300 ms or more, within 100 ms (%v)", start.Sub(end), start.Sub(run), onset)
				case onset["runs"] != 1 || onset["window_ms"] != int64(300) || onset["decision"] != "a yes commits" || !at.Equal(engine):
					t.Errorf("control: the onset audit is %v; want one run, a 300 ms window, the engine's time and a commit", onset)
				}
				return
			}
			time.Sleep(propQuiet)
			if st := f.ActState(id); st != StateProposed {
				t.Fatalf("after a yes whose run did not begin the window after the end, the proposal is %s; want it still waiting, neither sent nor dropped", st)
			}
			if heard := outHeard(t, f.cfg.Audit, r7Again); heard["heard"] != true {
				t.Fatalf("the line %q did not play to its end: %v", r7Again, heard)
			}
			at := r7cWait(t, "the line to play its last loud audio", second)
			r7cYes(t, c, conv, at.Add(800*ms), at.Add(900*ms))
			waitFor(t, "the second yes, 500 ms after the line, to send the answer", func() bool { return f.ActState(id) == StateSent })
		})
	}
}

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
	propSay(conv, 1, propSentence(r1))
	propUtter(t, c, conv, "Answer the nightly rollout checklist with option one.")
	conv.call("c3", "answer_ask", `{"ask":"a2","option":"1"}`)
	r2 := conv.answer(t, "c3")
	propSay(conv, 2, propSentence(r2))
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
// (Sol's sixth review: a named undo trusted the call's arguments). The
// control: "Take back the nightly one." with the same call cancels it.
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
			if u := conv.answer(t, "u1"); u.Status == tools.StatusOK || f.ActState(w2) != StateQueued {
				t.Errorf("Sami named the billing write, and the undo %s = %+v left the nightly one %s; want it refused and still queued", args, u, f.ActState(w2))
			}
			if st := f.ActState(w1); st != StateQueued {
				t.Errorf("the billing write %s is %s; want it still queued", w1, st)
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

// TestATargetsNameMustBeSaidExactly fails if a playback that holds a
// proposal's words, but not its issue's title or a document's name and
// version as written, counts as heard, so that a yes sends it (Sol's sixth
// review: only quoted texts had to be said exactly, and the word match
// drops marks). The control: the proposal said exactly, and a yes, send it.
func TestATargetsNameMustBeSaidExactly(t *testing.T) {
	for _, tc := range []struct {
		name, exact, said string
		review            bool
	}{
		{"the issue's title", "Nightly rollout checklist", "Nightly rollout-checklist", false},
		{"a document and its version", "release notes version two", "release-notes version two", true},
		{"control: said exactly", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newPropStandIn()
			c, conv, _ := propCall(t, s, propWait)
			r6Inbox(t, conv)
			var r tools.Result
			if tc.review {
				conv.call("c2", "read_ask", `{"ask":"a3"}`)
				conv.answer(t, "c2")
				propUtter(t, c, conv, "Approve the release checklist.")
				conv.call("c3", "review", `{"ask":"a3","decision":"approve"}`)
				r = conv.answer(t, "c3")
			} else {
				propUtter(t, c, conv, "Answer the nightly rollout checklist with option two.")
				conv.call("c3", "answer_ask", `{"ask":"a2","option":"2"}`)
				r = conv.answer(t, "c3")
			}
			sentence := propSentence(r)
			if sentence == "" || !strings.Contains(sentence, tc.exact) {
				t.Fatalf("the proposal %q does not hold %q", sentence, tc.exact)
			}
			propSay(conv, 1, strings.Replace(sentence, tc.exact, tc.said, 1))
			propUtter(t, c, conv, "Yes.")
			if tc.exact == "" {
				waitFor(t, "control: the answer", func() bool { return len(s.answers()) == 1 })
				return
			}
			time.Sleep(propQuiet)
			if got := s.answers(); len(got) != 0 {
				t.Fatalf("a playback that said %q for %q counted, and the yes sent %+v", tc.said, tc.exact, got)
			}
		})
	}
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

// TestACutProposalPrefixIsDroppedByItsOwnDelivery fails if the numbered
// first fragment of a proposal, alone, delivered unknown, with no end of
// its speech, leaves the proposal waiting (Sol's sixth review: the prefix
// stayed open until a SpeechEnded that a joined reply never sends), or if
// its drop gives no note. The control: an undecided prefix whose rest comes
// later, delivered confirmed, is heard, and a yes sends it.
func TestACutProposalPrefixIsDroppedByItsOwnDelivery(t *testing.T) {
	for _, lost := range []bool{true, false} {
		t.Run(fmt.Sprint("delivered unknown ", lost), func(t *testing.T) {
			t.Parallel()
			s := newPropStandIn()
			c, conv, f := propCall(t, s, propWait)
			notes := r6Notes(t, f)
			r6Inbox(t, conv)
			propUtter(t, c, conv, "Answer the nightly rollout checklist with option two.")
			conv.call("c2", "answer_ask", `{"ask":"a2","option":"2"}`)
			r := conv.answer(t, "c2")
			id, sentence := actOf(r), propSentence(r)
			number := r6Number.FindString(sentence)
			if number == "" {
				t.Fatalf("the proposal %q does not begin with its number", sentence)
			}
			conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: 1, Fragment: "n1", Text: number}
			if lost {
				conv.events <- voice.TalkEvent{Kind: voice.Delivered, Speech: 1, Fragments: []string{"n1"}, Outcome: voice.OutcomeUnknown, At: time.Now()}
				waitFor(t, "the proposal whose numbered fragment was delivered unknown to be dropped", func() bool { return f.ActState(id) == StateDropped })
				var got []Note
				waitFor(t, "its note", func() bool {
					r6Drain(notes, id, &got)
					return len(got) > 0
				})
				if got[0].Kind != "undone" || !strings.Contains(got[0].Text, "not sent") {
					t.Errorf("the note is %+v; want undone, saying it was not sent", got[0])
				}
				return
			}
			time.Sleep(propQuiet)
			if st := f.ActState(id); st != StateProposed {
				t.Fatalf("control: the proposal is %s while its prefix waits for its delivery; want it kept", st)
			}
			conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: 1, Fragment: "n2", Text: sentence[len(number):]}
			conv.events <- voice.TalkEvent{Kind: voice.Delivered, Speech: 1, Fragments: []string{"n1", "n2"}, Outcome: voice.OutcomeConfirmed, At: time.Now()}
			waitFor(t, "control: Sami to hear the proposal", func() bool { p, ok := f.proposalOf(c.fc.key); return !ok || p.heard })
			propUtter(t, c, conv, "Yes.")
			waitFor(t, "control: the answer", func() bool { return len(s.answers()) == 1 })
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
