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

// The tests of Sol's seventh review, lane D (round 8 of sjawhar/ghost-wispr
// #361, INFRA-10431): a named undo takes back only the write Sami's words
// name, by its own words; a quoted text counts only where the proposal says
// it; a first proposal tells apart asks of two issues with one title; a
// claim is checked clause by clause, each ask with its own kind and
// verdict; the confirmed words of a continuation the engine names are the
// voice's echo; and a turn of Sami's that nothing answers gets a line of
// the program's. Their helpers start with r8.

// r8Events is the audit's events named event.
func r8Events(a *Audit, event string) []map[string]any {
	var out []map[string]any
	for _, e := range a.Events() {
		if e.Event == event {
			out = append(out, e.Fields)
		}
	}
	return out
}

// r8Comments has Sami post two comments on the nightly rollout checklist in
// at-once mode, each heard to its end, which wait in their undo time: w1
// says "Hold staging.", then w2 says "Deploy production.". Their title,
// issue and summary are the same: only their words tell them apart.
func r8Comments(t *testing.T) (c *Call, conv *fakeConv, f *Functions, w1, w2 string) {
	t.Helper()
	s := newPropStandIn()
	c, conv, f = propCallMode(t, s, PostAtOnce, QueueWait)
	r6Inbox(t, conv)
	propUtter(t, c, conv, "Comment on the nightly rollout checklist: hold staging.")
	conv.call("c2", "comment", `{"issue":"OPS-4","body":"Hold staging."}`)
	r1 := conv.answer(t, "c2")
	propSay(conv, 1, propSentence(r1))
	propUtter(t, c, conv, "Comment there again: deploy production.")
	conv.call("c3", "comment", `{"issue":"OPS-4","body":"Deploy production."}`)
	r2 := conv.answer(t, "c3")
	propSay(conv, 2, propSentence(r2))
	w1, w2 = actOf(r1), actOf(r2)
	if w1 == "" || w2 == "" {
		t.Fatalf("the comments = %+v and %+v; want both proposed", r1, r2)
	}
	waitFor(t, "both comments to wait in their undo time", func() bool { return f.ActState(w1) == StateQueued && f.ActState(w2) == StateQueued })
	return c, conv, f, w1, w2
}

// TestANamedUndoTakesBackOnlyTheCommentSamiQuoted fails if, with two
// comments on one issue waiting in their undo time, "Undo the comment that
// says hold staging." lets the voice's undo call cancel the newer comment,
// whether the call names it or names none (Sol's seventh review, high: the
// named match read only title, issue and summary, which the two share, and
// fell back to the newest write); or if an undo call after "Don't undo
// that." or after words that ask for no undo cancels anything. The
// controls: "Undo the comment that says deploy production." with the call
// naming the newer comment cancels it, and a plain "Undo." takes the
// program's own path and cancels the newer one; the older stays queued.
func TestANamedUndoTakesBackOnlyTheCommentSamiQuoted(t *testing.T) {
	for _, tc := range []struct {
		name, said string
		names      bool // the undo call names the newer comment
		call       bool // the voice makes an undo call
		cancels    bool // the newer comment is cancelled
	}{
		{"the older comment by its words, the call naming the newer", "Undo the comment that says hold staging.", true, true, false},
		{"the older comment by its words, the call naming none", "Undo the comment that says hold staging.", false, true, false},
		{"a negated undo", "Don't undo that.", false, true, false},
		{"words that ask for no undo", "Read me the nightly rollout checklist again.", false, true, false},
		{"control: the newer comment by its words", "Undo the comment that says deploy production.", true, true, true},
		{"control: a plain undo", "Undo.", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, conv, f, w1, w2 := r8Comments(t)
			propUtter(t, c, conv, tc.said)
			if tc.call {
				args := `{}`
				if tc.names {
					args = `{"act":"` + w2 + `"}`
				}
				conv.call("u1", "undo", args)
				u := conv.answer(t, "u1")
				if !tc.cancels && (u.Status == tools.StatusOK || f.ActState(w2) != StateQueued) {
					t.Errorf("after %q, the undo %s = %+v left the newer comment %s; want it refused and still queued", tc.said, args, u, f.ActState(w2))
				}
				if tc.cancels && (u.Status != tools.StatusOK || f.ActState(w2) != StateCancelled) {
					t.Errorf("control: after %q, the undo %s = %+v left the newer comment %s; want it cancelled", tc.said, args, u, f.ActState(w2))
				}
			} else {
				waitFor(t, "control: the plain undo to cancel the newer comment", func() bool { return f.ActState(w2) == StateCancelled })
			}
			if st := f.ActState(w1); st != StateQueued {
				t.Errorf("after %q, the older comment %s is %s; want it still queued", tc.said, w1, st)
			}
		})
	}
}

