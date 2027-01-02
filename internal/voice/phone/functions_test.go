package phone

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// TestAWriteIsMadeInItsCall fails if a write function does not reach
// Dispatch before its call returns, sends other words or another target
// than it was given, or returns no "done": the voice says what was done
// from that result alone.
func TestAWriteIsMadeInItsCall(t *testing.T) {
	const watch = `"11111111-aaaa-bbbb-cccc-000000000001"`
	const sessionActor = `{"id":"ghost-wispr-phone","kind":"session","origin":{"session_title":"(by voice)"}}`
	for _, tc := range []struct {
		name, function, args, path string
		body                       map[string]string // fields it must send, as JSON
	}{
		{"an option by its number", "answer_ask", `{"ask":"a1","option":"two"}`, "/answers",
			map[string]string{"ask": `"ask-0001"`, "outcome": `"answered"`, "selected": `["Cut the hosted query service"]`, "expected_edited_at": `"2026-12-30T10:00:00Z"`}},
		{"an answer in words", "answer_ask", `{"ask":"a1","text":"Neither: ask me next week."}`, "/answers", map[string]string{"text": `"Neither: ask me next week.\n\n(by voice)"`}},
		{"an approval", "answer_ask", `{"ask":"a2","option":"approve"}`, "/answers",
			map[string]string{"ask": `"ask-0002"`, "outcome": `"approved"`, "artifacts": `[{"id":"doc-0001","version":3},{"id":"doc-0002","version":1}]`}},
		{"an approval by the number of its option", "answer_ask", `{"ask":"a2","option":"1"}`, "/answers", map[string]string{"outcome": `"approved"`}},
		{"changes requested", "answer_ask", `{"ask":"a2","option":"request changes","text":"Add a rollback."}`, "/answers",
			map[string]string{"outcome": `"changes_requested"`, "reason": `"Add a rollback.\n\n(by voice)"`}},
		{"an ask declined", "decline_ask", `{"ask":"a1","note":"Not mine."}`, "/answers",
			map[string]string{"ask": `"ask-0001"`, "outcome": `"declined"`, "reason": `"Not mine.\n\n(by voice)"`, "expected_edited_at": `"2026-12-30T10:00:00Z"`}},
		{"a comment on an issue", "comment", `{"issue":"work-12","body":"Ship it.\n\nThen tell me."}`, "/comments",
			map[string]string{"issue": `"WORK-12"`, "body": `"Ship it.\n\nThen tell me.\n\n(by voice)"`, "actor": sessionActor}},
		{"a comment under an ask", "comment", `{"ask":"a1","body":"Why?"}`, "/comments", map[string]string{"ask": `"ask-0001"`, "actor": sessionActor}},
		{"a message to an agent by name", "tell_agent", `{"agent":"Watcher","text":"Stop the watch."}`, "/comments", map[string]string{"agent": watch, "delivery": `"steer"`, "body": `"Stop the watch.\n\n(by voice)"`}},
		{"a question to an agent by session", "ask_agent", `{"agent":"11111111-aaaa-bbbb-cccc-000000000001","text":"How far?"}`, "/comments", map[string]string{"agent": watch, "delivery": `"btw"`}},
		{"an issue", "file_issue", `{"project":"work","title":"Fix the page","body":"It is blank."}`, "/issues",
			map[string]string{"project": `"WORK"`, "title": `"Fix the page"`, "actor": sessionActor}},
		{"a comment edit", "dispatch_api", `{"method":"patch","path":"/api/v2/comments/comment-1","body":"{\"body\":\"Updated.\"}"}`, "/comments/comment-1",
			map[string]string{"body": `"Updated."`}},
		{"a caller-supplied actor", "dispatch_api", `{"method":"patch","path":"/api/v2/issues/WORK-7","body":{"status":"done","actor":{"id":"example-session","kind":"session"}}}`,
			"/issues/WORK-7", map[string]string{"status": `"done"`, "actor": `{"id":"example-session","kind":"session"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStandIn()
			f := testFunctions(t, s)
			call(t, f, "inbox", `{}`)
			r := call(t, f, tc.function, tc.args)
			if r.Status != tools.StatusOK || !strings.Contains(r.Output, `"done":true`) {
				t.Fatalf("%s = %+v, want it done", tc.function, r)
			}
			took := s.took()
			if len(took) != 1 || took[0].Path != tc.path {
				t.Fatalf("Dispatch took %+v, want one write to %s", took, tc.path)
			}
			for field, want := range tc.body {
				if got, _ := json.Marshal(took[0].Body[field]); string(got) != want {
					t.Errorf("%s = %s, want %s", field, got, want)
				}
			}
			if _, wantActor := tc.body["actor"]; !wantActor {
				if actor, ok := took[0].Body["actor"]; ok {
					t.Errorf("unexpected actor on a person write: %v", actor)
				}
			}
		})
	}
}

func TestPhoneCommentRecipients(t *testing.T) {
	const callerText = "The caller confirms these words."
	for _, tc := range []struct {
		name, target, recipient string
		steer                   bool
	}{
		{name: "under a session ask", target: `"ask":"ask-0001"`, recipient: "session:ask-author"},
		{name: "reply to a session", target: `"issue":"ISSUE-1","reply_to":"agent-comment"`, recipient: "session:comment-author", steer: true},
		{name: "reply to a person", target: `"issue":"ISSUE-1","reply_to":"person-comment"`},
		{name: "reply to the phone's own comment", target: `"issue":"ISSUE-1","reply_to":"phone-comment"`},
		{name: "ordinary issue comment", target: `"issue":"ISSUE-1"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStandIn()
			s.asks[0].Author = &Author{Kind: "session", ID: "ask-author"}
			s.comments = map[string]standInComment{
				"agent-comment":  {ID: "agent-comment", IssueKey: "ISSUE-1", Author: Author{Kind: "session", ID: "comment-author"}},
				"person-comment": {ID: "person-comment", IssueKey: "ISSUE-1", Author: Author{Kind: "user", ID: "person@example.test"}},
				"phone-comment":  {ID: "phone-comment", IssueKey: "ISSUE-1", Author: Author{Kind: "session", ID: "ghost-wispr-phone"}},
			}
			f := testFunctions(t, s)
			var heard []string
			defer f.Listen(func(n *Note) bool {
				heard = append(heard, n.Text)
				return true
			})()
			r := call(t, f, "comment", `{`+tc.target+`,"body":"`+callerText+`"}`)
			if r.Status != tools.StatusOK {
				t.Fatalf("comment: %+v", r)
			}
			writes := s.took()
			if len(writes) != 1 || writes[0].Path != "/comments" {
				t.Fatalf("expected one comment, got %+v", writes)
			}
			var want []string
			if tc.recipient != "" {
				want = []string{tc.recipient}
			}
			if !slices.Equal(writes[0].Recipients, want) {
				t.Errorf("comment recipients = %q, want %q", writes[0].Recipients, want)
			}
			body := writes[0].Body
			if tc.steer {
				mentions, _ := json.Marshal(body["mentions"])
				if string(mentions) != `[{"target":"session:comment-author"}]` || body["delivery"] != "steer" {
					t.Errorf("mentions = %s, delivery = %v, want one steering mention to the author's session", mentions, body["delivery"])
				}
			} else if body["mentions"] != nil || body["delivery"] != nil {
				t.Errorf("unexpected explicit delivery: mentions %v, delivery %v", body["mentions"], body["delivery"])
			}
			if body["body"] != callerText+"\n\n(by voice)" || !slices.Equal(heard, []string{"commented: " + callerText}) {
				t.Errorf("unexpected caller text: sent %q, spoken %q", body["body"], heard)
			}
		})
	}
}

