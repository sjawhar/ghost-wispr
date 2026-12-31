package phone

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The tests of Sol's fifth review (round 6 of sjawhar/ghost-wispr #361,
// INFRA-10431): a yes, a refusal and an undo count only on a whole turn of
// Sami's, begun after the proposal played to its end; the playback that
// confirms a proposal is its own; shutdown never shortens the undo time;
// a spoken undo reaches the write it means at once. Their helpers start
// with r6.

// r6Call is a call on a fake voice that gives Sami's words in pieces
// (pieces) or as whole turns, with the functions of Dispatch h in post mode
// mode, whose queued writes wait wait; and the voice.
func r6Call(t *testing.T, h http.Handler, mode PostMode, wait time.Duration, pieces bool) (*Call, *fakeConv, *Functions, *fakeVoice) {
	t.Helper()
	f := testFunctionsMode(t, h, mode, wait)
	conv := newFakeConv()
	v := &fakeVoice{conv: conv, pieces: pieces}
	c, err := StartCall(context.Background(), &CallConfig{Voice: v, Functions: f, Audit: f.cfg.Audit,
		Send: func(bool, []byte) error { return nil }, SessionID: "test", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c, conv, f, v
}

// r6Piece gives the call words of Sami's with no report that he began to
// speak: a piece of a turn, as GPT-Live gives them, or a turn whose start
// the test reported itself. It returns once the call took them.
func r6Piece(t *testing.T, c *Call, conv *fakeConv, text string) {
	t.Helper()
	heard := func() int {
		n := 0
		for _, e := range c.cfg.Audit.Events() {
			if e.Event == "heard" && e.Fields["text"] == text {
				n++
			}
		}
		return n
	}
	before := heard()
	conv.events <- voice.TalkEvent{Kind: voice.Heard, Text: text}
	waitFor(t, "the call to take "+text, func() bool { return heard() > before })
}

// r6Play has the voice play a speech of one fragment to its end on the
// speaker: it began, its words came, it was confirmed played (at the time
// the engine stamps), and it ended. Its words are then the voice's, for
// the echo check, for the echo window.
func r6Play(conv *fakeConv, speech uint64, text string) {
	frag := fmt.Sprint("r", speech)
	conv.events <- voice.TalkEvent{Kind: voice.SpeechStarted, Speech: speech}
	conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: speech, Fragment: frag, Text: text}
	conv.events <- voice.TalkEvent{Kind: voice.Delivered, Speech: speech, Fragments: []string{frag}, Outcome: voice.OutcomeConfirmed, At: time.Now()}
	conv.events <- voice.TalkEvent{Kind: voice.SpeechEnded, Speech: speech}
}

// r6Inbox has the voice read the Inbox.
func r6Inbox(t *testing.T, conv *fakeConv) {
	t.Helper()
	conv.call("c1", "inbox", `{}`)
	if r := conv.answer(t, "c1"); r.Status != tools.StatusOK {
		t.Fatalf("inbox = %+v", r)
	}
}

// r6Asks adds asks to the stand-in's Inbox, after its own four (a5, a6, …).
func r6Asks(s *propStandIn, asks ...Ask) {
	s.standIn.mu.Lock()
	defer s.standIn.mu.Unlock()
	s.asks = append(s.asks, asks...)
}

// r6YesNo is a question on the freeze of the payment services whose
// options are Yes and No.
func r6YesNo(id, question string) Ask {
	return Ask{ID: id, IssueKey: "OPS-9", Issue: &IssueRef{Key: "OPS-9", Title: "Freeze of the payment services"}, Kind: "question",
		Question: question, WaitingOn: "human", State: "open", EditedAt: new("2026-12-30T07:00:00Z"),
		Options: []Option{{ID: "y", Label: "Yes"}, {ID: "n", Label: "No"}}}
}

// r6Number is the number a proposal begins with, if any ("Proposal
// twenty-one. ").
var r6Number = regexp.MustCompile(`^Proposal [a-z -]+\. `)

// r6Content is the words of a proposal without the number it begins with:
// what Sami hears of what it does.
func r6Content(sentence string) []string { return wordsOf(r6Number.ReplaceAllString(sentence, "")) }

// r6Notes collects f's notes until the test ends.
func r6Notes(t *testing.T, f *Functions) chan Note {
	t.Helper()
	notes := make(chan Note, 32)
	t.Cleanup(f.Listen(func(n *Note) {
		select {
		case notes <- *n:
		default:
		}
	}))
	return notes
}

// TestAnEngineOfPiecesOffersNoWrite fails if a call on an engine that gives
// Sami's words in pieces with no end of his turn (GPT-Live's
// session.input_transcript.delta) is offered a write function, runs a
// write call, or lets the piece "Yes" of "Yes, but don't send it." send a
// write (Sol's Blocker at feaff15). The control: on an engine of whole
// turns (Deepgram's one ConversationText for each turn), the writes are
// offered, and a whole "Yes." after the proposal sends it.
func TestAnEngineOfPiecesOffersNoWrite(t *testing.T) {
	for _, pieces := range []bool{true, false} {
		t.Run(fmt.Sprint("pieces ", pieces), func(t *testing.T) {
			t.Parallel()
			s := newPropStandIn()
			c, conv, _, v := r6Call(t, s, PostConfirm, propWait, pieces)
			var writes []string
			for _, fn := range v.start.Functions {
				if fn.Writes {
					writes = append(writes, fn.Name)
				}
			}
			switch {
			case pieces && len(writes) != 0:
				t.Errorf("the engine of pieces was offered the writes %v", writes)
			case !pieces && !slices.Contains(writes, "answer_ask"):
				t.Errorf("control: the engine of whole turns was offered the writes %v, without answer_ask", writes)
			}
			r6Inbox(t, conv)
			if pieces {
				r6Piece(t, c, conv, "Answer the nightly rollout checklist with option two.")
			} else {
				propUtter(t, c, conv, "Answer the nightly rollout checklist with option two.")
			}
			conv.call("c2", "answer_ask", `{"ask":"a2","option":"2"}`)
			r := conv.answer(t, "c2")
			sentence := propSentence(r)
			switch {
			case pieces && (r.Status == tools.StatusOK || !strings.Contains(r.Output, "only reads")):
				t.Errorf("a write call on the engine of pieces = %+v; want it refused: the voice only reads", r)
			case !pieces && sentence == "":
				t.Fatalf("control: answer_ask = %+v, want a proposal", r)
			}
			if sentence != "" {
				propSay(conv, 1, sentence)
			}
			if !pieces {
				propUtter(t, c, conv, "Yes.")
				waitFor(t, "the answer to the whole yes", func() bool { return len(s.answers()) == 1 })
				return
			}
			r6Piece(t, c, conv, "Yes")
			r6Piece(t, c, conv, ", but don't send it.")
			time.Sleep(propQuiet)
			if got := s.answers(); len(got) != 0 {
				t.Fatalf("the piece \"Yes\" of \"Yes, but don't send it.\" sent %+v", got)
			}
		})
	}
}

// TestARefusalIsNeverIgnored fails if Sami's "No." to a proposal whose own
// text holds "no", played on the speaker just now, leaves it waiting, so
// that his "Yes." to the voice's next question sends it (Sol's fifth
// review: a reply whose words were all played was taken for echo and
// ignored). The control: a "Yes." after the same proposal sends it.
func TestARefusalIsNeverIgnored(t *testing.T) {
	for _, refuse := range []bool{true, false} {
		t.Run(fmt.Sprint("refuse ", refuse), func(t *testing.T) {
			t.Parallel()
			s := newPropStandIn()
			c, conv, f := propCall(t, s, propWait)
			r6Inbox(t, conv)
			propUtter(t, c, conv, "Comment on the billing exporter rollout: no deploys until the audit ends.")
			conv.call("c2", "comment", `{"issue":"BILL-7","body":"No deploys until the audit ends."}`)
			r := conv.answer(t, "c2")
			sentence := propSentence(r)
			if sentence == "" {
				t.Fatalf("comment = %+v, want a proposal", r)
			}
			r6Play(conv, 1, sentence)
			if !refuse {
				propUtter(t, c, conv, "Yes.")
				waitFor(t, "the comment Sami said yes to", func() bool { return len(s.sentComments()) == 1 })
				return
			}
			propUtter(t, c, conv, "No.")
			waitFor(t, "Sami's no to drop the proposal", func() bool { return f.ActState(actOf(r)) == StateDropped })
			r6Play(conv, 2, "Shall I go on to the next ask?")
			propUtter(t, c, conv, "Yes.")
			time.Sleep(propQuiet)
			if got := s.sentComments(); len(got) != 0 {
				t.Fatalf("Sami's no left the proposal waiting, and his yes to the next question sent %q", got)
			}
		})
	}
}

// TestAYesToAProposalThatHoldsYesCommitsIt fails if Sami's "Yes.", said
// after a proposal that holds the word (an ask whose option is Yes) played
// to its end, commits nothing (Sol's fifth review: it was taken for the
// proposal's echo, and it is the most common reply).
func TestAYesToAProposalThatHoldsYesCommitsIt(t *testing.T) {
	s := newPropStandIn()
	r6Asks(s, r6YesNo("ask-freeze-api", "Freeze the payments API tonight?"))
	c, conv, _ := propCall(t, s, propWait)
	r6Inbox(t, conv)
	propUtter(t, c, conv, "Answer the payments freeze with yes.")
	conv.call("c2", "answer_ask", `{"ask":"a5","option":"1"}`)
	sentence := propSentence(conv.answer(t, "c2"))
	if !strings.Contains(sentence, `"Yes"`) {
		t.Fatalf("the proposal %q does not hold the option Yes", sentence)
	}
	r6Play(conv, 1, sentence)
	propUtter(t, c, conv, "Yes.")
	waitFor(t, "the answer Yes", func() bool { return len(s.answers()) == 1 })
	if got := s.answers()[0]; got.Ask != "ask-freeze-api" || len(got.Selected) != 1 || got.Selected[0] != "Yes" {
		t.Errorf("Dispatch was sent %+v; want Yes on the payments API freeze", got)
	}
}

// TestAYesBegunBeforeTheEndCommitsNothing fails if a "Yes." whose turn
// began (UserSpeechStarted) before the proposal's last fragment was
// confirmed played commits it: the echo of its words, or a yes to part of
// it (Sol's fifth review). The control: the proposal again, heard to its
// end, and a turn begun after it send it.
func TestAYesBegunBeforeTheEndCommitsNothing(t *testing.T) {
	s := newPropStandIn()
	c, conv, _ := propCall(t, s, propWait)
	r6Inbox(t, conv)
	propUtter(t, c, conv, "Answer the nightly rollout checklist with option two.")
	conv.call("c2", "answer_ask", `{"ask":"a2","option":"2"}`)
	sentence := propSentence(conv.answer(t, "c2"))
	conv.events <- voice.TalkEvent{Kind: voice.SpeechStarted, Speech: 1}
	conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: 1, Fragment: "t1", Text: sentence}
	conv.events <- voice.TalkEvent{Kind: voice.UserSpeechStarted}
	conv.events <- voice.TalkEvent{Kind: voice.Delivered, Speech: 1, Fragments: []string{"t1"}, Outcome: voice.OutcomeConfirmed}
	conv.events <- voice.TalkEvent{Kind: voice.SpeechEnded, Speech: 1}
	r6Piece(t, c, conv, "Yes.")
	time.Sleep(propQuiet)
	if got := s.answers(); len(got) != 0 {
		t.Fatalf("a yes whose turn began while the proposal played sent %+v", got)
	}
	propUtter(t, c, conv, "Answer the nightly rollout checklist with option two.")
	conv.call("c3", "answer_ask", `{"ask":"a2","option":"2"}`)
	r6Play(conv, 2, propSentence(conv.answer(t, "c3")))
	propUtter(t, c, conv, "Yes.")
	waitFor(t, "the answer to a yes begun after the end", func() bool { return len(s.answers()) == 1 })
}