// TestAQuotedTextCountsOnlyWhereItIsSaid fails if, on an issue titled "Use
// C++ for parser", the voice's rendering of a comment whose body is "Use
// C++" with the body said as "Use C#" counts as heard, so that a yes posts
// "Use C++" (Sol's seventh review, high: each quoted text was looked for
// anywhere in the proposal, and the title held the body's text). The
// control: the body said as written is heard, and a yes posts it.
func TestAQuotedTextCountsOnlyWhereItIsSaid(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		heard      bool
	}{
		{"the body said with another mark", `"Use C#"`, false},
		{"control: the body as written", `"Use C++"`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newPropStandIn()
			r6Asks(s, Ask{ID: "ask-parser", IssueKey: "LANG-2", Issue: &IssueRef{Key: "LANG-2", Title: "Use C++ for parser"}, Kind: "question",
				Question: "Which language should the parser use?", WaitingOn: "human", State: "open", EditedAt: new("2026-12-30T05:00:00Z"),
				Options: []Option{{ID: "y", Label: "Yes"}, {ID: "n", Label: "No"}}})
			c, conv, f := propCall(t, s, propWait)
			r6Inbox(t, conv)
			propUtter(t, c, conv, "Comment on the parser issue: use C plus plus.")
			conv.call("c2", "comment", `{"issue":"LANG-2","body":"Use C++"}`)
			sentence := propSentence(conv.answer(t, "c2"))
			if !strings.Contains(sentence, "Use C++ for parser") || !strings.Contains(sentence, `"Use C++"`) {
				t.Fatalf("the proposal %q does not hold the title and the quoted body", sentence)
			}
			propSay(conv, 1, strings.Replace(sentence, `"Use C++"`, tc.body, 1))
			if tc.heard {
				waitFor(t, "control: Sami to hear the proposal", func() bool { p, ok := f.proposalOf(c.fc.key); return ok && p.heard })
				propUtter(t, c, conv, "Yes.")
				waitFor(t, "control: the comment", func() bool { return len(s.sentComments()) == 1 })
				if got := s.sentComments(); !strings.HasPrefix(got[0], "Use C++") {
					t.Errorf("control: the comment posted is %q; want it to begin with the body Sami heard", got[0])
				}
				return
			}
			time.Sleep(propQuiet)
			if p, ok := f.proposalOf(c.fc.key); ok && p.heard {
				t.Errorf("the playback that said %s for \"Use C++\" counted as heard", tc.body)
			}
			propUtter(t, c, conv, "Yes.")
			time.Sleep(propQuiet)
			if got := s.sentComments(); len(got) != 0 {
				t.Fatalf("the playback said %s for the body \"Use C++\", and the yes posted %q", tc.body, got)
			}
		})
	}
}

// r8Ask is a question on issue key, titled title, whose options are Yes and
// No.
func r8Ask(id, key, title, question string) Ask {
	return Ask{ID: id, IssueKey: key, Issue: &IssueRef{Key: key, Title: title}, Kind: "question", Question: question,
		WaitingOn: "human", State: "open", EditedAt: new("2026-12-30T06:30:00Z"), Options: []Option{{ID: "y", Label: "Yes"}, {ID: "n", Label: "No"}}}
}