// TestAReplyGoesToTheIssueThatTheVoiceNamed fails if a reply is written on
// another issue than the voice told Sami: Dispatch takes the comment alone. The
// control: the same reply, with the comment's own issue.
func TestAReplyGoesToTheIssueThatTheVoiceNamed(t *testing.T) {
	for issue, want := range map[string]tools.Status{"ISSUE-2": tools.StatusRefused, "issue-1": tools.StatusOK} {
		s := newStandIn()
		s.comments = map[string]standInComment{"c-1": {ID: "c-1", IssueKey: "ISSUE-1", Author: Author{Kind: "user", ID: "person@example.test"}}}
		r := call(t, testFunctions(t, s), "comment", `{"issue":"`+issue+`","reply_to":"c-1","body":"Yes."}`)
		if r.Status != want || (len(s.took()) == 1) != (want == tools.StatusOK) {
			t.Errorf("a reply on %s = %+v, and Dispatch took %+v, want %s", issue, r, s.took(), want)
		}
	}
}

// TestAnAnswerToAChangedAskIsNotMade fails if an answer or a decline goes to
// an ask that was edited after the voice read it to Sami, or if the voice is
// not told to read it again. The control: once read again, the same call is
// made.
func TestAnAnswerToAChangedAskIsNotMade(t *testing.T) {
	for name, tc := range map[string]struct {
		ask            int
		function, args string
	}{
		"an approval": {1, "answer_ask", `{"ask":"a2","option":"approve"}`},
		"a decline":   {0, "decline_ask", `{"ask":"a1"}`},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn()
			f := testFunctions(t, s)
			call(t, f, "inbox", `{}`)
			later := "2026-12-30T12:00:00Z"
			s.mu.Lock()
			s.asks[tc.ask].EditedAt = &later
			s.mu.Unlock()
			r := call(t, f, tc.function, tc.args)
			if r.Status != tools.StatusRefused || !strings.Contains(r.Output, "changed since you read it") || len(s.took()) != 0 {
				t.Fatalf("%s on a changed ask = %+v, and Dispatch took %+v", tc.function, r, s.took())
			}
			call(t, f, "read_ask", tc.args)
			if r := call(t, f, tc.function, tc.args); r.Status != tools.StatusOK || len(s.took()) != 1 {
				t.Fatalf("control: %s after the ask was read again = %+v", tc.function, r)
			}
		})
	}
}