// TestAProposalIsDroppedWhenTheVoiceSpeaksAgain fails if a yes commits a
// proposal after the voice said more after it: a question in a later
// speech, or words after the proposal in its own speech (Sol's fifth
// review: the yes could answer them). The control: the proposal alone, and
// a yes after it, send it.
func TestAProposalIsDroppedWhenTheVoiceSpeaksAgain(t *testing.T) {
	for _, tc := range []struct {
		name  string
		say   func(conv *fakeConv, sentence string)
		sends bool
	}{
		{"a later speech", func(conv *fakeConv, sentence string) {
			propSay(conv, 1, sentence)
			propSay(conv, 2, "Do you want the rollback plan read too?")
		}, false},
		{"words after it in its speech", func(conv *fakeConv, sentence string) {
			conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: 1, Fragment: "a1", Text: sentence}
			conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: 1, Fragment: "a2", Text: " Shall I also read the rollback plan?"}
			conv.events <- voice.TalkEvent{Kind: voice.Delivered, Speech: 1, Fragments: []string{"a1", "a2"}, Outcome: voice.OutcomeConfirmed}
		}, false},
		{"control: nothing after it", func(conv *fakeConv, sentence string) { propSay(conv, 1, sentence) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newPropStandIn()
			c, conv, _ := propCall(t, s, propWait)
			r6Inbox(t, conv)
			propUtter(t, c, conv, "Answer the nightly rollout checklist with option two.")
			conv.call("c2", "answer_ask", `{"ask":"a2","option":"2"}`)
			tc.say(conv, propSentence(conv.answer(t, "c2")))
			propUtter(t, c, conv, "Yes.")
			if tc.sends {
				waitFor(t, "the answer", func() bool { return len(s.answers()) == 1 })
				return
			}
			time.Sleep(propQuiet)
			if got := s.answers(); len(got) != 0 {
				t.Fatalf("a yes after the voice spoke again after the proposal sent %+v", got)
			}
		})
	}
}

