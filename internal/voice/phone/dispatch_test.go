package phone

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// dispatchAt is a client of a Dispatch that answers with serve.
func dispatchAt(t *testing.T, serve http.HandlerFunc) *Dispatch {
	t.Helper()
	srv := httptest.NewServer(serve)
	t.Cleanup(srv.Close)
	return NewDispatch(srv.URL, "token", nil)
}

// answerOf is the answer of production recorded in testdata/name, its personal
// data replaced.
func answerOf(t *testing.T, name string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	var answer map[string]any
	if err := json.Unmarshal(data, &answer); err != nil {
		t.Fatal(err)
	}
	return answer
}

// TestAListIsWholeOrAnError fails if a list that lacks its rows, or that ends
// before its total, is read as a short list. The control: the same answer as
// it was given is read in full.
func TestAListIsWholeOrAnError(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		answer     map[string]any
		rows       int
		byKey      bool // the last page is the one that is not full
		read       func(*Dispatch) (int, error)
	}{
		{"agents", "/api/v2/agents", answerOf(t, "agents.json"), 2, true, func(d *Dispatch) (int, error) {
			rows, err := d.Agents(t.Context())
			return len(rows), err
		}},
		{"inbox", "/api/v2/me/inbox", answerOf(t, "inbox.json"), 6, false, func(d *Dispatch) (int, error) {
			rows, err := d.Inbox(t.Context())
			return len(rows), err
		}},
		{"routes", "/api/v2", answerOf(t, "routes.json"), 1, false, func(d *Dispatch) (int, error) {
			f := NewFunctions(&FunctionsConfig{Dispatch: d, Logf: t.Logf})
			defer f.Close()
			r := f.dispatchRoutes(t.Context(), &tools.Call{Args: json.RawMessage(`{"query":"everyone who has signed in"}`)})
			if r.Status != tools.StatusOK {
				return 0, fmt.Errorf("dispatch_routes: %+v", r)
			}
			return strings.Count(r.Output, `"/api/v2/people"`), nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer := tc.answer
			d := dispatchAt(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tc.path {
					refuse(w, http.StatusNotFound, "NO_ROUTE")
					return
				}
				if r.URL.Query().Has("offset") {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "total": answer["total"]})
					return
				}
				_ = json.NewEncoder(w).Encode(answer)
			})
			if rows, err := tc.read(d); err != nil || rows != tc.rows {
				t.Fatalf("control: %d rows and %v, want %d", rows, err, tc.rows)
			}
			items := answer["items"].([]any)
			answer["total"] = len(items) + 1
			if rows, err := tc.read(d); err == nil && !tc.byKey {
				t.Errorf("a list that ends before its total gave %d rows and no error", rows)
			}
			answer["total"] = len(items)
			delete(answer, "items")
			if rows, err := tc.read(d); err == nil {
				t.Errorf("an answer without its list gave %d rows and no error", rows)
			}
		})
	}
}

// TestEveryAgentIsRead fails if an agent on a later page is left out, also
// when agents of an earlier page leave and others take their places before the
// later one is read, or if the agents do not come in the order of when they
// were last seen.
func TestEveryAgentIsRead(t *testing.T) {
	const limit = 200
	var agents []Agent
	for i := range 2*limit + limit/2 {
		agents = append(agents, Agent{SessionID: fmt.Sprintf("session %03d", i), LastSeen: int64(i / 2)})
	}
	want := slices.Clone(agents)
	slices.SortStableFunc(want, func(a, b Agent) int { return cmp.Compare(b.LastSeen, a.LastSeen) })
	d := dispatchAt(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		offset := 0
		_, _ = fmt.Sscan(q.Get("offset"), &offset)
		if r.URL.Path != "/api/v2/agents" || q.Get("limit") != strconv.Itoa(limit) {
			refuse(w, http.StatusNotFound, "NO_ROUTE")
			return
		}
		rest := slices.DeleteFunc(slices.Clone(agents), func(a Agent) bool { return a.SessionID <= q.Get("after") })[offset:]
		_ = json.NewEncoder(w).Encode(map[string]any{"items": rest[:min(limit, len(rest))], "total": len(agents)})
		// After each page two leave, and after the second more come than left,
		// each at the front of the list.
		if agents = agents[2:]; q.Has("after") {
			agents = slices.Concat(make([]Agent, 5), agents)
		}
	})
	got, err := d.Agents(t.Context())
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("read %d agents and %v, want all %d, the last seen first", len(got), err, len(want))
	}
}