// TestARefusalThatTheWordsMovedOnSaysSo fails if the voice is not told to read
// the ask again where Dispatch says that what it decided on has changed: each
// refusal after which Sami has to decide again. The control: another refusal
// is given as it is.
func TestARefusalThatTheWordsMovedOnSaysSo(t *testing.T) {
	for code, again := range map[string]bool{"ASK_EDITED": true, "ASK_ANSWER_CHANGED": true, "REVIEW_VERSION_MOVED": true, "APPROVAL_REQUEST_MOVED": true, "ISSUE_CLOSED": false} {
		s := newStandIn()
		s.fail = func(w http.ResponseWriter, _ *http.Request) bool { refuse(w, http.StatusConflict, code); return true }
		f := testFunctions(t, s)
		call(t, f, "inbox", `{}`)
		r := call(t, f, "answer_ask", `{"ask":"a2","option":"approve"}`)
		if r.Status != tools.StatusRefused || strings.Contains(r.Output, "changed since you read it") != again || !again && !strings.Contains(r.Output, code) {
			t.Errorf("%s: answer_ask = %+v, want it refused, told to read again: %v", code, r, again)
		}
	}
}

// TestAnAnswerCanBeChanged fails if a second answer, which Sami gives to
// change the first, does not replace it.
func TestAnAnswerCanBeChanged(t *testing.T) {
	for name, calls := range map[string][]string{
		"a question":  {`{"ask":"a1","option":"1"}`, `{"ask":"a1","option":"2"}`, `{"ask":"a1","option":"1"}`},
		"an approval": {`{"ask":"a2","option":"approve"}`, `{"ask":"a2","option":"request changes","text":"Add a rollback."}`, `{"ask":"a2","option":"approve"}`},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn()
			f := testFunctions(t, s)
			call(t, f, "inbox", `{}`)
			for i, args := range calls {
				if r := call(t, f, "answer_ask", args); r.Status != tools.StatusOK || len(s.took()) != i+1 {
					t.Fatalf("answer %d = %+v, want it taken", i+1, r)
				}
			}
		})
	}
}

// TestAnApprovalNeedsAVerdict fails if words alone go to an approval, which
// say neither that Sami approves nor that Sami requests changes.
func TestAnApprovalNeedsAVerdict(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	call(t, f, "inbox", `{}`)
	if r := call(t, f, "answer_ask", `{"ask":"a2","text":"Looks fine."}`); r.Status != tools.StatusRefused || !strings.Contains(r.Output, "request changes") || len(s.took()) != 0 {
		t.Errorf("answer_ask = %+v, and Dispatch took %+v", r, s.took())
	}
}

// TestAnAgentIsFoundByName fails if a name that fits two sessions is sent
// to one of them, if a name that fits none is not answered with the names
// to choose from, or if those hold the sessions that work on one issue.
func TestAnAgentIsFoundByName(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	r := call(t, f, "tell_agent", `{"agent":"build","text":"Merge it."}`)
	if r.Status != tools.StatusRefused || !strings.Contains(r.Output, "BUILD: service") || !strings.Contains(r.Output, "BUILD: site") {
		t.Errorf("two sessions fit: %+v, want both named", r)
	}
	r = call(t, f, "tell_agent", `{"agent":"botch","text":"Merge it."}`)
	if r.Status != tools.StatusRefused || !strings.Contains(r.Output, "WATCH") || strings.Contains(r.Output, "ISSUE-9") {
		t.Errorf("none fits: %+v, want the named agents", r)
	}
	if took := s.took(); len(took) != 0 {
		t.Fatalf("Dispatch took %+v with no agent settled", took)
	}
	if r := call(t, f, "tell_agent", `{"agent":"site build","text":"Merge it."}`); r.Status != tools.StatusOK {
		t.Errorf("control: one session fits best: %+v, want it sent", r)
	}
}

