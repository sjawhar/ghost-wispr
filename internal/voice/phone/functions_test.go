package phone

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// standIn is a stand-in Dispatch: an Inbox of asks it can reorder and edit,
// and a record of the answers it took. An answer whose expected_edited_at is
// not the ask's edited_at is refused with 409 ASK_EDITED, and one on an ask
// not open with 409 ASK_CLOSED, as Dispatch refuses them; a taken answer
// comes back as the ask, answered.
type standIn struct {
	mu       sync.Mutex
	asks     []Ask
	answers  []answerPost
	comments int
	deleted  []string // comment ids deleted
	messages int
	delivery string // the state a message's delivery settles as; "" is sent
	// noReceipt answers a taken answer with {} instead of the ask.
	noReceipt bool
	// commentStatus, when set, is the status a comment is refused with.
	commentStatus int
}

type answerPost struct {
	Ask      string
	Selected []string `json:"selected"`
	Text     string   `json:"text"`
	Expected *string  `json:"expected_edited_at"`
}

func newStandIn() *standIn {
	return &standIn{asks: []Ask{
		{ID: "ask-1", IssueKey: "ISSUE-1", Kind: "question", Question: "Cut the hosted query service?", WaitingOn: "human", EditedAt: new("2026-12-30T10:00:00Z"),
			Options: []Option{{ID: "o1", Label: "Keep it one more quarter"}, {ID: "o2", Label: "Cut the hosted query service"}}},
		{ID: "ask-2", IssueKey: "ISSUE-2", Kind: "question", Question: "Ship the release?", WaitingOn: "human", EditedAt: new("2026-12-30T11:00:00Z"),
			Options: []Option{{ID: "o3", Label: "Ship it"}, {ID: "o4", Label: "Wait a week"}}},
		{ID: "ask-3", IssueKey: "ISSUE-3", Kind: "approval", Question: "Approve the spec?", WaitingOn: "human", State: "open", EditedAt: new("2026-12-30T09:00:00Z"),
			Approval: &Approval{ArtifactID: "doc-1", Name: "spec.md", Version: 4, RequestedVersion: 4, Documents: []ApprovalDoc{
				{ArtifactID: "doc-1", Name: "spec.md", Version: 4, RequestedVersion: 4},
				{ArtifactID: "doc-2", Name: "verification.md", Version: 2, RequestedVersion: 2},
			}}},
	}}
}