// TestAFirstProposalTellsApartAsksOfTwoIssuesWithOneTitle fails if the
// first proposal on one of two asks on two issues whose titles are both
// "Release checklist" sounds the same as a first proposal on the other
// (Sol's seventh review, high: only asks on the same issue were compared),
// or if one that cannot be told apart from the other is proposed instead
// of refused. The control: with two titles, both are proposed, sound
// different, and name no question.
func TestAFirstProposalTellsApartAsksOfTwoIssuesWithOneTitle(t *testing.T) {
	t.Run("one title, two questions", func(t *testing.T) {
		t.Parallel()
		asks := []Ask{r8Ask("ask-r1", "REL-1", "Release checklist", "Is the phone build ready to ship?"),
			r8Ask("ask-r2", "REL-2", "Release checklist", "Is the web build ready to ship?")}
		first, second := propSentence(r7First(t, "a5", asks...)), propSentence(r7First(t, "a6", asks...))
		if first == "" || second == "" {
			t.Fatalf("the first proposals are %q and %q; want both proposed", first, second)
		}
		if slices.Equal(r6Content(first), r6Content(second)) {
			t.Errorf("the first proposals on asks of two issues titled alike sound the same: %q", first)
		}
		if !strings.Contains(first, "phone") || !strings.Contains(second, "web") {
			t.Errorf("the first proposals %q and %q do not hold the words that tell their asks apart", first, second)
		}
	})
	t.Run("one title, one question", func(t *testing.T) {
		t.Parallel()
		asks := []Ask{r8Ask("ask-r1", "REL-1", "Release checklist", "Is it ready to ship?"),
			r8Ask("ask-r2", "REL-2", "Release checklist", "Is it ready to ship?")}
		for _, ref := range []string{"a5", "a6"} {
			if r := r7First(t, ref, asks...); r.Status == tools.StatusOK || propSentence(r) != "" || !strings.Contains(r.Output, "Dispatch") {
				t.Errorf("an answer on %s, which sounds the same as one on the other issue's ask = %+v; want it refused, sending Sami to Dispatch", ref, r)
			}
		}
	})
	t.Run("control: two titles", func(t *testing.T) {
		t.Parallel()
		asks := []Ask{r8Ask("ask-r1", "REL-1", "Release checklist", "Is it ready to ship?"),
			r8Ask("ask-r2", "REL-2", "Rollback checklist", "Is it ready to ship?")}
		first, second := propSentence(r7First(t, "a5", asks...)), propSentence(r7First(t, "a6", asks...))
		if first == "" || second == "" || slices.Equal(r6Content(first), r6Content(second)) {
			t.Fatalf("control: the first proposals are %q and %q; want both proposed, and different", first, second)
		}
		if strings.Contains(first, "the question") || strings.Contains(second, "the question") {
			t.Errorf("control: the first proposals %q and %q name a question, though their titles tell them apart", first, second)
		}
	})
}

// TestACommentOrMessageNamesATargetNoOtherSoundsLike fails if a comment on
// one of two issues titled alike, or a message to one of two sessions whose
// asks are titled alike, is proposed: its proposal names the target by
// that title alone, so Sami could not tell by ear which issue or agent it
// goes to (found beside Sol's seventh review). The controls: with two
// titles, each is proposed.
func TestACommentOrMessageNamesATargetNoOtherSoundsLike(t *testing.T) {
	const (
		sessionA = "1111aaaa-2222-3333-4444-555566667777"
		sessionB = "8888bbbb-9999-0000-1111-222233334444"
	)
	byAgent := func(a Ask, session string) Ask {
		a.Author = &Author{Kind: "session", ID: session}
		return a
	}
	for _, tc := range []struct {
		name, other string
		message     bool
		refused     bool
	}{
		{"a comment, one title", "Release checklist", false, true},
		{"control: a comment, two titles", "Rollback checklist", false, false},
		{"a message, one title", "Release checklist", true, true},
		{"control: a message, two titles", "Rollback checklist", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newPropStandIn()
			r6Asks(s, byAgent(r8Ask("ask-r1", "REL-1", "Release checklist", "Is the phone build ready to ship?"), sessionA),
				byAgent(r8Ask("ask-r2", "REL-2", tc.other, "Is the web build ready to ship?"), sessionB))
			f := testFunctionsMode(t, s, PostConfirm, propWait)
			run(t, f, "c1", "inbox", `{}`)
			name, args := "comment", `{"issue":"REL-1","body":"Hold the build."}`
			if tc.message {
				name, args = "tell_agent", `{"target":"`+sessionA+`","text":"Hold the build."}`
			}
			r := run(t, f, "c2", name, args)
			if tc.refused && (r.Status == tools.StatusOK || propSentence(r) != "" || !strings.Contains(r.Output, "Dispatch")) {
				t.Errorf("a write whose target sounds like another's = %+v; want it refused, sending Sami to Dispatch", r)
			}
			if !tc.refused && propSentence(r) == "" {
				t.Errorf("control: a write on a target no other sounds like = %+v; want it proposed", r)
			}
		})
	}
}