// TestTheNamesAreListenedFor fails if a person's first name, or the name a
// live session's title begins with, is left out of the words the
// speech-to-text listens for, or is there twice; or if a session with no
// such name adds one.
func TestTheNamesAreListenedFor(t *testing.T) {
	if got := testFunctions(t, newStandIn()).Names(t.Context()); !slices.Equal(got, []string{"Kim", "Lee", "Build", "Watch"}) {
		t.Fatalf("names = %q, want Kim, Lee, Build and Watch", got)
	}
}

// TestUndoTakesBackTheLastWrite fails if undo does not delete the last
// comment, or tell the agent a message went to, or takes one back twice.
func TestUndoTakesBackTheLastWrite(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	call(t, f, "inbox", `{}`)
	call(t, f, "answer_ask", `{"ask":"a1","option":"1"}`)
	call(t, f, "tell_agent", `{"agent":"watcher","text":"Stop."}`)
	call(t, f, "comment", `{"issue":"ISSUE-1","body":"No."}`)
	for range 2 {
		if r := call(t, f, "undo", `{}`); r.Status != tools.StatusOK {
			t.Fatalf("undo = %+v", r)
		}
	}
	took := s.took()
	if len(took) != 5 || took[3].Method != http.MethodDelete || took[3].Path != "/comments/comment-3" {
		t.Fatalf("Dispatch took %+v, want the comment deleted fourth", took)
	}
	if actor, _ := json.Marshal(took[3].Body["actor"]); string(actor) != `{"id":"ghost-wispr-phone","kind":"session","origin":{"session_title":"(by voice)"}}` {
		t.Errorf("comment delete actor = %s, want the session that posted the comment", actor)
	}
	if _, ok := took[4].Body["actor"]; ok {
		t.Errorf("unexpected actor on the agent withdrawal: %+v", took[4].Body["actor"])
	}
	if body, _ := took[4].Body["body"].(string); !strings.Contains(body, "Ignore my last message") || took[4].Body["reply_to"] != "msg-2" || took[4].Body["agent"] != nil {
		t.Errorf("the agent was told %+v, want the message withdrawn in its conversation", took[4].Body)
	}
	if r := call(t, f, "undo", `{}`); r.Status != tools.StatusRefused || !strings.Contains(r.Output, "answer_ask again") {
		t.Errorf("a third undo = %+v, want the answer named, and how to change it", r)
	}
}

// TestSentListsEveryWrite fails if sent leaves out a write of the call, or
// says that one was made which was refused or taken back.
func TestSentListsEveryWrite(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	call(t, f, "inbox", `{}`)
	call(t, f, "answer_ask", `{"ask":"a1","option":"1"}`)
	call(t, f, "comment", `{"issue":"ISSUE-1","body":"No."}`)
	call(t, f, "undo", `{}`)
	s.fail = func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(http.StatusForbidden); return true }
	call(t, f, "comment", `{"issue":"ISSUE-2","body":"Yes."}`)
	if got, want := sentStates(t, f), []string{"answer_ask done", "comment taken back", "undo done", "comment refused"}; !slices.Equal(got, want) {
		t.Errorf("sent = %q, want %q", got, want)
	}
}

// TestSentTellsWhatAnAgentHas fails if sent gives a message, or the word that
// takes it back, as one the agent has while Dispatch still keeps it.
func TestSentTellsWhatAnAgentHas(t *testing.T) {
	const not = ", but the agent did not have "
	for _, tc := range []struct {
		message, undo string
		want          []string
	}{
		{"sent", "sent", []string{"tell_agent taken back", "undo done"}},
		{"sent", "queued", []string{"tell_agent taken back" + not + "the word of it", "undo done" + not + "it"}},
		{"queued", "", []string{"tell_agent done" + not + "it"}},
	} {
		s := newStandIn()
		f := testFunctions(t, s)
		s.delivery = tc.message
		call(t, f, "tell_agent", tellWatch)
		if tc.undo != "" {
			s.delivery = tc.undo
			if r := call(t, f, "undo", `{}`); strings.Contains(r.Output, "not_delivered_yet") != (tc.undo == "queued") {
				t.Errorf("%+v: undo = %+v", tc, r)
			}
		}
		got := sentStates(t, f)
		for i := range got {
			got[i], _, _ = strings.Cut(got[i], " when it was sent")
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%+v: sent = %q", tc, got)
		}
	}
}

// sentStates is each write that sent lists: its function and its state.
func sentStates(t *testing.T, f *Functions) []string {
	t.Helper()
	var out struct {
		Writes []map[string]string `json:"writes"`
	}
	if err := json.Unmarshal([]byte(call(t, f, "sent", `{}`).Output), &out); err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, w := range out.Writes {
		got = append(got, w["function"]+" "+w["state"])
	}
	return got
}

