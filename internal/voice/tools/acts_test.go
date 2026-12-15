package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

type actStore struct {
	fakeStore
	rows []storage.VoiceItem
}

//nolint:gocritic // Store takes VoiceItem by value.
func (s *actStore) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	item.ID = int64(len(s.rows) + 1)
	s.rows = append(s.rows, item)
	return item.ID, true, nil
}
func (s *actStore) SetVoiceItem(id int64, u *storage.VoiceItemUpdate) error {
	for i := range s.rows {
		if s.rows[i].ID == id {
			if u.Status != "" {
				s.rows[i].Status = u.Status
			}
			if u.Reason != "" {
				s.rows[i].Reason = u.Reason
			}
			if u.Text != "" && (s.rows[i].Kind == "write" || s.rows[i].Kind == "message") {
				s.rows[i].Text = u.Text
			}
			if u.Link != "" {
				s.rows[i].Link = u.Link
			}
			if u.Target != "" {
				s.rows[i].Target = u.Target
			}
			if u.EventID != "" {
				s.rows[i].EventID = u.EventID
			}
			return nil
		}
	}
	return errors.New("missing row")
}
func (s *actStore) VoiceItems(session string) ([]storage.VoiceItem, error) {
	var out []storage.VoiceItem
	for i := range s.rows {
		if s.rows[i].SessionID == session {
			out = append(out, s.rows[i])
		}
	}
	return out, nil
}

type actWriter struct {
	issues                     []dispatch.NewIssue
	comments                   []string
	asks                       []dispatch.NewAsk
	deleted, retracted, closed []string
	refuseParent               bool
}

//nolint:gocritic // Writer takes NewIssue by value.
func (w *actWriter) CreateIssue(_ context.Context, n dispatch.NewIssue) (dispatch.Created, error) {
	w.issues = append(w.issues, n)
	if n.Parent != "" && w.refuseParent {
		return dispatch.Created{}, dispatch.ErrParentRefused
	}
	return dispatch.Created{ID: "issue-id", Key: "TEST-9", Link: "dispatch://TEST-9"}, nil
}
func (w *actWriter) Comment(_ context.Context, key, body string) (dispatch.Created, error) {
	w.comments = append(w.comments, body)
	return dispatch.Created{ID: "comment-1", Key: key, Link: "dispatch://" + key + "/comment/comment-1"}, nil
}
func (w *actWriter) OpenAsk(_ context.Context, key string, ask dispatch.NewAsk) (dispatch.Created, error) {
	w.asks = append(w.asks, ask)
	return dispatch.Created{ID: "ask-1", Key: key, Link: "dispatch://" + key + "/ask/ask-1"}, nil
}
func (w *actWriter) DeleteComment(_ context.Context, id string) error {
	w.deleted = append(w.deleted, id)
	return nil
}
func (w *actWriter) RetractAsk(_ context.Context, id string) error {
	w.retracted = append(w.retracted, id)
	return nil
}
func (w *actWriter) CloseIssue(_ context.Context, key, reason string) error {
	w.closed = append(w.closed, key+"|"+reason)
	return nil
}

type actRecords struct{ fakeRecords }

func (actRecords) People(_ context.Context, query string) ([]dispatch.Person, error) {
	if strings.Contains(query, "@") {
		return []dispatch.Person{{Email: query}}, nil
	}
	return []dispatch.Person{}, nil
}

func heldAct(t *testing.T, s *Set, kind, args string, exchange int) Act {
	t.Helper()
	result := s.Run(context.Background(), Call{ID: fmt.Sprintf("call-%d", exchange), Name: kind, Args: json.RawMessage(args), SessionID: "meeting-1", Exchange: exchange, At: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Heard: "Ben asks Wispr"})
	if result.Status != StatusHeld {
		t.Fatalf("%s: %+v", kind, result)
	}
	a, ok := s.dequeueAct()
	if !ok {
		t.Fatal("missing queued act")
	}
	return a
}