// TestAPunctuatedClaimIsCheckedClauseByClause fails if, through the voice's
// words (onSaid), "I approved the release checklist. I requested changes
// on the rollback plan." passes when changes were requested on the release
// checklist and the rollback plan was approved (Sol's seventh review,
// medium: the claim check erased the marks its clauses are split at), or
// if "I approved the release checklist and the rollback plan." passes when
// only a comment was posted on the release checklist (a comment fitted any
// verdict, and kinds were filtered only after). The controls: the claims
// that pair each ask with its own write pass.
func TestAPunctuatedClaimIsCheckedClauseByClause(t *testing.T) {
	s := newPropStandIn()
	c, conv, f := propCall(t, s, propWait)
	run(t, f, "c1", "inbox", `{}`)
	run(t, f, "c2", "read_ask", `{"ask":"a3"}`)
	run(t, f, "c3", "read_ask", `{"ask":"a4"}`)
	sent := func(r tools.Result) turnAct {
		t.Helper()
		propYes(t, f, r)
		waitFor(t, "the write to be sent", func() bool { return f.ActState(actOf(r)) == StateSent })
		a, ok := f.turnActOf(actOf(r))
		if !ok {
			t.Fatalf("the write %+v is not on record", r)
		}
		return a
	}
	changes := sent(run(t, f, "c4", "review", `{"ask":"a3","decision":"request_changes","reason":"Split the notes in two."}`))
	approve := sent(run(t, f, "c5", "review", `{"ask":"a4","decision":"approve"}`))
	comment := sent(run(t, f, "c6", "comment", `{"issue":"APP-3","body":"Hold the notes."}`))
	speech := uint64(0)
	// flagged has the voice say text, with acts the writes of Sami's turn,
	// and reports whether the claim check flagged it.
	flagged := func(text string, acts ...turnAct) bool {
		t.Helper()
		speech++
		c.mu.Lock()
		c.turnActs = slices.Clone(acts)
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
	if !flagged("I approved the release checklist. I requested changes on the rollback plan.", changes, approve) {
		t.Error("a claim in two sentences that swapped the two verdicts passed")
	}
	if flagged("I requested changes on the release checklist. I approved the rollback plan.", changes, approve) {
		t.Error("control: the claim in two sentences with each ask's own verdict was flagged")
	}
	if !flagged("I approved the release checklist and the rollback plan.", comment, approve) {
		t.Error("a claim of approval on two asks passed when only a comment was posted on one of them")
	}
	if flagged("I commented on the release checklist and approved the rollback plan.", comment, approve) {
		t.Error("control: the claim of the comment and the approval, each on its own ask, was flagged")
	}
}

// TestAContinuationTheEngineNamesIsTheVoicesEcho fails if the words of a
// reply that continues another, which the engine names (Continues), are not
// in the echo record once confirmed played, when both replies' words came
// before any of their audio began, so that no speech played as the
// continuation's words came (Sol's seventh review, medium: the call guessed
// the join from the time the words came). The control: the same words,
// delivered unknown, are not compared.
func TestAContinuationTheEngineNamesIsTheVoicesEcho(t *testing.T) {
	const continued = "The rollback plan waits for your review."
	for _, outcome := range []voice.Outcome{voice.OutcomeConfirmed, voice.OutcomeUnknown} {
		t.Run(fmt.Sprint("delivered ", outcome), func(t *testing.T) {
			t.Parallel()
			c, conv, _ := rcptCall(t, 5*time.Second)
			rcptSaid(conv, 1, "1.0", "Here is what I found.")
			conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: 2, Fragment: "2.0", Text: continued, Continues: 1}
			playStart(t, c, conv, 1)
			conv.events <- voice.TalkEvent{Kind: voice.SpeechEnded, Speech: 1}
			rcptDelivered(conv, 1, outcome, "1.0")
			rcptDelivered(conv, 2, outcome, "2.0")
			want := outcome == voice.OutcomeConfirmed
			if got := rcptEchoed(t, c, conv, continued); got != want {
				t.Errorf("%q heard after the continuation of speech 1 that said it was delivered %v: echo %t, want %t", continued, outcome, got, want)
			}
		})
	}
}

// The waits of the unanswered-turn watch: a plain yes or no with nothing
// waiting, and any other turn.
const (
	r8Nothing = 3 * time.Second
	r8Other   = 6 * time.Second
)

// The program's lines for a turn of Sami's that nothing answered.
const (
	r8NoYes    = "Nothing is waiting for a yes."
	r8NoAnswer = "Nothing is waiting for an answer."
	r8Again    = "Say that again?"
)

// r8Watch is a call on a fake voice whose outcome lines play on a page that
// plays in real time, with the functions of the stand-in s in confirm mode;
// a plain yes counts with no timing, as these tests have no microphone
// audio (yesUntimed).
func r8Watch(t *testing.T, s *propStandIn) (*Call, *fakeConv, *Functions, *outPage) {
	t.Helper()
	f := r7Functions(t, s, PostConfirm, propWait, outMade(t), "")
	f.audioWait, f.yesUntimed = 0, true
	c, conv, pg := outCall(t, f)
	return c, conv, f, pg
}