// TestTheInboxGivesTheMostUrgentFirst fails if the Inbox holds a thread or an
// ask whose turn is an agent's, if it asks for another person's, or if an ask
// does not stand by the priority that its issue resolves to, and then by its
// latest activity. The ask that Dispatch gives last inherits the most urgent
// priority. Nor may an ask without its thread pass for one that nobody replied
// to, or an entry without its ask for no entry.
func TestTheInboxGivesTheMostUrgentFirst(t *testing.T) {
	answer := answerOf(t, "inbox.json")
	d := dispatchAt(t, func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); r.URL.Path != "/api/v2/me/inbox" || q.Get("waiting_on") != "lee@example.test" || !slices.Equal(q["type"], []string{"question", "decision", "approval"}) {
			t.Errorf("asked for %s", r.URL)
		}
		_ = json.NewEncoder(w).Encode(answer)
	})
	d.Assignee = "lee@example.test"
	got, err := d.Inbox(t.Context())
	var order []string
	for i := range got {
		order = append(order, got[i].ID)
	}
	if want := []string{"inherits-0", "own-1", "own-1-older", "own-3", "none", "none-on-a-document"}; err != nil || !slices.Equal(order, want) {
		t.Fatalf("inbox = %q, %v, want %q", order, err, want)
	}
	if got[0].Title() != "Broken latch" || len(got[3].Thread.Replies) != 2 || len(got[5].Approval.Docs()) != 2 || got[5].EditedAt == nil {
		t.Errorf("inbox = %+v, want each ask with its title, replies, documents and last edit", got)
	}
	first := answer["items"].([]any)[0].(map[string]any)
	delete(first["ask"].(map[string]any), "thread")
	if got, err := d.Inbox(t.Context()); err == nil {
		t.Errorf("an ask without its thread gave %+v and no error", got)
	}
	delete(first, "ask")
	if got, err := d.Inbox(t.Context()); err == nil {
		t.Errorf("an entry without its ask gave %+v and no error", got)
	}
}

// TestARefusedInboxIsNotAnEmptyOne fails if the voice, whose token may not
// read the Inbox, is told that no ask waits.
func TestARefusedInboxIsNotAnEmptyOne(t *testing.T) {
	f := NewFunctions(&FunctionsConfig{Logf: t.Logf, Dispatch: dispatchAt(t, func(w http.ResponseWriter, _ *http.Request) {
		refuse(w, http.StatusForbidden, "OAUTH_SCOPE_REQUIRED")
	})})
	defer f.Close()
	if r := f.inbox(t.Context(), &tools.Call{}); r.Status == tools.StatusOK || !strings.Contains(r.Output, "OAUTH_SCOPE_REQUIRED") || strings.Contains(r.Output, `"count"`) {
		t.Errorf("inbox = %+v, want the refusal", r)
	}
}

// TestAnAskComesWithItsThread fails if an ask is read without the replies in
// its thread, or if an answer without them passes for an ask that nobody
// replied to.
func TestAnAskComesWithItsThread(t *testing.T) {
	answer := answerOf(t, "ask.json")
	answer["thread"].(map[string]any)["replies"] = []any{map[string]any{"author": map[string]any{"kind": "session", "id": "s"}, "body": "Why?"}}
	d := dispatchAt(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/asks/ask-1" || r.URL.Query().Get("include") != "thread" {
			refuse(w, http.StatusNotFound, "NO_ROUTE")
			return
		}
		_ = json.NewEncoder(w).Encode(answer)
	})
	a, err := d.ReadAsk(t.Context(), "ask-1")
	if err != nil || a.ID != answer["id"] || a.Title() != "text 18" || len(a.Options) != 2 ||
		len(a.Thread.Replies) != 1 || a.Thread.Replies[0].Body != "Why?" {
		t.Fatalf("ask = %+v, %v", a, err)
	}
	for _, member := range []string{"thread", "id"} {
		delete(answer, member)
		if a, err := d.ReadAsk(t.Context(), "ask-1"); err == nil {
			t.Errorf("an answer without its %s gave %+v and no error", member, a)
		}
	}
}