//nolint:gocritic // The test helper accepts acts returned by value.
func performAct(t *testing.T, s *Set, store *actStore, a Act) dispatch.Created {
	t.Helper()
	created, err := s.executeAct(context.Background(), &a)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetVoiceItem(a.RowID, &storage.VoiceItemUpdate{Status: "ok", Link: created.Link}); err != nil {
		t.Fatal(err)
	}
	return created
}

func TestTheReadBackNeverHoldsTheContent(t *testing.T) {
	containsBody := func(sentence string) bool { return strings.Contains(sentence, "secret-marker") }
	if !containsBody("I will write secret-marker. Say cancel to stop.") || containsBody("I will write on TEST-1. Say cancel to stop.") {
		t.Fatal("body-leak control is blind")
	}
	for _, a := range []Act{{Kind: "file_issue", Target: "TEST", Body: "secret-marker"}, {Kind: "comment", Target: "TEST-1", Body: "secret-marker"}, {Kind: "ask_person", Target: "TEST-1", For: "Ben", Body: "secret-marker"}, {Kind: "put_notes", Target: "TEST-1", Body: "secret-marker"}, {Kind: "undo", Target: "a1", Body: "secret-marker"}} {
		sentence := ReadBack(&a)
		if containsBody(sentence) || !strings.HasSuffix(sentence, "Say cancel to stop.") {
			t.Fatalf("read-back: %q", sentence)
		}
		if !strings.Contains(sentence, a.Target) {
			t.Fatalf("missing target: %q", sentence)
		}
	}
	if got := ReadBack(&Act{Kind: "put_notes", Target: "LINUX-1622"}); got != "I will put the notes of this meeting on LINUX-1622. Say cancel to stop." {
		t.Fatal(got)
	}
	if got := ReadBack(&Act{Kind: "ask_person", Target: "LINUX-1622", For: "ben@example.test"}); got != "I will open an ask for ben@example.test on LINUX-1622. Say cancel to stop." {
		t.Fatal(got)
	}
}

func TestAWriteUnderARefusingParentHasNoParentAndNamesIt(t *testing.T) {
	w := &actWriter{refuseParent: true}
	store := &actStore{}
	s := New(&Config{Writer: w, Store: store})
	a := heldAct(t, s, "file_issue", `{"project":"TEST","title":"work","body":"details","parent":"TEST-2","requester":"Ben"}`, 1)
	if len(w.issues) != 0 {
		t.Fatal("wrote before hold")
	}
	performAct(t, s, store, a)
	if len(w.issues) != 2 || w.issues[0].Parent != "TEST-2" || w.issues[1].Parent != "" || !strings.Contains(w.issues[1].Body, "TEST-2") {
		t.Fatalf("issues: %+v", w.issues)
	}
}

func TestEachWrittenTextEndsWithTheRequestLine(t *testing.T) {
	w := &actWriter{}
	store := &actStore{fakeStore: fakeStore{segments: []transcribe.Segment{{Text: "a transcript"}}}}
	s := New(&Config{Records: actRecords{}, Writer: w, Store: store, Summarize: func(_ context.Context, session, transcript string) (string, error) {
		if session != "meeting-1" || !strings.Contains(transcript, "a transcript") {
			t.Fatalf("summary input %q %q", session, transcript)
		}
		return "notes summary", nil
	}})
	for i, tc := range []struct{ name, args string }{{"file_issue", `{"project":"TEST","title":"title","body":"issue","requester":"Ben"}`}, {"comment", `{"issue":"TEST-1","body":"comment","requester":"Ben"}`}, {"ask_person", `{"issue":"TEST-1","person":"ada@example.test","question":"question","requester":"Ben"}`}, {"put_notes", `{"issue":"TEST-1","requester":"Ben"}`}} {
		performAct(t, s, store, heldAct(t, s, tc.name, tc.args, i+1))
	}
	if len(w.issues) != 1 || len(w.comments) != 2 || len(w.asks) != 1 {
		t.Fatalf("writes: %d issues, %d comments, %d asks; want 1, 2, 1", len(w.issues), len(w.comments), len(w.asks))
	}
	for _, text := range []string{w.issues[0].Body, w.comments[0], w.asks[0].Text, w.comments[1]} {
		if !strings.HasSuffix(text, "written by Ghost Wispr at the request of Ben, in the meeting of 2026-01-02") {
			t.Errorf("attribution: %q", text)
		}
	}
	if !strings.HasPrefix(w.asks[0].Text, "ada@example.test") || w.asks[0].AskedOf != "ada@example.test" || !strings.Contains(w.comments[1], "notes summary") {
		t.Fatalf("ask %+v comments %+v", w.asks, w.comments)
	}
}

