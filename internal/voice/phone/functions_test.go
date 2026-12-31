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
// not the ask's edited_at is refused with 409, as Dispatch refuses it.
type standIn struct {
	mu       sync.Mutex
	asks     []Ask
	answers  []answerPost
	reviews  []string // "artifact v<version> <state>"
	comments int
	deleted  []string // comment ids deleted
	messages int
	delivery string // the state a message's delivery settles as; "" is sent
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
			if a := &s.asks[i]; a.ID == id && (p.Expected == nil || a.EditedAt == nil || *p.Expected != *a.EditedAt) {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"the ask was edited"}`))
				return
			}
		}
		s.answers = append(s.answers, p)
		_, _ = w.Write([]byte(`{}`))
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/artifacts/") && strings.HasSuffix(r.URL.Path, "/reviews"):
		parts := strings.Split(r.URL.Path, "/") // "", api, v1, artifacts, id, versions, n, reviews
		var in struct {
			State string `json:"state"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &in)
		s.reviews = append(s.reviews, parts[4]+" v"+parts[6]+" "+in.State)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/issues/") && strings.HasSuffix(r.URL.Path, "/comments"):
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

func (s *standIn) reviewsTaken() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.reviews...)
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
// with a spec and a verification document), or if a review queued on an
// ask that closed before it left is sent (the finding on 61d2dcd: the
// review route names no ask). The control: the same review on an open ask
// leaves once.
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
	r = run(t, f, "c4", "review", `{"ask":"a3","decision":"approve"}`)
	if r.Status != tools.StatusOK || !strings.Contains(r.Output, "spec.md version 4") || !strings.Contains(r.Output, "verification.md version 2") {
		t.Fatalf("review = %+v; want it queued, naming both documents", r)
	}
	s.setState("ask-3", "answered")
	if p := waitSettled(t, f); p.State != StateFailed {
		t.Errorf("a review on a closed ask settled %s, want failed", p.State)
	}
	if got := s.reviewsTaken(); len(got) != 0 {
		t.Fatalf("Dispatch took %v for a closed ask", got)
	}
	s.setState("ask-3", "open")
	if r := run(t, f, "c5", "review", `{"ask":"a3","decision":"approve"}`); r.Status != tools.StatusOK {
		t.Fatalf("control: review = %+v", r)
	}
	if p := waitSettled(t, f); p.State != StateSent {
		t.Fatalf("control: the review settled %s: %v", p.State, p.Err)
	}
	if got := s.reviewsTaken(); len(got) != 1 || got[0] != "doc-1 v4 approved" {
		t.Fatalf("Dispatch took %v; want one approval of doc-1 version 4", got)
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/inbox" {
			_, _ = w.Write([]byte(`[{"id":"ask-1","kind":"question","waiting_on":"human","question":"Is ` + token + ` yours?"}]`))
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

func TestAReadOnlyVoiceDeclaresAndRunsNoWrite(t *testing.T) {
	declared := func(f *Functions) map[string]bool {
		out := map[string]bool{}
		for _, fn := range f.Functions() {
			out[fn.Name] = true
		}
		return out
	}
	// Control: with writes on, every write is declared.
	on := declared(testFunctions(t, newStandIn()))
	for name := range phoneWrites {
		if !on[name] {
			t.Fatalf("control: %s is not declared with writes on", name)
		}
	}

	s := newStandIn()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	audit, err := OpenAudit("", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	f := NewFunctions(FunctionsConfig{Dispatch: NewDispatch(srv.URL, "token", nil), Audit: audit, QueueWait: 50 * time.Millisecond, ReadOnly: true, Logf: t.Logf})
	t.Cleanup(f.Close)
	got := declared(f)
	for name := range phoneWrites {
		if got[name] {
			t.Errorf("%s is declared on a voice that only reads", name)
		}
	}
	for _, name := range []string{"inbox", "read_ask", "agent_replies"} {
		if !got[name] {
			t.Errorf("%s is not declared on a voice that only reads", name)
		}
	}
	if r := run(t, f, "c1", "inbox", `{}`); r.Status != tools.StatusOK {
		t.Fatalf("inbox = %+v", r)
	}
	r := run(t, f, "c2", "answer_ask", `{"ask":"a1","option":"2"}`)
	if r.Status == tools.StatusOK || !strings.Contains(r.Output, "only reads") {
		t.Errorf("answer_ask on a voice that only reads = %+v; want it refused", r)
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(f.Queue().Items()); n != 0 {
		t.Errorf("%d writes queued on a voice that only reads", n)
	}
	if n := len(s.taken()); n != 0 {
		t.Errorf("%d answers reached Dispatch from a voice that only reads", n)
	}
}
