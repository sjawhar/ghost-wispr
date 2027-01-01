package phone

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The tests of the proposal design (round 5 of sjawhar/ghost-wispr #361,
// INFRA-10431). A write is a proposal the server builds: the program says
// it in its own voice (round 9), and in confirm mode, the default, only a
// plain yes that Sami began after he heard it to its end commits it. Their helpers start
// with prop.

// propSession is the session that wrote the billing exporter ask.
const propSession = "0000cccc-1111-2222-3333-444455556666"

// The billing exporter ask's edit time as Dispatch serves it, and after an
// edit (standIn.edit).
const (
	propEdited      = "2026-12-30T10:00:00Z"
	propEditedAgain = "2026-12-30T12:00:00Z"
)

// propWait is the queue's wait in these tests. The code before the
// proposal design sent a write two and a half times it after it was queued
// when no receipt armed it (its fallback): propQuiet is longer, so a check
// that nothing was sent sees such a send.
const (
	propWait  = 200 * time.Millisecond
	propQuiet = 1200 * time.Millisecond
)

// propReleaseRead is a speech that tells Sami each document of the release
// checklist with its version: the code before the proposal design queued
// a review only after one.
const propReleaseRead = "The release checklist for the mobile app asks you to approve the checklist at version four and the release notes at version two."

// propStandIn is a stand-in Dispatch whose asks are made up: two questions
// (the billing exporter rollout, by its own session, and the nightly
// rollout checklist, whose two options differ in one word) and two
// approvals for the mobile app (its release checklist and its rollback
// plan). It records each answer, comment and message posted to it, taken
// or refused.
type propStandIn struct {
	*standIn
	mu       sync.Mutex
	posts    []answerPost
	comments []string
	messages []string
}

func newPropStandIn() *propStandIn {
	return &propStandIn{standIn: &standIn{asks: []Ask{
		{ID: "ask-exporter", IssueKey: "BILL-7", Issue: &IssueRef{Key: "BILL-7", Title: "Rollout of the billing exporter"}, Kind: "question",
			Question: "Ship the billing exporter this week, or wait for the audit?", WaitingOn: "human", State: "open",
			EditedAt: new(propEdited), Author: &Author{Kind: "session", ID: propSession},
			Options: []Option{{ID: "o1", Label: "Ship it this week"}, {ID: "o2", Label: "Wait for the audit"}}},
		{ID: "ask-nightly", IssueKey: "OPS-4", Issue: &IssueRef{Key: "OPS-4", Title: "Nightly rollout checklist"}, Kind: "question",
			Question: "Where should tonight's build go first?", WaitingOn: "human", State: "open", EditedAt: new("2026-12-30T11:00:00Z"),
			Options: []Option{{ID: "o3", Label: "Deploy staging"}, {ID: "o4", Label: "Deploy production"}}},
		{ID: "ask-release", IssueKey: "APP-3", Issue: &IssueRef{Key: "APP-3", Title: "Release checklist for the mobile app"}, Kind: "approval",
			Question: "Approve the release checklist and its notes?", WaitingOn: "human", State: "open", EditedAt: new("2026-12-30T09:00:00Z"),
			Approval: &Approval{ArtifactID: "doc-checklist", Name: "checklist.md", Version: 4, RequestedVersion: 4, Documents: []ApprovalDoc{
				{ArtifactID: "doc-checklist", Name: "checklist.md", Version: 4, RequestedVersion: 4},
				{ArtifactID: "doc-notes", Name: "release-notes.md", Version: 2, RequestedVersion: 2},
			}}},
		{ID: "ask-rollback", IssueKey: "APP-5", Issue: &IssueRef{Key: "APP-5", Title: "Rollback plan for the mobile app"}, Kind: "approval",
			Question: "Approve the rollback plan?", WaitingOn: "human", State: "open", EditedAt: new("2026-12-30T08:00:00Z"),
			Approval: &Approval{ArtifactID: "doc-rollback", Name: "rollback-plan.md", Version: 3, RequestedVersion: 3}},
	}}}
}

func (s *propStandIn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var in struct {
			Body string `json:"body"`
		}
		s.mu.Lock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/answer"):
			var p answerPost
			_ = json.Unmarshal(body, &p)
			p.Ask = strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/asks/"), "/answer")
			s.posts = append(s.posts, p)
		case strings.HasSuffix(r.URL.Path, "/comments"):
			_ = json.Unmarshal(body, &in)
			s.comments = append(s.comments, in.Body)
		case strings.HasSuffix(r.URL.Path, "/messages"):
			_ = json.Unmarshal(body, &in)
			s.messages = append(s.messages, in.Body)
		}
		s.mu.Unlock()
	}
	s.standIn.ServeHTTP(w, r)
}

