package phone

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// write is one write the stand-in Dispatch took.
type write struct {
	Method, Path string
	Body         map[string]any
	Recipients   []string
}

type standInComment struct {
	ID       string `json:"id"`
	IssueKey string `json:"issue_key"`
	Author   Author `json:"author"`
}

// standInAct is a decision on an ask, as GET /answers lists it. The newest one
// of an ask is its current one.
type standInAct struct {
	ID       string   `json:"id"`
	AskID    string   `json:"ask_id"`
	Outcome  string   `json:"outcome"`
	Selected []string `json:"selected"`
	Text     *string  `json:"text"`
	Ask      struct {
		Current bool `json:"current"`
	} `json:"ask"`
}

// standIn is a Dispatch the tests drive: an Inbox of two asks, four agent
// sessions, and every write it was sent. As the real one, it serves no address
// outside /api/v2 and refuses a query key that a route does not declare.
type standIn struct {
	mu       sync.Mutex
	asks     []Ask
	comments map[string]standInComment
	writes   []write
	replies  []ConversationReply // of agents, to each message
	acts     []standInAct        // the decisions on the asks, the newest last
	// fail, when set, answers a write in the place of the stand-in, and
	// reports whether it did.
	fail func(w http.ResponseWriter, r *http.Request) bool
	// delivery is the state of each message's delivery, "" for sent.
	delivery string
	// noAgents has the list of agents fail.
	noAgents bool
	// noReplies, when set, runs as the replies to a message are read, and has
	// the read refused.
	noReplies func()
	// beforeRead, when set, runs as something is read, before the answer.
	beforeRead func(path string)
	// hold, when set, is waited on by each write before it is taken.
	hold chan struct{}
}

// servedWrites are the writes of /api/v2 that the phone makes.
var servedWrites = regexp.MustCompile(`^(POST /(issues|comments|answers)|PATCH /(issues|comments)/[\w-]+|DELETE /comments/[\w-]+)$`)

func newStandIn() *standIn {
	text := "2026-12-30T10:00:00Z"
	return &standIn{asks: []Ask{
		{ID: "ask-0001", IssueKey: "ISSUE-1", Kind: "question", Question: "How do we serve queries?", EditedAt: &text, WaitingOn: "human", State: "open",
			Issue: &IssueRef{Key: "ISSUE-1", Title: "Hosted queries"}, Options: []Option{{ID: "o1", Label: "Keep the hosted query service"}, {ID: "o2", Label: "Cut the hosted query service"}}},
		{ID: "ask-0002", IssueKey: "ISSUE-2", Kind: "approval", Question: "Approve the release plan.", EditedAt: &text, WaitingOn: "human", State: "open",
			Issue: &IssueRef{Key: "ISSUE-2", Title: "Release plan"}, Options: []Option{{ID: "o1", Label: "Approve"}, {ID: "o2", Label: "Request changes"}},
			Approval: &Approval{ArtifactID: "doc-0001", Name: "spec.md", Version: 3, Documents: []ApprovalDoc{{ArtifactID: "doc-0001", Name: "spec.md", Version: 3}, {ArtifactID: "doc-0002", Name: "verification.md", Version: 1}}}},
	}}
}