// r8Proposal has Sami ask, in a call whose outcome lines play (every line
// made), for an answer on the hosted query service ask, and the voice say
// its proposal in one fragment, delivered confirmed; it returns once the
// call took the proposal as heard to its end, with the call, its
// conversation, the functions and the act.
func r8Proposal(t *testing.T) (c *Call, conv *fakeConv, f *Functions, id string) {
	t.Helper()
	f = outFunctions(t, outMade(t))
	c, conv, _ = outCall(t, f)
	r6Inbox(t, conv)
	propUtter(t, c, conv, "Answer the hosted query service ask with option two.")
	conv.call("c2", "answer_ask", `{"ask":"a1","option":"2"}`)
	r := conv.answer(t, "c2")
	sentence := propSentence(r)
	if sentence == "" {
		t.Fatalf("answer_ask = %+v, want a proposal", r)
	}
	conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: 1, Fragment: "y1", Text: sentence}
	conv.events <- voice.TalkEvent{Kind: voice.Delivered, Speech: 1, Fragments: []string{"y1"}, Outcome: voice.OutcomeConfirmed, At: time.Now()}
	waitFor(t, "Sami to hear the proposal", func() bool { p, ok := f.proposalOf(c.fc.key); return ok && p.heard })
	return c, conv, f, actOf(r)
}

// r8PlayedAt is when line began to play, once it did.
func r8PlayedAt(t *testing.T, a *Audit, line string) time.Time {
	t.Helper()
	var at time.Time
	outWait(t, fmt.Sprintf("the line %q to play", line), func() bool {
		events := outEvents(a, "outcome_played", line)
		if len(events) == 0 {
			return false
		}
		at, _ = events[0]["at"].(time.Time)
		return true
	})
	return at
}

// r8Unanswered fails the test unless the audit holds an unanswered turn of
// kind, with how long it waited.
func r8Unanswered(t *testing.T, a *Audit, kind string) {
	t.Helper()
	for _, e := range r8Events(a, "turn_unanswered") {
		if _, timed := e["waited_ms"]; e["kind"] == kind && timed {
			return
		}
	}
	t.Errorf("no turn_unanswered of kind %q, with waited_ms, in %v", kind, r8Events(a, "turn_unanswered"))
}

// r8Quiet fails the test if any of lines played, or the audit holds an
// unanswered turn.
func r8Quiet(t *testing.T, a *Audit, lines ...string) {
	t.Helper()
	for _, line := range lines {
		if n := len(outEvents(a, "outcome_played", line)); n != 0 {
			t.Errorf("the line %q played %d times; want none", line, n)
		}
	}
	if events := r8Events(a, "turn_unanswered"); len(events) != 0 {
		t.Errorf("turn_unanswered was audited: %v; want none", events)
	}
}

// r8Within reports whether ok came true within d. It does not fail the
// test, so a control after it still runs when it did not.
func r8Within(d time.Duration, ok func() bool) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return true
		}
	}
	return ok()
}

// TestAYesWithNothingWaitingIsAnswered fails if Sami's plain "Yes.", with
// no proposal waiting and a voice that says nothing and calls nothing, gets
// no line (WRANGL's count of the recorded runs: such a yes waited up to a
// minute in silence): "Nothing is waiting for a yes." must play 3 s after
// it, heard to its end, and turn_unanswered be audited. The control: the
// voice's speech begins within the 3 s, and no line plays.
func TestAYesWithNothingWaitingIsAnswered(t *testing.T) {
	for _, speaks := range []bool{false, true} {
		t.Run(fmt.Sprint("the voice speaks ", speaks), func(t *testing.T) {
			t.Parallel()
			c, conv, f, _ := r8Watch(t, newPropStandIn())
			said := time.Now()
			propUtter(t, c, conv, "Yes.")
			if speaks {
				time.Sleep(time.Second)
				playStart(t, c, conv, 1)
				time.Sleep(r8Nothing + time.Second)
				r8Quiet(t, f.cfg.Audit, r8NoYes, r8NoAnswer, r8Again)
				return
			}
			if waited := r8PlayedAt(t, f.cfg.Audit, r8NoYes).Sub(said); waited < r8Nothing {
				t.Errorf("the line %q began %v after the yes; want %v or more", r8NoYes, waited, r8Nothing)
			}
			if heard := outHeard(t, f.cfg.Audit, r8NoYes); heard["heard"] != true {
				t.Errorf("the line %q was not heard to its end: %v", r8NoYes, heard)
			}
			r8Unanswered(t, f.cfg.Audit, "yes")
		})
	}
}