// TestTwoAsksOnOneIssueNeverSoundTheSame fails if the answers Yes to two
// asks on one issue with the same options sound the same (Sol's fifth
// review: the sentence named the issue's title only), or if an answer on
// an ask whose question is the same as another's on its issue is proposed
// instead of refused: no words of a proposal could tell Sami which of the
// two it is on (Sol's sixth review: the first of the two was proposed).
// The controls: the same answer on the same ask again is proposed, and so
// is the ask whose question differs.
func TestTwoAsksOnOneIssueNeverSoundTheSame(t *testing.T) {
	s := newPropStandIn()
	r6Asks(s, r6YesNo("ask-freeze-api", "Freeze the payments API tonight?"), r6YesNo("ask-freeze-ledger", "Freeze the ledger tonight?"))
	f := testFunctionsMode(t, s, PostConfirm, propWait)
	run(t, f, "c1", "inbox", `{}`)
	api := propSentence(run(t, f, "c2", "answer_ask", `{"ask":"a5","option":"1"}`))
	ledger := propSentence(run(t, f, "c3", "answer_ask", `{"ask":"a6","option":"1"}`))
	if api == "" || slices.Equal(r6Content(api), r6Content(ledger)) {
		t.Errorf("the answers Yes to two asks on one issue sound the same: %q and %q", api, ledger)
	}
	if same := run(t, f, "c5", "answer_ask", `{"ask":"a5","option":"1"}`); same.Status != tools.StatusOK || propSentence(same) == "" {
		t.Errorf("control: the same answer on the same ask again = %+v, want it proposed", same)
	}
	twice := newPropStandIn()
	r6Asks(twice, r6YesNo("ask-freeze-api", "Freeze the payments API tonight?"), r6YesNo("ask-freeze-ledger", "Freeze the ledger tonight?"),
		r6YesNo("ask-freeze-again", "Freeze the payments API tonight?"))
	g := testFunctionsMode(t, twice, PostConfirm, propWait)
	run(t, g, "c1", "inbox", `{}`)
	for _, ref := range []string{"a5", "a7"} {
		if r := run(t, g, "c2"+ref, "answer_ask", `{"ask":"`+ref+`","option":"1"}`); r.Status == tools.StatusOK || propSentence(r) != "" || !strings.Contains(r.Output, "Dispatch") {
			t.Errorf("an answer on %s, whose question another ask on its issue has too = %+v; want it refused, sending Sami to Dispatch", ref, r)
		}
	}
	if r := run(t, g, "c3", "answer_ask", `{"ask":"a6","option":"1"}`); propSentence(r) == "" {
		t.Errorf("control: the answer on the ask whose question differs = %+v, want it proposed", r)
	}
}

// TestOnlyTheExactPayloadIsHeard fails if "+5" and "-5" in a title sound
// the same, or if a speech that says a comment's text with "-5" where it
// holds "+5" counts as the proposal heard, so that a yes sends it (Sol's
// fifth review: the match dropped the signs). The control: the proposal
// said as written, and a yes after it, send the text exactly.
func TestOnlyTheExactPayloadIsHeard(t *testing.T) {
	if plus, minus := wordsOf(spokenTitle("Use +5 as the offset")), wordsOf(spokenTitle("Use -5 as the offset")); slices.Equal(plus, minus) {
		t.Errorf("the titles with +5 and -5 are both said as %q", plus)
	}
	s := newPropStandIn()
	c, conv, _ := propCall(t, s, propWait)
	r6Inbox(t, conv)
	propUtter(t, c, conv, "Comment on the billing exporter rollout: use plus five as the offset.")
	conv.call("c2", "comment", `{"issue":"BILL-7","body":"Use +5 as the offset."}`)
	sentence := propSentence(conv.answer(t, "c2"))
	if !strings.Contains(sentence, "Use +5 as the offset.") {
		t.Fatalf("the proposal %q does not hold the comment as written", sentence)
	}
	propSay(conv, 1, strings.Replace(sentence, "+5", "-5", 1))
	propUtter(t, c, conv, "Yes.")
	time.Sleep(propQuiet)
	if got := s.sentComments(); len(got) != 0 {
		t.Fatalf("a speech that said -5 for +5 counted as the proposal, and a yes sent %q", got)
	}
	propSay(conv, 2, sentence)
	propUtter(t, c, conv, "Yes.")
	waitFor(t, "the comment", func() bool { return len(s.sentComments()) == 1 })
	if got := s.sentComments()[0]; got != "Use +5 as the offset.\n\n(Sami, confirmed by voice)" {
		t.Errorf("control: Dispatch was sent %q", got)
	}
}

// TestAReplacedProposalsPlaybackConfirmsNothing fails if the speech of a
// proposal that a newer one with the same effect replaced, played late,
// counts as the newer one heard, so that a yes sends it (Sol's fifth
// review: playback was matched by words alone). The proposal's spoken
// number binds its playback. The control: the newer proposal's own speech,
// and a yes after it, send it.
func TestAReplacedProposalsPlaybackConfirmsNothing(t *testing.T) {
	s := newPropStandIn()
	c, conv, _ := propCall(t, s, propWait)
	r6Inbox(t, conv)
	propUtter(t, c, conv, "Answer the nightly rollout checklist with option two.")
	conv.call("c2", "answer_ask", `{"ask":"a2","option":"2"}`)
	first := propSentence(conv.answer(t, "c2"))
	conv.call("c3", "answer_ask", `{"ask":"a2","option":"2"}`)
	second := propSentence(conv.answer(t, "c3"))
	if !slices.Equal(r6Content(first), r6Content(second)) {
		t.Fatalf("the two proposals differ in more than their number: %q and %q", first, second)
	}
	propSay(conv, 1, first)
	propUtter(t, c, conv, "Yes.")
	time.Sleep(propQuiet)
	if got := s.answers(); len(got) != 0 {
		t.Fatalf("the late speech of the replaced proposal counted for the newer one, and a yes sent %+v", got)
	}
	propSay(conv, 2, second)
	propUtter(t, c, conv, "Yes.")
	waitFor(t, "the newer proposal's answer", func() bool { return len(s.answers()) == 1 })
}

// TestDocumentNamesThatSoundTheSameAreRefused fails if a review is
// proposed on an approval whose two documents are said the same once their
// extensions and separators go ("release-notes.md", "release_notes.txt"):
// Sami could not tell which version he approves (Sol's finding 4, partly
// closed). The control: the release checklist's two documents are told
// apart, and its review is proposed.
func TestDocumentNamesThatSoundTheSameAreRefused(t *testing.T) {
	s := newPropStandIn()
	r6Asks(s, Ask{ID: "ask-notes", IssueKey: "APP-7", Issue: &IssueRef{Key: "APP-7", Title: "Release notes for the web app"}, Kind: "approval",
		Question: "Approve both notes files?", WaitingOn: "human", State: "open", EditedAt: new("2026-12-30T06:00:00Z"),
		Approval: &Approval{ArtifactID: "doc-n1", Name: "release-notes.md", Version: 1, RequestedVersion: 1, Documents: []ApprovalDoc{
			{ArtifactID: "doc-n1", Name: "release-notes.md", Version: 1, RequestedVersion: 1},
			{ArtifactID: "doc-n2", Name: "release_notes.txt", Version: 1, RequestedVersion: 1},
		}}})
	f := testFunctionsMode(t, s, PostConfirm, propWait)
	run(t, f, "c1", "inbox", `{}`)
	if r := run(t, f, "c2", "read_ask", `{"ask":"a5"}`); r.Status != tools.StatusOK {
		t.Fatalf("read_ask = %+v", r)
	}
	if r := run(t, f, "c3", "review", `{"ask":"a5","decision":"approve"}`); r.Status == tools.StatusOK || propSentence(r) != "" || !strings.Contains(r.Output, "Dispatch") {
		t.Errorf("a review of two documents said the same = %+v; want it refused, sending Sami to Dispatch", r)
	}
	run(t, f, "c4", "read_ask", `{"ask":"a3"}`)
	if r := run(t, f, "c5", "review", `{"ask":"a3","decision":"approve"}`); r.Status != tools.StatusOK || !strings.Contains(propSentence(r), "release notes version two") {
		t.Errorf("control: the release checklist's review = %+v, want it proposed", r)
	}
}