func (s *standIn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/inbox":
		_ = json.NewEncoder(w).Encode(s.asks)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/asks/"):
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/asks/")
		for i := range s.asks {
			if a := &s.asks[i]; a.ID == id {
				_ = json.NewEncoder(w).Encode(map[string]any{"ask": a, "replies": []any{}})
				return
			}
		}
		http.NotFound(w, r)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/answer"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/asks/"), "/answer")
		var p answerPost
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &p)
		p.Ask = id
		for i := range s.asks {
			a := &s.asks[i]
			if a.ID != id {
				continue
			}
			switch {
			case a.State != "" && a.State != "open":
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"code":"ASK_CLOSED","error":"the ask is closed"}`))
				return
			case p.Expected == nil || a.EditedAt == nil || *p.Expected != *a.EditedAt:
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"code":"ASK_EDITED","error":"the ask was edited"}`))
				return
			}
			s.answers = append(s.answers, p)
			if s.noReceipt {
				_, _ = w.Write([]byte(`{}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "state": "answered", "answer": map[string]any{"selected": p.Selected, "text": p.Text}})
			return
		}
		http.NotFound(w, r)
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/issues/") && strings.HasSuffix(r.URL.Path, "/comments"):
		if s.commentStatus != 0 {
			w.WriteHeader(s.commentStatus)
			_, _ = w.Write([]byte(`{"code":"COMMENT_REFUSED","error":"no"}`))
			return
		}
		s.comments++
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"id":"cm-%d"}`, s.comments)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/comments/"):
		s.deleted = append(s.deleted, strings.TrimPrefix(r.URL.Path, "/api/v1/comments/"))
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/agents/") && strings.HasSuffix(r.URL.Path, "/messages"):
		s.messages++
		state, errText := cmp.Or(s.delivery, "sent"), "null"
		if state == "failed" {
			errText = `"the session is stopped"`
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"id":"msg-%d","deliveries":[{"attempt":1,"state":%q,"error":%s}]}`, s.messages, state, errText)
	default:
		http.NotFound(w, r)
	}
}

// setState sets ask id's state: "answered" closes it, "open" opens it.
func (s *standIn) setState(id, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.asks {
		if s.asks[i].ID == id {
			s.asks[i].State = state
		}
	}
}

// moveVersion posts a new version of an approval ask's second document:
// Dispatch moves the open ask to it, and its edited_at with it
// (docs.moveApprovalAsk).
func (s *standIn) moveVersion(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.asks {
		if a := &s.asks[i]; a.ID == id && a.Approval != nil {
			a.Approval.Documents[1].Version++
			a.Approval.Documents[1].RequestedVersion++
			a.EditedAt = new("2026-12-30T13:00:00Z")
		}
	}
}

func (s *standIn) deletedComments() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.deleted...)
}

func (s *standIn) reorder() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asks[0], s.asks[1] = s.asks[1], s.asks[0]
}

func (s *standIn) edit(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.asks {
		if s.asks[i].ID == id {
			s.asks[i].EditedAt = new("2026-12-30T12:00:00Z")
		}
	}
}

func (s *standIn) taken() []answerPost {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]answerPost(nil), s.answers...)
}

func testFunctions(t *testing.T, s *standIn) *Functions {
	t.Helper()
	return testFunctionsWait(t, s, 200*time.Millisecond)
}

// testFunctionsWait is testFunctions with a queued write waiting wait (and
// two and a half times that with no Arm).
func testFunctionsWait(t *testing.T, s *standIn, wait time.Duration) *Functions {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	audit, err := OpenAudit("", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	f := NewFunctions(FunctionsConfig{Dispatch: NewDispatch(srv.URL, "token", nil), Audit: audit, QueueWait: wait, Logf: t.Logf})
	t.Cleanup(f.Close)
	return f
}

// testFunctionsDecline is testFunctions with decline_ask turned on.
func testFunctionsDecline(t *testing.T, s *standIn) *Functions {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	audit, err := OpenAudit("", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	f := NewFunctions(FunctionsConfig{Dispatch: NewDispatch(srv.URL, "token", nil), Audit: audit, QueueWait: 5 * time.Second, Decline: true, Logf: t.Logf})
	t.Cleanup(f.Close)
	return f
}

func run(t *testing.T, f *Functions, id, name, args string) tools.Result {
	t.Helper()
	return f.Run(context.Background(), &tools.Call{ID: id, Name: name, Args: json.RawMessage(args), Heard: "the words Sami said"})
}

func waitSettled(t *testing.T, f *Functions) Pending {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		items := f.Queue().Items()
		if len(items) > 0 && items[len(items)-1].State != StateQueued && items[len(items)-1].State != StateSending {
			return items[len(items)-1]
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the queued write did not settle: %+v", f.Queue().Items())
	return Pending{}
}

// TestAQueuedAnswerStaysBoundToTheAskSamiHeard fails if an answer queued for
// the first ask is sent to another ask, with another option, or without the
// edit time of the ask as it was read, when the Inbox reorders before it is
// sent. The control: the same flow with the ask edited after it was read is
// refused, and nothing is taken.
func TestAQueuedAnswerStaysBoundToTheAskSamiHeard(t *testing.T) {
	t.Run("an Inbox reorder", func(t *testing.T) {
		s := newStandIn()
		f := testFunctions(t, s)
		if r := run(t, f, "c1", "inbox", `{}`); r.Status != tools.StatusOK || !strings.Contains(r.Output, "a1") {
			t.Fatalf("inbox = %+v", r)
		}
		if r := run(t, f, "c2", "answer_ask", `{"ask":"a1","option":"2"}`); r.Status != tools.StatusOK {
			t.Fatalf("answer_ask = %+v", r)
		}
		s.reorder()
		if r := run(t, f, "c3", "inbox", `{}`); r.Status != tools.StatusOK {
			t.Fatalf("inbox after the reorder = %+v", r)
		}
		if p := waitSettled(t, f); p.State != StateSent {
			t.Fatalf("the answer settled %s: %v", p.State, p.Err)
		}
		got := s.taken()
		if len(got) != 1 || got[0].Ask != "ask-1" || len(got[0].Selected) != 1 || got[0].Selected[0] != "Cut the hosted query service" ||
			got[0].Expected == nil || *got[0].Expected != "2026-12-30T10:00:00Z" {
			t.Fatalf("Dispatch took %+v; want one answer to ask-1, option 2, bound to the edit time read", got)
		}
	})
	t.Run("control: the ask edited after it was read", func(t *testing.T) {
		s := newStandIn()
		f := testFunctions(t, s)
		run(t, f, "c1", "inbox", `{}`)
		s.edit("ask-1")
		r := run(t, f, "c2", "answer_ask", `{"ask":"a1","option":"2"}`)
		if r.Status == tools.StatusOK {
			if p := waitSettled(t, f); p.State == StateSent {
				t.Fatal("an answer to an ask edited after Sami heard it was sent")
			}
		}
		if got := s.taken(); len(got) != 0 {
			t.Fatalf("Dispatch took %+v for an edited ask", got)
		}
	})
	t.Run("undo before the wait sends nothing", func(t *testing.T) {
		s := newStandIn()
		f := testFunctions(t, s)
		run(t, f, "c1", "inbox", `{}`)
		run(t, f, "c2", "answer_ask", `{"ask":"a2","option":"ship it"}`)
		if r := run(t, f, "c3", "undo", `{}`); r.Status != tools.StatusOK {
			t.Fatalf("undo = %+v", r)
		}
		time.Sleep(400 * time.Millisecond)
		if got := s.taken(); len(got) != 0 {
			t.Fatalf("Dispatch took %+v after the undo", got)
		}
	})
}

// TestMatchOptionsTakesWhatSamiSays fails if an option said as a number, a
// number word, its label or the unique start of it does not resolve to its
// label, if an ambiguous start resolves to one, or if words around a label
// or inside it resolve to it: "do not ship it" is not "Ship it" (the
// finding on 61d2dcd, a substring match both ways).
func TestMatchOptionsTakesWhatSamiSays(t *testing.T) {
	options := []Option{{Label: "Keep it one more quarter"}, {Label: "Cut the hosted query service"}, {Label: "Cut the budget"}}
	for said, want := range map[string]string{
		"2":                            "Cut the hosted query service",
		"two":                          "Cut the hosted query service",
		"Keep it one more quarter":     "Keep it one more quarter",
		"keep it":                      "Keep it one more quarter",
		"cut the hosted query service": "Cut the hosted query service",
	} {
		got, err := matchOptions(options, said)
		if err != nil || len(got) != 1 || got[0] != want {
			t.Errorf("matchOptions(%q) = %v, %v; want [%s]", said, got, err, want)
		}
	}
	for _, said := range []string{"cut the", "hosted query", "ke"} {
		if got, err := matchOptions(options, said); err == nil {
			t.Errorf("matchOptions(%q) = %v; want an error", said, got)
		}
	}
	ship := []Option{{Label: "Ship it"}, {Label: "Wait a week"}}
	if got, err := matchOptions(ship, "do not ship it"); err == nil {
		t.Errorf("matchOptions(\"do not ship it\") = %v; want an error, not Ship it", got)
	}
}

// TestAnInboxRefreshDoesNotRebindAnAnswer fails if, after the author edits
// an ask Sami heard and an Inbox read runs, an answer is queued bound to the
// edit he never heard (the finding on 61d2dcd: each Inbox read replaced the
// snapshot an answer is bound to). The control: once read_ask reads the
// ask to him again, the answer is taken, bound to the new edit.
func TestAnInboxRefreshDoesNotRebindAnAnswer(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	run(t, f, "c1", "inbox", `{}`)
	s.edit("ask-1")
	if r := run(t, f, "c2", "inbox", `{}`); !strings.Contains(r.Output, `"changed_since_read":true`) {
		t.Errorf("the refreshed Inbox does not mark the edited ask: %s", r.Output)
	}
	if r := run(t, f, "c3", "answer_ask", `{"ask":"a1","option":"2"}`); r.Status == tools.StatusOK {
		t.Fatalf("an answer was queued on an edit Sami did not hear: %s", r.Output)
	}
	if r := run(t, f, "c4", "read_ask", `{"ask":"a1"}`); r.Status != tools.StatusOK {
		t.Fatalf("read_ask = %+v", r)
	}
	if r := run(t, f, "c5", "answer_ask", `{"ask":"a1","option":"2"}`); r.Status != tools.StatusOK {
		t.Fatalf("control: the answer after read_ask = %+v", r)
	}
	if p := waitSettled(t, f); p.State != StateSent {
		t.Fatalf("control: the answer settled %s: %v", p.State, p.Err)
	}
	if got := s.taken(); len(got) != 1 || got[0].Expected == nil || *got[0].Expected != "2026-12-30T12:00:00Z" {
		t.Fatalf("Dispatch took %+v; want one answer bound to the edit read to Sami", got)
	}
}

// TestACallRunsOnceAndAnEarlyCancelStopsIt fails if a call cancelled after
// the engine gave it but before it ran still queues its write, if a call
// cancelled before it was begun can begin, or if one call id runs twice
// (the finding on 61d2dcd: a cancel before the worker registered was lost,
// and an id could run again once it ended). The control: a call begun and
// run once queues its write once.
func TestACallRunsOnceAndAnEarlyCancelStopsIt(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	ctx := context.Background()
	run(t, f, "c1", "inbox", `{}`)
	if !f.Begin(ctx, "c2") {
		t.Fatal("a new call id was refused")
	}
	if f.Begin(ctx, "c2") {
		t.Error("one call id was begun twice")
	}
	f.Cancel("c2")
	if r := run(t, f, "c2", "answer_ask", `{"ask":"a1","option":"2"}`); r.Status == tools.StatusOK {
		t.Errorf("a call cancelled before it ran was run: %s", r.Output)
	}
	f.Cancel("c3")
	if f.Begin(ctx, "c3") {
		t.Error("a call cancelled before it was begun was begun")
	}
	if n := len(f.Queue().Items()); n != 0 {
		t.Fatalf("%d writes queued by cancelled calls", n)
	}
	if !f.Begin(ctx, "c4") {
		t.Fatal("control: a new call id was refused")
	}
	if r := run(t, f, "c4", "answer_ask", `{"ask":"a1","option":"2"}`); r.Status != tools.StatusOK {
		t.Fatalf("control: answer_ask = %+v", r)
	}
	if r := run(t, f, "c4", "answer_ask", `{"ask":"a1","option":"2"}`); r.Status == tools.StatusOK {
		t.Errorf("one call ran twice: %s", r.Output)
	}
	if n := len(f.Queue().Items()); n != 1 {
		t.Fatalf("%d writes queued, want 1", n)
	}
}

// TestAReviewNamesEveryDocumentAndLeavesOnlyWhileTheAskIsOpen fails if a
// review is queued before read_ask told Sami what it approves, if read_ask
// or the review leaves out a document of the ask (the live Inbox held asks
// with a spec and a verification document), if a review queued on an ask
// that closed before it left is taken, or if one queued before a new
// version of a document is taken (the finding on dabfbb7: the review route
// named no ask, and a re-read before it left could not stop a move between
// the read and the write). The verdict is the ask's own answer, bound to
// its edit time: Dispatch refuses it at once (409 ASK_CLOSED, ASK_EDITED).
// The control: the same review on the open, unmoved ask is taken once, as
// the answer "Approve" bound to the edit time read.
func TestAReviewNamesEveryDocumentAndLeavesOnlyWhileTheAskIsOpen(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	run(t, f, "c1", "inbox", `{}`)
	if r := run(t, f, "c2", "review", `{"ask":"a3","decision":"approve"}`); r.Status == tools.StatusOK {
		t.Errorf("a review was queued before read_ask: %s", r.Output)
	}
	r := run(t, f, "c3", "read_ask", `{"ask":"a3"}`)
	for _, want := range []string{"spec.md", "verification.md"} {
		if !strings.Contains(r.Output, want) {
			t.Errorf("read_ask leaves out %s: %s", want, r.Output)
		}
	}
	// The read counts as told once Sami has heard the speech that carries it.
	f.Heard("The spec asks you to approve spec.md at version 4 and verification.md at version 2.", time.Now())
	r = run(t, f, "c4", "review", `{"ask":"a3","decision":"approve"}`)
	if r.Status != tools.StatusOK || !strings.Contains(r.Output, "spec.md version 4") || !strings.Contains(r.Output, "verification.md version 2") {
		t.Fatalf("review = %+v; want it queued, naming both documents", r)
	}
	s.setState("ask-3", "answered")
	if p := waitSettled(t, f); p.State != StateFailed || !strings.Contains(speakableError(p.Err), "closed") {
		t.Errorf("a review on a closed ask settled %s (%v), want failed as closed", p.State, p.Err)
	}
	if got := s.taken(); len(got) != 0 {
		t.Fatalf("Dispatch took %+v for a closed ask", got)
	}
	s.setState("ask-3", "open")
	if r := run(t, f, "c5", "review", `{"ask":"a3","decision":"approve"}`); r.Status != tools.StatusOK {
		t.Fatalf("control: review = %+v", r)
	}
	if p := waitSettled(t, f); p.State != StateSent {
		t.Fatalf("control: the review settled %s: %v", p.State, p.Err)
	}
	got := s.taken()
	if len(got) != 1 || got[0].Ask != "ask-3" || len(got[0].Selected) != 1 || got[0].Selected[0] != "Approve" ||
		got[0].Expected == nil || *got[0].Expected != "2026-12-30T09:00:00Z" {
		t.Fatalf("Dispatch took %+v; want one answer Approve on ask-3 bound to the edit time read", got)
	}
	if r := run(t, f, "c6", "review", `{"ask":"a3","decision":"approve"}`); r.Status != tools.StatusOK {
		t.Fatalf("review = %+v", r)
	}
	s.moveVersion("ask-3") // verification.md version 3 is posted before it leaves
	if p := waitSettled(t, f); p.State != StateFailed {
		t.Errorf("a review queued before a new version settled %s (%v), want failed", p.State, p.Err)
	}
	if got := s.taken(); len(got) != 1 {
		t.Fatalf("Dispatch took %+v; want only the control's answer", got)
	}
}

// TestAnAnswerWithNoReceiptIsUnknown fails if an answer Dispatch took with
// 2xx but whose body is not the ask answered with the labels sent settles
// sent (the finding on dabfbb7: any 2xx was a receipt). The control: the
// same answer with the receipt settles sent.
func TestAnAnswerWithNoReceiptIsUnknown(t *testing.T) {
	for _, receipt := range []bool{false, true} {
		s := newStandIn()
		s.noReceipt = !receipt
		f := testFunctions(t, s)
		run(t, f, "c1", "inbox", `{}`)
		if r := run(t, f, "c2", "answer_ask", `{"ask":"a1","option":"2"}`); r.Status != tools.StatusOK {
			t.Fatalf("answer_ask = %+v", r)
		}
		want := StateUnknown
		if receipt {
			want = StateSent
		}
		if p := waitSettled(t, f); p.State != want {
			t.Errorf("receipt %t: the answer settled %s (%v), want %s", receipt, p.State, p.Err, want)
		}
	}
}

// TestAWriteMadeAtOnceWithNoClearAnswerIsUnknown fails if a comment whose
// answer was a server error is said to have failed: Dispatch may have made
// it (the finding on dabfbb7: "it did not reach Dispatch"). The control: a
// refusal (4xx) is a failure, nothing made.
func TestAWriteMadeAtOnceWithNoClearAnswerIsUnknown(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   tools.Status
		says   string
	}{
		{http.StatusBadGateway, tools.StatusUnknown, "may or may not"},
		{http.StatusBadRequest, tools.StatusError, "Dispatch refused it"},
	} {
		s := newStandIn()
		s.commentStatus = tc.status
		f := testFunctions(t, s)
		r := run(t, f, "c1", "comment", `{"issue":"ISSUE-1","body":"Hold this one."}`)
		if r.Status != tc.want || !strings.Contains(r.Output, tc.says) {
			t.Errorf("comment answered %d = %+v; want %s saying %q", tc.status, r, tc.want, tc.says)
		}
	}
}

// TestACancelAfterAdmissionUndoesTheWrite fails if a cancel that comes
// before a write is queued lets it be queued, or one that comes after
// leaves it queued (the finding on dabfbb7: the check and the queueing were
// apart, and a cancel after it left the write to send). Both orders, then
// the two raced.
func TestACancelAfterAdmissionUndoesTheWrite(t *testing.T) {
	ctx := context.Background()
	send := func(context.Context) error { return nil }
	t.Run("cancel first", func(t *testing.T) {
		f := testFunctionsWait(t, newStandIn(), 5*time.Second)
		if !f.Begin(ctx, "c1") {
			t.Fatal("a new call id was refused")
		}
		callCtx, why := f.take(ctx, "", "c1")
		if why != "" {
			t.Fatal(why)
		}
		if _, ok := f.Cancel("c1"); ok {
			t.Error("a cancel before the write undid something")
		}
		if _, err := f.queue.Add("answer_ask", "ask-1", "An ask", "option 2", "c1", f.admit(callCtx), send); err == nil {
			t.Error("a write was queued for a call cancelled before it")
		}
		if n := len(f.Queue().Items()); n != 0 {
			t.Fatalf("%d writes queued", n)
		}
	})
	t.Run("cancel after", func(t *testing.T) {
		s := newStandIn()
		f := testFunctionsWait(t, s, 5*time.Second)
		run(t, f, "c1", "inbox", `{}`)
		if !f.Begin(ctx, "c2") {
			t.Fatal("a new call id was refused")
		}
		if r := run(t, f, "c2", "answer_ask", `{"ask":"a1","option":"2"}`); r.Status != tools.StatusOK {
			t.Fatalf("answer_ask = %+v", r)
		}
		p, ok := f.Cancel("c2")
		if !ok || p.Act != "q1" || p.State != StateCancelled {
			t.Fatalf("Cancel after the write was queued = %+v, %t; want q1 cancelled", p, ok)
		}
		if got := f.Queue().Items()[0].State; got != StateCancelled {
			t.Fatalf("the write is %s after the cancel, want cancelled", got)
		}
	})
	t.Run("raced", func(t *testing.T) {
		f := testFunctionsWait(t, newStandIn(), 5*time.Second)
		for i := range 200 {
			id := fmt.Sprint("r", i)
			if !f.Begin(ctx, id) {
				t.Fatal("a new call id was refused")
			}
			callCtx, _ := f.take(ctx, "", id)
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, _ = f.queue.Add("answer_ask", "ask-1", "An ask", "option 2", id, f.admit(callCtx), send)
			}()
			go func() {
				defer wg.Done()
				f.Cancel(id)
			}()
			wg.Wait()
			items := f.Queue().Items()
			for j := range items {
				if items[j].State == StateQueued {
					t.Fatalf("run %d: %s stays queued after its call was cancelled", i, items[j].Act)
				}
			}
		}
	})
}

// TestAReusedIDRunsInANewConversation fails if a call id that one
// conversation ran is refused in the next (the finding on dabfbb7: one
// registry for every conversation refused an engine's reused ids), or if
// one conversation runs an id twice. The control: an ended conversation
// begins nothing.
func TestAReusedIDRunsInANewConversation(t *testing.T) {
	f := testFunctions(t, newStandIn())
	ctx := context.Background()
	call := func() *tools.Call { return &tools.Call{ID: "call-1", Name: "inbox", Args: json.RawMessage(`{}`)} }
	first := f.Conversation()
	if r := first.Run(ctx, call()); r.Status != tools.StatusOK {
		t.Fatalf("the first run = %+v", r)
	}
	if r := first.Run(ctx, call()); r.Status == tools.StatusOK {
		t.Error("one conversation ran an id twice")
	}
	first.End()
	if first.Begin(ctx, "call-2") {
		t.Error("control: an ended conversation began a call")
	}
	second := f.Conversation()
	if r := second.Run(ctx, call()); r.Status != tools.StatusOK {
		t.Fatalf("the id in a new conversation = %+v; want it run", r)
	}
}

// TestShutdownClosesAdmissionThenDrains fails if Close sends the queue
// before a call worker running ends (its write would be left out), if a
// worker starts once Close has begun, or if a write is queued after the
// queue was sent (the finding on dabfbb7: nothing waited for the workers,
// and Add took writes after Flush).
func TestShutdownClosesAdmissionThenDrains(t *testing.T) {
	s := newStandIn()
	f := testFunctionsWait(t, s, 5*time.Second)
	run(t, f, "c1", "inbox", `{}`)
	release := make(chan struct{})
	var mu sync.Mutex
	var queued tools.Result
	if !f.Go(func() {
		<-release
		r := f.Run(context.Background(), &tools.Call{ID: "c2", Name: "answer_ask", Args: json.RawMessage(`{"ask":"a1","option":"2"}`), Heard: "option two"})
		mu.Lock()
		queued = r
		mu.Unlock()
	}) {
		t.Fatal("a worker was refused before Close")
	}
	closed := make(chan struct{})
	go func() {
		f.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("Close returned while a worker ran")
	case <-time.After(200 * time.Millisecond):
	}
	if f.Go(func() {}) {
		t.Error("a worker started after Close began")
	}
	close(release)
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return after the worker ended")
	}
	mu.Lock()
	r := queued
	mu.Unlock()
	if r.Status != tools.StatusOK {
		t.Fatalf("the worker's answer_ask = %+v", r)
	}
	if got := s.taken(); len(got) != 1 {
		t.Fatalf("Dispatch took %+v; want the worker's answer, sent by the flush", got)
	}
	if r := run(t, f, "c3", "answer_ask", `{"ask":"a2","option":"1"}`); r.Status != tools.StatusRefused || !strings.Contains(r.Output, "stopping") {
		t.Errorf("a write after the flush = %+v; want it refused as the voice stops", r)
	}
	if n := len(f.Queue().Items()); n != 1 {
		t.Errorf("%d writes queued, want the worker's alone", n)
	}
}

// TestDeclineIsOffAndSendsNothing fails if decline_ask, off as it is by
// default, queues or sends anything, or does not tell the voice to send
// Sami to Dispatch. The control: turned on, the same call queues a decline.
func TestDeclineIsOffAndSendsNothing(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	run(t, f, "c1", "inbox", `{}`)
	if f.Writes("decline_ask") {
		t.Error("decline_ask, off, is declared as a write")
	}
	r := run(t, f, "c2", "decline_ask", `{"ask":"a1"}`)
	if r.Status != tools.StatusRefused || !strings.Contains(r.Output, "decline it in Dispatch") {
		t.Errorf("decline_ask, off = %+v; want it refused, sending Sami to Dispatch", r)
	}
	if n := len(f.Queue().Items()); n != 0 {
		t.Errorf("%d writes queued by decline_ask, off", n)
	}
	on := testFunctionsDecline(t, newStandIn())
	run(t, on, "c1", "inbox", `{}`)
	if r := run(t, on, "c2", "decline_ask", `{"ask":"a1"}`); r.Status != tools.StatusOK || !on.Writes("decline_ask") {
		t.Fatalf("control: decline_ask, on = %+v; want it queued", r)
	}
	if items := on.Queue().Items(); len(items) != 1 || items[0].Kind != "decline_ask" {
		t.Fatalf("control: queued %+v; want one decline", items)
	}
}

// TestAFailureNoteIsKeptUntilThePageHasIt fails if a failure's note is
// dropped once a listener took it but before the page said it showed it
// (the finding on dabfbb7: a page gone mid-note lost it), or if one the
// page acknowledged comes again. The control: a sent note is not kept.
func TestAFailureNoteIsKeptUntilThePageHasIt(t *testing.T) {
	f := testFunctions(t, newStandIn())
	got := make(chan Note, 8)
	listen := func() func() { return f.Listen(func(n *Note) { got <- *n }) }
	next := func(what string) Note {
		t.Helper()
		select {
		case n := <-got:
			return n
		case <-time.After(2 * time.Second):
			t.Fatalf("no note: %s", what)
			return Note{}
		}
	}
	remove := listen()
	f.note(&Note{Kind: "failed", Title: "An ask", Text: "Dispatch refused it"})
	n := next("the failure")
	if n.ID == "" {
		t.Fatal("a failure's note has no id to acknowledge")
	}
	remove()
	remove = listen()
	if again := next("the failure again, not acknowledged"); again.ID != n.ID {
		t.Fatalf("the next page got %+v; want note %s again", again, n.ID)
	}
	remove()
	f.Ack(n.ID)
	remove = listen()
	f.note(&Note{Kind: "sent", Title: "An ask", Text: "answer option 2"})
	if sent := next("the sent note"); sent.Kind != "sent" || sent.ID != "" {
		t.Fatalf("got %+v; want the sent note, with no id (the failure was acknowledged)", sent)
	}
	remove()
	remove = listen()
	defer remove()
	select {
	case extra := <-got:
		t.Fatalf("got %+v again; want nothing kept", extra)
	case <-time.After(200 * time.Millisecond):
	}
}

// TestUndoTakesBackTheNewestWrite fails if an undo with no act, said after
// a comment, cancels an answer queued before the comment instead (the
// finding on 61d2dcd: a queued write always came first). The control: the
// queued answer stays queued, and the comment is deleted.
func TestUndoTakesBackTheNewestWrite(t *testing.T) {
	s := newStandIn()
	f := testFunctionsWait(t, s, 5*time.Second)
	run(t, f, "c1", "inbox", `{}`)
	if r := run(t, f, "c2", "answer_ask", `{"ask":"a1","option":"2"}`); r.Status != tools.StatusOK {
		t.Fatalf("answer_ask = %+v", r)
	}
	if r := run(t, f, "c3", "comment", `{"issue":"ISSUE-1","body":"Hold this one."}`); r.Status != tools.StatusOK {
		t.Fatalf("comment = %+v", r)
	}
	r := run(t, f, "c4", "undo", `{}`)
	if r.Status != tools.StatusOK || !strings.Contains(r.Output, `"act":"c1"`) {
		t.Errorf("undo = %+v; want the comment, c1, taken back", r)
	}
	if got := s.deletedComments(); len(got) != 1 || got[0] != "cm-1" {
		t.Errorf("Dispatch deleted %v; want the comment cm-1", got)
	}
	if p := f.Queue().Items()[0]; p.State != StateQueued {
		t.Errorf("the answer queued before the comment is %s, want queued", p.State)
	}
	if r := run(t, f, "c5", "undo", `{"act":"c1"}`); r.Status == tools.StatusOK {
		t.Errorf("the comment was taken back twice: %s", r.Output)
	}
}

// TestAMessageSaysNoMoreThanTheRelaySettled fails if a message Dispatch
// could not deliver is reported sent (the finding on 61d2dcd: the delivery
// state was not read), or if a delivered or stored message is reported as
// anything else.
func TestAMessageSaysNoMoreThanTheRelaySettled(t *testing.T) {
	const session = "0000aaaa-1111-2222-3333-444455556666"
	for _, tc := range []struct {
		state, want string
		ok          bool
	}{
		{"failed", "could not reach", false},
		{"queued", "not running now", true},
		{"sent", "delivered", true},
	} {
		s := newStandIn()
		s.delivery = tc.state
		f := testFunctions(t, s)
		r := run(t, f, "m-"+tc.state, "ask_agent", `{"target":"`+session+`","text":"Why the second check?"}`)
		if (r.Status == tools.StatusOK) != tc.ok || !strings.Contains(r.Output, tc.want) {
			t.Errorf("delivery %s: ask_agent = %+v; want ok %t and %q", tc.state, r, tc.ok, tc.want)
		}
	}
}

// TestATokenAnAnswerEchoesNeverLeaves fails if a credential that Dispatch or
// GitHub echoes in an answer or an error reaches what the client returns,
// which goes to the model, the page and the audit log. The control: the
// server did send it.
func TestATokenAnAnswerEchoesNeverLeaves(t *testing.T) {
	const token = "tok-0123456789-synthetic"
	// The token as JSON can spell it: its first letter escaped.
	const escaped = `\u0074ok-0123456789-synthetic`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/inbox":
			_, _ = w.Write([]byte(`[{"id":"ask-1","kind":"question","waiting_on":"human","question":"Is ` + token + ` yours?"}]`))
			return
		case "/api/v1/asks/ask-2":
			_, _ = w.Write([]byte(`{"ask":{"id":"ask-2","kind":"question","question":"Is ` + escaped + ` yours?"},"replies":[]}`))
			return
		case "/api/v1/asks/ask-3":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":"BAD_TOKEN","message":"the token ` + escaped + ` is not valid"}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":"BAD_TOKEN","message":"the token ` + token + ` is not valid"}`))
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/x")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(raw), token) {
		t.Fatal("control: the server does not echo the token")
	}
	d := NewDispatch(srv.URL, token, nil)
	asks, err := d.Inbox(context.Background())
	if err != nil || len(asks) != 1 || strings.Contains(asks[0].Question, token) || !strings.Contains(asks[0].Question, redacted) {
		t.Errorf("Inbox = %+v, %v; want the token redacted", asks, err)
	}
	if _, err := d.ReadAsk(context.Background(), "ask-1"); err == nil || strings.Contains(err.Error(), token) {
		t.Errorf("ReadAsk's error = %v; want one without the token", err)
	}
	// The escaped token: the bytes do not hold it, the decoded text does.
	resp, err = http.Get(srv.URL + "/api/v1/asks/ask-2")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	var decoded struct {
		Ask struct {
			Question string `json:"question"`
		} `json:"ask"`
	}
	if strings.Contains(string(raw), token) || json.Unmarshal(raw, &decoded) != nil || !strings.Contains(decoded.Ask.Question, token) {
		t.Fatal("control: the server does not send the token escaped")
	}
	if a, err := d.ReadAsk(context.Background(), "ask-2"); err != nil || strings.Contains(a.Question, token) || !strings.Contains(a.Question, redacted) {
		t.Errorf("ReadAsk of an escaped token = %+v, %v; want it redacted", a, err)
	}
	if _, err := d.ReadAsk(context.Background(), "ask-3"); err == nil || strings.Contains(err.Error(), token) {
		t.Errorf("ReadAsk's error with an escaped token = %v; want one without the token", err)
	}
	g := NewGitHub(srv.URL, token, nil, nil)
	if _, err := g.File(context.Background(), "o/r", "README.md", "", 100); err == nil || strings.Contains(err.Error(), token) {
		t.Errorf("GitHub's error = %v; want one without the token", err)
	}
}