// TestANoWithNothingWaitingIsAnswered fails if Sami's plain "No, not yet.",
// with no proposal waiting and a silent voice, gets no "Nothing is waiting
// for an answer." 3 s after it. The control: with a proposal he heard
// waiting, the no drops it and "Not sent." plays, as before, and no line
// of an unanswered turn plays.
func TestANoWithNothingWaitingIsAnswered(t *testing.T) {
	t.Run("nothing waiting", func(t *testing.T) {
		t.Parallel()
		c, conv, f, _ := r8Watch(t, newPropStandIn())
		said := time.Now()
		propUtter(t, c, conv, "No, not yet.")
		if waited := r8PlayedAt(t, f.cfg.Audit, r8NoAnswer).Sub(said); waited < r8Nothing {
			t.Errorf("the line %q began %v after the no; want %v or more", r8NoAnswer, waited, r8Nothing)
		}
		if heard := outHeard(t, f.cfg.Audit, r8NoAnswer); heard["heard"] != true {
			t.Errorf("the line %q was not heard to its end: %v", r8NoAnswer, heard)
		}
		r8Unanswered(t, f.cfg.Audit, "no")
	})
	t.Run("control: a proposal heard", func(t *testing.T) {
		t.Parallel()
		c, conv, f, id := r8Proposal(t)
		propUtter(t, c, conv, "No, not yet.")
		waitFor(t, "control: the no to drop the proposal", func() bool { return f.ActState(id) == StateDropped })
		if heard := outHeard(t, f.cfg.Audit, lineNotSent); heard["heard"] != true {
			t.Errorf("control: the line %q was not heard to its end: %v", lineNotSent, heard)
		}
		time.Sleep(r8Other + time.Second)
		r8Quiet(t, f.cfg.Audit, r8NoYes, r8NoAnswer, r8Again)
	})
}

// r8Sentence is the proposal a first review approving the release
// checklist gives, on functions of their own.
func r8Sentence(t *testing.T) string {
	t.Helper()
	f := testFunctionsMode(t, newPropStandIn(), PostConfirm, propWait)
	run(t, f, "c1", "inbox", `{}`)
	run(t, f, "c2", "read_ask", `{"ask":"a3"}`)
	sentence := propSentence(run(t, f, "c3", "review", `{"ask":"a3","decision":"approve"}`))
	if sentence == "" {
		t.Fatal("the review proposed nothing")
	}
	return sentence
}

// TestAProposalTheProgramNeverMadeCommitsNothing fails if the voice's
// speech of a proposal sentence that no function call of this call made
// (a live call: the voice said "Proposal ten. … Do you want it sent?" and
// never called review) is not audited proposal_unregistered and told to
// the voice, or if Sami's "Yes." after it does not get "Nothing is waiting
// for a yes." at once, or sends anything. The control: the same sentence,
// of a proposal the call made, is not flagged, and the yes sends it.
func TestAProposalTheProgramNeverMadeCommitsNothing(t *testing.T) {
	sentence := r8Sentence(t)
	t.Run("never made", func(t *testing.T) {
		t.Parallel()
		s := newPropStandIn()
		c, conv, f, _ := r8Watch(t, s)
		r6Inbox(t, conv)
		propSay(conv, 1, sentence)
		waitFor(t, "the proposal never made to be audited", func() bool {
			for _, e := range r8Events(f.cfg.Audit, "proposal_unregistered") {
				if text, _ := e["text"].(string); strings.Contains(text, "Proposal one.") {
					return true
				}
			}
			return false
		})
		waitFor(t, "the voice to be told", func() bool { return conv.told("never made") > 0 })
		yes := time.Now()
		propUtter(t, c, conv, "Yes.")
		if waited := r8PlayedAt(t, f.cfg.Audit, r8NoYes).Sub(yes); waited >= r8Nothing-500*time.Millisecond {
			t.Errorf("the line %q began %v after the yes; want it at once", r8NoYes, waited)
		}
		r8Unanswered(t, f.cfg.Audit, "yes")
		time.Sleep(propQuiet)
		if got := s.answers(); len(got) != 0 {
			t.Errorf("a yes to a proposal never made sent %+v", got)
		}
	})
	t.Run("control: made", func(t *testing.T) {
		t.Parallel()
		s := newPropStandIn()
		c, conv, f, _ := r8Watch(t, s)
		r6Inbox(t, conv)
		conv.call("c2", "read_ask", `{"ask":"a3"}`)
		conv.answer(t, "c2")
		propUtter(t, c, conv, "Approve the release checklist.")
		conv.call("c3", "review", `{"ask":"a3","decision":"approve"}`)
		if made := propSentence(conv.answer(t, "c3")); made != sentence {
			t.Fatalf("control: the call's proposal is %q; want %q", made, sentence)
		}
		propSay(conv, 1, sentence)
		waitFor(t, "control: Sami to hear the proposal", func() bool { p, ok := f.proposalOf(c.fc.key); return !ok || p.heard })
		propUtter(t, c, conv, "Yes.")
		waitFor(t, "control: the approval to be sent", func() bool { return len(s.answers()) == 1 })
		if events := r8Events(f.cfg.Audit, "proposal_unregistered"); len(events) != 0 {
			t.Errorf("control: the proposal the call made was audited as never made: %v", events)
		}
		if n := len(outEvents(f.cfg.Audit, "outcome_played", r8NoYes)); n != 0 {
			t.Errorf("control: the line %q played after a yes to a proposal waiting", r8NoYes)
		}
	})
}

