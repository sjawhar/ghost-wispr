package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// dropConnection makes the fake Dispatch close the connection with no
// answer, as a Dispatch that is down does.
const dropConnection = -1

// noticeRetry is how long the outbox waits before it sends again a notice
// that a round could not place (internal/voice, unheardNoticeRetry).
const noticeRetry = 5 * time.Minute

// replyingDispatch is a fake Dispatch for the unit's replies to its
// deliveries. It answers each reply with status, where 0 takes it; and, as
// Dispatch does, it keeps the first reply to each attempt of a delivery, so
// a repeat stores nothing and gets the first reply back. keepsEvery stores
// each repeat too, to show that a test sees one.
type replyingDispatch struct {
	server *httptest.Server

	mu         sync.Mutex
	status     int
	code       string // a refusal's code, at the top of its body as Dispatch writes it; "" is REFUSED
	keepsEvery bool
	requests   []answerCall
	stored     []answerCall
}

func newReplyingDispatch(t *testing.T) *replyingDispatch {
	t.Helper()
	d := &replyingDispatch{}
	d.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		call := answerCall{route: request.Method + " " + request.URL.EscapedPath()}
		if err := json.NewDecoder(request.Body).Decode(&call.body); err != nil {
			t.Errorf("the reply's body: %v", err)
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		d.requests = append(d.requests, call)
		switch d.status {
		case 0:
		case dropConnection:
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
			return
		default:
			code := d.code
			if code == "" {
				code = "REFUSED"
			}
			w.WriteHeader(d.status)
			_, _ = fmt.Fprintf(w, `{"code":%q,"error":"refused"}`, code)
			return
		}
		for i := range d.stored {
			if !d.keepsEvery && d.stored[i].route == call.route && d.stored[i].body["attempt"] == call.body["attempt"] {
				_, _ = fmt.Fprintf(w, `{"id":"reply-%d"}`, i+1)
				return
			}
		}
		d.stored = append(d.stored, call)
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"id":"reply-%d"}`, len(d.stored))
	}))
	t.Cleanup(d.server.Close)
	return d
}

// client is a Dispatch client of the unit's, with its token, for the fake.
func (d *replyingDispatch) client(t *testing.T) *dispatch.Client {
	t.Helper()
	records, err := dispatch.NewClient(d.server.URL, "unit-token", d.server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return records
}

func (d *replyingDispatch) answer(status int) {
	d.refuse(status, "")
}

// refuse makes Dispatch answer status, and a refusal carry code.
func (d *replyingDispatch) refuse(status int, code string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.status, d.code = status, code
}

// calls are the replies the unit sent, and those the fake stored.
func (d *replyingDispatch) calls() (requests, stored []answerCall) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]answerCall(nil), d.requests...), append([]answerCall(nil), d.stored...)
}

// syncLog is a log that the unit's goroutines write while the test reads it.
type syncLog struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *syncLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// unitNotices is the part of a unit that sends its notices, as main wires
// it: the unit's Envoy session, which opens only when the test opens it; the
// Dispatch client with the unit's token, which writes as that session
// (voiceFunctions); and the voice's messages (wireVoiceMessages): the
// Dispatch answer and the outbox of the notices, whose rounds are the work of
// the unit's session manager. queue counts the outbox's reads of the notice
// queue.
type unitNotices struct {
	envoy     *adapterSession
	lifetime  *envoyLifetime
	agents    *unitAgents
	functions *tools.Set
	messages  voiceMessages
	queue     *readCountingQueue
	notices   *voice.Outbox
}

// wireUnitNotices wires a unit's notices over store, to Dispatch through
// records (nil for a unit with no Dispatch client), logging to logger.
func wireUnitNotices(t *testing.T, store *storage.SQLiteStore, records *dispatch.Client, logger *slog.Logger, manager *session.Manager, clock voice.LoopTime) *unitNotices {
	t.Helper()
	n := &unitNotices{envoy: &adapterSession{id: "unit-session"}, queue: &readCountingQueue{SQLiteStore: store}}
	n.lifetime = openingLifetime(t, n.envoy)
	n.agents = &unitAgents{lifetime: n.lifetime}
	// Before anything shares the client, it learns to write as the unit's
	// Envoy session, as main does.
	n.functions = voiceFunctions(records, store, nil, nil, n.agents)
	n.messages = wireVoiceMessages(n.queue, n.agents, records, n.lifetime, manager, clock, logger)
	n.notices = n.messages.notices
	return n
}

// open opens the unit's Envoy session, and waits for the open's round to
// read the notice queue: any later round reads it again.
func (n *unitNotices) open(t *testing.T) {
	t.Helper()
	reads := n.queue.reads.Load()
	n.lifetime.followEnabled(true)
	waitUntil(t, "the open's round to read the notice queue", func() bool { return n.queue.reads.Load() > reads })
}

// heldDispatchRig is the unit as main wires it, around a message Dispatch
// delivered while a meeting records: the store; the session manager that
// starts, ends and discards meetings, with the voice's session hooks
// (wireVoiceSessionHooks); the voice (startVoice); and what sends the
// notices (unitNotices), over a fake Dispatch that stores the unit's
// replies.
type heldDispatchRig struct {
	store    *storage.SQLiteStore
	manager  *session.Manager
	link     voiceLink
	dispatch *replyingDispatch
	records  bool // the unit has a Dispatch client
	logs     *syncLog
	logger   *slog.Logger
	clock    *fakeclock.Clock
	unit     *unitNotices

	mu sync.Mutex
	// late is a meeting the voice still takes for the one recording after
	// its end: a message that comes then meets the end's race (Deliver).
	late string
}

type rigOptions struct {
	noClient    bool // the unit has no Dispatch token
	minSegments int  // the manager discards a meeting with fewer segments
}

func newHeldDispatchRig(t *testing.T, d *replyingDispatch, options rigOptions) *heldDispatchRig {
	t.Helper()
	r := &heldDispatchRig{store: voiceStore(t), dispatch: d, records: !options.noClient, logs: &syncLog{}, clock: fakeclock.New(t, time.Now().UTC())}
	r.logger = slog.New(slog.NewTextHandler(r.logs, nil))
	r.manager = newWorkManager(t, r.store, options.minSegments)
	r.unit = wireUnitNotices(t, r.store, r.client(t), r.logger, r.manager, r.clock)
	output := audio.NewOutput(audio.OutputConfig{Open: noSpeaker})
	t.Cleanup(func() { _ = output.Close() })
	if err := startVoice(r.unit.messages.into(&voiceDeps{
		output: output, tap: voice.NewTap(), link: &r.link, recorder: r.store,
		functions: r.unit.functions, enabled: func() bool { return true }, wakePhrases: []string{"Wispr"},
		red: func() bool { return true }, notify: func(string, string) {},
	}), newMeetingNow(r.sessionNow)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.link.Close)
	wireVoiceSessionHooks(r.manager, &r.link)
	return r
}

// newWorkManager is a unit's session manager over store, with no recorder,
// which discards a meeting with fewer than minSegments segments.
func newWorkManager(t *testing.T, store *storage.SQLiteStore, minSegments int) *session.Manager {
	t.Helper()
	manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), minSegments, discardLogger)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testWait)
		defer cancel()
		_ = manager.StopBackground(ctx)
	})
	return manager
}

func (r *heldDispatchRig) client(t *testing.T) *dispatch.Client {
	t.Helper()
	if !r.records {
		return nil
	}
	return r.dispatch.client(t)
}

func (r *heldDispatchRig) sessionNow() string {
	r.mu.Lock()
	late := r.late
	r.mu.Unlock()
	if late != "" {
		return late
	}
	return r.manager.SettledSession()
}

// startMeeting starts a meeting, as a person's start does.
func (r *heldDispatchRig) startMeeting(t *testing.T) string {
	t.Helper()
	id, err := r.manager.ManualStartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// endMeeting ends the meeting, as a person's stop does: the end's write,
// the discard of a meeting too short to keep, and the voice's hooks.
func (r *heldDispatchRig) endMeeting(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	if err := r.manager.ForceEndSession(ctx); err != nil {
		t.Fatal(err)
	}
}

// hold delivers m while meeting records, and checks that the voice holds it
// for that meeting.
func (r *heldDispatchRig) hold(t *testing.T, meeting string, m *envoy.Message) {
	t.Helper()
	if err := r.link.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	item, found, err := r.store.VoiceReplyByEvent(m.EventID)
	if err != nil || !found || !item.Held || item.SessionID != meeting {
		t.Fatalf("stored %+v, %v (%v); want the message held for meeting %s", item, found, err, meeting)
	}
}

// settle waits for the work the unit has under way, its rounds included,
// and starts no more of it.
func (r *heldDispatchRig) settle(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	if err := r.manager.StopBackground(ctx); err != nil {
		t.Fatal(err)
	}
}

// crash stops the unit with no end of its meeting: the voice and the Envoy
// session go, and nothing else runs.
func (r *heldDispatchRig) crash(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	r.link.Close()
	r.unit.lifetime.Stop(ctx)
	r.settle(t)
}

// restart starts the unit again over the same store, as a start after a
// crash does: its recovery ends each meeting left open, and it wires a new
// unit's notices, whose Envoy session the test opens. It returns the
// meetings the recovery ended.
func (r *heldDispatchRig) restart(t *testing.T) []string {
	t.Helper()
	ended, err := r.store.RecoverStaleSessions(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	r.unit = wireUnitNotices(t, r.store, r.client(t), r.logger, newWorkManager(t, r.store, 0), r.clock)
	return ended
}

// owed are the notices the unit still owes.
func (r *heldDispatchRig) owed(t *testing.T) []storage.UnheardNotice {
	t.Helper()
	owed, err := r.store.PendingUnheardNotices()
	if err != nil {
		t.Fatal(err)
	}
	return owed
}

func (r *heldDispatchRig) owesNothing(t *testing.T) {
	t.Helper()
	waitUntil(t, "the unit to owe no notice", func() bool { return len(r.owed(t)) == 0 })
}

// storedReplies waits until the fake Dispatch has stored n replies.
func (r *heldDispatchRig) storedReplies(t *testing.T, n int) []answerCall {
	t.Helper()
	var stored []answerCall
	waitUntil(t, fmt.Sprintf("%d replies stored in Dispatch", n), func() bool {
		_, stored = r.dispatch.calls()
		return len(stored) >= n
	})
	if len(stored) != n {
		requests, _ := r.dispatch.calls()
		t.Fatalf("Dispatch stored %+v from the requests %+v, want %d replies", stored, requests, n)
	}
	return stored
}

// requests waits until the unit has sent Dispatch n replies.
func (r *heldDispatchRig) requests(t *testing.T, n int) []answerCall {
	t.Helper()
	var requests []answerCall
	waitUntil(t, fmt.Sprintf("%d replies sent to Dispatch", n), func() bool {
		requests, _ = r.dispatch.calls()
		return len(requests) >= n
	})
	if len(requests) != n {
		t.Fatalf("the unit sent Dispatch %+v, want %d replies", requests, n)
	}
	return requests
}

// noRequests checks that a round the test runs now sends Dispatch nothing,
// and that nothing was sent before it.
func (r *heldDispatchRig) noRequests(t *testing.T, why string) {
	t.Helper()
	r.unit.notices.Send(context.Background())
	if requests, _ := r.dispatch.calls(); len(requests) != 0 {
		t.Fatalf("%s: the unit sent Dispatch %+v, want nothing", why, requests)
	}
}

// heldDelivery is a delivery the test holds, and the reply Dispatch takes
// for it.
type heldDelivery struct {
	name  string
	to    envoy.DispatchDelivery
	route string
	body  map[string]any // beside the words
}

var (
	unitActor      = map[string]any{"kind": "session", "id": "unit-session"}
	aDirectMessage = heldDelivery{"a direct message", envoy.DispatchDelivery{ID: nobodyHeardMessage, Attempt: 1, Target: "session:unit-session"},
		"POST /api/v2/comments/" + nobodyHeardMessage + "/replies", map[string]any{"attempt": 1.0, "actor": unitActor, "target": "session:unit-session"}}
	aMentionComment = heldDelivery{"a comment that mentions the voice", envoy.DispatchDelivery{Comment: true, ID: nobodyHeardComment, Attempt: 2, Target: "role:notes"},
		"POST /api/v2/comments/" + nobodyHeardComment + "/replies", map[string]any{"attempt": 2.0, "actor": unitActor, "target": "role:notes"}}
)

// message is the message the Envoy session gives the voice for the
// delivery: Dispatch's, with no sender session.
func (h *heldDelivery) message() *envoy.Message {
	to := h.to
	return &envoy.Message{EventID: "5b0f3c6e-2d6a-4e0b-9d57-1f2a3b4c5d6e", Text: "The release build passed its checks.", Dispatch: &to}
}

// check fails unless reply is the one Dispatch takes for the delivery.
func (h *heldDelivery) check(t *testing.T, reply answerCall) string {
	t.Helper()
	if reply.route != h.route {
		t.Errorf("the reply went to %s, want %s", reply.route, h.route)
	}
	body := make(map[string]any, len(reply.body))
	for k, v := range reply.body {
		body[k] = v
	}
	words, _ := body["body"].(string)
	delete(body, "body")
	if !reflect.DeepEqual(body, h.body) {
		t.Errorf("the reply carries %v beside its words, want %v", body, h.body)
	}
	return words
}

// anAgentsMessage is an agent's Envoy message, which the meeting holds
// beside the one from Dispatch.
func anAgentsMessage() *envoy.Message {
	return &envoy.Message{EventID: "9c4e2a71-6b3d-4f5e-8a19-0d2c3b4a5f6e", SourceSession: "agent-7", Text: "The bridge is ready."}
}

// TestAHeldDispatchMessageNobodyHeardIsAnsweredInDispatch fails if a message
// Dispatch delivered, which the voice held while a meeting recorded and
// nobody asked for, does not get one reply in Dispatch, on its delivery's
// own reply route, as the unit's Envoy session, with the words of an agent's
// notice, when the write that clears it runs: at the meeting's end, at the
// discard of a meeting too short to keep, at the start's recovery of a
// meeting a crash left open, and as the meeting it came for ends. It fails
// if a delivery cleared and sent more than once is stored more than once,
// if a message the voice said or one held in a test recorder session gets a
// reply, if a reply goes before the unit's Envoy session opens, or if the
// unit gives up a reply Dispatch may still take, keeps one Dispatch refused
// or one past 72 hours, or keeps one it has no Dispatch client to send.
func TestAHeldDispatchMessageNobodyHeardIsAnsweredInDispatch(t *testing.T) {
	runParallel(t)
	t.Run("at the meeting's end", func(t *testing.T) {
		for _, h := range []heldDelivery{aDirectMessage, aMentionComment} {
			t.Run(h.name, func(t *testing.T) {
				r := newHeldDispatchRig(t, newReplyingDispatch(t), rigOptions{})
				r.unit.open(t)
				meeting := r.startMeeting(t)
				r.hold(t, meeting, h.message())
				r.hold(t, meeting, anAgentsMessage())
				r.endMeeting(t)
				words := h.check(t, r.storedReplies(t, 1)[0])
				waitUntil(t, "the agent's notice", func() bool { return len(r.unit.envoy.sends()) >= 1 })
				sent := r.unit.envoy.sends()
				if len(sent) != 1 || sent[0].Target != "agent-7" || sent[0].InReplyTo != anAgentsMessage().EventID {
					t.Fatalf("Envoy sends %+v, want only the agent's notice", sent)
				}
				if words == "" || words != sent[0].Message {
					t.Errorf("the reply says %q, want the words of the agent's notice, %q", words, sent[0].Message)
				}
				r.owesNothing(t)
			})
		}
	})

	t.Run("at the discard of a meeting too short to keep", func(t *testing.T) {
		r := newHeldDispatchRig(t, newReplyingDispatch(t), rigOptions{minSegments: 1})
		r.unit.open(t)
		meeting := r.startMeeting(t)
		r.hold(t, meeting, aDirectMessage.message())
		r.endMeeting(t)
		var status string
		if err := r.store.DB().QueryRow(`SELECT status FROM sessions WHERE id = ?`, meeting).Scan(&status); err != nil || status != "discarded" {
			t.Fatalf("the meeting is %q (%v), want it discarded", status, err)
		}
		aDirectMessage.check(t, r.storedReplies(t, 1)[0])
		r.owesNothing(t)
	})

	t.Run("at the recovery of a meeting a crash left open", func(t *testing.T) {
		r := newHeldDispatchRig(t, newReplyingDispatch(t), rigOptions{})
		meeting := r.startMeeting(t)
		r.hold(t, meeting, aMentionComment.message())
		r.crash(t)
		if ended := r.restart(t); !slices.Equal(ended, []string{meeting}) {
			t.Fatalf("the recovery ended %v, want %s", ended, meeting)
		}
		if owed := r.owed(t); len(owed) != 1 {
			t.Fatalf("the recovery queued %+v, want one notice", owed)
		}
		r.unit.open(t)
		aMentionComment.check(t, r.storedReplies(t, 1)[0])
		r.owesNothing(t)
	})

	t.Run("once for a delivery cleared and sent more than once", func(t *testing.T) {
		r := newHeldDispatchRig(t, newReplyingDispatch(t), rigOptions{})
		r.unit.open(t)
		meeting := r.startMeeting(t)
		m := aDirectMessage.message()
		r.hold(t, meeting, m)
		// The unit sends the notice and cannot forget it, as a unit that
		// stops between the two.
		if _, err := r.store.DB().Exec(`CREATE TRIGGER refuse_forget BEFORE DELETE ON unheard_notices BEGIN SELECT RAISE(FAIL, 'forget refused'); END`); err != nil {
			t.Fatal(err)
		}
		r.endMeeting(t)
		r.requests(t, 1)
		// Envoy delivers the message again while the next meeting records.
		next := r.startMeeting(t)
		if err := r.link.Deliver(context.Background(), m); err != nil {
			t.Fatal(err)
		}
		if item, found, err := r.store.VoiceReplyByEvent(m.EventID); err != nil || !found || item.Held || item.SessionID != meeting {
			t.Fatalf("delivered again, it is stored %+v, %v (%v); want it the ended meeting's and held no more", item, found, err)
		}
		r.requests(t, 2)
		// The unit restarts before it has forgotten the notice.
		r.crash(t)
		if _, err := r.store.DB().Exec(`DROP TRIGGER refuse_forget`); err != nil {
			t.Fatal(err)
		}
		if ended := r.restart(t); !slices.Equal(ended, []string{next}) {
			t.Fatalf("the recovery ended %v, want %s", ended, next)
		}
		r.unit.open(t)
		r.owesNothing(t)
		for _, request := range r.requests(t, 3) {
			aDirectMessage.check(t, request)
		}
		aDirectMessage.check(t, r.storedReplies(t, 1)[0])
	})

	t.Run("control: not for a message the voice said", func(t *testing.T) {
		r := newHeldDispatchRig(t, newReplyingDispatch(t), rigOptions{})
		r.unit.open(t)
		meeting := r.startMeeting(t)
		m := aDirectMessage.message()
		r.hold(t, meeting, m)
		item, found, err := r.store.VoiceReplyByEvent(m.EventID)
		if err != nil || !found {
			t.Fatalf("the held message: found %v, %v", found, err)
		}
		// The rig's voice said no words, so its own write before the end
		// (voice.Loop.BeforeSessionEnd) leaves every held message unmarked.
		// The test sets the mark in the same hook, after the voice's write,
		// as that write sets it when the voice's words say the message:
		// TestAMessageTheVoiceSaidJustBeforeTheMeetingEndedGetsNoNotice
		// (internal/voice) covers that side with a real voice loop.
		r.manager.SetBeforeSessionEndHook(func(sessionID string) {
			r.link.BeforeSessionEnd(sessionID)
			if err := r.store.SetHeldSaid(sessionID, []int64{item.ID}); err != nil {
				t.Errorf("the said mark: %v", err)
			}
		})
		r.hold(t, meeting, anAgentsMessage())
		r.endMeeting(t)
		// The agent's notice shows that the end's round ran.
		waitUntil(t, "the agent's notice", func() bool { return len(r.unit.envoy.sends()) >= 1 })
		r.settle(t)
		r.noRequests(t, "a message the voice said")
		if sent := r.unit.envoy.sends(); len(sent) != 1 || sent[0].Target != "agent-7" {
			t.Errorf("Envoy sends %+v, want only the agent's notice", sent)
		}
		if owed := r.owed(t); len(owed) != 0 {
			t.Errorf("the unit owes %+v, want nothing", owed)
		}
	})

	t.Run("control: not in a test recorder session", func(t *testing.T) {
		r := newHeldDispatchRig(t, newReplyingDispatch(t), rigOptions{})
		r.unit.open(t)
		r.manager.PauseCapture()
		if err := r.manager.ArmTestSessions(); err != nil {
			t.Fatal(err)
		}
		r.manager.ResumeCapture()
		meeting := r.startMeeting(t)
		var test bool
		if err := r.store.DB().QueryRow(`SELECT test_session FROM sessions WHERE id = ?`, meeting).Scan(&test); err != nil || !test {
			t.Fatalf("meeting %s is a test recorder session: %v (%v), want true", meeting, test, err)
		}
		r.hold(t, meeting, aDirectMessage.message())
		r.endMeeting(t)
		r.settle(t)
		r.noRequests(t, "a test recorder session")
		if owed := r.owed(t); len(owed) != 0 {
			t.Errorf("the unit owes %+v, want nothing", owed)
		}
	})

	t.Run("again later, while Dispatch cannot take it yet", func(t *testing.T) {
		delivery := "POST /api/v2/deliveries/" + nobodyHeardMessage + ":session:unit-session/replies"
		for _, tc := range []struct {
			name   string
			status int
			code   string
			routes []string // the requests of the first try, in order
		}{
			{"Dispatch answers 500", http.StatusInternalServerError, "", []string{aDirectMessage.route}},
			{"Dispatch answers 503", http.StatusServiceUnavailable, "", []string{aDirectMessage.route}},
			{"Dispatch answers 429", http.StatusTooManyRequests, "", []string{aDirectMessage.route}},
			{"Dispatch gives no answer", dropConnection, "", []string{aDirectMessage.route}},
			// A refusal of the route sends the answer to the delivery's own
			// route too, which this Dispatch refuses as well.
			{"the v1 address is gone (410 API_V1_ENDED)", http.StatusGone, "API_V1_ENDED", []string{aDirectMessage.route, delivery}},
			{"Dispatch serves no such route (404 NO_ROUTE)", http.StatusNotFound, "NO_ROUTE", []string{aDirectMessage.route, delivery}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				d := newReplyingDispatch(t)
				d.refuse(tc.status, tc.code)
				r := newHeldDispatchRig(t, d, rigOptions{})
				r.unit.open(t)
				meeting := r.startMeeting(t)
				r.hold(t, meeting, aDirectMessage.message())
				r.endMeeting(t)
				var routes []string
				for _, request := range r.requests(t, len(tc.routes)) {
					routes = append(routes, request.route)
				}
				if !reflect.DeepEqual(routes, tc.routes) {
					t.Fatalf("the unit sent %v, want %v", routes, tc.routes)
				}
				waitUntil(t, "the round to keep the notice for a retry", func() bool { return r.clock.Started(noticeRetry) >= 1 })
				if owed := r.owed(t); len(owed) != 1 {
					t.Fatalf("after Dispatch did not take the reply the unit owes %+v, want the notice", owed)
				}
				d.answer(0)
				r.clock.Advance(noticeRetry)
				aDirectMessage.check(t, r.storedReplies(t, 1)[0])
				r.owesNothing(t)
			})
		}
	})

	t.Run("never again once Dispatch refuses it", func(t *testing.T) {
		for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusConflict} {
			t.Run(http.StatusText(status), func(t *testing.T) {
				d := newReplyingDispatch(t)
				d.refuse(status, map[int]string{http.StatusNotFound: "COMMENT_NOT_FOUND"}[status])
				r := newHeldDispatchRig(t, d, rigOptions{})
				r.unit.open(t)
				meeting := r.startMeeting(t)
				r.hold(t, meeting, aDirectMessage.message())
				r.endMeeting(t)
				r.owesNothing(t)
				r.settle(t)
				r.requests(t, 1)
				if n := r.clock.Started(noticeRetry); n != 0 {
					t.Errorf("the round armed %d retries, want none", n)
				}
				if !strings.Contains(r.logs.String(), nobodyHeardMessage) {
					t.Errorf("log %q names no message", r.logs.String())
				}
			})
		}
	})

	t.Run("never by a unit with no Dispatch client", func(t *testing.T) {
		r := newHeldDispatchRig(t, newReplyingDispatch(t), rigOptions{noClient: true})
		r.unit.open(t)
		meeting := r.startMeeting(t)
		r.hold(t, meeting, aDirectMessage.message())
		r.endMeeting(t)
		r.owesNothing(t)
		r.settle(t)
		r.noRequests(t, "a unit with no Dispatch client")
		if sent := r.unit.envoy.sends(); len(sent) != 0 {
			t.Errorf("Envoy sends %+v, want none", sent)
		}
		if !strings.Contains(r.logs.String(), nobodyHeardMessage) {
			t.Errorf("log %q names no message", r.logs.String())
		}
	})

	t.Run("never after 72 hours", func(t *testing.T) {
		d := newReplyingDispatch(t)
		d.answer(http.StatusServiceUnavailable)
		r := newHeldDispatchRig(t, d, rigOptions{})
		meeting := r.startMeeting(t)
		r.hold(t, meeting, aDirectMessage.message())
		r.endMeeting(t)
		if owed := r.owed(t); len(owed) != 1 {
			t.Fatalf("the end queued %+v, want one notice", owed)
		}
		// The notice waited 73 hours for the unit's Envoy session.
		if _, err := r.store.DB().Exec(`UPDATE unheard_notices SET queued_at = ?`,
			time.Now().UTC().Add(-73*time.Hour).Format("2006-01-02T15:04:05.000000000Z07:00")); err != nil {
			t.Fatal(err)
		}
		r.unit.open(t)
		r.owesNothing(t)
		r.settle(t)
		r.requests(t, 1)
		if n := r.clock.Started(noticeRetry); n != 0 {
			t.Errorf("the round armed %d retries, want none", n)
		}
	})

	t.Run("as the meeting it came for ends", func(t *testing.T) {
		r := newHeldDispatchRig(t, newReplyingDispatch(t), rigOptions{})
		r.unit.open(t)
		meeting := r.startMeeting(t)
		r.endMeeting(t)
		// The voice read the meeting as recording just before its end.
		r.mu.Lock()
		r.late = meeting
		r.mu.Unlock()
		m := aMentionComment.message()
		if err := r.link.Deliver(context.Background(), m); err != nil {
			t.Fatal(err)
		}
		if item, found, err := r.store.VoiceReplyByEvent(m.EventID); err != nil || !found || item.Held || item.SessionID != meeting {
			t.Fatalf("stored %+v, %v (%v); want the message stored unheld in the ended meeting", item, found, err)
		}
		if words := aMentionComment.check(t, r.storedReplies(t, 1)[0]); !strings.Contains(words, "nobody heard this message") {
			t.Errorf("the reply says %q", words)
		}
		r.owesNothing(t)
	})
}