func TestUndoTakesBackEachKind(t *testing.T) {
	var requests []string
	var reason, actor string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		var body struct {
			Body  string `json:"body"`
			Actor struct {
				ID string `json:"id"`
			} `json:"actor"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if r.URL.Path == "/api/v1/issues/TEST-9/messages" {
			reason = body.Body
			actor = body.Actor.ID
		}
		// Status codes as Dispatch's routes answer them (legion 3ffa7833).
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/issues":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"key":"TEST-9","assignee":null,"route":null}`))
		case "POST /api/v1/issues/TEST-1/comments", "POST /api/v1/issues/TEST-9/messages":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"comment-1"}`))
		case "POST /api/v1/issues/TEST-1/asks":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"ask-1","waiting_on_person":"ben@example.test"}`))
		case "DELETE /api/v1/comments/comment-1":
			_, _ = w.Write([]byte(`{"id":"comment-1","deleted_at":"2026-12-09T00:00:00Z"}`))
		case "POST /api/v1/asks/ask-1/resolve":
			_, _ = w.Write([]byte(`{"id":"ask-1","state":"resolved","resolution":{"kind":"retracted"}}`))
		case "POST /api/v1/issues/TEST-9/status-change":
			_, _ = w.Write([]byte(`{"issue":{"key":"TEST-9","status":"done"},"changed":true}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer server.Close()
	client, err := dispatch.NewClient(server.URL, "test-token", "", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	currentActor := "first-pi-session"
	client.SetActorSource(func() string { return currentActor })
	agents := &agentFixture{sendState: envoy.StateLive}
	store := &actStore{}
	set := New(&Config{Records: actRecords{}, Writer: client, Agents: agents, Store: store, Summarize: func(context.Context, string, string) (string, error) { return "summary", nil }})
	for i, tc := range []struct{ name, args string }{
		{"file_issue", `{"project":"TEST","title":"title","body":"body"}`},
		{"comment", `{"issue":"TEST-1","body":"body"}`},
		{"put_notes", `{"issue":"TEST-1"}`},
		{"ask_person", `{"issue":"TEST-1","person":"ben@example.test","question":"question"}`},
	} {
		performAct(t, set, store, heldAct(t, set, tc.name, tc.args, i))
	}
	if sent := set.Run(context.Background(), agentCall("tell_agent", "worker", "hello", 10)); sent.Status != StatusOK {
		t.Fatal(sent)
	}
	currentActor = "second-pi-session"
	for i := 1; i <= 5; i++ {
		performAct(t, set, store, heldAct(t, set, "undo", fmt.Sprintf(`{"act":"a%d"}`, i), 20+i))
	}
	want := "[POST /api/v1/issues POST /api/v1/issues/TEST-1/comments POST /api/v1/issues/TEST-1/comments POST /api/v1/issues/TEST-1/asks POST /api/v1/issues/TEST-9/messages POST /api/v1/issues/TEST-9/status-change DELETE /api/v1/comments/comment-1 DELETE /api/v1/comments/comment-1 POST /api/v1/asks/ask-1/resolve]"
	if fmt.Sprint(requests) != want || reason != "filed in error by Wispr, undone in the room" || actor != "second-pi-session" {
		t.Fatalf("requests %v reason %q actor %q", requests, reason, actor)
	}
	if len(agents.sends) != 2 || agents.sends[1].Target != "worker" || agents.sends[1].Message != "Withdrawn: ignore my message event-1" || agents.sends[1].Reply != envoy.ReplyNone {
		t.Fatalf("notice: %+v", agents.sends)
	}
}

func TestUndoRefusesAnotherSessionsAct(t *testing.T) {
	for _, tc := range []struct {
		name, kind, target, link, eventID string
	}{
		{"file_issue", "write", "", "dispatch://TEST-9", ""},
		{"comment", "write", "", "dispatch://TEST-1/comment/c1", ""},
		{"put_notes", "write", "", "dispatch://TEST-1/comment/c1", ""},
		{"ask_person", "write", "", "dispatch://TEST-1/ask/a1", ""},
		{"tell_agent", "message", "worker", "", "event-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &actWriter{}
			agents := &agentFixture{sendState: envoy.StateLive}
			store := &actStore{rows: []storage.VoiceItem{{SessionID: "another", Act: "a1", Kind: tc.kind, Name: tc.name, Status: "ok", Target: tc.target, Link: tc.link, EventID: tc.eventID}}}
			s := New(&Config{Writer: w, Agents: agents, Store: store})
			result := s.Run(context.Background(), Call{ID: "undo", Name: "undo", Args: json.RawMessage(`{"act":"a1"}`), SessionID: "meeting-1"})
			if result.Status != StatusRefused {
				t.Fatalf("undo from another meeting: %+v", result)
			}
			if len(w.deleted) != 0 || len(w.retracted) != 0 || len(w.closed) != 0 || len(agents.sends) != 0 || len(agents.publishes) != 0 || len(store.rows) != 2 || store.rows[0].SessionID != "another" || store.rows[1].Status != "refused" {
				t.Fatalf("undo changed another meeting: writer=%+v agents=%+v rows=%+v", w, agents, store.rows)
			}
		})
	}
}

func TestAskPersonUsesTheRequestedEmailWithoutHandOn(t *testing.T) {
	var paths []string
	var question string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case "/api/v1/users", "/api/v1/asks/ask-1/asked-of":
			w.WriteHeader(http.StatusForbidden)
		case "/api/v1/issues/TEST-1/asks":
			var body struct {
				Question string `json:"question"`
				AskedOf  string `json:"asked_of"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			question = body.Question
			if body.AskedOf != "ben@example.test" {
				t.Errorf("recipient %q", body.AskedOf)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"ask-1","waiting_on_person":"ben@example.test"}`))
		default:
			t.Errorf("unexpected Dispatch request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer server.Close()
	for _, control := range []struct{ method, path string }{{"GET", "/api/v1/users"}, {"PUT", "/api/v1/asks/ask-1/asked-of"}} {
		req, err := http.NewRequest(control.method, server.URL+control.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("control %s %s: %d", control.method, control.path, resp.StatusCode)
		}
	}
	paths = nil
	client, err := dispatch.NewClient(server.URL, "test-token", "", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	client.SetActorSource(func() string { return "pi-session" })
	store := &actStore{}
	set := New(&Config{Records: actRecords{}, Writer: client, Store: store})
	a := heldAct(t, set, "ask_person", `{"issue":"TEST-1","person":"ben@example.test","question":"Can you check?"}`, 1)
	performAct(t, set, store, a)
	if fmt.Sprint(paths) != "[POST /api/v1/issues/TEST-1/asks]" || !strings.HasPrefix(question, "ben@example.test: Can you check?") {
		t.Fatalf("paths %v question %q", paths, question)
	}
}

func TestNoFunctionWritesStatusLabelAssigneeClaimDocumentApprovalOrAnswer(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/issues":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"key":"TEST-9","assignee":null,"route":null}`))
		case "POST /api/v1/issues/TEST-1/comments":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"comment-1"}`))
		case "POST /api/v1/issues/TEST-1/asks":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"ask-1","waiting_on_person":"ben@example.test"}`))
		default:
			t.Errorf("forbidden request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer server.Close()
	client, err := dispatch.NewClient(server.URL, "test-token", "", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	client.SetActorSource(func() string { return "pi" })
	store := &actStore{}
	set := New(&Config{Records: actRecords{}, Writer: client, Store: store, Summarize: func(context.Context, string, string) (string, error) { return "notes", nil }})
	for i, tc := range []struct{ name, args string }{
		{"file_issue", `{"project":"TEST","title":"work","body":"text"}`},
		{"comment", `{"issue":"TEST-1","body":"text"}`},
		{"ask_person", `{"issue":"TEST-1","person":"ben@example.test","question":"question"}`},
		{"put_notes", `{"issue":"TEST-1"}`},
	} {
		performAct(t, set, store, heldAct(t, set, tc.name, tc.args, i+1))
	}
	if len(paths) != 4 {
		t.Fatalf("requests %v", paths)
	}
}

func TestUndoWithoutWriterWithdrawsMessage(t *testing.T) {
	agents := &agentFixture{sendState: envoy.StateLive}
	store := &actStore{}
	set := New(&Config{Agents: agents, Store: store})
	if result := set.Run(context.Background(), agentCall("tell_agent", "worker", "hello", 1)); result.Status != StatusOK {
		t.Fatal(result)
	}
	performAct(t, set, store, heldAct(t, set, "undo", `{"act":"a1"}`, 2))
	if len(agents.sends) != 2 || agents.sends[1].Message != "Withdrawn: ignore my message event-1" {
		t.Fatalf("sends %+v", agents.sends)
	}
}

func TestWriteIsRecordedAndQueuedBeforeItReturns(t *testing.T) {
	store := &actStore{}
	writer := &actWriter{}
	set := New(&Config{Writer: writer, Store: store})
	result := set.Run(context.Background(), Call{ID: "call-1", Name: "comment", Args: json.RawMessage(`{"issue":"TEST-1","body":"secret"}`), SessionID: "meeting-1", Exchange: 4})
	var output struct{ Status, Act, Note string }
	if err := json.Unmarshal([]byte(result.Output), &output); err != nil {
		t.Fatal(err)
	}
	if result.Status != StatusHeld || output.Status != "held for 10 s" || output.Act != "a1" || output.Note != "Wispr reads this write back to the room and says its key itself. Do not read it back or say a key." {
		t.Fatalf("result %+v output %+v", result, output)
	}
	if len(store.rows) != 1 || store.rows[0].Act != "a1" || store.rows[0].Status != "held" || !strings.HasPrefix(store.rows[0].Text, "secret\n\nwritten by Ghost Wispr") || len(writer.comments) != 0 {
		t.Fatalf("rows %+v writes %+v", store.rows, writer.comments)
	}
	act, ok := set.dequeueAct()
	if !ok || act.ID != "a1" || act.CallID != "call-1" || act.SessionID != "meeting-1" || act.Exchange != 4 || act.Body != "secret" {
		t.Fatalf("act %+v present %t", act, ok)
	}
}

func TestUndoRoleMessagePublishesNoticeToSameRole(t *testing.T) {
	agents := &agentFixture{role: envoy.RoleHolder{Holder: "worker", HolderState: envoy.StateLive}}
	store := &actStore{}
	set := New(&Config{Agents: agents, Store: store})
	if got := set.Run(context.Background(), agentCall("tell_agent", "role:builder", "hello", 1)); got.Status != StatusOK {
		t.Fatal(got)
	}
	performAct(t, set, store, heldAct(t, set, "undo", `{"act":"a1"}`, 2))
	if len(agents.publishes) != 2 || agents.publishes[1].Role != "builder" || agents.publishes[1].Message != "Withdrawn: ignore my message role-event-1" || agents.publishes[1].Reply != envoy.ReplyNone {
		t.Fatalf("publishes %+v", agents.publishes)
	}
}

func TestAskPersonResultNamesWhoReceivesTheAsk(t *testing.T) {
	set := New(&Config{Records: actRecords{}, Writer: &actWriter{}, Store: &actStore{}})
	got := set.Run(context.Background(), Call{ID: "ask", Name: "ask_person", Args: json.RawMessage(`{"issue":"TEST-1","person":"ben@example.test","question":"Question?"}`), SessionID: "meeting-1"})
	var result struct {
		WaitsOn string `json:"waits_on"`
	}
	if err := json.Unmarshal([]byte(got.Output), &result); err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusHeld || result.WaitsOn != "ben@example.test" {
		t.Fatal(got)
	}
}

func TestAskPersonRefusesUnknownOrMalformedRecipientsBeforeQueuingAWrite(t *testing.T) {
	store := &actStore{}
	writer := &actWriter{}
	set := New(&Config{Records: actRecords{}, Writer: writer, Store: store})
	for _, person := range []string{"Aditya", "", "Aditya <a@example.test>"} {
		args, err := json.Marshal(map[string]string{"issue": "TEST-1", "person": person, "question": "Question?"})
		if err != nil {
			t.Fatal(err)
		}
		got := set.Run(context.Background(), Call{ID: person, Name: "ask_person", Args: args, SessionID: "meeting-1"})
		if got.Status != StatusRefused {
			t.Fatalf("person %q: %+v", person, got)
		}
	}
	if len(store.rows) != 3 || len(writer.asks) != 0 {
		t.Fatalf("name queued or written: %+v %+v", store.rows, writer.asks)
	}
	for _, row := range store.rows {
		if row.Status != "refused" || row.Name != "ask_person" {
			t.Fatalf("missing refused attempt: %+v", row)
		}
	}
}

func TestTheRecordKeepsTheTextActuallySent(t *testing.T) {
	w := &actWriter{refuseParent: true}
	store := &actStore{}
	s := New(&Config{Writer: w, Store: store, Summarize: func(context.Context, string, string) (string, error) { return "actual meeting notes", nil }})
	issue := heldAct(t, s, "file_issue", `{"project":"TEST","title":"release","body":"issue body","parent":"TEST-2"}`, 1)
	if !strings.Contains(store.rows[0].Text, "issue body") {
		t.Fatalf("held row %+v", store.rows[0])
	}
	performAct(t, s, store, issue)
	if store.rows[0].Text != w.issues[1].Body || !strings.Contains(store.rows[0].Text, "Requested parent: TEST-2") {
		t.Fatalf("fallback row %+v, sent %+v", store.rows[0], w.issues[1])
	}
	notes := heldAct(t, s, "put_notes", `{"issue":"TEST-1"}`, 2)
	performAct(t, s, store, notes)
	if store.rows[1].Text != w.comments[0] || !strings.Contains(store.rows[1].Text, "actual meeting notes") {
		t.Fatalf("notes row %+v, sent %q", store.rows[1], w.comments[0])
	}
}

type failingActStore struct{ actStore }

func (*failingActStore) AddVoiceItem(storage.VoiceItem) (int64, bool, error) {
	return 0, false, errors.New("storage unavailable")
}

func TestUnrecordableWriteNeverEntersTheQueue(t *testing.T) {
	store := &failingActStore{}
	writer := &actWriter{}
	set := New(&Config{Store: store, Writer: writer})
	result := set.Run(context.Background(), Call{ID: "one", Name: "comment",
		Args: json.RawMessage(`{"issue":"TEST-1","body":"message"}`), SessionID: "meeting-1"})
	if result.Status != StatusError {
		t.Fatalf("write without a record: %+v", result)
	}
	if _, ok := set.dequeueAct(); ok || len(writer.comments) != 0 {
		t.Fatal("an unrecorded write was queued or sent")
	}
}

func TestWriteArgumentsKeepWhitespaceAndDuplicateKeys(t *testing.T) {
	store := &actStore{}
	set := New(&Config{Store: store, Writer: &actWriter{}})
	const args = ` { "issue": "TEST-1", "body": "value", "extra": 1, "extra": 2 } `
	result := set.Run(context.Background(), Call{ID: "one", Name: "comment",
		Args: json.RawMessage(args), SessionID: "meeting-1"})
	if result.Status != StatusHeld || len(store.rows) != 1 || store.rows[0].Arguments == nil || *store.rows[0].Arguments != args {
		t.Fatalf("result %+v, rows %+v", result, store.rows)
	}
}
