package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

const (
	nobodyHeardMessage = "730d61a9-1b8d-401b-b6c0-9c10dc12edde"
	nobodyHeardComment = "0f5c0f0e-6c4f-4a1e-9f0f-6a0d4a2b3c4d"
)

// meetingNow is the recorder's sessions as a rig sees them: the meeting that
// records now, read at each call ("" for none). Each change of the meeting is
// a new start, as the session manager counts them, and a start keeps its
// meeting.
type meetingNow struct {
	now    func() string
	mu     sync.Mutex
	last   string
	starts uint64
	of     map[uint64]string
}

func newMeetingNow(now func() string) *meetingNow {
	return &meetingNow{now: now, of: map[uint64]string{}}
}

func (m *meetingNow) SettledSession() string { return m.now() }

func (m *meetingNow) SessionMark() (string, uint64) {
	id := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if id != m.last {
		m.last = id
		if id != "" {
			m.starts++
			m.of[m.starts] = id
		}
	}
	return id, m.starts
}

func (m *meetingNow) SessionOfStart(seq uint64) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.of[seq]
}

func (*meetingNow) StartSettledAt(uint64) time.Time { return time.Time{} }

// answerCall is one request the fake Dispatch got.
type answerCall struct {
	route string
	body  map[string]any
}

// nobodyHeardRig is the voice as startVoice builds it, with the unit's store,
// Dispatch client and agent sender as main wires them, while nothing records.
// Its Dispatch answers each request with status and, as Dispatch's server
// does, keeps only the first reply to an attempt: "A repeated reply returns
// the first stored reply" (the reply routes' own text, read 2027-01-02). A
// refusal carries code at the top of its body, as Dispatch's refusals do.
type nobodyHeardRig struct {
	link   voiceLink
	store  *storage.SQLiteStore
	envoy  *adapterSession
	server *httptest.Server
	logs   strings.Builder // read only once Deliver has returned

	mu      sync.Mutex
	status  int
	code    string // a refusal's code; "" refuses with REFUSED
	ended   bool   // the comments' reply route has ended: 410 API_ROUTE_ENDED
	meeting string
	calls   []answerCall
	stored  map[string]answerCall // the replies Dispatch keeps, by route and attempt
}

