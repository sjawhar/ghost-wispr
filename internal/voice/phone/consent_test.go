package phone

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The sessions that wrote the made-up asks of consentStandIn.
const (
	exporterSession = "0000aaaa-1111-2222-3333-444455556666"
	paletteSession  = "0000bbbb-1111-2222-3333-444455556666"
)

// consentStandIn is a stand-in Dispatch whose asks have issue titles, all
// made up: two questions that share the word "billing", each by its own
// session (refs a1 and a2), and an approval of two documents (a3).
func consentStandIn() *standIn {
	return &standIn{asks: []Ask{
		{ID: "ask-exporter", IssueKey: "BILL-7", Issue: &IssueRef{Key: "BILL-7", Title: "Rollout of the billing exporter"}, Kind: "question",
			Question: "Ship the billing exporter this week, or wait for the audit?", WaitingOn: "human", State: "open",
			EditedAt: new("2026-12-30T10:00:00Z"), Author: &Author{Kind: "session", ID: exporterSession},
			Options: []Option{{ID: "o1", Label: "Ship it this week"}, {ID: "o2", Label: "Wait for the audit"}}},
		{ID: "ask-palette", IssueKey: "BILL-9", Issue: &IssueRef{Key: "BILL-9", Title: "Billing dashboard theme"}, Kind: "question",
			Question: "Use the blue or the green palette on the billing dashboard?", WaitingOn: "human", State: "open",
			EditedAt: new("2026-12-30T11:00:00Z"), Author: &Author{Kind: "session", ID: paletteSession},
			Options: []Option{{ID: "o3", Label: "Blue"}, {ID: "o4", Label: "Green"}}},
		{ID: "ask-checklist", IssueKey: "APP-3", Issue: &IssueRef{Key: "APP-3", Title: "Release checklist for the mobile app"}, Kind: "approval",
			Question: "Approve the release checklist and its rollback plan?", WaitingOn: "human", State: "open",
			EditedAt: new("2026-12-30T09:00:00Z"),
			Approval: &Approval{ArtifactID: "doc-checklist", Name: "checklist.md", Version: 4, RequestedVersion: 4, Approved: &ApprovedVersion{Version: 3},
				Documents: []ApprovalDoc{
					{ArtifactID: "doc-checklist", Name: "checklist.md", Version: 4, RequestedVersion: 4},
					{ArtifactID: "doc-rollback", Name: "rollback.md", Version: 2, RequestedVersion: 2},
				}}},
	}}
}

// versionStandIn is a standIn that also serves documents' versions: texts
// by "artifact/version". A version it does not hold is 404.
type versionStandIn struct {
	*standIn
	texts map[string]string
}

func (v *versionStandIn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/artifacts/") {
		doc, version, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/api/v1/artifacts/"), "/versions/")
		text, ok := v.texts[doc+"/"+version]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"markdown": text})
		return
	}
	v.standIn.ServeHTTP(w, r)
}

