package phone

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
	ID     string `json:"id"`
	Author Author `json:"author"`
}

// standIn is a Dispatch the tests drive: an Inbox of two asks, three agent
// sessions, and every write it was sent.
type standIn struct {
	mu       sync.Mutex
	asks     []Ask
	comments map[string]standInComment
	writes   []write
	replies  []ConversationReply // of agents, to each message
	// fail, when set, answers a write in the place of the stand-in, and
	// reports whether it did.
	fail func(w http.ResponseWriter, r *http.Request) bool
	// delivery is the state of each message's delivery, "" for sent.
	delivery string
	// noAgents has the list of agents fail.
	noAgents bool
	// beforeRead, when set, runs as something is read, before the answer.
	beforeRead func(path string)
	// hold, when set, is waited on by each write before it is taken.
	hold chan struct{}
}

func newStandIn() *standIn {
	text := "2026-12-30T10:00:00Z"
	return &standIn{asks: []Ask{
		{ID: "ask-0001", IssueKey: "ISSUE-1", Kind: "question", Question: "How do we serve queries?", EditedAt: &text, WaitingOn: "human", State: "open",
			Issue: &IssueRef{Key: "ISSUE-1", Title: "Hosted queries"}, Options: []Option{{ID: "o1", Label: "Keep the hosted query service"}, {ID: "o2", Label: "Cut the hosted query service"}}},
		{ID: "ask-0002", IssueKey: "ISSUE-2", Kind: "approval", Question: "Approve the release plan.", EditedAt: &text, WaitingOn: "human", State: "open",
			Issue: &IssueRef{Key: "ISSUE-2", Title: "Release plan"}, Options: []Option{{ID: "o1", Label: "Approve"}, {ID: "o2", Label: "Request changes"}}},
	}}
}

func (s *standIn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v1")
	s.mu.Lock()
	before := s.beforeRead
	s.mu.Unlock()
	if before != nil && r.Method == http.MethodGet {
		before(path)
	}
	out := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	if r.Method == http.MethodGet {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch {
		case path == "/inbox" || path == "/asks":
			out(s.asks)
		case path == "/people":
			out([]Person{{Name: "Kim Example", Email: "kim@example.test"}, {Email: "lee@example.test"}})
		case path == "/agents" && s.noAgents:
			w.WriteHeader(http.StatusBadGateway)
		case path == "/agents":
			out([]Agent{
				{SessionID: "11111111-aaaa-bbbb-cccc-000000000001", Title: "WATCH: oversee the fleet", State: "live", LastActivity: "2027-01-01T10:00:00Z"},
				{SessionID: "11111111-aaaa-bbbb-cccc-000000000002", Title: "BUILD: service", State: "live", LastActivity: "2027-01-01T11:00:00Z"},
				{SessionID: "11111111-aaaa-bbbb-cccc-000000000003", Title: "BUILD: site", State: "live", LastActivity: "2027-01-01T09:00:00Z"},
				{SessionID: "11111111-aaaa-bbbb-cccc-000000000004", Title: "Legion tester · ISSUE-9", State: "live", LastActivity: "2027-01-01T12:00:00Z"},
			})
		case strings.HasPrefix(path, "/asks/"):
			for i := range s.asks {
				if s.asks[i].ID == strings.TrimPrefix(path, "/asks/") {
					out(s.asks[i])
					return
				}
			}
			http.NotFound(w, r)
		case strings.HasPrefix(path, "/api/v2/comments/"):
			if comment, ok := s.comments[strings.TrimPrefix(path, "/api/v2/comments/")]; ok {
				out(comment)
				return
			}
			http.NotFound(w, r)
		case strings.HasPrefix(path, "/messages/"):
			out(map[string]any{"replies": s.replies})
		case path == "":
			out(map[string]any{"routes": []route{{Method: "POST", Path: "/api/v1/issues/{key}/status-change", Description: "Write the status of an issue."},
				{Method: "GET", Path: "/api/v1/people", Description: "List the people."}}})
		default:
			http.NotFound(w, r)
		}
		return
	}
	body, _ := io.ReadAll(r.Body)
	got := write{Method: r.Method, Path: path}
	_ = json.Unmarshal(body, &got.Body)
	s.mu.Lock()
	hold, fail := s.hold, s.fail
	s.mu.Unlock()
	if hold != nil {
		<-hold
	}
	if fail != nil && fail(w, r) {
		return
	}
	if r.Method == http.MethodPost && (path == "/issues" || strings.HasPrefix(path, "/issues/") &&
		(strings.HasSuffix(path, "/comments") || strings.HasSuffix(path, "/messages") || strings.HasSuffix(path, "/status-change"))) {
		actor, _ := got.Body["actor"].(map[string]any)
		id, _ := actor["id"].(string)
		if actor["kind"] != "session" || strings.TrimSpace(id) == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"code":"ACTOR_KIND","error":"bearer callers require actor.kind session"}`)
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Method == http.MethodDelete && strings.HasPrefix(path, "/comments/") {
		for i, original := range s.writes {
			if original.Method != http.MethodPost || !strings.HasSuffix(original.Path, "/comments") || path != fmt.Sprintf("/comments/comment-%d", i+1) {
				continue
			}
			author, _ := original.Body["actor"].(map[string]any)
			actor, _ := got.Body["actor"].(map[string]any)
			if author["kind"] != actor["kind"] || author["id"] != actor["id"] {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"code":"NOT_AUTHOR","error":"only the comment author may delete it"}`)
				return
			}
			break
		}
	}
	if strings.HasSuffix(path, "/answer") {
		for i := range s.asks {
			a := &s.asks[i]
			if !strings.Contains(path, a.ID) {
				continue
			}
			code := ""
			switch at := got.Body["expected_answer_at"]; {
			case *a.EditedAt != got.Body["expected_edited_at"]:
				code = "ASK_EDITED"
			case a.Answer != nil && at == nil:
				code = "ASK_CLOSED"
			case a.Answer != nil && at != *a.Answer.At:
				code = "ASK_ANSWER_CHANGED"
			}
			if code != "" {
				w.WriteHeader(http.StatusConflict)
				_, _ = fmt.Fprintf(w, `{"code":%q,"error":"no"}`, code)
				return
			}
			at := fmt.Sprintf("2027-01-01T10:00:%02dZ", len(s.writes))
			a.State, a.Answer = "answered", &AskAnswer{At: &at}
		}
	}
	if r.Method == http.MethodPost && strings.HasSuffix(path, "/comments") {
		got.Recipients = s.commentRecipients(got.Body)
	}
	s.writes = append(s.writes, got)
	n := len(s.writes)
	switch {
	case strings.HasSuffix(path, "/answer"):
		out(map[string]any{"id": strings.Split(path, "/")[2], "state": "answered", "answer": map[string]any{"selected": got.Body["selected"], "text": cmp.Or(got.Body["text"], any(nil))}})
	case strings.HasSuffix(path, "/messages"):
		out(map[string]any{"id": fmt.Sprintf("msg-%d", n), "deliveries": []map[string]any{{"attempt": 1, "state": cmp.Or(s.delivery, "sent"), "error": "no such session"}}})
	case strings.HasSuffix(path, "/comments"):
		out(map[string]any{"id": fmt.Sprintf("comment-%d", n), "body": got.Body["body"]})
	case path == "/issues":
		project, _ := got.Body["project"].(string)
		out(map[string]any{"key": project + "-7", "route": nil, "assignee": nil})
	default:
		out(map[string]any{"ok": true})
	}
}

func (s *standIn) commentRecipients(body map[string]any) []string {
	var recipients []string
	askID, _ := body["ask_id"].(string)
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