// TestSentWaitsForAnUndo fails if a write reads as taken back while its undo
// is under way, or after Dispatch refused it.
func TestSentWaitsForAnUndo(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	call(t, f, "comment", `{"issue":"ISSUE-1","body":"No."}`)
	hold := make(chan struct{})
	s.mu.Lock()
	s.hold = hold
	s.fail = func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(http.StatusForbidden); return true }
	s.mu.Unlock()
	done := make(chan struct{})
	go func() { defer close(done); call(t, f, "undo", `{}`) }()
	waitFor(t, "the undo to begin", func() bool { return len(sentStates(t, f)) == 2 })
	waitFor(t, "the comment to be held", func() bool { return slices.Contains(sentStates(t, f), "comment being taken back") })
	if got, want := sentStates(t, f), []string{"comment being taken back", "undo still being made"}; !slices.Equal(got, want) {
		t.Errorf("during the undo: sent = %q, want %q", got, want)
	}
	close(hold)
	<-done
	if got := sentStates(t, f); got[0] != "comment done" {
		t.Errorf("after Dispatch refused the undo: sent = %q, want the comment done", got)
	}
}

// TestUndoTakesBackNothingElse fails if undo, asked for the last write,
// takes back an earlier one because the last was an answer, or was not
// done, or has no known end. The control: the earlier one is named, and is
// taken back by its act.
func TestUndoTakesBackNothingElse(t *testing.T) {
	for name, last := range map[string]struct {
		call, args string
		status     int // what Dispatch answers it, 0 for its own
		says       string
	}{
		"an answer": {"answer_ask", `{"ask":"a1","option":"1"}`, 0, "answer_ask again"},
		"a refusal": {"comment", `{"issue":"ISSUE-2","body":"Yes."}`, 403, "was not done"},
		"no answer": {"comment", `{"issue":"ISSUE-2","body":"Yes."}`, 502, "not known"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn()
			f := testFunctions(t, s)
			call(t, f, "inbox", `{}`)
			call(t, f, "comment", `{"issue":"ISSUE-1","body":"No."}`)
			if last.status != 0 {
				s.fail = func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(last.status); return true }
			}
			call(t, f, last.call, last.args)
			s.mu.Lock()
			s.fail = nil
			s.mu.Unlock()
			before := len(s.took())
			r := call(t, f, "undo", `{}`)
			if r.Status != tools.StatusRefused || !strings.Contains(r.Output, last.says) || !strings.Contains(r.Output, `"act":"w1"`) {
				t.Errorf("undo = %+v, want it refused with %q, and the comment named", r, last.says)
			}
			if took := s.took(); len(took) != before {
				t.Errorf("undo made %+v, want nothing", took[before:])
			}
			if r := call(t, f, "undo", `{"act":"w1"}`); r.Status != tools.StatusOK {
				t.Errorf("control: undo of the comment = %+v", r)
			}
		})
	}
}

