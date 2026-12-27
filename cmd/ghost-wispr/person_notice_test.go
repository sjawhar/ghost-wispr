package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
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

// answerCall is one request the fake Dispatch got.
type answerCall struct {
	route string
	body  map[string]any
}

// nobodyHeardRig is the voice as startVoice builds it, with the unit's store,
// Dispatch client and agent sender as main wires them, while nothing records.
// Its Dispatch answers each request with status.
type nobodyHeardRig struct {
	link   voiceLink
	store  *storage.SQLiteStore
	envoy  *adapterSession
	server *httptest.Server
	logs   strings.Builder // read only once Deliver has returned

	mu      sync.Mutex
	status  int
	meeting string
	calls   []answerCall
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
	if err := startVoice(&voiceDeps{
		output: output, tap: voice.NewTap(), link: &r.link, recorder: r.store,
		functions: voiceFunctions(records, r.store, nil, nil, agents),
		enabled:   func() bool { return true }, wakePhrases: []string{"Wispr"},
		session: func() string { r.mu.Lock(); defer r.mu.Unlock(); return r.meeting },
		red:     func() bool { return true }, notify: func(string, string) {},
		notice: agents.notice,
		answer: dispatchAnswer(records, slog.New(slog.NewTextHandler(&r.logs, nil))),
	}); err != nil {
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

// fromDispatch is a message as the Envoy session gives the voice a delivery
// of Dispatch's: it names no sender session, whoever wrote it.
func fromDispatch(to envoy.DispatchDelivery) *envoy.Message {
	return &envoy.Message{EventID: "event-1", Text: "Wispr, are you there?", Dispatch: &to}
}

// TestAMessageFromDispatchThatNobodyHeardIsAnsweredThere fails if, with
// nothing recording, the unit does not answer a message Dispatch delivered on
// that delivery's own reply route, as its own Envoy session, saying that
// nobody heard it; or answers it more than once, or over Envoy too.
func TestAMessageFromDispatchThatNobodyHeardIsAnsweredThere(t *testing.T) {
	runParallel(t)
	actor := map[string]any{"kind": "session", "id": "unit-session"}
	for _, tc := range []struct {
		name  string
		to    envoy.DispatchDelivery
		route string
		body  map[string]any // beside the words
	}{
		{"a direct message", envoy.DispatchDelivery{ID: nobodyHeardMessage, Attempt: 1},
			"POST /api/v1/messages/" + nobodyHeardMessage + "/reply", map[string]any{"attempt": 1.0, "actor": actor}},
		{"a comment that mentions the voice", envoy.DispatchDelivery{Comment: true, ID: nobodyHeardComment, Attempt: 2, Target: "session:unit-session"},
			"POST /api/v1/comments/" + nobodyHeardComment + "/reply", map[string]any{"attempt": 2.0, "actor": actor, "target": "session:unit-session"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newNobodyHeardRig(t, http.StatusCreated)
			if err := r.link.Deliver(context.Background(), fromDispatch(tc.to)); err != nil {
				t.Fatal(err)
			}
			calls := r.dispatchCalls()
			if len(calls) != 1 || calls[0].route != tc.route {
				t.Fatalf("calls %+v, want one %s", calls, tc.route)
			}
			words, _ := calls[0].body["body"].(string)
			if !strings.Contains(words, "nobody heard this message") {
				t.Errorf("the answer says %q", words)
			}
			delete(calls[0].body, "body")
			if !reflect.DeepEqual(calls[0].body, tc.body) {
				t.Errorf("the answer carries %v beside its words, want %v", calls[0].body, tc.body)
			}
			if sent := r.envoy.sends(); len(sent) != 0 {
				t.Errorf("Envoy sends %+v, want none", sent)
			}
		})
	}
}

// TestOnlyAFailureThatCanPassBringsTheMessageBack fails if the voice takes a
// message whose answer Dispatch may still take later, so that its writer is
// never told, or refuses to take one whose answer Dispatch will never take,
// which would come back until Envoy drops it; or ends one without a log line.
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
		{"the message is unknown", http.StatusNotFound, sound, nil, false},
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