// consentFunctions is the functions on Dispatch h, a queued write waiting
// 5 s.
func consentFunctions(t *testing.T, h http.Handler) *Functions {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	audit, err := OpenAudit("", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	f := NewFunctions(FunctionsConfig{Dispatch: NewDispatch(srv.URL, "token", nil), Audit: audit, QueueWait: 5 * time.Second, Logf: t.Logf})
	t.Cleanup(f.Close)
	return f
}

// consentCall is a call on f whose voice the test drives.
func consentCall(t *testing.T, f *Functions) *fakeConv {
	t.Helper()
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
	return conv
}

// authorize asks f whether Sami's words of turn authorize a call of name
// with args, and returns the call, why not ("" when they do) and what the
// voice is told to say.
func authorize(f *Functions, id, name, args string, turn Turn) (call *tools.Call, why, say string) {
	call = &tools.Call{ID: id, Name: name, Args: json.RawMessage(args), Heard: turn.Words}
	why, say = f.Authorize(call, turn)
	return call, why, say
}

// TestALaterRetractionWins fails if words that ask for an approval and then
// take it back authorize it (the finding on 08400d3: in "Approve it.
// Actually, don't approve it." the approve word with no negation before it
// won, and "no wait, cancel that" or "never mind" after it did not count).
// The control: the request with nothing after it, or with a "wait" before
// it, authorizes the approval.
func TestALaterRetractionWins(t *testing.T) {
	f := consentFunctions(t, consentStandIn())
	run(t, f, "c1", "inbox", `{}`)
	const approve = `{"ask":"a3","decision":"approve"}`
	for i, words := range []string{
		"Approve the release checklist for the mobile app. Actually, don't approve it.",
		"Approve the release checklist for the mobile app... no wait, cancel that.",
		"Approve the release checklist for the mobile app. Never mind.",
		"Approve it. Hold on.",
	} {
		if _, why, _ := authorize(f, fmt.Sprint("r", i), "review", approve, Turn{Words: words, Presented: "ask-checklist"}); why == "" {
			t.Errorf("%q authorized the approval; want it refused: his last words take it back", words)
		}
	}
	for i, words := range []string{
		"Approve the release checklist for the mobile app.",
		"Wait. Approve the release checklist for the mobile app.",
	} {
		if _, why, _ := authorize(f, fmt.Sprint("ok", i), "review", approve, Turn{Words: words}); why != "" {
			t.Errorf("control: %q was refused: %s", words, why)
		}
	}
}

// TestAQuestionNeverAuthorizesAWrite fails if a question Sami asks, with or
// without a question mark in the transcript, authorizes a write (the
// finding on 08400d3: "Can you tell me what the agent said about the
// rollout?" authorized tell_agent, as "can" opened no question). The
// controls: a yes to the voice's own proposal, and a plain request,
// authorize.
func TestAQuestionNeverAuthorizesAWrite(t *testing.T) {
	f := consentFunctions(t, consentStandIn())
	run(t, f, "c1", "inbox", `{}`)
	tell := `{"target":"` + exporterSession + `","text":"What did you say about the rollout?"}`
	const approve = `{"ask":"a3","decision":"approve"}`
	for i, tc := range []struct{ name, args, words string }{
		{"tell_agent", tell, "Can you tell me what the agent said about the rollout?"},
		{"tell_agent", tell, "Can you tell me what the agent said about the billing exporter rollout"},
		{"review", approve, "Could you approve the release checklist for the mobile app"},
		{"review", approve, "Should I approve the release checklist for the mobile app?"},
		{"answer_ask", `{"ask":"a1","option":"1"}`, "Would option one ship the billing exporter this week?"},
	} {
		if _, why, _ := authorize(f, fmt.Sprint("q", i), tc.name, tc.args, Turn{Words: tc.words}); why == "" {
			t.Errorf("the question %q authorized %s; want it refused", tc.words, tc.name)
		}
	}
	if _, why, _ := authorize(f, "yes", "review", approve, Turn{Words: "Yes, do it.", Proposal: "Shall I approve the release checklist for the mobile app?"}); why != "" {
		t.Errorf("control: a yes to the voice's proposal was refused: %s", why)
	}
	if _, why, _ := authorize(f, "tell", "tell_agent", `{"target":"`+exporterSession+`","text":"Wait for the audit."}`,
		Turn{Words: "Tell the agent on the billing exporter rollout to wait for the audit."}); why != "" {
		t.Errorf("control: a plain request to tell the agent was refused: %s", why)
	}
}

// TestAWriteSendsOnlyWordsSamiGaveOrHeard fails if a comment or a message is
// authorized whose text holds words Sami did not say for it, or turns his
// words around, and that he did not hear read back and say yes to (the
// finding on 08400d3: Authorize did not read the text), or if the refusal
// does not have the voice read the text back. The controls: his own words,
// and a read-back he said yes to, authorize.
func TestAWriteSendsOnlyWordsSamiGaveOrHeard(t *testing.T) {
	f := consentFunctions(t, consentStandIn())
	run(t, f, "c1", "inbox", `{}`)
	const asked = "Comment on the billing exporter rollout that the audit must finish first."
	const added = `{"issue":"BILL-7","body":"The audit must finish first, and delete the old exporter."}`
	_, why, say := authorize(f, "x1", "comment", added, Turn{Words: asked})
	if why == "" {
		t.Error("a comment with words Sami never said was authorized")
	} else if !strings.Contains(say, "word for word") {
		t.Errorf("the refusal says %q; want it to have the voice read the text back word for word", say)
	}
	const notToShip = "Tell the agent on the billing exporter rollout not to ship it this week."
	if _, why, _ := authorize(f, "x2", "tell_agent", `{"target":"`+exporterSession+`","text":"Ship it this week."}`, Turn{Words: notToShip}); why == "" {
		t.Error("a message that drops Sami's \"not\" was authorized")
	}
	if _, why, _ := authorize(f, "ok1", "comment", `{"issue":"BILL-7","body":"The audit must finish first."}`, Turn{Words: asked}); why != "" {
		t.Errorf("control: a comment in Sami's own words was refused: %s", why)
	}
	if _, why, _ := authorize(f, "ok2", "comment", added, Turn{Words: "Yes.",
		Proposal: "Shall I post this comment on the billing exporter rollout: the audit must finish first, and delete the old exporter?"}); why != "" {
		t.Errorf("control: a comment read back to Sami, and his yes, was refused: %s", why)
	}
	if _, why, _ := authorize(f, "ok3", "tell_agent", `{"target":"`+exporterSession+`","text":"Don't ship it this week."}`, Turn{Words: notToShip}); why != "" {
		t.Errorf("control: a message in Sami's own words was refused: %s", why)
	}
}

// TestOneWordNamesNoAsk fails if a write is authorized on an ask that Sami's
// words name by one word, or by words another ask holds as well (the
// finding on 08400d3: one shared word named the target). The control: an
// ask named by its own words authorizes.
func TestOneWordNamesNoAsk(t *testing.T) {
	f := consentFunctions(t, consentStandIn())
	run(t, f, "c1", "inbox", `{}`)
	const pick = `{"ask":"a1","option":"2"}`
	for i, words := range []string{
		"Answer the billing one with option two.",
		"Answer the exporter one with option two.",
	} {
		if _, why, _ := authorize(f, fmt.Sprint("n", i), "answer_ask", pick, Turn{Words: words}); why == "" {
			t.Errorf("%q authorized an answer on the billing exporter rollout; want it refused", words)
		}
	}
	if _, why, _ := authorize(f, "ok", "answer_ask", pick, Turn{Words: "Pick option two on the billing exporter rollout."}); why != "" {
		t.Errorf("control: an answer on the ask Sami named was refused: %s", why)
	}
}

// TestOneUtteranceMakesOneWrite fails if Sami's one request authorizes a
// second write of the same action on the same target under another call
// id, or a second undo (the finding on 08400d3: an authorization could be
// used again). The control: his next request for it authorizes it again.
func TestOneUtteranceMakesOneWrite(t *testing.T) {
	f := consentFunctions(t, consentStandIn())
	run(t, f, "c1", "inbox", `{}`)
	const pick = `{"ask":"a1","option":"2"}`
	turn := Turn{Words: "Pick option two on the billing exporter rollout."}
	if _, why, _ := authorize(f, "w1", "answer_ask", pick, turn); why != "" {
		t.Fatalf("the first answer was refused: %s", why)
	}
	if _, why, _ := authorize(f, "w2", "answer_ask", pick, turn); why == "" {
		t.Error("a second call on the same words was authorized")
	}
	if _, why, _ := authorize(f, "w3", "answer_ask", pick, Turn{Words: "Yes, pick option two on the billing exporter rollout again."}); why != "" {
		t.Errorf("control: Sami's next request for the answer was refused: %s", why)
	}
	run(t, f, "c2", "answer_ask", `{"ask":"a1","option":"2"}`)
	run(t, f, "c3", "answer_ask", `{"ask":"a2","option":"1"}`)
	undoThat := Turn{Words: "Undo that."}
	call, why, _ := authorize(f, "u1", "undo", `{}`, undoThat)
	if why != "" {
		t.Fatalf("the first undo was refused: %s", why)
	}
	if r := f.Run(context.Background(), call); r.Status != tools.StatusOK {
		t.Fatalf("the first undo = %+v", r)
	}
	if _, why, _ := authorize(f, "u2", "undo", `{}`, undoThat); why == "" {
		t.Error("one \"undo that\" authorized a second undo")
	}
}

// TestUndoTakesBackOnlyTheWriteSamiMeans fails if "undo the last one"
// authorizes an undo of an older write that the call names, if the undo
// function takes back the act a call names with no word of Sami's for it,
// or if an undo Sami's words name runs on another write than the one they
// name (the finding on 08400d3: Authorize did not read the act, and undo
// took it over the newest). The controls: an older write Sami names, and
// "undo that" for the newest, are taken back.
func TestUndoTakesBackOnlyTheWriteSamiMeans(t *testing.T) {
	s := consentStandIn()
	f := consentFunctions(t, s)
	run(t, f, "c1", "inbox", `{}`)
	if r := run(t, f, "c2", "answer_ask", `{"ask":"a1","option":"2"}`); r.Status != tools.StatusOK {
		t.Fatalf("answer_ask = %+v", r)
	}
	if r := run(t, f, "c3", "comment", `{"issue":"BILL-9","body":"Green reads better."}`); r.Status != tools.StatusOK {
		t.Fatalf("comment = %+v", r)
	}
	queued := func() bool { return f.Queue().Items()[0].State == StateQueued }
	if _, why, _ := authorize(f, "u1", "undo", `{"act":"q1"}`, Turn{Words: "Undo the last one."}); why == "" {
		t.Error("\"undo the last one\" authorized an undo of the older answer")
	}
	if r := run(t, f, "u2", "undo", `{"act":"q1"}`); r.Status == tools.StatusOK {
		t.Errorf("undo took back the act the call named, with no word of Sami's for it: %s", r.Output)
	}
	if !queued() {
		t.Fatal("the answer was cancelled by an act Sami never named")
	}
	call, why, _ := authorize(f, "u3", "undo", `{}`, Turn{Words: "Undo the answer on the billing exporter rollout."})
	if why != "" {
		t.Fatalf("control: an undo of the answer Sami named was refused: %s", why)
	}
	if r := f.Run(context.Background(), call); r.Status != tools.StatusOK || !strings.Contains(r.Output, `"act":"q1"`) {
		t.Errorf("the undo Sami named the answer for = %+v; want the answer, q1, taken back", r)
	}
	if queued() {
		t.Error("the answer Sami named is still queued")
	}
	if got := s.deletedComments(); len(got) != 0 {
		t.Errorf("Dispatch deleted %v; want the comment kept", got)
	}
	call, why, _ = authorize(f, "u4", "undo", `{}`, Turn{Words: "Undo that."})
	if why != "" {
		t.Fatalf("control: \"undo that\" was refused: %s", why)
	}
	if r := f.Run(context.Background(), call); r.Status != tools.StatusOK || !strings.Contains(r.Output, `"act":"c1"`) {
		t.Errorf("control: \"undo that\" = %+v; want the newest write, c1, taken back", r)
	}
	if got := s.deletedComments(); len(got) != 1 || got[0] != "cm-1" {
		t.Errorf("Dispatch deleted %v; want the comment cm-1", got)
	}
}

// TestTakingBackARequestUndoesNoOlderWrite fails if "approve it... no wait,
// cancel that" takes back an older write, a comment made in an earlier
// turn, when the voice calls undo on it: the words take back the request
// they began with, which was never made. The control: "undo my comment"
// takes the comment back.
func TestTakingBackARequestUndoesNoOlderWrite(t *testing.T) {
	s := consentStandIn()
	f := consentFunctions(t, s)
	conv := consentCall(t, f)
	conv.call("c1", "inbox", `{}`)
	conv.answer(t, "c1")
	conv.hear("Comment on the billing dashboard theme that green reads better.")
	conv.call("c2", "comment", `{"issue":"BILL-9","body":"Green reads better."}`)
	if r := conv.answer(t, "c2"); r.Status != tools.StatusOK {
		t.Fatalf("comment = %+v", r)
	}
	conv.say(1, "I posted your comment on the billing dashboard theme.", voice.OutcomeConfirmed)
	conv.hear("Approve the release checklist for the mobile app... no wait, cancel that.")
	conv.call("c3", "undo", `{}`)
	if r := conv.answer(t, "c3"); r.Status == tools.StatusOK {
		t.Errorf("\"no wait, cancel that\" took back the earlier comment: %s", r.Output)
	}
	if got := s.deletedComments(); len(got) != 0 {
		t.Fatalf("Dispatch deleted %v; want the comment kept", got)
	}
	conv.say(2, "Okay.", voice.OutcomeConfirmed)
	conv.hear("Undo my comment on the billing dashboard theme.")
	conv.call("c4", "undo", `{}`)
	if r := conv.answer(t, "c4"); r.Status != tools.StatusOK || !strings.Contains(r.Output, `"act":"c1"`) {
		t.Errorf("control: \"undo my comment\" = %+v; want the comment taken back", r)
	}
}

// TestReadAskTellsWhatChangedInEachDocument fails if read_ask tells what
// changed in the primary document alone, or leaves out that what changed
// in a document cannot be told (the finding on 08400d3). The control: the
// primary document's change since the version Sami approved is told.
func TestReadAskTellsWhatChangedInEachDocument(t *testing.T) {
	v := &versionStandIn{standIn: consentStandIn(), texts: map[string]string{
		"doc-checklist/3": "# Checklist\n\nRun the smoke test.\n",
		"doc-checklist/4": "# Checklist\n\nRun the smoke test.\nPage the on-call lead before the rollout.\n",
		// rollback.md version 1 cannot be read: what changed in it is unknown.
		"doc-rollback/2": "# Rollback\n\nTurn the flag off.\n",
	}}
	f := consentFunctions(t, v)
	run(t, f, "c1", "inbox", `{}`)
	r := run(t, f, "c2", "read_ask", `{"ask":"a3"}`)
	var out struct {
		Approval struct {
			Say       string `json:"say"`
			Documents []struct {
				Name        string `json:"name"`
				Version     int    `json:"version"`
				Changes     string `json:"changes"`
				Unavailable string `json:"changes_unavailable"`
			} `json:"documents"`
		} `json:"approval"`
	}
	if err := json.Unmarshal([]byte(r.Output), &out); err != nil {
		t.Fatalf("read_ask = %+v: %v", r, err)
	}
	docs := out.Approval.Documents
	if len(docs) != 2 {
		t.Fatalf("read_ask names %d documents, want 2: %s", len(docs), r.Output)
	}
	if docs[0].Version != 4 || !strings.Contains(docs[0].Changes, "Page the on-call lead") || docs[0].Unavailable != "" {
		t.Errorf("control: checklist.md = %+v; want version 4 and the line it added", docs[0])
	}
	if docs[1].Version != 2 || docs[1].Changes != "" || docs[1].Unavailable == "" {
		t.Errorf("rollback.md = %+v; want version 2, and that what changed cannot be told", docs[1])
	}
	if !strings.Contains(out.Approval.Say, "changes_unavailable") {
		t.Errorf("read_ask tells the voice %q; want it to say when what changed cannot be told", out.Approval.Say)
	}
}

// TestAReviewIsBoundToTheVersionsSamiHeard fails if a review is queued
// after read_ask but before Sami heard the speech that carried the read
// (the finding on 08400d3: a read counted as told before any playback), or
// on document versions read again but never told to him. The controls:
// once he has heard the read, and then the new version, each review he
// asks for is queued. His words after a speech are not its words, so they
// are not taken for its echo.
func TestAReviewIsBoundToTheVersionsSamiHeard(t *testing.T) {
	s := consentStandIn()
	f := consentFunctions(t, s)
	conv := consentCall(t, f)
	const approve = `{"ask":"a3","decision":"approve"}`
	const asked = "Approve the release checklist for the mobile app."
	conv.call("c1", "inbox", `{}`)
	conv.answer(t, "c1")
	conv.call("c2", "read_ask", `{"ask":"a3"}`)
	if r := conv.answer(t, "c2"); r.Status != tools.StatusOK {
		t.Fatalf("read_ask = %+v", r)
	}
	conv.hear(asked)
	conv.call("c3", "review", approve)
	if r := conv.answer(t, "c3"); r.Status == tools.StatusOK {
		t.Errorf("a review was queued before Sami heard the read: %s", r.Output)
	}
	conv.say(1, "The release checklist for the mobile app asks you to approve the checklist at version 4, which now pages the on-call lead, and the rollback plan at version 2.", voice.OutcomeConfirmed)
	conv.hear("Yes, go ahead and approve it.")
	conv.call("c4", "review", approve)
	if r := conv.answer(t, "c4"); r.Status != tools.StatusOK {
		t.Fatalf("control: the review after Sami heard the read = %+v", r)
	}
	s.moveVersion("ask-checklist") // rollback.md version 3
	conv.call("c5", "read_ask", `{"ask":"a3"}`)
	conv.answer(t, "c5")
	conv.say(2, "The rollback plan has a new version.", voice.OutcomeHeld)
	conv.hear("Okay, sign off on it.")
	conv.call("c6", "review", approve)
	if r := conv.answer(t, "c6"); r.Status == tools.StatusOK {
		t.Errorf("a review was queued on a version Sami never heard: %s", r.Output)
	}
	conv.say(3, "The rollback plan of the release checklist is at version 3 now; the checklist is still at version 4.", voice.OutcomeConfirmed)
	conv.hear("Fine, approve it.")
	conv.call("c7", "review", approve)
	if r := conv.answer(t, "c7"); r.Status != tools.StatusOK {
		t.Errorf("control: the review after Sami heard the new version = %+v", r)
	}
}

// TestAReadIsToldOnlyWithEachDocumentsVersion fails if a review is queued
// when the speech Sami heard after read_ask named the ask but not each
// document with its version, or gave the documents each other's versions:
// he received no version, or the wrong ones; or if words Sami said before
// he heard the documents authorize it. The controls: a speech that gives
// each document its own version lets the review be queued, and his words
// after it authorize it.
func TestAReadIsToldOnlyWithEachDocumentsVersion(t *testing.T) {
	f := consentFunctions(t, consentStandIn())
	const approve = `{"ask":"a3","decision":"approve"}`
	run(t, f, "c1", "inbox", `{}`)
	if r := run(t, f, "c2", "read_ask", `{"ask":"a3"}`); r.Status != tools.StatusOK {
		t.Fatalf("read_ask = %+v", r)
	}
	for i, heard := range []string{
		"Here is the release checklist for the mobile app.",
		"The checklist is at version 2 and the rollback plan at version 4.",
	} {
		f.Heard(heard, time.Now())
		if r := run(t, f, fmt.Sprint("r", i), "review", approve); r.Status == tools.StatusOK {
			t.Errorf("after Sami heard %q a review was queued: %s", heard, r.Output)
		}
	}
	before := time.Now()
	f.Heard("The checklist is at version four and the rollback plan at version 2.", time.Now())
	if r := run(t, f, "ok", "review", approve); r.Status != tools.StatusOK {
		t.Errorf("control: the review after Sami heard each document's version = %+v", r)
	}
	const asked = "Approve the release checklist for the mobile app."
	if _, why, _ := authorize(f, "early", "review", approve, Turn{Words: asked, Since: before}); why == "" {
		t.Error("words Sami said before he heard each document's version authorized the review")
	}
	if _, why, _ := authorize(f, "after", "review", approve, Turn{Words: asked, Since: time.Now()}); why != "" {
		t.Errorf("control: his words after he heard them were refused: %s", why)
	}
}

// TestOneUtteranceMayTellAndAskTheSameAgent fails if Sami's words that both
// tell an agent something and ask it something authorize only the first:
// telling and asking are two actions, each used once. The fault it guards:
// a second message of the same action on those words is still refused.
func TestOneUtteranceMayTellAndAskTheSameAgent(t *testing.T) {
	f := consentFunctions(t, consentStandIn())
	run(t, f, "c1", "inbox", `{}`)
	both := Turn{Words: "Tell the agent on the billing exporter rollout to wait for the audit, and ask it when the audit ends."}
	tell := `{"target":"` + exporterSession + `","text":"Wait for the audit."}`
	if _, why, _ := authorize(f, "m1", "tell_agent", tell, both); why != "" {
		t.Fatalf("the message telling the agent was refused: %s", why)
	}
	if _, why, _ := authorize(f, "m2", "ask_agent", `{"target":"`+exporterSession+`","text":"When does the audit end?"}`, both); why != "" {
		t.Errorf("the question Sami asked the agent in the same words was refused: %s", why)
	}
	if _, why, _ := authorize(f, "m3", "tell_agent", tell, both); why == "" {
		t.Error("control: a second message telling the agent on the same words was authorized")
	}
}