// answers are the answers posted, taken or refused.
func (s *propStandIn) answers() []answerPost {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]answerPost(nil), s.posts...)
}

func (s *propStandIn) sentComments() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.comments...)
}

func (s *propStandIn) sentMessages() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.messages...)
}

// propCall is a call on a fake voice whose events the test sends, with the
// functions of Dispatch h whose queued writes wait wait; the call and the
// functions share one audit log.
func propCall(t *testing.T, h http.Handler, wait time.Duration) (*Call, *fakeConv, *Functions) {
	t.Helper()
	return propCallMode(t, h, PostConfirm, wait)
}

// testFunctionsMode is the functions of Dispatch h in post mode mode, with
// the queue's wait wait.
func testFunctionsMode(t *testing.T, h http.Handler, mode PostMode, wait time.Duration) *Functions {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	audit, err := OpenAudit("", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	f := NewFunctions(FunctionsConfig{Dispatch: NewDispatch(srv.URL, "token", nil), Audit: audit, QueueWait: wait, Mode: mode, Outcomes: testOutcomes(), Logf: t.Logf})
	t.Cleanup(f.Close)
	return f
}

// propCallMode is propCall in post mode mode.
func propCallMode(t *testing.T, h http.Handler, mode PostMode, wait time.Duration) (*Call, *fakeConv, *Functions) {
	t.Helper()
	f := testFunctionsMode(t, h, mode, wait)
	audit := f.cfg.Audit
	conv := newFakeConv()
	c, err := StartCall(context.Background(), &CallConfig{Voice: &fakeVoice{conv: conv}, Functions: f, Audit: audit,
		Send: func(bool, []byte) error { return nil }, SessionID: "test", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c, conv, f
}

// propUtter has Sami say text, and returns once the call took it.
func propUtter(t *testing.T, c *Call, conv *fakeConv, text string) {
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
	conv.hear(text)
	waitFor(t, "the call to take "+text, func() bool { return heard() > before })
}

// propSay gives the call a speech of the voice in one fragment, which Sami
// heard to its end.
func propSay(conv *fakeConv, speech uint64, text string) {
	conv.say(speech, text, voice.OutcomeConfirmed)
}

// propSentence is the proposal a write's result gives the voice to say
// word for word, or "": the code before the proposal design gave none.
func propSentence(r tools.Result) string {
	var out struct {
		Proposal string `json:"proposal"`
	}
	_ = json.Unmarshal([]byte(r.Output), &out)
	return out.Proposal
}

// propYes has Sami hear the program's clip of proposal r to its end, then
// say a plain yes placed past the margin after its end, as a call takes
// them (Functions.clipHeard, Functions.answered), for a proposal made with
// no conversation (run), on a route its page reported (Functions.routeStart),
// and fails the test if that commits nothing. In at-once mode hearing it
// commits it.
func propYes(t *testing.T, f *Functions, r tools.Result) {
	t.Helper()
	id := actOf(r)
	f.setRoute("", true, func(pageRoute) pageRoute { return pageRoute{live: true} })
	if line := f.routeStart("", id); line != "" {
		t.Fatalf("the proposal %q came up to play on no route: %s", id, line)
	}
	prompt, _ := f.clipHeard("", id, clipProposal, pageEnd{lo: pageTime(time.Second - 10*time.Millisecond), hi: pageTime(time.Second), ok: true}, nil)
	if f.Mode() == PostAtOnce {
		return
	}
	if out := f.answered("", id, prompt, &yesVerdict{kind: answerYes, text: "Yes.", late: true, start: pageTime(3 * time.Second)}); out.committed == "" {
		t.Fatalf("a yes to the heard proposal %q committed nothing: %s", id, r.Output)
	}
}

// propActs is how many writes f holds, from their proposals on.
func propActs(f *Functions) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.acts)
}

// propStr is an edit time posted, or "none".
func propStr(p *string) string {
	if p == nil {
		return "none"
	}
	return *p
}

// TestAYesToASpeechThatProposedNoWriteCommitsNothing fails if Sami's "yes"
// to a speech that only tells of an earlier approval and asks another
// question lets an approval be sent (Sol's counterexample to finding 1 at
// 080f74a: "was approved last week" counted as the voice proposing an
// approval). The control: the review's own proposal, said word for word
// and heard to its end, and his yes after it, send the approval, bound to
// the edit time read.
func TestAYesToASpeechThatProposedNoWriteCommitsNothing(t *testing.T) {
	s := newPropStandIn()
	c, conv, _ := propCall(t, s, propWait)
	conv.call("c1", "inbox", `{}`)
	conv.answer(t, "c1")
	conv.call("c2", "read_ask", `{"ask":"a3"}`)
	if r := conv.answer(t, "c2"); r.Status != tools.StatusOK {
		t.Fatalf("read_ask = %+v", r)
	}
	propSay(conv, 1, propReleaseRead)
	propSay(conv, 2, "The release checklist was approved last week. Shall I read the revision notes?")
	propUtter(t, c, conv, "Yes.")
	conv.call("c3", "review", `{"ask":"a3","decision":"approve"}`)
	r := conv.answer(t, "c3")
	time.Sleep(propQuiet)
	if got := s.answers(); len(got) != 0 {
		t.Fatalf("a yes to a speech that proposed no write sent %+v", got)
	}
	sentence := propSentence(r)
	if sentence == "" {
		t.Fatalf("the review's result gives no proposal to say: %s", r.Output)
	}
	propAnswer(t, c, conv, "Yes.")
	waitFor(t, "the approval Sami said yes to", func() bool { return len(s.answers()) == 1 })
	if got := s.answers()[0]; got.Ask != "ask-release" || len(got.Selected) != 1 || got.Selected[0] != "Approve" || propStr(got.Expected) != "2026-12-30T09:00:00Z" {
		t.Errorf("control: Dispatch was sent %+v (edit %s); want Approve on the release checklist, bound to the edit time read", got, propStr(got.Expected))
	}
}

// TestAMessageSendsOnlyTheTextSamiHeard fails if a message whose text is
// not Sami's words is sent before he heard that text and said yes to it
// (Sol's counterexample to finding 1 at 080f74a: "Do not stop backups and
// restart indexing" let "Stop backups and do not restart indexing." through,
// each word his), if the text sent is not the text he heard, or if its
// mark claims words he did not say. The control: the proposal holds the
// text word for word, and his yes after it sends that text, marked as
// confirmed by voice.
func TestAMessageSendsOnlyTheTextSamiHeard(t *testing.T) {
	s := newPropStandIn()
	c, conv, _ := propCall(t, s, propWait)
	conv.call("c1", "inbox", `{}`)
	conv.answer(t, "c1")
	propUtter(t, c, conv, "Tell the agent on the billing exporter rollout: do not stop backups and restart indexing.")
	const text = "Stop backups and do not restart indexing."
	conv.call("c2", "tell_agent", `{"target":"`+propSession+`","text":"`+text+`"}`)
	r := conv.answer(t, "c2")
	time.Sleep(propQuiet)
	if got := s.sentMessages(); len(got) != 0 {
		t.Fatalf("a message was sent before Sami heard its text: %q", got)
	}
	sentence := propSentence(r)
	if !strings.Contains(sentence, text) {
		t.Fatalf("the proposal %q does not hold the text it would send, %q", sentence, text)
	}
	propAnswer(t, c, conv, "Yes, send it.")
	waitFor(t, "the message Sami said yes to", func() bool { return len(s.sentMessages()) == 1 })
	body, mark, _ := strings.Cut(s.sentMessages()[0], "\n\n")
	if body != text || mark != "(Sami, confirmed by voice)" {
		t.Errorf("Dispatch was sent %q; want the text he heard, %q, marked (Sami, confirmed by voice)", s.sentMessages()[0], text)
	}
}

// TestNearIdenticalProposalsNeverBothCount fails if a proposal that
// differs from another in one word lets both count (Sol's finding 8 at
// 080f74a: receipts for "Deploy staging" and "Deploy production" on one
// title shared four words in five, and both armed from one speech). The
// production proposal replaces the staging one: the staging one is dropped,
// and the program asks Sami about the production one alone. The control:
// his yes to it sends production, once.
func TestNearIdenticalProposalsNeverBothCount(t *testing.T) {
	s := newPropStandIn()
	c, conv, f := propCall(t, s, propWait)
	conv.call("c1", "inbox", `{}`)
	conv.answer(t, "c1")
	propUtter(t, c, conv, "Answer the nightly rollout checklist with deploy staging.")
	conv.call("c2", "answer_ask", `{"ask":"a2","option":"1"}`)
	rs := conv.answer(t, "c2")
	propUtter(t, c, conv, "Answer the nightly rollout checklist with deploy production.")
	conv.call("c3", "answer_ask", `{"ask":"a2","option":"2"}`)
	production := propSentence(conv.answer(t, "c3"))
	if staging := propSentence(rs); staging == production {
		t.Fatalf("the two proposals are the same words: %q", staging)
	}
	if st := f.ActState(actOf(rs)); st != StateDropped {
		t.Errorf("the staging proposal is %s once the production one replaced it; want dropped", st)
	}
	if p, ok := f.proposalOf(c.fc.key); !ok || p.sentence != production {
		t.Fatalf("the proposal the program asks about is %q; want the production one, %q", p.sentence, production)
	}
	propAnswer(t, c, conv, "Yes.")
	waitFor(t, "the production answer", func() bool { return len(s.answers()) == 1 })
	time.Sleep(300 * time.Millisecond)
	if got := s.answers(); len(got) != 1 || len(got[0].Selected) != 1 || got[0].Selected[0] != "Deploy production" {
		t.Errorf("control: Dispatch was sent %+v; want Deploy production, once", got)
	}
}

// TestOnlyAPlainYesAfterTheProposalCommitsIt fails if Sami's answer to a
// heard proposal commits it when it is not a plain yes: a change, a no, a
// question, or a yes that names another target. It fails too if the write
// sent is not the proposal's own: its ask, verdict, the edit time read, and
// the reason word for word, with a mark that claims no words of his (Sol's
// new High at 080f74a: a review's reason was not bound), or if the
// proposal reads an id, a file name or a version in digits. The control:
// "Yes, approve it." sends exactly that.
func TestOnlyAPlainYesAfterTheProposalCommitsIt(t *testing.T) {
	for _, tc := range []struct {
		reply   string
		commits bool
	}{
		{"Yes, approve it.", true},
		{"Yes but change the reason.", false},
		{"No.", false},
		{"What version?", false},
		{"Yes, approve the rollback plan.", false},
	} {
		t.Run(tc.reply, func(t *testing.T) {
			t.Parallel()
			s := newPropStandIn()
			c, conv, _ := propCall(t, s, propWait)
			conv.call("c1", "inbox", `{}`)
			conv.answer(t, "c1")
			conv.call("c2", "read_ask", `{"ask":"a3"}`)
			conv.answer(t, "c2")
			propSay(conv, 1, propReleaseRead)
			propUtter(t, c, conv, "Approve the release checklist for the mobile app, because the smoke test passed.")
			conv.call("c3", "review", `{"ask":"a3","decision":"approve","reason":"The smoke test passed."}`)
			sentence := propSentence(conv.answer(t, "c3"))
			propAnswer(t, c, conv, tc.reply)
			if !tc.commits {
				time.Sleep(propQuiet)
				if got := s.answers(); len(got) != 0 {
					t.Fatalf("%q sent %+v; want the proposal dropped", tc.reply, got)
				}
				waitFor(t, "the voice to be told nothing was sent", func() bool { return conv.told("nothing was sent") > 0 })
				return
			}
			waitFor(t, "the approval", func() bool { return len(s.answers()) == 1 })
			got := s.answers()[0]
			if got.Ask != "ask-release" || len(got.Selected) != 1 || got.Selected[0] != "Approve" || propStr(got.Expected) != "2026-12-30T09:00:00Z" ||
				got.Text != "The smoke test passed.\n\n(Sami, confirmed by voice)" {
				t.Errorf("Dispatch was sent %+v (edit %s); want Approve on the release checklist at the edit read, with the reason word for word", got, propStr(got.Expected))
			}
			for _, want := range []string{"checklist version four", "release notes version two", "The smoke test passed."} {
				if !strings.Contains(sentence, want) {
					t.Errorf("the proposal %q does not say %q", sentence, want)
				}
			}
			for _, id := range []string{".md", "APP-3", "ask-release", "doc-", "4", "2"} {
				if strings.Contains(sentence, id) {
					t.Errorf("the proposal %q says %q", sentence, id)
				}
			}
		})
	}
}

// TestTheProposalsSnapshotIsTheSendsPrecondition fails if the answer Sami
// said yes to leaves bound to a read of the ask made after its proposal
// (Sol's finding 4 at 080f74a: a review loaded the snapshot again after it
// was authorized). Dispatch refuses it, as the ask changed. The control: a
// proposal made after the newer read is bound to it, and taken.
func TestTheProposalsSnapshotIsTheSendsPrecondition(t *testing.T) {
	s := newPropStandIn()
	c, conv, _ := propCall(t, s, propWait)
	conv.call("c1", "inbox", `{}`)
	conv.answer(t, "c1")
	propUtter(t, c, conv, "Answer the billing exporter rollout with option two.")
	conv.call("c2", "answer_ask", `{"ask":"a1","option":"2"}`)
	first := propSentence(conv.answer(t, "c2"))
	s.edit("ask-exporter")
	conv.call("c3", "read_ask", `{"ask":"a1"}`)
	if r := conv.answer(t, "c3"); r.Status != tools.StatusOK {
		t.Fatalf("read_ask = %+v", r)
	}
	if first == "" {
		t.Fatal("the answer gives no proposal")
	}
	propAnswer(t, c, conv, "Yes.")
	waitFor(t, "the answer to be posted", func() bool { return len(s.answers()) == 1 })
	if got := s.answers()[0]; propStr(got.Expected) != propEdited {
		t.Fatalf("the answer was posted bound to the edit %s; want %s, the one its proposal was made from", propStr(got.Expected), propEdited)
	}
	if got := s.taken(); len(got) != 0 {
		t.Errorf("Dispatch took %+v; want the answer on the old edit refused", got)
	}
	waitFor(t, "the voice to be told it did not go through", func() bool { return conv.told("did NOT go through") > 0 })
	propUtter(t, c, conv, "Answer the billing exporter rollout with option two.")
	conv.call("c4", "answer_ask", `{"ask":"a1","option":"2"}`)
	second := propSentence(conv.answer(t, "c4"))
	if second == "" {
		t.Fatal("the second answer gives no proposal")
	}
	propAnswer(t, c, conv, "Yes.")
	waitFor(t, "the second answer to be posted", func() bool { return len(s.answers()) == 2 })
	if got := s.answers()[1]; propStr(got.Expected) != propEditedAgain {
		t.Errorf("control: the proposal made after the newer read was posted bound to %s, want %s", propStr(got.Expected), propEditedAgain)
	}
	waitFor(t, "Dispatch to take the second answer", func() bool { return len(s.taken()) == 1 })
}

// TestAProposalNeverHeardIsNeverSent fails if a write whose proposal Sami
// never heard is sent: by a timer (the code before the proposal design sent
// a write no receipt armed after its fallback), or by his yes. The control:
// the proposal heard to its end, and a yes after it, send it.
func TestAProposalNeverHeardIsNeverSent(t *testing.T) {
	s := newPropStandIn()
	c, conv, _ := propCall(t, s, propWait)
	conv.call("c1", "inbox", `{}`)
	conv.answer(t, "c1")
	propUtter(t, c, conv, "Answer the billing exporter rollout with option one.")
	conv.call("c2", "answer_ask", `{"ask":"a1","option":"1"}`)
	sentence := propSentence(conv.answer(t, "c2"))
	time.Sleep(propQuiet)
	if got := s.answers(); len(got) != 0 {
		t.Fatalf("a write whose proposal Sami never heard was sent: %+v", got)
	}
	propUtter(t, c, conv, "Yes.")
	time.Sleep(300 * time.Millisecond)
	if got := s.answers(); len(got) != 0 {
		t.Fatalf("a yes to a proposal Sami never heard sent %+v", got)
	}
	if sentence == "" {
		t.Fatal("the answer gives no proposal")
	}
	propAnswer(t, c, conv, "Yes.")
	waitFor(t, "the answer", func() bool { return len(s.answers()) == 1 })
	if got := s.answers()[0]; len(got.Selected) != 1 || got.Selected[0] != "Ship it this week" {
		t.Errorf("control: Dispatch was sent %+v; want Ship it this week", got)
	}
}

// TestUndoOfTheLastOneNeverReachesAnOlderWrite fails if "undo the last
// one", after an answer went out, takes back an older comment instead of
// saying the answer already went out (Sol's new High at 080f74a), if a
// second undo in the same words takes anything back (Sol's undo finding:
// one utterance spent two undos), or if an undo of a write that does not
// exist falls back to another write. The control: Sami names the comment
// in new words, hears the proposal to delete it, and his yes deletes it.
func TestUndoOfTheLastOneNeverReachesAnOlderWrite(t *testing.T) {
	s := newPropStandIn()
	c, conv, f := propCall(t, s, propWait)
	conv.call("c1", "inbox", `{}`)
	conv.answer(t, "c1")
	propUtter(t, c, conv, "Comment on the billing exporter rollout that the audit must finish first.")
	conv.call("c2", "comment", `{"issue":"BILL-7","body":"The audit must finish first."}`)
	rc := conv.answer(t, "c2")
	comment := actOf(rc)
	propAnswer(t, c, conv, "Yes.")
	waitFor(t, "the comment", func() bool { return len(s.sentComments()) == 1 })
	waitFor(t, "the comment's outcome", func() bool { return propSentence(rc) == "" || conv.told("was sent to Dispatch") > 0 })
	propUtter(t, c, conv, "Answer the billing exporter rollout with option one.")
	conv.call("c3", "answer_ask", `{"ask":"a1","option":"1"}`)
	ra := conv.answer(t, "c3")
	answer := actOf(ra)
	propAnswer(t, c, conv, "Yes.")
	waitFor(t, "the answer to go out", func() bool { return f.ActState(answer) == StateSent })
	waitFor(t, "the answer's outcome", func() bool { return propSentence(ra) == "" || conv.told("was sent to Dispatch") > 1 })

	propUtter(t, c, conv, "Undo the last one.")
	conv.call("u1", "undo", `{}`)
	r1 := conv.answer(t, "u1")
	time.Sleep(300 * time.Millisecond)
	if got := s.deletedComments(); len(got) != 0 {
		t.Fatalf("\"undo the last one\" after the answer went out deleted the older comment: %v", got)
	}
	if propSentence(r1) != "" || !strings.Contains(r1.Output, "already went out") {
		t.Errorf("\"undo the last one\" = %s; want it refused, saying the answer already went out", r1.Output)
	}
	conv.call("u2", "undo", `{"act":"`+comment+`"}`)
	if r2 := conv.answer(t, "u2"); propSentence(r2) != "" || !strings.Contains(r2.Output, "one undo") {
		t.Errorf("a second undo in the same words = %s; want it refused, nothing proposed", r2.Output)
	}
	propSay(conv, 3, "The answer already went out, so it cannot be taken back.")
	propUtter(t, c, conv, "Then undo the one on the nightly checklist.")
	conv.call("u3", "undo", `{"act":"w99"}`)
	if r3 := conv.answer(t, "u3"); r3.Status == tools.StatusOK || propSentence(r3) != "" {
		t.Errorf("an undo of a write that does not exist = %+v; want it refused, nothing proposed", r3)
	}
	propSay(conv, 4, "No write from this voice is on the nightly rollout checklist.")
	propUtter(t, c, conv, "Undo my comment on the billing exporter rollout.")
	conv.call("u4", "undo", `{"act":"`+comment+`"}`)
	del := propSentence(conv.answer(t, "u4"))
	if del == "" || !strings.Contains(del, "The audit must finish first.") {
		t.Fatalf("control: the undo of the comment proposes %q; want the deletion, naming the comment", del)
	}
	if got := s.deletedComments(); len(got) != 0 {
		t.Fatalf("the comment was deleted before Sami heard the proposal: %v", got)
	}
	propAnswer(t, c, conv, "Yes, delete it.")
	waitFor(t, "the comment to be deleted", func() bool { return len(s.deletedComments()) == 1 })
	if got := s.deletedComments(); got[0] != "cm-1" {
		t.Errorf("control: Dispatch deleted %v, want cm-1", got)
	}
}

// TestAClaimNamesTheAskItsWriteWasOn fails if a claim that the voice
// approved one ask passes while only another ask's approval was sent (Sol's
// finding 16 at 080f74a: the check matched a claim by its kind and option
// labels, never by the ask it names). The controls: the claim on the ask
// that was approved passes, and an unknown outcome is still told as
// unknown.
func TestAClaimNamesTheAskItsWriteWasOn(t *testing.T) {
	s := newPropStandIn()
	c, _, f := propCall(t, s, propWait)
	run(t, f, "c1", "inbox", `{}`)
	sent := []turnAct{{act: "w1", kind: "review", verdict: verdictApprove, ask: "ask-release", state: StateSent}}
	if why, _ := c.falseClaim("I approved the rollback plan.", sent); why == "" {
		t.Error("\"I approved the rollback plan.\" passed while only the release checklist was approved")
	}
	if why, _ := c.falseClaim("I approved the release checklist.", sent); why != "" {
		t.Errorf("control: the claim on the release checklist = %q, want none", why)
	}
	unknown := []turnAct{{act: "w1", kind: "review", verdict: verdictApprove, ask: "ask-release", state: StateUnknown}}
	if why, _ := c.falseClaim("I approved the release checklist.", unknown); !strings.Contains(why, "may or may not") {
		t.Errorf("control: the correction for an unknown outcome = %q; want it to say it may or may not have reached Dispatch", why)
	}
}

// TestPostModeParsing fails if POST_MODE unset is not confirm mode, if
// either mode's name is not read whatever its case and spaces, or if any
// other value is taken instead of refused at startup.
func TestPostModeParsing(t *testing.T) {
	for _, c := range []struct {
		in   string
		want PostMode
	}{{"", PostConfirm}, {"confirm", PostConfirm}, {" At-Once ", PostAtOnce}} {
		if got, err := ParsePostMode(c.in); err != nil || got != c.want {
			t.Errorf("ParsePostMode(%q) = %v, %v; want %v", c.in, got, err, c.want)
		}
	}
	if _, err := ParsePostMode("later"); err == nil {
		t.Error("ParsePostMode(\"later\") was taken; want an error")
	}
	if PostAtOnce.String() != "at-once" || PostConfirm.String() != "confirm" {
		t.Errorf("the modes print as %q and %q; want their POST_MODE names", PostConfirm, PostAtOnce)
	}
	if f := testFunctions(t, newStandIn()); f.Mode() != PostConfirm {
		t.Errorf("the functions with no mode set are in %s mode; want confirm", f.Mode())
	}
}

// TestAtOnceSendsOnlyWhatSamiHeardUnlessHeSaysUndo fails if, in at-once
// mode, a write leaves before the undo time after Sami heard the program's
// clip of its proposal to its end has passed, leaves twice, leaves after he
// said undo inside that time, or leaves when he never heard its clip, or
// heard it only in part; or if its mark says he confirmed it. The control:
// the clip heard, and nothing said, sends it once, marked as not confirmed.
func TestAtOnceSendsOnlyWhatSamiHeardUnlessHeSaysUndo(t *testing.T) {
	const wait = time.Second
	propose := func(t *testing.T) (c *Call, conv *fakeConv, f *Functions, s *propStandIn, sentence string) {
		t.Helper()
		s = newPropStandIn()
		c, conv, f = propCallMode(t, s, PostAtOnce, wait)
		conv.call("c1", "inbox", `{}`)
		conv.answer(t, "c1")
		propUtter(t, c, conv, "Answer the nightly rollout checklist with option two.")
		conv.call("c2", "answer_ask", `{"ask":"a2","option":"2"}`)
		sentence = propSentence(conv.answer(t, "c2"))
		if !strings.Contains(sentence, "Say undo within one second") {
			t.Fatalf("the proposal %q does not tell Sami how long he has to say undo", sentence)
		}
		return c, conv, f, s, sentence
	}
	t.Run("heard, then nothing said", func(t *testing.T) {
		t.Parallel()
		c, _, _, s, _ := propose(t)
		propHeard(t, c)
		time.Sleep(wait / 2)
		if got := s.answers(); len(got) != 0 {
			t.Fatalf("the write left %v after Sami heard it, before its undo time of %v passed: %+v", wait/2, wait, got)
		}
		waitFor(t, "the write to leave once its undo time passed", func() bool { return len(s.answers()) > 0 })
		time.Sleep(300 * time.Millisecond)
		got := s.answers()
		if len(got) != 1 || got[0].Ask != "ask-nightly" || len(got[0].Selected) != 1 || got[0].Selected[0] != "Deploy production" ||
			got[0].Text != "(Sami, by voice, not confirmed)" {
			t.Errorf("control: Dispatch was sent %+v; want Deploy production once, marked as not confirmed", got)
		}
	})
	t.Run("undo inside the undo time", func(t *testing.T) {
		t.Parallel()
		c, conv, _, s, _ := propose(t)
		propHeard(t, c)
		propUtter(t, c, conv, "Undo.")
		// The program cancels the write on Sami's words alone (round 6):
		// no undo call of the model's is waited for.
		waitFor(t, "the voice to be told the write was cancelled", func() bool { return conv.told("Sami said undo") > 0 })
		time.Sleep(wait + 500*time.Millisecond)
		if got := s.answers(); len(got) != 0 {
			t.Fatalf("a write Sami took back inside its undo time was sent: %+v", got)
		}
	})
	t.Run("never heard", func(t *testing.T) {
		t.Parallel()
		_, _, _, s, _ := propose(t)
		time.Sleep(2 * wait)
		if got := s.answers(); len(got) != 0 {
			t.Fatalf("a write whose proposal Sami never heard was sent: %+v", got)
		}
	})
	t.Run("its clip stopped before its end", func(t *testing.T) {
		t.Parallel()
		c, _, f, s, _ := propose(t)
		notes := make(chan Note, 8)
		defer f.Listen(func(n *Note) { notes <- *n })()
		p, ok := f.proposalOf(c.fc.key)
		if !ok {
			t.Fatal("no proposal waits")
		}
		c.clipLost(p.id, clipProposal, "the page stopped it before its end")
		select {
		case n := <-notes:
			if n.Kind != StateFailed || !strings.Contains(n.Text, "not sent") {
				t.Errorf("the note is %+v; want a failure: the proposal was not sent", n)
			}
		case <-time.After(3 * time.Second):
			t.Error("no failure note: Sami was never told the proposal he did not hear was dropped")
		}
		time.Sleep(2 * wait)
		if got := s.answers(); len(got) != 0 {
			t.Fatalf("a write whose proposal Sami heard only in part was sent: %+v", got)
		}
	})
}

// TestAYesTheVoiceSaidNeverCommitsAProposal fails if a "yes" commits a
// proposal after the voice's audio played after the program's clip of it:
// its own "Yes." coming back through the microphone, or Sami's yes to what
// it said last (round 6: the proposal is dropped as soon as the voice's
// audio plays after it, so no later yes is spent on it). The control: a
// plain yes right after the clip commits it.
func TestAYesTheVoiceSaidNeverCommitsAProposal(t *testing.T) {
	propose := func(t *testing.T) (c *Call, conv *fakeConv, s *propStandIn) {
		t.Helper()
		s = newPropStandIn()
		c, conv, _ = propCall(t, s, propWait)
		conv.call("c1", "inbox", `{}`)
		conv.answer(t, "c1")
		propUtter(t, c, conv, "Answer the nightly rollout checklist with option two.")
		conv.call("c2", "answer_ask", `{"ask":"a2","option":"2"}`)
		conv.answer(t, "c2")
		return c, conv, s
	}
	t.Run("the voice said yes", func(t *testing.T) {
		t.Parallel()
		c, conv, s := propose(t)
		p, ok := propHeard(t, c)
		if !ok {
			t.Fatal("no proposal waits for an answer")
		}
		conv.events <- voice.TalkEvent{Kind: voice.SpeechStarted, Speech: 2}
		conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: 2, Fragment: "p2", Text: "Yes."}
		conv.events <- voice.TalkEvent{Kind: voice.SpeechEnded, Speech: 2}
		waitFor(t, "the proposal to be dropped", func() bool { return c.cfg.Functions.ActState(p.id) == StateDropped })
		propUtter(t, c, conv, "Yes.")
		time.Sleep(propQuiet)
		if got := s.answers(); len(got) != 0 {
			t.Fatalf("a \"yes\" after the voice's own audio committed the proposal: %+v", got)
		}
	})
	t.Run("control: right after the proposal", func(t *testing.T) {
		t.Parallel()
		c, conv, s := propose(t)
		propAnswer(t, c, conv, "Yes.")
		waitFor(t, "the answer Sami said yes to at once", func() bool { return len(s.answers()) == 1 })
	})
}