// TestTheRepliesToAMessageAreRead fails if an agent's reply is left out, or if
// an answer without the replies passes for a message that nobody replied to.
func TestTheRepliesToAMessageAreRead(t *testing.T) {
	answer := answerOf(t, "comment.json")
	d := dispatchAt(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/comments/msg-1" {
			refuse(w, http.StatusNotFound, "NO_ROUTE")
			return
		}
		_ = json.NewEncoder(w).Encode(answer)
	})
	replies, err := d.Replies(t.Context(), "msg-1")
	if err != nil || len(replies) != 2 || replies[0].Body != "text 9" || replies[0].Author.Origin.SessionTitle != "text 8" {
		t.Fatalf("replies = %+v, %v, want the two of the recorded thread", replies, err)
	}
	answer["replies"] = []any{}
	if replies, err := d.Replies(t.Context(), "msg-1"); err != nil || len(replies) != 0 {
		t.Errorf("control: a message with no reply gave %+v, %v", replies, err)
	}
	delete(answer, "replies")
	if replies, err := d.Replies(t.Context(), "msg-1"); err == nil {
		t.Errorf("an answer without its replies gave %+v and no error", replies)
	}
}

// TestAVersionWithoutItsTextIsAnError fails if an answer that holds no text
// passes for an empty document, whose every line the voice would call removed.
func TestAVersionWithoutItsTextIsAnError(t *testing.T) {
	answer := `{"number":2,"markdown":"Ship it."}`
	d := dispatchAt(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/artifacts/doc-1/versions/2" {
			refuse(w, http.StatusNotFound, "NO_ROUTE")
			return
		}
		_, _ = io.WriteString(w, answer)
	})
	if text, err := d.VersionText(t.Context(), "doc-1", 2); err != nil || text != "Ship it." {
		t.Fatalf("version 2 = %q, %v", text, err)
	}
	answer = `{"number":2}`
	if text, err := d.VersionText(t.Context(), "doc-1", 2); err == nil {
		t.Errorf("an answer without its text gave %q and no error", text)
	}
}

// TestAnActIsDoneOnlyWithItsReceipt fails if an act counts as made on an
// answer that names another ask, outcome, choice or text than was sent, or
// none. The control: the whole receipt, and the one of an act that Dispatch
// holds already.
func TestAnActIsDoneOnlyWithItsReceipt(t *testing.T) {
	act := Act{Ask: "ask-1", Outcome: "answered", Selected: []string{"B", "A"}, Text: "Both."}
	for answer, made := range map[string]bool{
		`{"id":"4","ask_id":"ask-1","outcome":"answered","selected":["A","B"],"text":"Both."}`: true,
		`{"id":"4","ask_id":"ask-2","outcome":"answered","selected":["A","B"],"text":"Both."}`: false,
		`{"id":"4","ask_id":"ask-1","outcome":"declined","selected":["A","B"],"text":"Both."}`: false,
		`{"id":"4","ask_id":"ask-1","outcome":"answered","selected":["A"],"text":"Both."}`:     false,
		`{"id":"4","ask_id":"ask-1","outcome":"answered","selected":["A","B"],"text":"One."}`:  false,
		`{}`: false,
		``:   false,
	} {
		for _, status := range []int{http.StatusCreated, http.StatusOK} {
			d := dispatchAt(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, answer)
			})
			if err := d.Decide(t.Context(), &act); made != (err == nil) || !made && !errors.Is(err, errNoReceipt) {
				t.Errorf("%d %s = %v, want the act made: %v", status, answer, err, made)
			}
		}
	}
}

// TestTheActThatStandsIsTheCurrentOne fails if an answer would replace another
// act than the one that counts, or if a list without one is no error.
func TestTheActThatStandsIsTheCurrentOne(t *testing.T) {
	rows := `{"id":"3","ask":{"current":false}},{"id":"2","ask":{"current":true}},{"id":"1","ask":{"current":false}}`
	d := dispatchAt(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"items":[`+rows+`]}`) })
	if id, err := d.standingAct(t.Context(), "ask-1"); err != nil || id != "2" {
		t.Errorf("the act that stands = %q, %v, want 2", id, err)
	}
	rows = `{"id":"1","ask":{"current":false}}`
	if id, err := d.standingAct(t.Context(), "ask-1"); err == nil {
		t.Errorf("no act stands, and %q was given", id)
	}
}

// TestTheLatestAttemptSaysWhatBecameOfAMessage fails if the state of a message
// is not that of its last delivery attempt, in either form of the list: an entry
// for each attempt, or one for each recipient with its attempts.
func TestTheLatestAttemptSaysWhatBecameOfAMessage(t *testing.T) {
	const attempts = `{"attempt":2,"state":"queued","error":null},{"attempt":1,"state":"failed","error":"no such session"}`
	for _, deliveries := range []string{attempts, `{"id":"d1","target":"session:s","attempts":[` + attempts + `]}`} {
		d := dispatchAt(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"id":"msg-1","body":"Stop.","deliveries":[`+deliveries+`]}`)
		})
		if sent, err := d.SendToAgent(t.Context(), "s", "Stop.", "steer", ""); err != nil || sent != (MessageSent{ID: "msg-1", State: "queued"}) {
			t.Errorf("deliveries %s: sent = %+v, %v, want msg-1 queued", deliveries, sent, err)
		}
	}
}