// TestFlushCancelsOnlyWhatIsNotDueYet fails if Flush, at shutdown, sends a
// write whose undo time has not ended (Sol's fifth review: it fired every
// timer at once), or leaves it anything but cancelled. The control: a
// write already due (Sami's yes, wait 0) is sent by the flush.
func TestFlushCancelsOnlyWhatIsNotDueYet(t *testing.T) {
	q, _, _ := testQueue(t)
	var early, due atomic.Int32
	add(t, q, "answer_ask", "ask-1", "An ask", "option 1", "call-1", func(context.Context) error {
		early.Add(1)
		return nil
	})
	if _, err := q.Add("w2", "review", "ask-2", "Another", "approve", "call-2", 0, func(context.Context) error {
		due.Add(1)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	q.Flush()
	if n := early.Load(); n != 0 {
		t.Errorf("the flush sent a write %d times before its undo time of %v ended", n, q.Wait())
	}
	if n := due.Load(); n != 1 {
		t.Errorf("control: the flush sent the write that was due %d times, want once", n)
	}
	if items := q.Items(); len(items) != 2 || items[0].State != StateCancelled || items[1].State != StateSent {
		t.Errorf("after the flush the queue holds %+v; want the first cancelled and the second sent", items)
	}
}

// TestASpokenUndoStopsTheWriteBeforeAnyCall fails if, in at-once mode,
// Sami's whole turn "Undo." inside the undo time lets the write leave when
// the model's undo call comes only after the timer (Sol's fifth review:
// the cancel waited on that call), or if no undone note tells of it. The
// control: with nothing said, the write leaves when its undo time of eight
// seconds has passed, and not before.
func TestASpokenUndoStopsTheWriteBeforeAnyCall(t *testing.T) {
	for _, undo := range []bool{true, false} {
		t.Run(fmt.Sprint("undo ", undo), func(t *testing.T) {
			t.Parallel()
			s := newPropStandIn()
			c, conv, f := propCallMode(t, s, PostAtOnce, QueueWait)
			notes := r6Notes(t, f)
			r6Inbox(t, conv)
			propUtter(t, c, conv, "Answer the nightly rollout checklist with option two.")
			conv.call("c2", "answer_ask", `{"ask":"a2","option":"2"}`)
			r := conv.answer(t, "c2")
			before := time.Now()
			propSay(conv, 1, propSentence(r))
			waitFor(t, "the write to wait in its undo time", func() bool { return f.ActState(actOf(r)) == StateQueued })
			if !undo {
				deadline := time.Now().Add(QueueWait + 5*time.Second)
				for len(s.answers()) == 0 && time.Now().Before(deadline) {
					time.Sleep(20 * time.Millisecond)
				}
				if waited := time.Since(before); len(s.answers()) != 1 || waited < QueueWait {
					t.Fatalf("control: Dispatch was sent %+v %v after Sami heard the proposal; want one answer, after %v", s.answers(), waited, QueueWait)
				}
				return
			}
			propUtter(t, c, conv, "Undo.")
			time.Sleep(QueueWait + time.Second)
			conv.call("u1", "undo", `{}`)
			conv.answer(t, "u1")
			time.Sleep(300 * time.Millisecond)
			if got := s.answers(); len(got) != 0 {
				t.Fatalf("a write Sami said undo to inside its undo time left: %+v", got)
			}
			undone := false
			for len(notes) > 0 {
				if n := <-notes; n.Kind == "undone" && n.Act == actOf(r) {
					undone = true
				}
			}
			if !undone {
				t.Error("no undone note tells that the write was cancelled")
			}
		})
	}
}

// TestAnUndoCancelsOnlyWhatItIsSureOf fails if an undo whose arguments
// cannot be read takes anything back (Sol's fifth review: the decode error
// was ignored, so the newest write was dropped), or if an undo that names
// a queued write other than the newest cancels it on the model's word
// alone. The controls: read arguments drop the pending proposal, and the
// newest queued write, named, is cancelled.
func TestAnUndoCancelsOnlyWhatItIsSureOf(t *testing.T) {
	t.Run("arguments that cannot be read", func(t *testing.T) {
		t.Parallel()
		f := testFunctions(t, newStandIn())
		run(t, f, "c1", "inbox", `{}`)
		r := run(t, f, "c2", "answer_ask", `{"ask":"a1","option":"2"}`)
		if u := run(t, f, "u1", "undo", `{"act":`); u.Status == tools.StatusOK {
			t.Errorf("an undo whose arguments cannot be read = %+v; want it refused", u)
		}
		if st := f.ActState(actOf(r)); st != StateProposed {
			t.Fatalf("the proposal is %s after an undo whose arguments cannot be read, want still proposed", st)
		}
		if u := run(t, f, "u2", "undo", `{}`); u.Status != tools.StatusOK || f.ActState(actOf(r)) != StateDropped {
			t.Errorf("control: undo = %+v, and the proposal is %s; want it dropped", u, f.ActState(actOf(r)))
		}
	})
	t.Run("a queued write that is not the newest", func(t *testing.T) {
		t.Parallel()
		s := newPropStandIn()
		c, conv, f := propCallMode(t, s, PostAtOnce, QueueWait)
		r6Inbox(t, conv)
		propUtter(t, c, conv, "Answer the billing exporter rollout with option two.")
		conv.call("c2", "answer_ask", `{"ask":"a1","option":"2"}`)
		r1 := conv.answer(t, "c2")
		propSay(conv, 1, propSentence(r1))
		propUtter(t, c, conv, "Answer the nightly rollout checklist with option one.")
		conv.call("c3", "answer_ask", `{"ask":"a2","option":"1"}`)
		r2 := conv.answer(t, "c3")
		propSay(conv, 2, propSentence(r2))
		w1, w2 := actOf(r1), actOf(r2)
		waitFor(t, "both writes to wait in their undo time", func() bool { return f.ActState(w1) == StateQueued && f.ActState(w2) == StateQueued })
		propUtter(t, c, conv, "Take back the billing one.")
		conv.call("u1", "undo", `{"act":"`+w1+`"}`)
		if u := conv.answer(t, "u1"); u.Status == tools.StatusOK {
			t.Errorf("an undo naming %s, which is not the newest queued write = %+v; want it refused", w1, u)
		}
		if st := f.ActState(w1); st != StateQueued {
			t.Errorf("%s is %s: a model's id cancelled a write that is not the newest; want it still queued", w1, st)
		}
		propUtter(t, c, conv, "Take back the nightly one.")
		conv.call("u2", "undo", `{"act":"`+w2+`"}`)
		if u := conv.answer(t, "u2"); u.Status != tools.StatusOK || f.ActState(w2) != StateCancelled {
			t.Errorf("control: an undo naming the newest queued write %s = %+v, and it is %s; want it cancelled", w2, u, f.ActState(w2))
		}
	})
}

// TestAClaimMustMatchTheVerdict fails if "I approved the release
// checklist." passes after a request for changes on it was sent, or if a
// claim of approval on two asks passes when only one was approved (Sol's
// fifth review: approval and request changes were one kind of write). The
// controls: the claims that match what was sent pass.
func TestAClaimMustMatchTheVerdict(t *testing.T) {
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
	if why, _ := c.falseClaim("I approved the release checklist.", acts); why == "" {
		t.Error("\"I approved the release checklist.\" passed after a request for changes on it was sent")
	}
	if why, _ := c.falseClaim("I approved the release checklist and the rollback plan.", acts); why == "" {
		t.Error("a claim of approval on two asks passed when only the rollback plan was approved")
	}
	for _, claim := range []string{"I requested changes on the release checklist.", "I approved the rollback plan."} {
		if why, _ := c.falseClaim(claim, acts); why != "" {
			t.Errorf("control: %q = %q, want no correction", claim, why)
		}
	}
}

// TestOneTakeBackOfASentActAtATime fails if a second withdrawal of a sent
// message is admitted while the first waits in its undo time, so that two
// are sent (Sol's fifth review: the original was marked only once a
// take-back was sent). The control: after the first withdrawal definitely
// failed, a new one is proposed.
func TestOneTakeBackOfASentActAtATime(t *testing.T) {
	const wait = 3 * time.Second
	// sent has Sami send a message in at-once mode, and returns the call,
	// its conversation and functions, and the message's act once sent.
	sent := func(t *testing.T, s *propStandIn) (*Call, *fakeConv, *Functions, string) {
		t.Helper()
		c, conv, f := propCallMode(t, s, PostAtOnce, wait)
		r6Inbox(t, conv)
		propUtter(t, c, conv, "Tell the agent on the billing exporter rollout to pause the backfill.")
		conv.call("c2", "tell_agent", `{"target":"`+propSession+`","text":"Pause the backfill."}`)
		r := conv.answer(t, "c2")
		propSay(conv, 1, propSentence(r))
		waitFor(t, "the message to be sent", func() bool { return f.ActState(actOf(r)) == StateSent })
		waitFor(t, "the voice to be told it was sent", func() bool { return conv.told("was sent to Dispatch") > 0 })
		return c, conv, f, actOf(r)
	}
	withdrawals := func(s *propStandIn) int {
		n := 0
		for _, m := range s.sentMessages() {
			if strings.HasPrefix(m, withdrawText) {
				n++
			}
		}
		return n
	}
	t.Run("overlapping take-backs", func(t *testing.T) {
		t.Parallel()
		s := newPropStandIn()
		c, conv, f, msg := sent(t, s)
		propUtter(t, c, conv, "Take back that message.")
		conv.call("u1", "undo", `{"act":"`+msg+`"}`)
		first := conv.answer(t, "u1")
		if propSentence(first) == "" {
			t.Fatalf("undo = %+v, want the withdrawal proposed", first)
		}
		propSay(conv, 2, propSentence(first))
		waitFor(t, "the withdrawal to wait in its undo time", func() bool { return f.ActState(actOf(first)) == StateQueued })
		propUtter(t, c, conv, "Take back the message to the billing agent.")
		conv.call("u2", "undo", `{"act":"`+msg+`"}`)
		second := conv.answer(t, "u2")
		if second.Status == tools.StatusOK || propSentence(second) != "" {
			t.Errorf("a second take-back while the first waits = %+v; want it refused", second)
		}
		if again := propSentence(second); again != "" {
			propSay(conv, 3, again)
		}
		time.Sleep(wait + time.Second)
		if n := withdrawals(s); n != 1 {
			t.Errorf("%d withdrawals of one message were sent, want 1", n)
		}
	})
	t.Run("a retry after a definite failure", func(t *testing.T) {
		t.Parallel()
		s := newPropStandIn()
		c, conv, f, msg := sent(t, s)
		s.standIn.mu.Lock()
		s.delivery = "failed"
		s.standIn.mu.Unlock()
		propUtter(t, c, conv, "Take back that message.")
		conv.call("u1", "undo", `{"act":"`+msg+`"}`)
		first := conv.answer(t, "u1")
		propSay(conv, 2, propSentence(first))
		waitFor(t, "the withdrawal to fail", func() bool { return f.ActState(actOf(first)) == StateFailed })
		waitFor(t, "the voice to be told it failed", func() bool { return conv.told("did NOT go through") > 0 })
		s.standIn.mu.Lock()
		s.delivery = ""
		s.standIn.mu.Unlock()
		propUtter(t, c, conv, "Try to take it back again.")
		conv.call("u2", "undo", `{"act":"`+msg+`"}`)
		if retry := conv.answer(t, "u2"); retry.Status != tools.StatusOK || propSentence(retry) == "" {
			t.Errorf("control: a take-back after the first definitely failed = %+v, want it proposed", retry)
		}
	})
}

// TestEchoCountsOnlyWholeWordsThatPlayed fails if words of a speech count
// as the voice's echo when no audio of it played (Sol's finding 15, partly
// closed: four characters counted with zero frames), or when its audio
// only began a word (the count reached to that word's end). The controls:
// once the audio holds the words, they are the voice's echo.
func TestEchoCountsOnlyWholeWordsThatPlayed(t *testing.T) {
	for _, tc := range []struct {
		name, said, heard string
		played            time.Duration
		echo              bool
	}{
		{"no audio played", "Go on, then.", "Go on.", 0, false},
		{"control: a second of audio", "Go on, then.", "Go on, then.", time.Second, true},
		{"a word the audio only began", "Release it today.", "Release it.", 500 * time.Millisecond, false},
		{"control: all of it played", "Release it today.", "Release it today.", 1500 * time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, conv, _ := rcptCall(t, 5*time.Second)
			playStart(t, c, conv, 1)
			rcptSaid(conv, 1, "1.0", tc.said)
			playAudio(t, c, tc.played, true)
			if got := rcptEchoed(t, c, conv, tc.heard); got != tc.echo {
				t.Errorf("%q after %v of the audio of %q: echo %t, want %t", tc.heard, tc.played, tc.said, got, tc.echo)
			}
		})
	}
}

// TestAProposalSaysWhatItsTextIs fails if a proposal or its summary calls
// text the model wrote Sami's ("your words", "your reason") instead of
// saying what it is (Sol's fifth review, free text partly closed).
func TestAProposalSaysWhatItsTextIs(t *testing.T) {
	s := newPropStandIn()
	f := testFunctionsMode(t, s, PostConfirm, propWait)
	run(t, f, "c1", "inbox", `{}`)
	run(t, f, "c2", "read_ask", `{"ask":"a3"}`)
	rs := []tools.Result{
		run(t, f, "c3", "answer_ask", `{"ask":"a1","text":"Wait for the audit report first."}`),
		run(t, f, "c4", "answer_ask", `{"ask":"a1","option":"2","text":"The audit is due on Friday."}`),
		run(t, f, "c5", "review", `{"ask":"a3","decision":"request_changes","reason":"Split the notes in two."}`),
	}
	comment := run(t, f, "c6", "comment", `{"issue":"BILL-7","body":"Hold the rollout."}`)
	propYes(t, f, comment)
	waitFor(t, "the comment to be posted", func() bool { return f.ActState(actOf(comment)) == StateSent })
	rs = append(rs, comment, run(t, f, "u1", "undo", `{}`))
	message := run(t, f, "c7", "tell_agent", `{"target":"`+propSession+`","text":"Pause the backfill."}`)
	propYes(t, f, message)
	waitFor(t, "the message to be sent", func() bool { return f.ActState(actOf(message)) == StateSent })
	rs = append(rs, message, run(t, f, "u2", "undo", `{}`))
	decline := testFunctionsDecline(t, newStandIn())
	run(t, decline, "c1", "inbox", `{}`)
	rs = append(rs, run(t, decline, "c2", "decline_ask", `{"ask":"a1","note":"Not this quarter."}`))
	bad := []string{"your words", "your reason", "your note", "your comment", "your message"}
	for _, r := range rs {
		sentence := propSentence(r)
		if sentence == "" {
			t.Errorf("no proposal: %s", r.Output)
			continue
		}
		for _, b := range bad {
			if strings.Contains(strings.ToLower(sentence), b) {
				t.Errorf("the proposal %q says %q", sentence, b)
			}
		}
	}
	for _, g := range []*Functions{f, decline} {
		g.mu.Lock()
		for _, w := range g.acts {
			for _, b := range bad {
				if strings.Contains(strings.ToLower(w.Summary), b) {
					t.Errorf("the summary %q of %s says %q", w.Summary, w.ID, b)
				}
			}
		}
		g.mu.Unlock()
	}
}

// TestAReceiptMustHoldTheTextSent fails if an answer whose receipt holds
// other text than was sent, or a comment whose receipt holds another body,
// settles sent (Sol's fifth review: only the labels were compared). The
// controls: receipts that hold the text sent settle sent.
func TestAReceiptMustHoldTheTextSent(t *testing.T) {
	const answer = `{"ask":"a1","option":"1","text":"Keep it one more quarter."}`
	const comment = `{"issue":"ISSUE-1","body":"Hold this one."}`
	for _, tc := range []struct {
		name, function, args, want string
		set                        func(*standIn)
	}{
		{"an answer's text", "answer_ask", answer, StateUnknown, func(s *standIn) { s.receiptText = new("Keep it.") }},
		{"control: the answer's own text", "answer_ask", answer, StateSent, func(*standIn) {}},
		{"a comment's body", "comment", comment, StateUnknown, func(s *standIn) { s.commentBody = "Hold this." }},
		{"control: the comment's own body", "comment", comment, StateSent, func(s *standIn) {
			s.commentBody = "Hold this one.\n\n(Sami, confirmed by voice)"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newStandIn()
			tc.set(s)
			f := testFunctions(t, s)
			run(t, f, "c1", "inbox", `{}`)
			r := run(t, f, "c2", tc.function, tc.args)
			if r.Status != tools.StatusOK {
				t.Fatalf("%s = %+v", tc.function, r)
			}
			propYes(t, f, r)
			if p := waitSettled(t, f); p.State != tc.want {
				t.Errorf("the write settled %s (%v), want %s", p.State, p.Err, tc.want)
			}
		})
	}
}

// TestTheReadingVoicesInstructionsOfferNoWrite fails if the instructions
// of the GPT-Live voice, which only reads, name a write function or a
// proposal, or do not tell the voice what to say when Sami asks for a
// write. The control: the Deepgram voice's instructions name them.
func TestTheReadingVoicesInstructionsOfferNoWrite(t *testing.T) {
	names := []string{"answer_ask", "ask_agent", "tell_agent", "decline_ask", "undo", "proposal"}
	for _, name := range names {
		if strings.Contains(BackendInstructions, name) {
			t.Errorf("the reading voice's instructions name %q", name)
		}
	}
	if !strings.Contains(BackendInstructions, "This voice only reads. Please do it in Dispatch.") {
		t.Error("the reading voice's instructions do not tell it what to say when Sami asks for a write")
	}
	for _, name := range []string{"answer_ask", "undo", "proposal"} {
		if !strings.Contains(AgentInstructions, name) {
			t.Errorf("control: the Deepgram voice's instructions do not name %q", name)
		}
	}
}

// TestAProgramLineIsNeverSamisWords fails if a program line's own words,
// heard back through the microphone within the echo window (a one-word
// "Sent.", which echoOf never judges), drop the proposal waiting or count
// as Sami's words for the write gate (VoiceAgentFull, round 6). The
// control: the same words with no such line drop the proposal, and are
// his.
func TestAProgramLineIsNeverSamisWords(t *testing.T) {
	for _, line := range []bool{true, false} {
		t.Run(fmt.Sprint("line ", line), func(t *testing.T) {
			t.Parallel()
			s := newPropStandIn()
			c, conv, f := propCall(t, s, propWait)
			r6Inbox(t, conv)
			propUtter(t, c, conv, "Answer the nightly rollout checklist with option two.")
			conv.call("c2", "answer_ask", `{"ask":"a2","option":"2"}`)
			r := conv.answer(t, "c2")
			propSay(conv, 1, propSentence(r))
			waitFor(t, "the proposal to be heard", func() bool {
				p, ok := f.proposalOf(c.fc.key)
				return ok && p.heard
			})
			c.context("Program note: test.")
			if line {
				c.mu.Lock()
				c.recentSaid = append(c.recentSaid, saidAt{text: "Sent.", at: time.Now().Add(time.Second)})
				c.mu.Unlock()
			}
			propUtter(t, c, conv, "Sent.")
			if !line {
				waitFor(t, "control: the words to drop the proposal", func() bool { return f.ActState(actOf(r)) == StateDropped })
				if !c.samiSpokeLast() {
					t.Error("control: Sami's words after the program note are not his")
				}
				return
			}
			waitFor(t, "the line's echo to be judged", func() bool {
				for _, e := range c.cfg.Audit.Events() {
					if e.Event == "echo_suspect" && e.Fields["text"] == "Sent." {
						return true
					}
				}
				return false
			})
			if st := f.ActState(actOf(r)); st != StateProposed {
				t.Errorf("the echo of the program line %q left the proposal %s, want proposed", "Sent.", st)
			}
			if c.samiSpokeLast() {
				t.Error("the echo of a program line counts as Sami's words for the write gate")
			}
		})
	}
}

// TestALinePlayedAfterASpeechIsNotItsAudio fails if frames the speaker
// takes after a speech ended (SpeechEnded), such as a program line's,
// count as that speech's audio, so that its words past what played count
// as played and Sami's same words as its echo (VoiceAgentFull, round 6).
// The control: the same frames before the speech ended count.
func TestALinePlayedAfterASpeechIsNotItsAudio(t *testing.T) {
	for _, after := range []bool{true, false} {
		t.Run(fmt.Sprint("after the end ", after), func(t *testing.T) {
			t.Parallel()
			c, conv, _ := rcptCall(t, 5*time.Second)
			playStart(t, c, conv, 1)
			rcptSaid(conv, 1, "1.0", "Release it today.")
			if after {
				playAudio(t, c, 500*time.Millisecond, true)
				conv.events <- voice.TalkEvent{Kind: voice.SpeechEnded, Speech: 1}
				rcptSync(t, c, conv)
				playAudio(t, c, time.Second, true)
			} else {
				playAudio(t, c, 1500*time.Millisecond, true)
				conv.events <- voice.TalkEvent{Kind: voice.SpeechEnded, Speech: 1}
				rcptSync(t, c, conv)
			}
			if got := rcptEchoed(t, c, conv, "Release it today."); got == after {
				t.Errorf("\"Release it today.\" with 1s of the audio after the speech ended %t: echo %t, want %t", after, got, !after)
			}
		})
	}
}

// TestTheVoiceNeverAsksForItsOwnConfirmation fails if the Deepgram voice's
// instructions, or the write functions' descriptions, do not forbid it to
// ask Sami to confirm a write itself, or still tell it to ask before a
// review: the proposal is the only confirmation, and a yes to a question
// of its own sends nothing (VoiceAgentFull, round 6). The control: the
// reading voice, which makes no write, is given no such rule.
func TestTheVoiceNeverAsksForItsOwnConfirmation(t *testing.T) {
	const rule = "Never ask Sami to confirm a write yourself"
	if !strings.Contains(AgentInstructions, rule) {
		t.Errorf("the Deepgram voice's instructions do not hold %q", rule)
	}
	for _, ask := range []string{"ask him plainly whether to approve", "Call review only on his answer"} {
		if strings.Contains(AgentInstructions, ask) {
			t.Errorf("the Deepgram voice's instructions still tell it to %q", ask)
		}
	}
	f := testFunctions(t, newStandIn())
	for _, fn := range f.Functions() {
		if fn.Name == "answer_ask" && !strings.Contains(fn.Description, rule) {
			t.Errorf("answer_ask's description does not hold %q: %s", rule, fn.Description)
		}
	}
	if strings.Contains(BackendInstructions, rule) {
		t.Errorf("control: the reading voice's instructions hold %q, though it makes no write", rule)
	}
}

// r6Drain moves the notes of act id that came so far from notes to got.
func r6Drain(notes chan Note, id string, got *[]Note) {
	for {
		select {
		case n := <-notes:
			if n.Act == id {
				*got = append(*got, n)
			}
		default:
			return
		}
	}
}

// TestATypicalProposalIsShort fails if a typical answer or review is
// longer than maxWords words, or names its ask's question when no other ask
// read to Sami is on its issue: Sami must hear a proposal to its end before
// his yes counts, and the proposals of the live call at 13:23Z took too
// long (VoiceAgentFull, round 6). The bound is the review of the release
// checklist at its real count: 22 words, its two documents with their
// versions. The control: an answer on an issue that holds two asks names
// the question, cut to at most 12 words.
func TestATypicalProposalIsShort(t *testing.T) {
	const maxWords = 22
	s := newPropStandIn()
	r6Asks(s, r6YesNo("ask-freeze-api", "Freeze the payments API tonight, before the quarterly audit window of the finance team opens on Monday morning?"),
		r6YesNo("ask-freeze-ledger", "Freeze the ledger tonight?"))
	f := testFunctionsMode(t, s, PostConfirm, propWait)
	run(t, f, "c1", "inbox", `{}`)
	run(t, f, "c2", "read_ask", `{"ask":"a3"}`)
	run(t, f, "c3", "read_ask", `{"ask":"a4"}`)
	for i, args := range []string{`{"ask":"a2","option":"2"}`, `{"ask":"a3","decision":"approve"}`, `{"ask":"a4","decision":"approve"}`} {
		name := "answer_ask"
		if i > 0 {
			name = "review"
		}
		r := run(t, f, fmt.Sprint("t", i), name, args)
		sentence := propSentence(r)
		if sentence == "" {
			t.Fatalf("%s %s = %+v; want a proposal", name, args, r)
		}
		if n := len(wordsOf(sentence)); n > maxWords {
			t.Errorf("%s %s is %d words, more than %d: %q", name, args, n, maxWords, sentence)
		}
		if strings.Contains(sentence, ", the question ") || strings.Contains(sentence, ", the ask ") {
			t.Errorf("%s %s names its question, though no other ask is on its issue: %q", name, args, sentence)
		}
	}
	sentence := propSentence(run(t, f, "c4", "answer_ask", `{"ask":"a5","option":"1"}`))
	_, rest, ok := strings.Cut(sentence, `, the question "`)
	question, _, closed := strings.Cut(rest, `"`)
	if !ok || !closed {
		t.Fatalf("control: the answer on an issue with two asks = %q; want it to name the question", sentence)
	}
	if n := len(wordsOf(question)); n > maxQuestionWords || !strings.HasSuffix(question, "…") {
		t.Errorf("control: the question named is %d words, %q; want it cut to at most %d, marked with …", n, question, maxQuestionWords)
	}
}

// TestANumberWithThousandsIsSaidWhole fails if a number written with
// thousands separators is said as numbers apart: "4,108" was "four,one
// hundred eight" in the live call at 13:23Z (VoiceAgentFull, round 6). The
// controls: numbers on their own, and a list of small numbers with a comma,
// are said one by one.
func TestANumberWithThousandsIsSaidWhole(t *testing.T) {
	for in, want := range map[string]string{
		"Clean up 4,108 stale rows":   "Clean up four thousand one hundred eight stale rows",
		"Retry 3 times, then 12 more": "Retry three times, then twelve more",
		"Use options 1,2":             "Use options one,two",
	} {
		if got := spokenDigits(in); got != want {
			t.Errorf("spokenDigits(%q) = %q, want %q", in, got, want)
		}
	}
	if got := spokenQuestion("Delete the 4,108 stale rows?"); !strings.Contains(got, "four thousand one hundred eight") {
		t.Errorf("spokenQuestion says 4,108 as %q", got)
	}
}

// TestAHeardProposalDroppedGivesANote fails if a proposal Sami heard to its
// end is dropped with no undone note, so that the program never tells him
// it was not sent (VoiceAgentFull, round 6: the engine may never speak of
// it): while the call is live, or as the call ends, when the note must be
// kept, with an id, for the next call, its reason the call's end (Sol's
// sixth review; TestADropOrUndoSamiHeardIsSaidAfterADisconnect says it).
func TestAHeardProposalDroppedGivesANote(t *testing.T) {
	for _, ended := range []bool{false, true} {
		t.Run(fmt.Sprint("call ended ", ended), func(t *testing.T) {
			t.Parallel()
			s := newPropStandIn()
			c, conv, f := propCall(t, s, propWait)
			notes := r6Notes(t, f)
			r6Inbox(t, conv)
			propUtter(t, c, conv, "Answer the nightly rollout checklist with option two.")
			conv.call("c2", "answer_ask", `{"ask":"a2","option":"2"}`)
			r := conv.answer(t, "c2")
			id := actOf(r)
			propSay(conv, 1, propSentence(r))
			waitFor(t, "Sami to hear the proposal", func() bool { p, ok := f.proposalOf(c.fc.key); return ok && p.heard })
			var got []Note
			if !ended {
				propUtter(t, c, conv, "No, not yet.")
				waitFor(t, "the undone note of the dropped proposal", func() bool {
					r6Drain(notes, id, &got)
					return len(got) > 0
				})
				if got[0].Kind != "undone" || !strings.Contains(got[0].Text, "not sent") {
					t.Errorf("the note is %+v; want undone, saying it was not sent", got[0])
				}
				return
			}
			c.Close()
			waitFor(t, "the proposal to be dropped", func() bool { return f.ActState(id) == StateDropped })
			waitFor(t, "the note of the proposal the call ended", func() bool {
				r6Drain(notes, id, &got)
				return len(got) > 0
			})
			if got[0].Kind != "undone" || got[0].ID == "" || got[0].Reason != "ended" {
				t.Errorf("the note is %+v; want undone, kept with an id for the next call, its reason the call's end (ended)", got[0])
			}
		})
	}
}

// TestASpokenUndoOfAProposalBeingSaidGivesANote fails if Sami's plain
// undo drops a proposal the voice has begun to say with no note, so that
// no "Not sent." plays: in the at-once call at 13:30:15Z the undo dropped
// w2 and no note went out (VoiceAgentFull, round 6). The control: an undo
// before the voice said any of it gives no note, since Sami heard nothing
// of it.
func TestASpokenUndoOfAProposalBeingSaidGivesANote(t *testing.T) {
	for _, said := range []bool{true, false} {
		t.Run(fmt.Sprint("said ", said), func(t *testing.T) {
			t.Parallel()
			s := newPropStandIn()
			c, conv, f := propCallMode(t, s, PostAtOnce, QueueWait)
			notes := r6Notes(t, f)
			r6Inbox(t, conv)
			propUtter(t, c, conv, "Answer the nightly rollout checklist with option two.")
			conv.call("c2", "answer_ask", `{"ask":"a2","option":"2"}`)
			r := conv.answer(t, "c2")
			id := actOf(r)
			if said {
				// Its words came; their delivery has not: Sami is hearing it.
				conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: 1, Fragment: "b1", Text: propSentence(r)}
			}
			propUtter(t, c, conv, "Undo.")
			waitFor(t, "the proposal to be dropped", func() bool { return f.ActState(id) == StateDropped })
			var got []Note
			if !said {
				time.Sleep(propQuiet)
				if r6Drain(notes, id, &got); len(got) != 0 {
					t.Errorf("control: the undo of a proposal the voice never began gave notes %+v; want none", got)
				}
				return
			}
			waitFor(t, "the undone note", func() bool {
				r6Drain(notes, id, &got)
				return len(got) > 0
			})
			if got[0].Kind != "undone" || !strings.Contains(got[0].Text, "not sent") {
				t.Errorf("the note is %+v; want undone, saying it was not sent", got[0])
			}
			if n := len(s.answers()); n != 0 {
				t.Fatalf("Dispatch was sent %d answers after Sami said undo", n)
			}
		})
	}
}