func newNobodyHeardRig(t *testing.T, status int) *nobodyHeardRig {
	t.Helper()
	r := &nobodyHeardRig{store: voiceStore(t), envoy: &adapterSession{id: "unit-session"}, status: status}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		call := answerCall{route: request.Method + " " + request.URL.EscapedPath()}
		if err := json.NewDecoder(request.Body).Decode(&call.body); err != nil {
			t.Errorf("the answer's body: %v", err)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		r.calls = append(r.calls, call)
		if r.ended && strings.HasPrefix(call.route, "POST /api/v2/comments/") {
			w.WriteHeader(http.StatusGone)
			_, _ = io.WriteString(w, `{"code":"API_ROUTE_ENDED","error":"this route has ended"}`)
			return
		}
		if r.status < 200 || r.status > 299 {
			code := r.code
			if code == "" {
				code = "REFUSED"
			}
			w.WriteHeader(r.status)
			_, _ = fmt.Fprintf(w, `{"code":%q,"error":"refused"}`, code)
			return
		}
		attempt := fmt.Sprint(call.route, " attempt ", call.body["attempt"])
		if _, repeat := r.stored[attempt]; repeat {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"id":"reply-1","duplicate":true}`)
			return
		}
		if r.stored == nil {
			r.stored = map[string]answerCall{}
		}
		r.stored[attempt] = call
		w.WriteHeader(r.status)
		_, _ = io.WriteString(w, `{"id":"reply-1"}`)
	}))
	t.Cleanup(r.server.Close)
	records, err := dispatch.NewClient(r.server.URL, "unit-token", r.server.Client())
	if err != nil {
		t.Fatal(err)
	}
	r.start(t, records)
	return r
}

func (r *nobodyHeardRig) start(t *testing.T, records *dispatch.Client) {
	t.Helper()
	output := audio.NewOutput(audio.OutputConfig{Open: noSpeaker})
	t.Cleanup(func() { _ = output.Close() })
	agents := &unitAgents{lifetime: &envoyLifetime{run: &envoyRun{session: r.envoy}}}
	// No outbox: these tests read the notice queue a meeting's end fills.
	messages := voiceMessages{notice: agents.notice, answer: dispatchAnswer(records, slog.New(slog.NewTextHandler(&r.logs, nil)))}
	if err := startVoice(messages.into(&voiceDeps{
		output: output, tap: voice.NewTap(), link: &r.link, recorder: r.store,
		functions: voiceFunctions(records, r.store, nil, nil, agents),
		enabled:   func() bool { return true }, wakePhrases: []string{"Wispr"},
		red: func() bool { return true }, notify: func(string, string) {},
	}), newMeetingNow(func() string { r.mu.Lock(); defer r.mu.Unlock(); return r.meeting })); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.link.Close)
}

// record starts a meeting.
func (r *nobodyHeardRig) record(t *testing.T, id string) {
	t.Helper()
	if err := r.store.CreateSession(id, time.Now()); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.meeting = id
}

func (r *nobodyHeardRig) dispatchCalls() []answerCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]answerCall(nil), r.calls...)
}

// refuseWith makes Dispatch's refusals carry code.
func (r *nobodyHeardRig) refuseWith(code string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.code = code
}

// storedReplies are the replies Dispatch keeps.
func (r *nobodyHeardRig) storedReplies() []answerCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	replies := make([]answerCall, 0, len(r.stored))
	for _, reply := range r.stored {
		replies = append(replies, reply)
	}
	return replies
}

// fromDispatch is a message as the Envoy session gives the voice a delivery
// of Dispatch's: it names no sender session, whoever wrote it.
func fromDispatch(to envoy.DispatchDelivery) *envoy.Message {
	return &envoy.Message{EventID: "event-1", Text: "Wispr, are you there?", Dispatch: &to}
}

// TestAPersonWhoseDispatchMessageNobodyHeardIsAnsweredThere fails if, with
// nothing recording, the unit does not answer a message Dispatch delivered on
// the reply route of the comment the delivery names, for the target it was
// delivered for, as its own Envoy session, saying that nobody heard it; if
// one delivery sent twice leaves Dispatch two replies; if the voice takes the
// message when Dispatch could not take the answer (a 503), so that Envoy never
// delivers it again; if it leaves a message whose answer Dispatch refused (a
// 409, for a message its writer deleted) to come again, or ends it without a
// log line; or if it calls Dispatch at all for a message a recording meeting
// holds, or for an event the voice only follows (INFRA-9984). A direct
// message is a comment with the same id, and its answer goes where a
// comment's does: Dispatch ends the /api/v1 reply routes.
func TestAPersonWhoseDispatchMessageNobodyHeardIsAnsweredThere(t *testing.T) {
	runParallel(t)
	actor := map[string]any{"kind": "session", "id": "unit-session"}
	direct := envoy.DispatchDelivery{ID: nobodyHeardMessage, Attempt: 1, Target: "session:unit-session"}
	messageRoute := "POST /api/v2/comments/" + nobodyHeardMessage + "/replies"
	directBody := map[string]any{"attempt": 1.0, "actor": actor, "target": "session:unit-session"}
	for _, tc := range []struct {
		name       string
		status     int
		message    *envoy.Message
		records    bool // a meeting records
		sends      int  // how often Envoy delivers the message
		comesAgain bool // Deliver fails, so Envoy delivers it again
		route      string
		body       map[string]any // the answer beside its words; nil: no call
		stored     int            // the replies Dispatch keeps
		logged     bool           // a log line names the message
	}{
		{name: "a direct message", status: http.StatusCreated, message: fromDispatch(direct), sends: 1,
			route: messageRoute, body: directBody, stored: 1},
		{name: "a comment that mentions the voice", status: http.StatusCreated, sends: 1,
			message: fromDispatch(envoy.DispatchDelivery{Comment: true, ID: nobodyHeardComment, Attempt: 2, Target: "role:notes"}),
			route:   "POST /api/v2/comments/" + nobodyHeardComment + "/replies",
			body:    map[string]any{"attempt": 2.0, "actor": actor, "target": "role:notes"}, stored: 1},
		{name: "the same delivery sent twice", status: http.StatusCreated, message: fromDispatch(direct), sends: 2,
			route: messageRoute, body: directBody, stored: 1},
		{name: "Dispatch answers 503", status: http.StatusServiceUnavailable, message: fromDispatch(direct), sends: 1,
			comesAgain: true, route: messageRoute, body: directBody},
		{name: "Dispatch refuses with 409", status: http.StatusConflict, message: fromDispatch(direct), sends: 1,
			route: messageRoute, body: directBody, logged: true},
		{name: "control: a meeting records", status: http.StatusCreated, message: fromDispatch(direct), records: true, sends: 1},
		{name: "control: an event the voice only follows", status: http.StatusCreated, sends: 1,
			message: &envoy.Message{EventID: "event-1", SourceSession: "agent-7", Text: "An agent wrote on the issue.", Followed: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newNobodyHeardRig(t, tc.status)
			if tc.records {
				r.record(t, "20270102090000")
			}
			for range tc.sends {
				err := r.link.Deliver(context.Background(), tc.message)
				if comesAgain := err != nil; comesAgain != tc.comesAgain {
					t.Fatalf("Deliver: %v; want the message to come again %v", err, tc.comesAgain)
				}
			}
			calls := r.dispatchCalls()
			if tc.body == nil {
				if len(calls) != 0 {
					t.Fatalf("calls %+v, want none", calls)
				}
			} else {
				if len(calls) != tc.sends {
					t.Fatalf("calls %+v, want %d to %s", calls, tc.sends, tc.route)
				}
				for _, call := range calls {
					if call.route != tc.route {
						t.Errorf("a call went to %s, want %s", call.route, tc.route)
					}
					words, _ := call.body["body"].(string)
					if !strings.Contains(words, "nobody heard this message") {
						t.Errorf("the answer says %q", words)
					}
					beside := maps.Clone(call.body)
					delete(beside, "body")
					if !reflect.DeepEqual(beside, tc.body) {
						t.Errorf("the answer carries %v beside its words, want %v", beside, tc.body)
					}
				}
			}
			if stored := r.storedReplies(); len(stored) != tc.stored {
				t.Errorf("Dispatch keeps %d replies (%+v), want %d", len(stored), stored, tc.stored)
			}
			if logged := strings.Contains(r.logs.String(), nobodyHeardMessage); logged != tc.logged {
				t.Errorf("log %q; want a line that names the message %v", r.logs.String(), tc.logged)
			}
			if sent := r.envoy.sends(); len(sent) != 0 {
				t.Errorf("Envoy sends %+v, want none", sent)
			}
			item, found, err := r.store.VoiceReplyByEvent(tc.message.EventID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.records != (found && item.Held && item.SessionID == "20270102090000") || (!tc.records && found) {
				t.Errorf("stored %+v, %v; want it held for the meeting only when one records (%v)", item, found, tc.records)
			}
		})
	}
}

// TestOnlyAFailureThatCanPassBringsTheMessageBack fails if the voice takes a
// message whose answer Dispatch may still take later, so that its writer is
// never told, or refuses to take one whose answer Dispatch will never take,
// which would come back until Envoy drops it; or ends one without a log line.
// A 410 API_V1_ENDED and a 404 NO_ROUTE say that the address is gone, not the
// message: the answer can pass once the unit sends it to the address that
// took its place.
func TestOnlyAFailureThatCanPassBringsTheMessageBack(t *testing.T) {
	runParallel(t)
	sound := envoy.DispatchDelivery{ID: nobodyHeardMessage, Attempt: 1}
	for _, tc := range []struct {
		name   string
		status int
		to     envoy.DispatchDelivery
		change func(*nobodyHeardRig)
		again  bool
	}{
		{"Dispatch answers 500", http.StatusInternalServerError, sound, nil, true},
		{"Dispatch answers 503", http.StatusServiceUnavailable, sound, nil, true},
		{"Dispatch answers 429", http.StatusTooManyRequests, sound, nil, true},
		{"no Dispatch at the address", 0, sound, func(r *nobodyHeardRig) { r.server.Close() }, true},
		{"no open Envoy session to answer as", http.StatusCreated, sound, func(r *nobodyHeardRig) { r.envoy.id = "" }, true},
		{"the token is refused", http.StatusUnauthorized, sound, nil, false},
		{"the attempt was another session's", http.StatusForbidden, sound, nil, false},
		{"the v1 address is gone (410 API_V1_ENDED)", http.StatusGone, sound, func(r *nobodyHeardRig) { r.refuseWith("API_V1_ENDED") }, true},
		{"Dispatch serves no such route (404 NO_ROUTE)", http.StatusNotFound, sound, func(r *nobodyHeardRig) { r.refuseWith("NO_ROUTE") }, true},
		{"the message is unknown", http.StatusNotFound, sound, func(r *nobodyHeardRig) { r.refuseWith("COMMENT_NOT_FOUND") }, false},
		{"a 410 that is not of the route", http.StatusGone, sound, func(r *nobodyHeardRig) { r.refuseWith("POST_DELETED") }, false},
		{"the reply mentions somebody (400 MENTION_INPUT)", http.StatusBadRequest, sound, func(r *nobodyHeardRig) { r.refuseWith("MENTION_INPUT") }, false},
		{"the writer deleted the message", http.StatusConflict, sound, nil, false},
		{"an id no path can hold", http.StatusCreated, envoy.DispatchDelivery{ID: "../me", Attempt: 1}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newNobodyHeardRig(t, tc.status)
			if tc.change != nil {
				tc.change(r)
			}
			err := r.link.Deliver(context.Background(), fromDispatch(tc.to))
			if again := err != nil; again != tc.again {
				t.Fatalf("Deliver: %v; want the message to come again %v", err, tc.again)
			}
			if logged := strings.Contains(r.logs.String(), tc.to.ID); logged == tc.again {
				t.Errorf("log %q; want a line that names the message only where the voice gives up on it", r.logs.String())
			}
		})
	}
}

// TestAnAnswerWhoseReplyRouteEndedStillReachesItsWriter fails if, once
// Dispatch has ended the comments' reply route (410 API_ROUTE_ENDED), the
// unit's answer to a message nobody heard does not reach the delivery's own
// reply route, once for each delivery, with its words, attempt and actor; or
// if the message comes again though Dispatch took the answer there. The unit
// builds the address when it answers, so an answer sent after the route
// ended still reaches its writer (INFRA-9984).
func TestAnAnswerWhoseReplyRouteEndedStillReachesItsWriter(t *testing.T) {
	runParallel(t)
	r := newNobodyHeardRig(t, http.StatusCreated)
	r.mu.Lock()
	r.ended = true
	r.mu.Unlock()
	m := fromDispatch(envoy.DispatchDelivery{ID: nobodyHeardMessage, Attempt: 3, Target: "session:unit-session"})
	for range 2 {
		if err := r.link.Deliver(context.Background(), m); err != nil {
			t.Fatalf("Deliver: %v; want the message taken", err)
		}
	}
	comments := "POST /api/v2/comments/" + nobodyHeardMessage + "/replies"
	delivery := "POST /api/v2/deliveries/" + nobodyHeardMessage + ":session:unit-session/replies"
	var routes []string
	for _, call := range r.dispatchCalls() {
		routes = append(routes, call.route)
	}
	if want := []string{comments, delivery, comments, delivery}; !reflect.DeepEqual(routes, want) {
		t.Fatalf("calls %v, want %v", routes, want)
	}
	stored := r.storedReplies()
	if len(stored) != 1 || stored[0].route != delivery {
		t.Fatalf("Dispatch keeps %+v, want one reply on %s", stored, delivery)
	}
	if words, _ := stored[0].body["body"].(string); !strings.Contains(words, "nobody heard this message") {
		t.Errorf("the answer says %q", words)
	}
	beside := maps.Clone(stored[0].body)
	delete(beside, "body")
	if want := map[string]any{"attempt": 3.0, "actor": map[string]any{"kind": "session", "id": "unit-session"}}; !reflect.DeepEqual(beside, want) {
		t.Errorf("the answer carries %v beside its words, want %v", beside, want)
	}
}

// TestAMessageDispatchCouldNotAnswerIsHeldForTheMeetingThatRecordsByThen
// fails if a message that comes again, because Dispatch was down, is not held
// for the room of the meeting that records by then, or its writer is told
// that nobody heard it.
func TestAMessageDispatchCouldNotAnswerIsHeldForTheMeetingThatRecordsByThen(t *testing.T) {
	runParallel(t)
	r := newNobodyHeardRig(t, http.StatusServiceUnavailable)
	m := fromDispatch(envoy.DispatchDelivery{ID: nobodyHeardMessage, Attempt: 1})
	if err := r.link.Deliver(context.Background(), m); err == nil {
		t.Fatal("the voice took a message while Dispatch was down")
	}
	if item, found, err := r.store.VoiceReplyByEvent(m.EventID); err != nil || found {
		t.Fatalf("stored %+v (%v) before a meeting recorded", item, err)
	}
	r.record(t, "20261227120000")
	if err := r.link.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	item, found, err := r.store.VoiceReplyByEvent(m.EventID)
	if err != nil || !found || !item.Held || item.SessionID != "20261227120000" || item.Text != m.Text {
		t.Fatalf("stored %+v, %v (%v), want the message held for the meeting", item, found, err)
	}
	if calls := r.dispatchCalls(); len(calls) != 1 {
		t.Fatalf("calls %+v, want only the one Dispatch did not take", calls)
	}
}

// TestAnAgentsEnvoyMessageIsStillToldOverEnvoy fails if an agent's Envoy
// message that nobody heard is answered in Dispatch, or not over Envoy.
func TestAnAgentsEnvoyMessageIsStillToldOverEnvoy(t *testing.T) {
	runParallel(t)
	r := newNobodyHeardRig(t, http.StatusCreated)
	if err := r.link.Deliver(context.Background(), &envoy.Message{EventID: "event-1", SourceSession: "agent-7", Text: "The build is green."}); err != nil {
		t.Fatal(err)
	}
	sent := r.envoy.sends()
	if len(sent) != 1 || sent[0].Target != "agent-7" || sent[0].InReplyTo != "event-1" || !strings.Contains(sent[0].Message, "nobody heard this message") {
		t.Fatalf("Envoy sends %+v, want one that tells agent-7", sent)
	}
	if calls := r.dispatchCalls(); len(calls) != 0 {
		t.Fatalf("calls %+v, want none", calls)
	}
}

// TestAUnitWithNoDispatchClientTakesTheMessageAndSaysSo fails if a unit with
// no Dispatch token or URL leaves a message from Dispatch to come again,
// although it can never answer it, or drops it without a log line.
func TestAUnitWithNoDispatchClientTakesTheMessageAndSaysSo(t *testing.T) {
	runParallel(t)
	r := &nobodyHeardRig{store: voiceStore(t), envoy: &adapterSession{id: "unit-session"}}
	r.start(t, nil)
	if err := r.link.Deliver(context.Background(), fromDispatch(envoy.DispatchDelivery{ID: nobodyHeardMessage, Attempt: 1})); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.logs.String(), nobodyHeardMessage) {
		t.Fatalf("log %q names no message", r.logs.String())
	}
}

// TestAMeetingsEndOwesNobodyForAnEventTheUnitOnlyFollows fails if a Dispatch
// event the unit only follows, held during a meeting and never asked for, is
// owed a notice when the meeting ends: the agent that caused it sent the voice
// nothing, although Dispatch names it as the event's source session. The same
// agent's own message, held beside it, is owed one (#347's notice queue).
func TestAMeetingsEndOwesNobodyForAnEventTheUnitOnlyFollows(t *testing.T) {
	runParallel(t)
	const meeting = "20270102090000"
	r := newNobodyHeardRig(t, http.StatusCreated)
	r.record(t, meeting)
	for _, m := range []*envoy.Message{
		{EventID: "followed", SourceSession: "agent-7", Text: "An agent wrote on the issue.", Followed: true},
		{EventID: "sent", SourceSession: "agent-7", Text: "The build is green."},
	} {
		if err := r.link.Deliver(context.Background(), m); err != nil {
			t.Fatal(err)
		}
		if item, found, err := r.store.VoiceReplyByEvent(m.EventID); err != nil || !found || !item.Held {
			t.Fatalf("%s: stored %+v, %v (%v), want it held for the meeting", m.EventID, item, found, err)
		}
	}
	if err := r.store.EndSession(meeting, time.Now().UTC(), "", ""); err != nil {
		t.Fatal(err)
	}
	owed, err := r.store.PendingUnheardNotices()
	if err != nil || len(owed) != 1 || owed[0].EventID != "sent" || owed[0].Target != "agent-7" {
		t.Fatalf("the meeting's end owes %+v (%v), want only the message the agent sent", owed, err)
	}
}