// TestAPendingMessageIsReadAgain fails if the voice says that a text is on its
// way though its delivery settled within the second after the write, or if a
// read that fails makes the write one: Dispatch took the text.
func TestAPendingMessageIsReadAgain(t *testing.T) {
	const pending = `[{"attempts":[{"attempt":1,"state":"pending"}]}]`
	for _, tc := range []struct{ name, later, want string }{
		{"queued", `[{"attempts":[{"attempt":1,"state":"queued"}]}]`, "queued"},
		{"failed, an entry for each attempt", `[{"attempt":1,"state":"failed","error":"no such session"}]`, "failed"},
		{"not settled", pending, "pending"},
		{"no such comment", "", "pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reads := 0
			d := dispatchAt(t, func(w http.ResponseWriter, r *http.Request) {
				deliveries := pending
				if r.Method == http.MethodGet {
					if reads++; r.URL.RequestURI() != "/api/v2/comments/msg-1?include=deliveries" || tc.later == "" {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					if reads > 1 {
						deliveries = tc.later
					}
				}
				_, _ = io.WriteString(w, `{"id":"msg-1","body":"Stop.","deliveries":`+deliveries+`}`)
			})
			if sent, err := d.SendToAgent(t.Context(), "s", "Stop.", "steer", ""); err != nil || sent.ID != "msg-1" || sent.State != tc.want || reads == 0 {
				t.Errorf("sent = %+v, %v after %d reads, want msg-1 %s", sent, err, reads, tc.want)
			}
		})
	}
}

// TestTheRequestsNameTheProgram fails if Dispatch's request log cannot tell
// the phone voice's calls from another program's.
func TestTheRequestsNameTheProgram(t *testing.T) {
	var agent string
	d := dispatchAt(t, func(w http.ResponseWriter, r *http.Request) {
		agent = r.UserAgent()
		_, _ = io.WriteString(w, `{}`)
	})
	d.UserAgent = "inbox-voice/abc1234"
	if _, err := d.API(t.Context(), http.MethodGet, "/api/v2/me", nil); err != nil || agent != d.UserAgent {
		t.Errorf("User-Agent = %q, %v, want %q", agent, err, d.UserAgent)
	}
}

// TestRepliesThatCannotBeReadAreLogged fails if nothing says that the replies
// to a message cannot be read, if each try says so again, or if the watch ends
// there: a reply that can be read later still reaches the voice.
func TestRepliesThatCannotBeReadAreLogged(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	var mu sync.Mutex
	var logged []string
	f.logf = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		logged = append(logged, fmt.Sprintf(format, args...))
	}
	tries := 0
	s.mu.Lock()
	s.noReplies = func() { tries++ }
	s.replies = []ConversationReply{{ID: "r1", Author: &Author{Kind: "session"}, Body: "The watch is stopped."}}
	s.mu.Unlock()
	notes := make(chan *Note, 4)
	defer f.Listen(func(n *Note) bool { notes <- n; return true })()
	call(t, f, "ask_agent", `{"agent":"Watcher","text":"Is the watch stopped?"}`)
	waitFor(t, "three tries", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return tries >= 3 })
	mu.Lock()
	if len(logged) != 1 || !strings.Contains(logged[0], "410") || !strings.Contains(logged[0], "msg-1") {
		t.Errorf("logged %q, want one line that names the message and the refusal", logged)
	}
	mu.Unlock()
	s.mu.Lock()
	s.noReplies = nil
	s.mu.Unlock()
	waitFor(t, "the reply", func() bool {
		select {
		case n := <-notes:
			return n.Kind == "agent_reply" && n.Text == "The watch is stopped."
		default:
			return false
		}
	})
}

// TestAnAskSaysWhoseTurnItIs fails if an ask of the Inbox that does not say
// whose turn it is passes as one that waits on nobody.
func TestAnAskSaysWhoseTurnItIs(t *testing.T) {
	answer := answerOf(t, "inbox.json")
	d := dispatchAt(t, func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(answer) })
	delete(answer["items"].([]any)[0].(map[string]any)["ask"].(map[string]any), "waiting_on")
	if asks, err := d.Inbox(t.Context()); err == nil {
		t.Errorf("read %d asks and no error", len(asks))
	}
}