// TestAProposalThatCanNeverBeHeardIsDroppedAtOnce fails if a proposal whose
// speech was cut or not confirmed played, or ended after its number alone,
// stays pending: Sami can never hear it to its end, so his yes got 60 s of
// silence in the at-once call at 13:29Z (VoiceAgentFull, round 6). In both
// modes it is dropped at once, with a note, the voice is told, and a yes
// after it sends nothing. The control: a speech that ended while its last
// fragment still waits for its delivery keeps the proposal, and its
// delivery confirmed makes it heard and sent.
func TestAProposalThatCanNeverBeHeardIsDroppedAtOnce(t *testing.T) {
	type play func(conv *fakeConv, sentence string)
	cases := []struct {
		name string
		say  play
		lost bool
	}{
		{"delivered unknown", func(conv *fakeConv, sentence string) { conv.say(1, sentence, voice.OutcomeUnknown) }, true},
		{"delivered held", func(conv *fakeConv, sentence string) { conv.say(1, sentence, voice.OutcomeHeld) }, true},
		{"ended after its number", func(conv *fakeConv, sentence string) {
			conv.events <- voice.TalkEvent{Kind: voice.SpeechStarted, Speech: 1}
			conv.say(1, strings.TrimSpace(r6Number.FindString(sentence)), voice.OutcomeConfirmed)
			conv.events <- voice.TalkEvent{Kind: voice.SpeechEnded, Speech: 1}
		}, true},
		{"control: ended with its delivery waiting", func(conv *fakeConv, sentence string) {
			conv.events <- voice.TalkEvent{Kind: voice.SpeechStarted, Speech: 1}
			conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: 1, Fragment: "w1", Text: sentence}
			conv.events <- voice.TalkEvent{Kind: voice.SpeechEnded, Speech: 1}
		}, false},
	}
	for _, mode := range []PostMode{PostConfirm, PostAtOnce} {
		for _, tc := range cases {
			t.Run(mode.String()+" "+tc.name, func(t *testing.T) {
				t.Parallel()
				s := newPropStandIn()
				c, conv, f := propCallMode(t, s, mode, propWait)
				notes := r6Notes(t, f)
				r6Inbox(t, conv)
				propUtter(t, c, conv, "Answer the nightly rollout checklist with option two.")
				conv.call("c2", "answer_ask", `{"ask":"a2","option":"2"}`)
				r := conv.answer(t, "c2")
				id, sentence := actOf(r), propSentence(r)
				if r6Number.FindString(sentence) == "" {
					t.Fatalf("the proposal %q does not begin with its number", sentence)
				}
				tc.say(conv, sentence)
				if !tc.lost {
					time.Sleep(propQuiet)
					if st := f.ActState(id); st != StateProposed {
						t.Fatalf("control: the proposal is %s while its delivery waits; want it kept", st)
					}
					conv.events <- voice.TalkEvent{Kind: voice.Delivered, Speech: 1, Fragments: []string{"w1"}, Outcome: voice.OutcomeConfirmed}
					waitFor(t, "Sami to hear the proposal", func() bool { p, ok := f.proposalOf(c.fc.key); return !ok || p.heard })
					if mode == PostConfirm {
						propUtter(t, c, conv, "Yes.")
					}
					waitFor(t, "control: the answer", func() bool { return len(s.answers()) == 1 })
					return
				}
				waitFor(t, "the proposal to be dropped", func() bool { return f.ActState(id) == StateDropped })
				waitFor(t, "the voice to be told", func() bool { return conv.told("was dropped and nothing was sent") > 0 })
				var got []Note
				waitFor(t, "the note", func() bool {
					r6Drain(notes, id, &got)
					return len(got) > 0
				})
				if got[0].Kind != "undone" && got[0].Kind != StateFailed || !strings.Contains(got[0].Text, "not sent") {
					t.Errorf("the note is %+v; want undone or failed, saying it was not sent", got[0])
				}
				propUtter(t, c, conv, "Yes.")
				time.Sleep(propQuiet)
				if n := len(s.answers()); n != 0 {
					t.Fatalf("Dispatch was sent %d answers for a proposal Sami could never hear", n)
				}
			})
		}
	}
}