// TestAnotherTurnNothingAnswersIsAskedAgain fails if a turn of Sami's that
// is neither a plain yes nor a plain no, which no speech of the voice's and
// no line of the program's follows, gets no "Say that again?" 6 s after it.
// The controls: the voice's speech begins within the 6 s, also after a
// call (a call alone is TestATurnOnlyASilentCallFollowsIsAskedAgain); or
// the turn is the echo of the voice's words. Then no line plays.
func TestAnotherTurnNothingAnswersIsAskedAgain(t *testing.T) {
	const asked = "What is on the nightly rollout checklist?"
	const echoed = "The rollback plan waits for your review."
	for _, tc := range []string{"silent", "control: the voice speaks", "control: a call, then the voice speaks", "control: an echo"} {
		t.Run(tc, func(t *testing.T) {
			t.Parallel()
			c, conv, f, _ := r8Watch(t, newPropStandIn())
			said := time.Now()
			switch tc {
			case "control: an echo":
				r6Play(conv, 1, echoed)
				propUtter(t, c, conv, echoed)
				waitFor(t, "control: the voice's own words, heard back, to be judged its echo", func() bool { return len(r8Events(f.cfg.Audit, "echo_suspect")) > 0 })
			case "control: the voice speaks":
				propUtter(t, c, conv, asked)
				time.Sleep(2 * time.Second)
				playStart(t, c, conv, 1)
			case "control: a call, then the voice speaks":
				propUtter(t, c, conv, asked)
				time.Sleep(2 * time.Second)
				conv.call("c1", "inbox", `{}`)
				conv.answer(t, "c1")
				playStart(t, c, conv, 1)
			default:
				propUtter(t, c, conv, asked)
				if waited := r8PlayedAt(t, f.cfg.Audit, r8Again).Sub(said); waited < r8Other {
					t.Errorf("the line %q began %v after the turn; want %v or more", r8Again, waited, r8Other)
				}
				if heard := outHeard(t, f.cfg.Audit, r8Again); heard["heard"] != true {
					t.Errorf("the line %q was not heard to its end: %v", r8Again, heard)
				}
				r8Unanswered(t, f.cfg.Audit, "other")
				return
			}
			time.Sleep(r8Other + time.Second)
			r8Quiet(t, f.cfg.Audit, r8NoYes, r8NoAnswer, r8Again)
		})
	}
}

// TestALineForAnUnansweredTurnIsSkippedOnceAnswered fails if the line of an
// unanswered turn, waiting behind another outcome line, plays after the
// voice's speech began while it waited; or if, with no speech, it does not
// play. The control: the outcome line before it plays to its end.
func TestALineForAnUnansweredTurnIsSkippedOnceAnswered(t *testing.T) {
	for _, speaks := range []bool{true, false} {
		t.Run(fmt.Sprint("the voice speaks while the line waits ", speaks), func(t *testing.T) {
			t.Parallel()
			c, conv, f, pg := r8Watch(t, newPropStandIn())
			pg.hold(true)
			if !c.sayOutcome(&Note{Kind: "failed", Act: "w9"}, lineNotSent) {
				t.Fatalf("the line %q has no audio", lineNotSent)
			}
			outWait(t, "the first line to begin", func() bool { return len(outEvents(f.cfg.Audit, "outcome_played", lineNotSent)) > 0 })
			propUtter(t, c, conv, "Yes.")
			if !r8Within(20*time.Second, func() bool { return len(r8Events(f.cfg.Audit, "turn_unanswered")) > 0 }) {
				t.Error("the yes with nothing waiting, which nothing answered, was not audited turn_unanswered")
			}
			if speaks {
				playStart(t, c, conv, 1)
			}
			pg.hold(false)
			if heard := outHeard(t, f.cfg.Audit, lineNotSent); heard["heard"] != true {
				t.Errorf("control: the line %q was not heard to its end: %v", lineNotSent, heard)
			}
			if !speaks {
				if heard := outHeard(t, f.cfg.Audit, r8NoYes); heard["heard"] != true {
					t.Errorf("the line %q was not heard to its end: %v", r8NoYes, heard)
				}
				return
			}
			outWait(t, "the line to be skipped", func() bool { return len(outEvents(f.cfg.Audit, "outcome_skipped", r8NoYes)) > 0 })
			time.Sleep(300 * time.Millisecond)
			if n := len(outEvents(f.cfg.Audit, "outcome_played", r8NoYes)); n != 0 {
				t.Errorf("the line %q played after the voice's speech began while it waited", r8NoYes)
			}
		})
	}
}