// TestAWriteWithNoClearAnswerIsSentOnceMore fails if a write that Dispatch
// did not clearly answer is not sent again under the same Idempotency-Key,
// or if the voice is told that it was made, or that it was not, when the
// second try has no clear answer either. The control: a refusal is not
// sent again.
func TestAWriteWithNoClearAnswerIsSentOnceMore(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status []int // what Dispatch answers each try, 0 for its own
		tries  int
		want   tools.Status
		says   string
	}{
		{"the second try is made", []int{502, 0}, 2, tools.StatusOK, `"done":true`},
		{"no clear answer twice", []int{502, 502}, 2, tools.StatusUnknown, "may or may not"},
		{"control: a refusal", []int{403}, 1, tools.StatusRefused, "Not done"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStandIn()
			var keys []string
			s.fail = func(w http.ResponseWriter, r *http.Request) bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				keys = append(keys, r.Header.Get("Idempotency-Key"))
				status := tc.status[len(keys)-1]
				if status == 0 {
					return false
				}
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"error":"no"}`)
				return true
			}
			r := call(t, testFunctions(t, s), "comment", `{"issue":"ISSUE-1","body":"Hi."}`)
			if r.Status != tc.want || !strings.Contains(r.Output, tc.says) {
				t.Errorf("the comment = %+v, want %s with %q", r, tc.want, tc.says)
			}
			if len(keys) != tc.tries || keys[0] == "" || len(slices.Compact(slices.Clone(keys))) != 1 {
				t.Errorf("Dispatch had the tries %q, want %d under one key", keys, tc.tries)
			}
		})
	}
}

// TestAMessageNotDeliveredIsNotDone fails if the voice is told that a
// message reached its agent when Dispatch kept it and could not deliver it,
// or if it is sent a second time.
func TestAMessageNotDeliveredIsNotDone(t *testing.T) {
	s := newStandIn()
	s.delivery = "failed"
	r := call(t, testFunctions(t, s), "tell_agent", tellWatch)
	if r.Status == tools.StatusOK || !strings.Contains(r.Output, `"done":false`) || !strings.Contains(r.Output, "no such session") {
		t.Errorf("tell_agent = %+v, want it not done, and why", r)
	}
	if took := s.took(); len(took) != 1 {
		t.Errorf("Dispatch took %d messages, want 1", len(took))
	}
}

// TestARetriedWriteIsToldRight fails if the second try of a change has
// another Idempotency-Key than the first, or if a delete is told as not
// done because the second try finds the first one made, or as done because
// the second try was refused for another reason.
func TestARetriedWriteIsToldRight(t *testing.T) {
	for _, tc := range []struct {
		method string
		second int
		code   string
		want   tools.Status
	}{
		{http.MethodPatch, 200, "", tools.StatusOK},
		{http.MethodPut, 200, "", tools.StatusOK},
		{http.MethodDelete, 409, "POST_DELETED", tools.StatusOK},
		{http.MethodDelete, 404, "COMMENT_NOT_FOUND", tools.StatusOK},
		{http.MethodDelete, 404, "NO_ROUTE", tools.StatusUnknown},
		{http.MethodDelete, 404, "", tools.StatusUnknown},
		{http.MethodDelete, 410, "API_V1_ENDED", tools.StatusUnknown},
		{http.MethodDelete, 409, "DELETE_CONTENDED", tools.StatusUnknown},
	} {
		method := tc.method
		s := newStandIn()
		var keys []string
		s.fail = func(w http.ResponseWriter, r *http.Request) bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			keys = append(keys, r.Header.Get("Idempotency-Key"))
			w.WriteHeader([]int{502, tc.second}[len(keys)-1])
			_, _ = io.WriteString(w, `{"code":"`+tc.code+`"}`)
			return true
		}
		r := call(t, testFunctions(t, s), "dispatch_api", `{"method":"`+method+`","path":"/api/v2/comments/c1","body":{"body":"Hi."}}`)
		if r.Status != tc.want || len(keys) != 2 {
			t.Errorf("%s answered %d %s = %+v after %d tries, want %s after 2", method, tc.second, tc.code, r, len(keys), tc.want)
		}
		if method != http.MethodDelete && (keys[0] == "" || keys[0] != keys[1]) {
			t.Errorf("the tries of %s had keys %q, want one key", method, keys)
		}
	}
}

// TestAnAnswerKeepsToTheAskAsItWasTold fails if an answer takes the
// revision of an ask that another read, beside the answer's own, brought
// after Sami was told of it.
func TestAnAnswerKeepsToTheAskAsItWasTold(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	call(t, f, "inbox", `{}`)
	later, once := "2026-12-31T10:00:00Z", sync.Once{}
	s.beforeRead = func(path string) {
		if !strings.HasPrefix(path, "/asks/") {
			return
		}
		once.Do(func() {
			s.mu.Lock()
			s.asks[0].EditedAt = &later
			s.mu.Unlock()
			call(t, f, "inbox", `{}`)
		})
	}
	if r := call(t, f, "answer_ask", `{"ask":"a1","option":"1"}`); r.Status == tools.StatusOK || !strings.Contains(r.Output, "changed since you read it") {
		t.Errorf("answer_ask = %+v, want it refused: the ask changed", r)
	}
}

// TestAReadBesideAnAnswerDoesNotCount fails if an answer takes the revision
// of an ask that a read brought after the voice had called for the answer,
// and before the answer ran. The control: a call made after the read does.
func TestAReadBesideAnAnswerDoesNotCount(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	call(t, f, "inbox", `{}`)
	c := tools.Call{ID: "c", Name: "answer_ask", Args: json.RawMessage(`{"ask":"a1","option":"1"}`), At: time.Now()}
	later := "2026-12-31T10:00:00Z"
	s.asks[0].EditedAt = &later
	call(t, f, "inbox", `{}`)
	if r := f.Run(t.Context(), &c); r.Status == tools.StatusOK || !strings.Contains(r.Output, "changed since you read it") {
		t.Errorf("answer_ask = %+v, want it refused: the ask changed", r)
	}
	if r := call(t, f, "answer_ask", string(c.Args)); r.Status != tools.StatusOK {
		t.Errorf("control: answer_ask after the read = %+v, want it done", r)
	}
}

// TestAReadUnderWayDoesNotCount fails if an approval takes the revision of
// an ask from a read that has not ended, as the voice does not have it yet.
// The control: once the read ended, it does.
func TestAReadUnderWayDoesNotCount(t *testing.T) {
	s := newStandIn()
	s.asks[1].Approval = &Approval{ArtifactID: "doc-0001", Name: "spec", RequestedVersion: 2}
	f := testFunctions(t, s)
	call(t, f, "inbox", `{}`)
	later := "2026-12-31T10:00:00Z"
	s.asks[1].EditedAt = &later
	reading, release := make(chan struct{}), make(chan struct{})
	once := sync.Once{}
	s.beforeRead = func(path string) {
		if strings.HasPrefix(path, "/artifacts/") {
			once.Do(func() { close(reading); <-release })
		}
	}
	read := make(chan tools.Result)
	go func() { read <- call(t, f, "read_ask", `{"ask":"a2"}`) }()
	<-reading
	const approve = `{"ask":"a2","option":"approve"}`
	if r := call(t, f, "answer_ask", approve); r.Status == tools.StatusOK || !strings.Contains(r.Output, "changed since you read it") {
		t.Errorf("answer_ask = %+v, want it refused: the ask changed", r)
	}
	close(release)
	if r := <-read; r.Status != tools.StatusOK {
		t.Fatalf("read_ask = %+v", r)
	}
	if r := call(t, f, "answer_ask", approve); r.Status != tools.StatusOK {
		t.Errorf("control: answer_ask after the read = %+v, want it done", r)
	}
}

// TestAMessageToASessionWaitsForNothing fails if a message to a session's
// id is held back because the list of agents cannot be read. The control:
// a name needs the list.
func TestAMessageToASessionWaitsForNothing(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	call(t, f, "agents", `{"query":"watcher"}`)
	s.noAgents = true
	if r := call(t, f, "tell_agent", `{"agent":"11111111-aaaa-bbbb-cccc-000000000001","text":"Stop."}`); r.Status != tools.StatusOK || !strings.Contains(r.Output, "WATCH") {
		t.Errorf("tell_agent by id = %+v, want it done, to WATCH", r)
	}
	if r := call(t, f, "tell_agent", tellWatch); r.Status == tools.StatusOK {
		t.Errorf("control: tell_agent by name = %+v, want it to need the list", r)
	}
}

// TestAMessageKeptIsNotToldAsDelivered fails if the voice, or the card on
// the page, does not say that Dispatch keeps a message its agent does not
// have yet. The control: one that was delivered.
func TestAMessageKeptIsNotToldAsDelivered(t *testing.T) {
	for state, waits := range map[string]bool{"queued": true, "pending": true, "sent": false} {
		s := newStandIn()
		s.delivery = state
		f := testFunctions(t, s)
		var n *Note
		remove := f.Listen(func(x *Note) bool { n = x; return true })
		r := call(t, f, "tell_agent", tellWatch)
		remove()
		if r.Status != tools.StatusOK || strings.Contains(r.Output, "not_delivered_yet") != waits || strings.Contains(r.Output, `"delivery":"delivered"`) == waits {
			t.Errorf("%s: tell_agent = %+v, want it to say that it waits: %v", state, r, waits)
		}
		if n == nil || (n.Waits != "") != waits {
			t.Errorf("%s: the card is %+v, want it to say that it waits: %v", state, n, waits)
		}
	}
}

// TestTwoUndosTakeBackTwoWrites fails if two undos at the same time take
// back the same write.
func TestTwoUndosTakeBackTwoWrites(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	for range 2 {
		call(t, f, "comment", `{"issue":"ISSUE-1","body":"Hi."}`)
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { call(t, f, "undo", `{}`) })
	}
	wg.Wait()
	var deleted []string
	for _, w := range s.took() {
		if w.Method == http.MethodDelete {
			deleted = append(deleted, w.Path)
		}
	}
	slices.Sort(deleted)
	if !slices.Equal(deleted, []string{"/comments/comment-1", "/comments/comment-2"}) {
		t.Errorf("deleted %q, want each comment once", deleted)
	}
}

// TestTheVerdictIsWhatSamiSaid fails if the words for one answer to an
// approval give the other.
func TestTheVerdictIsWhatSamiSaid(t *testing.T) {
	a := newStandIn().asks[1]
	for said, want := range map[string]string{"Approve": "Approve", "yes": "Approve", "request changes": "Request changes", "reject": "Request changes", "approve the changes": ""} {
		if got, _ := verdict(&a, said); got != want {
			t.Errorf("%q gives %q, want %q", said, got, want)
		}
	}
}

// TestRoutesAreFoundByWords fails if dispatch_routes does not find, among
// Dispatch's own, the route that the words describe, or lists one with none of
// them. A short word is one of them only as a word of its own: "PR" is not in
// "priority".
func TestRoutesAreFoundByWords(t *testing.T) {
	f := testFunctions(t, newStandIn())
	for _, query := range []string{"change an issue's status", "change an issue's priority"} {
		r := call(t, f, "dispatch_routes", `{"query":"`+query+`"}`)
		var out struct{ Routes []route }
		if err := json.Unmarshal([]byte(r.Output), &out); err != nil {
			t.Fatal(err)
		}
		found := func(method, path string) bool {
			return slices.ContainsFunc(out.Routes, func(r route) bool { return r.Method == method && r.Path == path })
		}
		if !found("PATCH", "/api/v2/issues/{key}") || found("GET", "/api/v2/people") {
			t.Errorf("%s: dispatch_routes = %+v, want the change of an issue and not the users", query, r)
		}
	}
	const link = `{"routes":[{"method":"POST","path":"/api/v2/links","description":"Link a PR to an issue."}]}`
	f.mu.Lock()
	f.routes = append(f.routes, route{Method: "POST", Path: "/api/v2/links", Description: "Link a PR to an issue."})
	f.mu.Unlock()
	if r := call(t, f, "dispatch_routes", `{"query":"PR"}`); r.Output != link {
		t.Errorf("PR: dispatch_routes = %+v, want the one route that names it, and none that names only a priority", r)
	}
}

// TestTheVoiceHasOnlyTheFunctionsNamed fails if a function that the
// configuration does not name is declared or runs, or if a name with no
// function is not reported. Names of both function sets are in it.
func TestTheVoiceHasOnlyTheFunctionsNamed(t *testing.T) {
	s := newStandIn()
	for _, tc := range []struct{ names, declared, missing []string }{
		{[]string{"inbox", "dispatch_read", "no_such"}, []string{"dispatch_read", "inbox"}, []string{"no_such"}},
		{[]string{"inbox"}, []string{"inbox"}, nil},
		{nil, nil, nil},
	} {
		f := testFunctions(t, s)
		if n := len(f.Functions()); n < 15 {
			t.Fatalf("control: %d functions are declared before any is left out", n)
		}
		missing := f.Only(tc.names)
		var declared []string
		for _, fn := range f.Functions() {
			declared = append(declared, fn.Name)
		}
		if !slices.Equal(declared, tc.declared) || !slices.Equal(missing, tc.missing) {
			t.Errorf("%q declares %q and misses %q", tc.names, declared, missing)
		}
		if r := call(t, f, "comment", `{"issue":"ISSUE-1","body":"No."}`); r.Status != tools.StatusError || len(s.took()) > 0 {
			t.Errorf("%q: comment = %+v, want no such function", tc.names, r)
		}
	}
}

// TestTheFunctionsFitEveryThinkModel fails if a function's parameters use a
// JSON Schema keyword that a google think model cannot carry: Deepgram
// would be given no Settings at all.
func TestTheFunctionsFitEveryThinkModel(t *testing.T) {
	keywords := dgagent.GeminiKeywords()
	f := testFunctions(t, newStandIn())
	f.cfg.GitHub = NewGitHub("", func(string) (string, error) { return "token", nil }, nil, nil)
	f.register()
	functions := f.Functions()
	if len(functions) < 15 {
		t.Fatalf("control: only %d functions are declared", len(functions))
	}
	for _, fn := range functions {
		var schema map[string]any
		if err := json.Unmarshal(fn.Parameters, &schema); err != nil {
			t.Fatalf("%s: %v", fn.Name, err)
		}
		all := []map[string]any{schema}
		for _, p := range schema["properties"].(map[string]any) {
			all = append(all, p.(map[string]any))
		}
		for _, s := range all {
			for k := range s {
				if !slices.Contains(keywords, k) {
					t.Errorf("%s's parameters use %q", fn.Name, k)
				}
			}
		}
	}
}

// TestMatchOptionsTakesWhatSamiSays fails if an option said as a number, a
// number word, its label or the one start of it does not resolve to its
// label, or if words that negate a label do.
func TestMatchOptionsTakesWhatSamiSays(t *testing.T) {
	options := []Option{{Label: "Ship it now (recommended)"}, {Label: "Ship it later"}, {Label: "Cancel"}}
	for said, want := range map[string]string{"1": options[0].Label, "option two": options[1].Label, "Cancel": "Cancel", "ship it later": options[1].Label, "ship it": "", "do not cancel": "", "4": ""} {
		got, err := matchOptions(options, said)
		if want == "" && err == nil || want != "" && (err != nil || len(got) != 1 || got[0] != want) {
			t.Errorf("%q chose %q, %v; want %q", said, got, err, want)
		}
	}
}