// TestTheTokenStaysWithDispatch fails if a call, or the next page of a list,
// goes to another host than Dispatch's: its path stands right behind the
// server's own address.
func TestTheTokenStaysWithDispatch(t *testing.T) {
	var asked []string
	client := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		asked = append(asked, r.URL.Host)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"items":[],"total":5,"next":"@other.example.test/api/v2/people"}`))}, nil
	})}
	d := NewDispatch("https://dispatch.example.test", "token", client)
	if people, err := d.People(t.Context()); err == nil {
		t.Errorf("People = %v, want an error", people)
	}
	if _, err := d.API(t.Context(), http.MethodGet, ".other.example.test/api/v2/me", nil); !errors.Is(err, errNotSent) {
		t.Errorf("API = %v, want it not sent", err)
	}
	if !slices.Equal(asked, []string{"dispatch.example.test"}) {
		t.Errorf("asked %q, want Dispatch alone, once", asked)
	}
}

// TestARefusalIsToldOnce fails if the voice is given a refusal a second time,
// with only the members that every refusal has, or if it is not given the
// members that say more, however short they are.
func TestARefusalIsToldOnce(t *testing.T) {
	const message = "The parent issue is done, so this one cannot go back to in progress before somebody opens the parent."
	long := strings.Repeat("The list goes on. ", 20) + "The last words."
	for _, tc := range []struct{ message, more, want string }{
		{message, "", ""},
		{message, `,"holder":"WORK-1"`, `"holder":"WORK-1"`},
		{long, "", "The last words."},
	} {
		s := newStandIn()
		s.fail = func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusConflict)
			_, _ = fmt.Fprintf(w, `{"type":"https://dispatch.example/docs/refusals#PARENT_STATUS_CONFLICT","title":"Conflict","status":409,"detail":%q,"code":"PARENT_STATUS_CONFLICT","error":%q%s}`, tc.message, tc.message, tc.more)
			return true
		}
		r := call(t, testFunctions(t, s), "dispatch_api", `{"method":"PATCH","path":"/api/v2/issues/WORK-7","body":{"status":"in_progress"}}`)
		var out struct{ Error string }
		if err := json.Unmarshal([]byte(r.Output), &out); err != nil {
			t.Fatal(err)
		}
		if r.Status != tools.StatusRefused || strings.Count(out.Error, tc.message) > 1 || !strings.Contains(out.Error, tc.want) || strings.Contains(out.Error, "The answer also holds") != (tc.want != "") || strings.Contains(out.Error, "docs/refusals") {
			t.Errorf("refusal with %q = %+v, want it once, and %q", tc.more, r, tc.want)
		}
	}
}

type transport func(*http.Request) (*http.Response, error)

func (send transport) RoundTrip(r *http.Request) (*http.Response, error) { return send(r) }

// TestDispatchAPIKeepsToTheServedAddresses fails if the voice can call an
// address that Dispatch no longer serves, or sends the token to another host, or
// is not told where to find the right one. The control: an address under
// /api/v2 is called.
func TestDispatchAPIKeepsToTheServedAddresses(t *testing.T) {
	var asked []string
	client := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		asked = append(asked, r.URL.String())
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})}
	f := NewFunctions(&FunctionsConfig{Logf: t.Logf, Dispatch: NewDispatch("https://dispatch.example.test", "token", client)})
	defer f.Close()
	for _, path := range []string{"/api/v1/issues/WORK-7", "/api/v2/../v1/issues/WORK-7", "/api/v1/agents/..%2f..%2fv2/messages", "/api/v2/%2e%2e/v1/issues", "/api/v20/issues", "/api/v1/issues#/../../../api/v2/issues", "/healthz", "//dispatch.example.test/api/v2/issues", "https://dispatch.example.test/api/v2/issues/WORK-7", "x.example.test:/api/v2/issues/WORK-7"} {
		r := f.dispatchAPI(t.Context(), &tools.Call{Args: json.RawMessage(`{"method":"GET","path":"` + path + `"}`)})
		if r.Status != tools.StatusRefused || !strings.Contains(r.Output, "dispatch_routes") || len(asked) != 0 {
			t.Errorf("%s = %+v and asked for %q, want it refused", path, r, asked)
		}
	}
	if r := f.dispatchAPI(t.Context(), &tools.Call{Args: json.RawMessage(`{"method":"GET","path":"/api/v2/issues/WORK-7"}`)}); r.Status != tools.StatusOK || !slices.Equal(asked, []string{"https://dispatch.example.test/api/v2/issues/WORK-7"}) {
		t.Errorf("control: %+v, asked for %q", r, asked)
	}
}