func (s *standIn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path, ok := strings.CutPrefix(r.URL.Path, "/api/v2")
	if !ok {
		refuse(w, http.StatusGone, "API_V1_ENDED")
		return
	}
	s.mu.Lock()
	before := s.beforeRead
	s.mu.Unlock()
	if before != nil && r.Method == http.MethodGet {
		before(path)
	}
	out := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	// list answers rows as the only page of a list.
	list := func(rows ...any) {
		out(map[string]any{"items": rows, "total": len(rows), "limit": 200, "offset": 0})
	}
	if r.Method == http.MethodGet {
		declared := map[string][]string{"/me/inbox": {"waiting_on", "type"}, "/people": {"limit", "page_token"}, "/agents": {"limit", "after"}, "/answers": {"ask"}}[path]
		if strings.HasPrefix(path, "/asks/") {
			declared = []string{"include"}
		}
		for key := range r.URL.Query() {
			if !slices.Contains(declared, key) {
				refuse(w, http.StatusBadRequest, "QUERY_KEY_UNKNOWN")
				return
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		switch {
		case path == "/me/inbox":
			var rows []any
			for i := range s.asks {
				rows = append(rows, map[string]any{"kind": "ask", "type": s.asks[i].Kind, "ask": withThread(&s.asks[i])})
			}
			list(rows...)
		case path == "/answers":
			var rows []any
			for i, act := range slices.Backward(s.acts) {
				if act.AskID == r.URL.Query().Get("ask") {
					act.Ask.Current = s.current(act.AskID) == i
					rows = append(rows, act)
				}
			}
			list(rows...)
		case path == "/people":
			list(map[string]any{"email": "kim@example.test", "name": "Kim Example"}, map[string]any{"email": "lee@example.test", "name": nil})
		case path == "/agents" && s.noAgents:
			w.WriteHeader(http.StatusBadGateway)
		case path == "/agents":
			list(Agent{SessionID: "11111111-aaaa-bbbb-cccc-000000000001", Title: "WATCH: oversee the fleet", State: "live", LastActivity: "2027-01-01T10:00:00Z"},
				Agent{SessionID: "11111111-aaaa-bbbb-cccc-000000000002", Title: "BUILD: service", State: "live", LastActivity: "2027-01-01T11:00:00Z"},
				Agent{SessionID: "11111111-aaaa-bbbb-cccc-000000000003", Title: "BUILD: site", State: "live", LastActivity: "2027-01-01T09:00:00Z"},
				Agent{SessionID: "11111111-aaaa-bbbb-cccc-000000000004", Title: "Legion tester · ISSUE-9", State: "live", LastActivity: "2027-01-01T12:00:00Z"})
		case strings.HasPrefix(path, "/asks/"):
			for i := range s.asks {
				if s.asks[i].ID == strings.TrimPrefix(path, "/asks/") {
					if r.URL.Query().Get("include") == "thread" {
						out(withThread(&s.asks[i]))
					} else {
						out(s.asks[i])
					}
					return
				}
			}
			refuse(w, http.StatusNotFound, "ASK_NOT_FOUND")
		case strings.HasPrefix(path, "/comments/") && s.noReplies != nil:
			s.noReplies()
			refuse(w, http.StatusGone, "API_V1_ENDED")
		case strings.HasPrefix(path, "/comments/"):
			id := strings.TrimPrefix(path, "/comments/")
			if comment, ok := s.comments[id]; ok {
				out(comment)
				return
			}
			thread := map[string]any{"id": id, "replies": append([]ConversationReply{}, s.replies...)}
			if r.URL.Query().Get("include") == "deliveries" {
				thread["deliveries"] = []map[string]any{{"id": "d1", "target": "session:s", "attempts": []map[string]any{{"attempt": 1, "state": cmp.Or(s.delivery, "sent"), "error": "no such session"}}}}
			}
			out(thread)
		case path == "":
			recorded(w, "routes.json")
		default:
			refuse(w, http.StatusNotFound, "NO_ROUTE")
		}
		return
	}
	body, _ := io.ReadAll(r.Body)
	got := write{Method: r.Method, Path: path}
	_ = json.Unmarshal(body, &got.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	s.mu.Lock()
	hold, fail := s.hold, s.fail
	s.mu.Unlock()
	if hold != nil {
		<-hold
	}
	if fail != nil && fail(w, r) {
		return
	}
	toAgent := path == "/comments" && (got.Body["agent"] != nil || strings.HasPrefix(fmt.Sprint(got.Body["reply_to"]), "msg-"))
	if (strings.HasPrefix(path, "/issues") || path == "/comments" && !toAgent) && (r.Method == http.MethodPost || r.Method == http.MethodPatch) {
		actor, _ := got.Body["actor"].(map[string]any)
		id, _ := actor["id"].(string)
		if actor["kind"] != "session" || strings.TrimSpace(id) == "" {
			refuse(w, http.StatusBadRequest, "ACTOR_KIND")
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !servedWrites.MatchString(r.Method + " " + path) {
		refuse(w, http.StatusNotFound, "NO_ROUTE")
		return
	}
	if r.Method == http.MethodDelete && strings.HasPrefix(path, "/comments/") {
		for i, original := range s.writes {
			if original.Method != http.MethodPost || original.Path != "/comments" || path != fmt.Sprintf("/comments/comment-%d", i+1) {
				continue
			}
			author, _ := original.Body["actor"].(map[string]any)
			actor, _ := got.Body["actor"].(map[string]any)
			if author["kind"] != actor["kind"] || author["id"] != actor["id"] {
				refuse(w, http.StatusForbidden, "NOT_AUTHOR")
				return
			}
			break
		}
	}
	var act standInAct
	if path == "/answers" {
		var status int
		var code string
		if act, status, code = s.decide(got.Body); code != "" {
			refuse(w, status, code)
			return
		}
	}
	if path == "/comments" {
		places := 0
		for _, place := range []string{"issue", "artifact", "agent", "reply_to", "ask"} {
			if _, named := got.Body[place]; named {
				places++
			}
		}
		if places != 1 {
			refuse(w, http.StatusBadRequest, "INVALID_INPUT")
			return
		}
		got.Recipients = s.commentRecipients(got.Body)
	}
	s.writes = append(s.writes, got)
	n := len(s.writes)
	switch {
	case path == "/answers":
		w.WriteHeader(http.StatusCreated)
		out(act)
	case toAgent:
		// Dispatch answers before it has tried to deliver the text.
		out(map[string]any{"id": fmt.Sprintf("msg-%d", n), "deliveries": []map[string]any{{"id": "d1", "target": "session:s", "attempts": []map[string]any{{"attempt": 1, "state": "pending"}}}}})
	case path == "/comments":
		out(map[string]any{"id": fmt.Sprintf("comment-%d", n), "body": got.Body["body"]})
	case path == "/issues":
		project, _ := got.Body["project"].(string)
		out(map[string]any{"key": project + "-7", "route": nil, "assignee": nil})
	default:
		out(map[string]any{"ok": true})
	}
}

// current is the place in acts of the one that counts for ask id, or -1.
func (s *standIn) current(id string) int {
	for i, act := range slices.Backward(s.acts) {
		if act.AskID == id {
			return i
		}
	}
	return -1
}

// decide takes a decision on an ask as POST /answers does, or refuses it.
func (s *standIn) decide(body map[string]any) (act standInAct, status int, code string) {
	invalid := func() (standInAct, int, string) { return act, http.StatusBadRequest, "INVALID_INPUT" }
	id, _ := body["ask"].(string)
	i := slices.IndexFunc(s.asks, func(a Ask) bool { return a.ID == id }) //nolint:gocritic // IndexFunc gives each ask as a value.
	if i < 0 {
		return act, http.StatusNotFound, "ASK_NOT_FOUND"
	}
	a := &s.asks[i]
	outcome, _ := body["outcome"].(string)
	takes := map[string][]string{"answered": {"selected", "text"}, "declined": {"reason"}, "approved": {"reason", "artifacts"}, "changes_requested": {"reason", "artifacts"}}[outcome]
	if takes == nil || (a.Kind == "approval") != slices.Contains(takes, "artifacts") {
		return invalid()
	}
	for _, member := range []string{"selected", "text", "reason", "artifacts"} {
		value, sent := body[member]
		if sent && (value == nil || !slices.Contains(takes, member)) {
			return invalid()
		}
	}
	editedAt, sent := body["expected_edited_at"]
	if !sent {
		return act, http.StatusPreconditionRequired, "PRECONDITION_REQUIRED"
	}
	selected, _ := body["selected"].([]any)
	for _, label := range selected {
		name, _ := label.(string)
		if !slices.ContainsFunc(a.Options, func(o Option) bool { return o.Label == name }) {
			return invalid()
		}
		act.Selected = append(act.Selected, name)
	}
	text, _ := cmp.Or(body["text"], body["reason"]).(string)
	artifacts, named := body["artifacts"].([]any)
	replaces, corrects := body["replaces"].(string)
	if outcome == "answered" && len(selected) == 0 && text == "" || outcome == "changes_requested" && text == "" ||
		a.Kind == "approval" && named == corrects {
		return invalid()
	}
	current := s.current(id)
	switch {
	case corrects && !slices.ContainsFunc(s.acts, func(act standInAct) bool { return act.ID == replaces }):
		return act, http.StatusNotFound, "ANSWER_NOT_FOUND"
	case current >= 0 && s.acts[current].Outcome == "declined":
		return act, http.StatusConflict, "ASK_RESOLVED"
	case editedAt != *a.EditedAt:
		return act, http.StatusConflict, "ASK_EDITED"
	case current >= 0 && !corrects:
		return act, http.StatusConflict, "ASK_ANSWERED"
	case corrects && s.acts[current].ID != replaces:
		return act, http.StatusConflict, "ASK_ANSWER_CHANGED"
	}
	if named {
		var documents []any
		for _, d := range a.Approval.Docs() {
			documents = append(documents, map[string]any{"id": d.ArtifactID, "version": float64(d.Version)})
		}
		if !reflect.DeepEqual(artifacts, documents) {
			return act, http.StatusConflict, "APPROVAL_REQUEST_MOVED"
		}
	}
	act.ID, act.AskID, act.Outcome = fmt.Sprintf("48%03d", len(s.acts)), id, outcome
	switch outcome {
	case "approved":
		act.Selected = []string{"Approve"}
	case "changes_requested":
		act.Selected = []string{"Request changes"}
	}
	if text != "" {
		act.Text = &text
	}
	a.State, a.Answer = "answered", &AskAnswer{Selected: act.Selected, Text: act.Text}
	if outcome == "declined" {
		a.State, a.Answer = "resolved", nil
	}
	s.acts = append(s.acts, act)
	return act, 0, ""
}

// withThread is ask a with a thread that nobody replied in.
func withThread(a *Ask) Ask {
	answer := *a
	answer.Thread = &Thread{Replies: []Reply{}}
	return answer
}

// refuse answers a request with a refusal in the form of /api/v2.
func refuse(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"type":"about:blank","title":%q,"status":%d,"detail":"no","code":%q,"error":"no"}`, http.StatusText(status), status, code)
}

// recorded answers with an answer of production, its personal data replaced.
func recorded(w http.ResponseWriter, name string) {
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		panic(err)
	}
	_, _ = w.Write(data)
}

func (s *standIn) commentRecipients(body map[string]any) []string {
	var recipients []string
	askID, _ := body["ask"].(string)
	for i := range s.asks {
		if id := s.asks[i].AuthorSession(); s.asks[i].ID == askID && id != "" {
			recipients = append(recipients, "session:"+id)
		}
	}
	mentions, _ := body["mentions"].([]any)
	for _, mention := range mentions {
		item, _ := mention.(map[string]any)
		target, _ := item["target"].(string)
		if target != "" && !slices.Contains(recipients, target) {
			recipients = append(recipients, target)
		}
	}
	return recipients
}

// took is the writes the stand-in took.
func (s *standIn) took() []write {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.writes)
}

func testFunctions(t *testing.T, s *standIn) *Functions {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	audit, err := OpenAudit("", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	records, err := dispatch.NewClient(srv.URL, "token", nil)
	if err != nil {
		t.Fatal(err)
	}
	f := NewFunctions(&FunctionsConfig{Records: records, Dispatch: NewDispatch(srv.URL, "token", nil), Audit: audit, ReplyPoll: 20 * time.Millisecond, Logf: t.Logf,
		Signature: "(by voice)", NamesProject: func(_ context.Context, _ *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
			return tools.ProjectNamed, nil
		}})
	t.Cleanup(f.Close)
	f.begin("", false) // the calls of call(t, f, …) have no session
	return f
}

func call(t *testing.T, f *Functions, name, args string) tools.Result {
	t.Helper()
	c := &tools.Call{ID: "c", Name: name, Args: json.RawMessage(args), At: time.Now()}
	r := f.Run(t.Context(), c)
	f.Given(c, true, time.Now())
	return r
}