// TestASpokenUndoKeepsTheWriteItSpeaksOf fails if, after Sami's plain
// spoken "Undo that." is refused for a sent approval (Functions.spokenUndo:
// Dispatch cannot take it back), the voice's true reply "The approval was
// already sent and cannot be taken back." is flagged as a false claim
// (WRANGL's live set on 6eba637, 2026-12-31: the program told the voice
// that no write was made since Sami last spoke, and to tell him it was not
// done). A write a spoken undo drops, cancels or cannot take back is one
// Sami's turn speaks of, as it is for the voice's undo call. The controls:
// a claim of another verdict on that approval is still flagged, and so is
// a claim that a proposal a spoken "Undo." dropped was posted.
func TestASpokenUndoKeepsTheWriteItSpeaksOf(t *testing.T) {
	s := newPropStandIn()
	c, conv, f := propCall(t, s, propWait)
	run(t, f, "c1", "inbox", `{}`)
	run(t, f, "c2", "read_ask", `{"ask":"a3"}`)
	r := run(t, f, "c3", "review", `{"ask":"a3","decision":"approve"}`)
	propYes(t, f, r)
	waitFor(t, "the approval to be sent", func() bool { return f.ActState(actOf(r)) == StateSent })
	speech := uint64(100)
	// flagged has Sami say heard, then the voice say text, and reports
	// whether the claim check flagged the voice's words.
	flagged := func(heard, text string) bool {
		t.Helper()
		speech++
		propUtter(t, c, conv, heard)
		conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: speech, Fragment: fmt.Sprint("u", speech), Text: text}
		rcptSync(t, c, conv)
		for _, e := range r8Events(f.cfg.Audit, "false_claim") {
			if e["speech"] == speech {
				return true
			}
		}
		return false
	}
	if flagged("Undo that.", "The approval was already sent and cannot be taken back.") {
		t.Error("the true reply to a refused spoken undo of a sent approval was flagged as a false claim")
	}
	if n := len(r8Events(f.cfg.Audit, "undo_refused")); n != 1 {
		t.Fatalf("undo_refused was audited %d times; want the spoken undo refused once", n)
	}
	if !flagged("Undo that.", "I requested changes.") {
		t.Error("control: a claim of changes requested, after a spoken undo could not take back the approval, passed")
	}
	// The program's notes for the refused undo and the correction go out
	// on their own; a write needs Sami's words after the last of them, as
	// in a call: he asks for the comment once they are out.
	waitFor(t, "the program's notes to the voice", func() bool {
		return conv.told("Sami said undo, but nothing was taken back") >= 2 && conv.told("Correction from the program") >= 1
	})
	r6Inbox(t, conv)
	propUtter(t, c, conv, "Comment on the release notes issue: hold the notes.")
	conv.call("c4", "comment", `{"issue":"APP-3","body":"Hold the notes."}`)
	rc := conv.answer(t, "c4")
	if actOf(rc) == "" {
		t.Fatalf("comment = %+v, want a proposal", rc)
	}
	if !flagged("Undo.", "I've posted the comment.") {
		t.Error("control: a claim that the comment a spoken undo dropped was posted passed")
	}
	if f.ActState(actOf(rc)) != StateDropped {
		t.Errorf("the comment's state is %v; want it dropped by the spoken undo", f.ActState(actOf(rc)))
	}
}

// TestAnApprovalsReadTellsTheVoiceToProposeNext fails if read_ask on an
// approval does not tell the voice, in the result itself, to call review in
// the same reply when Sami asked for a verdict (approvalNext: in recorded
// live calls the voice read the documents and stopped on 27 of 129 such
// turns). The control: the read of a question ask, which takes no review,
// says nothing of one.
func TestAnApprovalsReadTellsTheVoiceToProposeNext(t *testing.T) {
	f := testFunctionsMode(t, newPropStandIn(), PostConfirm, propWait)
	run(t, f, "c1", "inbox", `{}`)
	if r := run(t, f, "c2", "read_ask", `{"ask":"a3"}`); r.Status != tools.StatusOK || !strings.Contains(r.Output, approvalNext) {
		t.Errorf("read_ask on the approval = %+v; want its result to hold %q", r, approvalNext)
	}
	if r := run(t, f, "c3", "read_ask", `{"ask":"a1"}`); r.Status != tools.StatusOK || strings.Contains(r.Output, "call review") {
		t.Errorf("control: read_ask on a question ask = %+v; want it read, with nothing of a review", r)
	}
}