// TestAPullSaysWhenReviewsOrChecksCouldNotBeRead fails if a pull request
// whose reviews or checks GitHub refused reads as one with no reviews and
// no failing checks (the finding on 61d2dcd), or if a cut list of checks
// is not marked partial. The control: answered reads mark nothing.
func TestAPullSaysWhenReviewsOrChecksCouldNotBeRead(t *testing.T) {
	var refuse atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/7":
			_, _ = w.Write([]byte(`{"title":"A change","state":"open","head":{"sha":"abc1234"}}`))
		case "/repos/o/r/pulls/7/reviews":
			if refuse.Load() {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`[{"user":{"login":"kim"},"state":"APPROVED","body":"Fine."}]`))
		case "/repos/o/r/commits/abc1234/check-runs":
			if refuse.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"total_count":150,"check_runs":[{"id":1,"name":"go","status":"completed","conclusion":"success"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	g := NewGitHub(srv.URL, "", nil, nil)
	refuse.Store(true)
	s, err := g.Pull(context.Background(), "o/r", 7)
	if err != nil || s.ReviewsUnavailable == "" || s.Checks.Unavailable == "" {
		t.Errorf("Pull with reviews and checks refused = %+v, %v; want both marked unavailable", s, err)
	}
	refuse.Store(false)
	s, err = g.Pull(context.Background(), "o/r", 7)
	if err != nil || s.ReviewsUnavailable != "" || s.Checks.Unavailable != "" || len(s.Reviews) != 1 || s.Checks.Passed != 1 || !s.Checks.Partial {
		t.Errorf("control: Pull = %+v, %v; want one review, one check passed of a partial list", s, err)
	}
}
