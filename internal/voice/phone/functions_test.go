package phone

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// standIn is a stand-in Dispatch: an Inbox of asks it can reorder and edit,
// and a record of the answers it took. An answer whose expected_edited_at is
// not the ask's edited_at is refused with 409, as Dispatch refuses it.
type standIn struct {
	mu      sync.Mutex
	asks    []Ask
	answers []answerPost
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
	default:
		http.NotFound(w, r)
	}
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
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	audit, err := OpenAudit("", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	f := NewFunctions(FunctionsConfig{Dispatch: NewDispatch(srv.URL, "token", nil), Audit: audit, QueueWait: 200 * time.Millisecond, Logf: t.Logf})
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
// number word, its label or a unique part of it does not resolve to its
// label, or an ambiguous part resolves to one.
func TestMatchOptionsTakesWhatSamiSays(t *testing.T) {
	options := []Option{{Label: "Keep it one more quarter"}, {Label: "Cut the hosted query service"}, {Label: "Cut the budget"}}
	for said, want := range map[string]string{
		"2":                            "Cut the hosted query service",
		"two":                          "Cut the hosted query service",
		"Keep it one more quarter":     "Keep it one more quarter",
		"hosted query":                 "Cut the hosted query service",
		"cut the hosted query service": "Cut the hosted query service",
	} {
		got, err := matchOptions(options, said)
		if err != nil || len(got) != 1 || got[0] != want {
			t.Errorf("matchOptions(%q) = %v, %v; want [%s]", said, got, err, want)
		}
	}
	if got, err := matchOptions(options, "cut the"); err == nil {
		t.Errorf("matchOptions(\"cut the\") = %v; want an error, two labels hold it", got)
	}
}
