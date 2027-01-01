package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/calendar"
	"github.com/sjawhar/ghost-wispr/internal/call"
	"github.com/sjawhar/ghost-wispr/internal/memnet"
)

const attendeeTestKey = "attendee-test-key"

// fakeAttendeeServer stands in for Attendee's web app on 127.0.0.1:8000: it
// refuses a request without the project's API key as Attendee's
// ApiKeyAuthentication does ("Authorization: Token <key>",
// bots/authentication.py), serves /api/v1 by the routes a test gives it, and
// records each request.
type fakeAttendeeServer struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	routes   map[string]http.HandlerFunc // "METHOD /path" below /api/v1
	requests []fakeAttendeeServerRequest
}

type fakeAttendeeServerRequest struct {
	Method, Path, Query string
	Body                []byte
}

func newFakeAttendeeServer(t *testing.T) *fakeAttendeeServer {
	t.Helper()
	return newFakeAttendeeServerOn(t, httptest.NewUnstartedServer)
}

// newFakeAttendeeServerOn starts the fake on the server newServer makes.
func newFakeAttendeeServerOn(t *testing.T, newServer func(http.Handler) *httptest.Server) *fakeAttendeeServer {
	t.Helper()
	f := &fakeAttendeeServer{t: t, routes: map[string]http.HandlerFunc{}}
	f.srv = newServer(http.HandlerFunc(f.serve))
	f.srv.Start()
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAttendeeServer) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if r.Header.Get("Authorization") != "Token "+attendeeTestKey {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"detail":"Invalid token"}`)
		return
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/api/v1")
	f.mu.Lock()
	f.requests = append(f.requests, fakeAttendeeServerRequest{Method: r.Method, Path: path, Query: r.URL.RawQuery, Body: body})
	h := f.routes[r.Method+" "+path]
	f.mu.Unlock()
	if !ok || h == nil {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"Not found"}`)
		return
	}
	r.Body = io.NopCloser(strings.NewReader(string(body)))
	w.Header().Set("Content-Type", "application/json")
	h(w, r)
}

func (f *fakeAttendeeServer) on(method, path string, h http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes[method+" "+path] = h
}

func (f *fakeAttendeeServer) calls(method, path string) []fakeAttendeeServerRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeAttendeeServerRequest
	for _, r := range f.requests {
		if r.Method == method && r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeAttendeeServer) client() *attendeeClient {
	c := newAttendeeClient(f.srv.URL, attendeeTestKey)
	// A host that stops the process for longer than attendeeTimeout, or than
	// the 30 s of http.DefaultTransport's dial, would fail a request that
	// nothing else fails. TestARequestToAttendeeEndsAfter15s holds the first,
	// on the virtual clock.
	c.http.Timeout, c.http.Transport = 0, f.srv.Client().Transport
	c.deleteDataRetry = time.Millisecond
	return c
}

// attendeeTestReply answers with status and a JSON body.
func attendeeTestReply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// attendeeTestBotJSON is a bot as BotSerializer writes it
// (bots/serializers.py:1911-1998), in state.
func attendeeTestBotJSON(id, state string) string {
	return `{"id":"` + id + `","metadata":{"event_id":"evt0001","nonce":"n1"},"meeting_url":"https://meet.google.com/abc-defg-hij",` +
		`"state":"` + state + `","events":[],"transcription_state":null,"recording_state":null,"join_at":null,"deduplication_key":null}`
}

func attendeeTestJSONEqual(t *testing.T, got []byte, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("the body is not JSON: %v\n%s", err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("the expected body is not JSON: %v", err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("body\n got %s\nwant %s", got, want)
	}
}

// TestTheBotHasNoTranscriptionAndItsLeaveSettings holds the body of POST
// /api/v1/bots, key for key as Attendee v1.100.6's CreateBotSerializer takes
// it, against the spec's table "The bot's settings": the Pi's bot name, the
// event's Meet link, metadata of the event id and the nonce alone, join_at
// only when the start is more than 60 s away, no recording file, no
// transcription, the mixed audio at 24000 and the per-participant audio at
// 16000 on one socket URL, the four triggers, and the leave settings, among
// them the host wait of the seconds to the event's end but at least 600.
func TestTheBotHasNoTranscriptionAndItsLeaveSettings(t *testing.T) {
	const (
		nonce   = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
		socket  = "wss://localhost:9443/attendee/audio/5e884898da28047151d0e56f8dc6292773603d0d6aabbdd62a11ef721d1542d8"
		webhook = "http://localhost:9081/attendee/webhook"
	)
	now := time.Date(2026, 12, 1, 16, 58, 0, 0, time.UTC)
	texts := call.Texts{BotName: "Ghost Wispr test (recording)", Consent: "consent text"}
	body := func(joinAt string, hostWait string) string {
		return `{
			"bot_name": "Ghost Wispr test (recording)",
			"meeting_url": "https://meet.google.com/abc-defg-hij",
			"metadata": {"event_id": "evt0001_20261201T170000Z", "nonce": "` + nonce + `"},` + joinAt + `
			"recording_settings": {"format": "none"},
			"transcription_settings": {"enabled": false},
			"websocket_settings": {
				"audio": {"url": "` + socket + `", "sample_rate": 24000},
				"per_participant_audio": {"url": "` + socket + `", "sample_rate": 16000}
			},
			"webhooks": [{"url": "` + webhook + `", "triggers": ["bot.state_change", "chat_messages.update", "participant_events.join_leave", "bot_logs.update"]}],
			"automatic_leave_settings": {
				"silence_timeout_seconds": 14400,
				"only_participant_in_meeting_timeout_seconds": 14400,
				"wait_for_host_to_start_meeting_timeout_seconds": ` + hostWait + `,
				"waiting_room_timeout_seconds": 900
			},
			"google_meet_settings": {"use_login": false}
		}`
	}
	cases := []struct {
		name       string
		start, end time.Time
		want       string
	}{
		{
			name:  "start 120 s away: join_at is the start; host wait to the end",
			start: time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC),
			end:   time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC),
			want:  body(`"join_at": "2026-12-01T17:00:00Z",`, "3720"),
		},
		{
			name:  "start 61 s away, in another zone: join_at in UTC",
			start: time.Date(2026, 12, 1, 8, 59, 1, 0, time.FixedZone("PST", -8*3600)),
			end:   time.Date(2026, 12, 1, 19, 0, 0, 0, time.UTC),
			want:  body(`"join_at": "2026-12-01T16:59:01Z",`, "7320"),
		},
		{
			name:  "start exactly 60 s away: no join_at; host wait at least 600",
			start: time.Date(2026, 12, 1, 16, 59, 0, 0, time.UTC),
			end:   time.Date(2026, 12, 1, 17, 5, 0, 0, time.UTC),
			want:  body("", "600"),
		},
		{
			name:  "started already: no join_at",
			start: time.Date(2026, 12, 1, 16, 30, 0, 0, time.UTC),
			end:   time.Date(2026, 12, 1, 17, 30, 0, 0, time.UTC),
			want:  body("", "1920"),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeAttendeeServer(t)
			f.on(http.MethodPost, "/bots", attendeeTestReply(http.StatusCreated, attendeeTestBotJSON("bot_1", "joining")))
			ev := calendar.Event{
				ID: "evt0001_20261201T170000Z", Organizer: "organizer@example.com", MeetURL: "https://meet.google.com/abc-defg-hij",
				Start: c.start, End: c.end, Joins: 1,
			}
			if _, err := f.client().CreateBot(context.Background(), botSettingsFor(ev, texts, nonce, socket, webhook, now)); err != nil {
				t.Fatalf("CreateBot: %v", err)
			}
			posts := f.calls(http.MethodPost, "/bots")
			if len(posts) != 1 {
				t.Fatalf("Attendee got %d POST /api/v1/bots, want 1", len(posts))
			}
			attendeeTestJSONEqual(t, posts[0].Body, c.want)
		})
	}
}

// TestDeleteDataRetriesUntilAttendeeAccepts holds that DeleteData calls
// delete_data again while Attendee refuses it, as it does with 400 until the
// bot reaches ended or fatal_error (bots/bots_api_views.py:638-643), returns
// once Attendee accepts, and gives up only when its context ends.
func TestDeleteDataRetriesUntilAttendeeAccepts(t *testing.T) {
	const refusal = `{"error":"Bot is not in a state where the data deleted event can be created"}`
	t.Run("400 twice, then 200", func(t *testing.T) {
		f := newFakeAttendeeServer(t)
		var mu sync.Mutex
		n := 0
		f.on(http.MethodPost, "/bots/bot_1/delete_data", func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			n++
			attempt := n
			mu.Unlock()
			if attempt <= 2 {
				attendeeTestReply(http.StatusBadRequest, refusal)(w, nil)
				return
			}
			attendeeTestReply(http.StatusOK, attendeeTestBotJSON("bot_1", "data_deleted"))(w, nil)
		})
		f.on(http.MethodGet, "/bots/bot_1", attendeeTestReply(http.StatusOK, attendeeTestBotJSON("bot_1", "post_processing")))
		var err error
		clockDo(t, 10*time.Second, func() { err = f.client().DeleteData(t.Context(), "bot_1") }, "DeleteData")
		if err != nil {
			t.Fatalf("DeleteData: %v", err)
		}
		if got := len(f.calls(http.MethodPost, "/bots/bot_1/delete_data")); got != 3 {
			t.Errorf("Attendee got %d delete_data calls, want 3", got)
		}
	})
	// A refused try comes again every 5 s, and the last ends with the context,
	// with the context's own error: its deadline, or a cancel.
	for _, end := range []struct {
		name string
		with func(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc)
		want error
	}{
		{"refused until the context's deadline", context.WithTimeout, context.DeadlineExceeded},
		{"refused until the context is canceled", func(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			time.AfterFunc(d, cancel)
			return ctx, cancel
		}, context.Canceled},
	} {
		runInBubble(t, end.name, func(t *testing.T) {
			ln := memnet.Listen()
			f := newFakeAttendeeServerOn(t, memServer(ln))
			began, from := time.Now(), momentNow()
			var tries []time.Duration // the handler's, read once DeleteData returned
			f.on(http.MethodPost, "/bots/bot_1/delete_data", func(w http.ResponseWriter, r *http.Request) {
				tries = append(tries, time.Since(began))
				attendeeTestReply(http.StatusBadRequest, refusal)(w, r)
			})
			f.on(http.MethodGet, "/bots/bot_1", attendeeTestReply(http.StatusOK, attendeeTestBotJSON("bot_1", "leaving")))
			c := newAttendeeClient(f.srv.URL, attendeeTestKey)
			transport := &http.Transport{DialContext: dialOnly(ln, memHTTPAddr)}
			t.Cleanup(transport.CloseIdleConnections)
			c.http.Transport = transport
			ctx, cancel := end.with(t.Context(), 12*time.Second)
			defer cancel()
			err := c.DeleteData(ctx, "bot_1")
			if took := time.Since(began); !errors.Is(err, end.want) || took != 12*time.Second {
				t.Fatalf("DeleteData ended after %v with %v; want %v after 12s", took, err, end.want)
			}
			if want := []time.Duration{0, 5 * time.Second, 10 * time.Second}; !slices.Equal(tries, want) {
				t.Fatalf("Attendee got delete_data at %v, want it at %v", tries, want)
			}
			if own := momentNow().after(t, from, 12*time.Second+200*time.Millisecond) - 12*time.Second; own >= 200*time.Millisecond {
				t.Fatalf("DeleteData's three tries computed or were in system calls for %v; want less than 200ms", own)
			}
		})
	}
}

// TestDeleteDataStopsWhenTheDataIsAlreadyDeleted holds that DeleteData
// returns when upkeep, which also deletes each ended bot's data, got there
// first: Attendee then refuses delete_data with the same 400 for good, and
// the bot reads data_deleted.
func TestDeleteDataStopsWhenTheDataIsAlreadyDeleted(t *testing.T) {
	f := newFakeAttendeeServer(t)
	f.on(http.MethodPost, "/bots/bot_1/delete_data", attendeeTestReply(http.StatusBadRequest, `{"error":"Bot is not in a state where the data deleted event can be created"}`))
	f.on(http.MethodGet, "/bots/bot_1", attendeeTestReply(http.StatusOK, attendeeTestBotJSON("bot_1", "data_deleted")))
	var err error
	clockDo(t, 2*time.Second, func() { err = f.client().DeleteData(t.Context(), "bot_1") }, "DeleteData")
	if err != nil {
		t.Fatalf("DeleteData: %v", err)
	}
	if got := len(f.calls(http.MethodPost, "/bots/bot_1/delete_data")); got != 1 {
		t.Errorf("Attendee got %d delete_data calls, want 1", got)
	}
}

// TestTheAttendeeClientReadsEveryPageOfBotsAndChat holds that the client
// follows Attendee's cursor pages (CursorPagination, 25 a page,
// bots/bots_api_views.py:137-139,1050-1052) to the last, and reads each bot's
// state, its metadata's event id and nonce, its events oldest first, its
// join_at (none when null), and each chat line's id, sender, text and time.
func TestTheAttendeeClientReadsEveryPageOfBotsAndChat(t *testing.T) {
	f := newFakeAttendeeServer(t)
	bot1 := `{"id":"bot_1","metadata":{"event_id":"evt0001","nonce":"n1"},"meeting_url":"https://meet.google.com/abc-defg-hij","state":"joined_recording",` +
		`"events":[{"type":"join_requested","created_at":"2026-12-01T16:59:35.000001Z"},{"type":"joined_meeting","created_at":"2026-12-01T17:00:03Z"}],` +
		`"transcription_state":null,"recording_state":"in_progress","join_at":"2026-12-01T17:00:00Z","deduplication_key":null}`
	bot2 := `{"id":"bot_2","metadata":null,"meeting_url":"https://meet.google.com/abc-defg-hij","state":"ended",` +
		`"events":[{"type":"join_requested","created_at":"2026-12-01T15:00:00Z"},{"type":"leave_requested","sub_type":"auto_leave_silence","created_at":"2026-12-01T16:00:00.5+00:00"}],` +
		`"transcription_state":null,"recording_state":null,"join_at":null,"deduplication_key":null}`
	page := func(next, results string) string {
		if next == "" {
			return `{"next":null,"previous":null,"results":[` + results + `]}`
		}
		return `{"next":"` + f.srv.URL + next + `","previous":null,"results":[` + results + `]}`
	}
	f.on(http.MethodGet, "/bots", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("cursor") {
		case "":
			attendeeTestReply(http.StatusOK, page("/api/v1/bots?cursor=cD0yMDI2", bot1))(w, r)
		case "cD0yMDI2":
			attendeeTestReply(http.StatusOK, page("", bot2))(w, r)
		default:
			attendeeTestReply(http.StatusBadRequest, `{"detail":"Invalid cursor"}`)(w, r)
		}
	})
	f.on(http.MethodGet, "/bots/bot_1", attendeeTestReply(http.StatusOK, bot1))
	line := func(id, text string, ts int64) string {
		b, _ := json.Marshal(map[string]any{
			"id": id, "text": text, "timestamp_ms": ts * 1000, "timestamp": ts, "to": "everyone",
			"sender_name": "Zo\u00eb", "sender_uuid": "spaces/AAQAbc123/devices/42", "sender_user_uuid": nil, "additional_data": map[string]any{},
		})
		return string(b)
	}
	f.on(http.MethodGet, "/bots/bot_1/chat_messages", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "" {
			attendeeTestReply(http.StatusOK, page("/api/v1/bots/bot_1/chat_messages?cursor=cj0x", line("msg_1", "wispr pause", 1764608400)))(w, r)
			return
		}
		attendeeTestReply(http.StatusOK, page("", line("msg_2", "<b>&</b>", 1764608401)))(w, r)
	})
	c := f.client()
	ctx := context.Background()

	wantBot1 := bot{ID: "bot_1", State: "joined_recording", EventID: "evt0001", Nonce: "n1", Events: []botEvent{
		{Type: "join_requested", At: time.Date(2026, 12, 1, 16, 59, 35, 1000, time.UTC)},
		{Type: "joined_meeting", At: time.Date(2026, 12, 1, 17, 0, 3, 0, time.UTC)},
	}, JoinAt: time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC)}
	wantBot2 := bot{ID: "bot_2", State: "ended", Events: []botEvent{
		{Type: "join_requested", At: time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)},
		{Type: "leave_requested", SubType: "auto_leave_silence", At: time.Date(2026, 12, 1, 16, 0, 0, 500_000_000, time.UTC)},
	}}
	bots, err := c.Bots(ctx)
	if err != nil {
		t.Fatalf("Bots: %v", err)
	}
	attendeeTestSameBots(t, bots, []bot{wantBot1, wantBot2})

	one, err := c.Bot(ctx, "bot_1")
	if err != nil {
		t.Fatalf("Bot: %v", err)
	}
	attendeeTestSameBots(t, []bot{one}, []bot{wantBot1})

	lines, err := c.ChatMessages(ctx, "bot_1")
	if err != nil {
		t.Fatalf("ChatMessages: %v", err)
	}
	want := []chatMessage{
		{ID: "msg_1", SenderID: "spaces/AAQAbc123/devices/42", Text: "wispr pause", At: time.Unix(1764608400, 0)},
		{ID: "msg_2", SenderID: "spaces/AAQAbc123/devices/42", Text: "<b>&</b>", At: time.Unix(1764608401, 0)},
	}
	if len(lines) != len(want) {
		t.Fatalf("ChatMessages gave %d lines, want %d: %+v", len(lines), len(want), lines)
	}
	for i := range want {
		g, w := lines[i], want[i]
		if g.ID != w.ID || g.SenderID != w.SenderID || g.Text != w.Text || !g.At.Equal(w.At) {
			t.Errorf("line %d: got %+v, want %+v", i, g, w)
		}
	}
}

func attendeeTestSameBots(t *testing.T, got, want []bot) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d bots, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		g, w := got[i], want[i]
		same := g.ID == w.ID && g.State == w.State && g.EventID == w.EventID && g.Nonce == w.Nonce && g.JoinAt.Equal(w.JoinAt) && len(g.Events) == len(w.Events)
		for j := 0; same && j < len(w.Events); j++ {
			same = g.Events[j].Type == w.Events[j].Type && g.Events[j].SubType == w.Events[j].SubType && g.Events[j].At.Equal(w.Events[j].At)
		}
		if !same {
			t.Errorf("bot %d: got %+v, want %+v", i, g, w)
		}
	}
}

// TestTheAttendeeClientPostsChatAndLeave holds the bodies and paths of the
// chat post (BotChatMessageRequestSerializer: "message", sent to everyone by
// default, bots/serializers.py:1078-1108) and of the leave, and that a
// refusal is an error that names its status.
func TestTheAttendeeClientPostsChatAndLeave(t *testing.T) {
	f := newFakeAttendeeServer(t)
	f.on(http.MethodPost, "/bots/bot_1/send_chat_message", attendeeTestReply(http.StatusOK, ""))
	f.on(http.MethodPost, "/bots/bot_1/leave", attendeeTestReply(http.StatusOK, attendeeTestBotJSON("bot_1", "leaving")))
	f.on(http.MethodPost, "/bots/bot_2/leave", attendeeTestReply(http.StatusBadRequest, `{"error":"Bot is in state ended"}`))
	c := f.client()
	ctx := context.Background()
	if err := c.Chat(ctx, "bot_1", "Type 'wispr resume' <to> resume & go."); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	posts := f.calls(http.MethodPost, "/bots/bot_1/send_chat_message")
	if len(posts) != 1 {
		t.Fatalf("Attendee got %d chat posts, want 1", len(posts))
	}
	attendeeTestJSONEqual(t, posts[0].Body, `{"message": "Type 'wispr resume' <to> resume & go."}`)

	if err := c.Leave(ctx, "bot_1"); err != nil {
		t.Fatalf("Leave: %v", err)
	}
	if got := len(f.calls(http.MethodPost, "/bots/bot_1/leave")); got != 1 {
		t.Errorf("Attendee got %d leave calls, want 1", got)
	}
	err := c.Leave(ctx, "bot_2")
	var se *attendeeStatusError
	if !errors.As(err, &se) || se.Status != http.StatusBadRequest {
		t.Fatalf("Leave of an ended bot returned %v, want an attendeeStatusError with 400", err)
	}
	if strings.Contains(err.Error(), "ended") {
		t.Errorf("the error %q carries Attendee's text; it must give only the call and the status", err)
	}
}

// TestTheAttendeeClientReachesAttendeeOnASocket holds that the client as the
// bridge makes it, with its own transport, gets each kind of request to a server
// on a socket, whole, and its answer back. Every other test of the client gives
// it another transport.
func TestTheAttendeeClientReachesAttendeeOnASocket(t *testing.T) {
	f := newFakeAttendeeServer(t)
	f.on(http.MethodGet, "/bots/bot_1", attendeeTestReply(http.StatusOK, attendeeTestBotJSON("bot_1", "joining")))
	f.on(http.MethodPost, "/bots/bot_1/send_chat_message", attendeeTestReply(http.StatusOK, "{}"))
	f.on(http.MethodPost, "/bots/bot_1/delete_data", attendeeTestReply(http.StatusOK, "{}"))
	f.on(http.MethodDelete, "/bots/bot_1", attendeeTestReply(http.StatusOK, "{}"))
	c := newAttendeeClient(f.srv.URL, attendeeTestKey)
	var got bot
	for _, tc := range []struct {
		name, method, path, body string
		call                     func(ctx context.Context) error
	}{
		{"Bot", http.MethodGet, "/bots/bot_1", "", func(ctx context.Context) (err error) { got, err = c.Bot(ctx, "bot_1"); return err }},
		{"Chat", http.MethodPost, "/bots/bot_1/send_chat_message", `{"message":"hello"}`, func(ctx context.Context) error { return c.Chat(ctx, "bot_1", "hello") }},
		{"DeleteData", http.MethodPost, "/bots/bot_1/delete_data", "", func(ctx context.Context) error { return c.DeleteData(ctx, "bot_1") }},
		{"Remove", http.MethodDelete, "/bots/bot_1", "", func(ctx context.Context) error { return c.Remove(ctx, "bot_1") }},
	} {
		// DeleteData tries again until its context ends.
		var err error
		clockUnstopped(t, func() {
			ctx, cancel := context.WithTimeout(t.Context(), clockWaitLimit)
			defer cancel()
			err = tc.call(ctx)
		})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		calls := f.calls(tc.method, tc.path)
		if len(calls) == 0 || string(calls[0].Body) != tc.body {
			t.Fatalf("%s: Attendee got %+v, want a %s of %s with the body %q", tc.name, calls, tc.method, tc.path, tc.body)
		}
	}
	if got.ID != "bot_1" || got.State != "joining" {
		t.Fatalf("Bot = %+v; want bot_1, joining", got)
	}
}

// TestARequestToAttendeeEndsAfter15s holds that the client gives a request that
// Attendee never answers 15 s, no more and no less.
func TestARequestToAttendeeEndsAfter15s(t *testing.T) {
	bubble(t, func(t *testing.T) {
		c := silentAttendee()
		clockLimit(t, 15*time.Second, func(ctx context.Context) error {
			_, err := c.Bot(ctx, "bot_1")
			return err
		})
	})
}

// noAnswer is a server that never answers: it ends with the request.
func noAnswer(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// silentAttendee is the bridge's client of an Attendee that never answers:
// each call on it ends with its context alone.
func silentAttendee() *attendeeClient {
	c := newAttendeeClient("http://attendee.invalid", attendeeTestKey)
	c.http.Transport = watchRoundTrip(noAnswer)
	return c
}

// TestTheAttendeeClientReadsTheJoinsAndLeaves holds that ParticipantEvents
// follows every page of GET /bots/{id}/participant_events and gives the joins
// and leaves alone, oldest first, with each participant's Meet id, name and
// time; Attendee's speech, screen share and update events on the same list
// are not joins or leaves (ParticipantEventTypes, bots/models.py:2383-2404).
func TestTheAttendeeClientReadsTheJoinsAndLeaves(t *testing.T) {
	f := newFakeAttendeeServer(t)
	event := func(id, uuid, name, kind string, ms int64) string {
		b, _ := json.Marshal(map[string]any{
			"id": id, "participant_name": name, "participant_uuid": uuid, "participant_user_uuid": nil,
			"participant_is_host": false, "event_type": kind, "event_data": map[string]any{}, "timestamp_ms": ms,
		})
		return string(b)
	}
	f.on(http.MethodGet, "/bots/bot_1/participant_events", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "" {
			attendeeTestReply(http.StatusOK, `{"next":"`+f.srv.URL+`/api/v1/bots/bot_1/participant_events?cursor=cD0x","previous":null,"results":[`+
				event("pe_1", "spaces/s/devices/1", "Zo\u00eb", "join", 1764608400000)+","+
				event("pe_2", "spaces/s/devices/1", "Zo\u00eb", "speech_start", 1764608401000)+","+
				event("pe_3", "spaces/s/devices/2", "Ann <a> & b", "join", 1764608402500)+`]}`)(w, r)
			return
		}
		attendeeTestReply(http.StatusOK, `{"next":null,"previous":null,"results":[`+
			event("pe_4", "spaces/s/devices/1", "Zo\u00eb", "update", 1764608403000)+","+
			event("pe_5", "spaces/s/devices/1", "Zo\u00eb", "screenshare_start", 1764608404000)+","+
			event("pe_6", "spaces/s/devices/1", "Zo\u00eb", "leave", 1764608405000)+`]}`)(w, r)
	})
	got, err := f.client().ParticipantEvents(context.Background(), "bot_1")
	if err != nil {
		t.Fatalf("ParticipantEvents: %v", err)
	}
	want := []participantEvent{
		{ID: "spaces/s/devices/1", Name: "Zo\u00eb", Join: true, At: time.UnixMilli(1764608400000)},
		{ID: "spaces/s/devices/2", Name: "Ann <a> & b", Join: true, At: time.UnixMilli(1764608402500)},
		{ID: "spaces/s/devices/1", Name: "Zo\u00eb", Join: false, At: time.UnixMilli(1764608405000)},
	}
	if len(got) != len(want) {
		t.Fatalf("ParticipantEvents gave %d events, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.ID != w.ID || g.Name != w.Name || g.Join != w.Join || !g.At.Equal(w.At) {
			t.Errorf("event %d: got %+v, want %+v", i, g, w)
		}
	}
}

// TestTheBotsSignInAndTheMeasuringBotsBody holds two bodies of POST
// /api/v1/bots beside the call's bot's (TestTheBotHasNoTranscriptionAndItsLeaveSettings):
// a bot whose settings sign it in has google_meet_settings.use_login true
// (Attendee bots/serializers.py:834-838, GOOGLE_MEET_SETTINGS_SCHEMA), as the
// callfault build's run spec asks by default (the sign-in contract, section
// 3); and measure_bot's bot names itself in its metadata beside its nonce,
// has no event id, takes only the call's mix on its own socket and no
// webhook. Attendee's answer of a measuring bot reads back as one, with no
// event.
func TestTheBotsSignInAndTheMeasuringBotsBody(t *testing.T) {
	const socket = "wss://localhost:9443/attendee/measure/abc123"
	f := newFakeAttendeeServer(t)
	f.on(http.MethodPost, "/bots", attendeeTestReply(http.StatusCreated,
		`{"id":"bot_9","metadata":{"measure_bot":"true","nonce":"n-7"},"meeting_url":"https://meet.google.com/abc-defg-hij","state":"joining","events":[],"join_at":null}`))
	measuring := botSettings{
		BotName: "Ghost Wispr test measurer", MeetingURL: "https://meet.google.com/abc-defg-hij", Nonce: "n-7",
		SocketURL: socket, HostWaitSeconds: 900, UseLogin: true, Measuring: true,
	}
	got, err := f.client().CreateBot(context.Background(), measuring)
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	if !got.Measuring || got.EventID != "" || got.Nonce != "n-7" {
		t.Fatalf("the answer reads %+v, want a measuring bot of nonce n-7 with no event", got)
	}
	posts := f.calls(http.MethodPost, "/bots")
	if len(posts) != 1 {
		t.Fatalf("Attendee got %d POST /api/v1/bots, want 1", len(posts))
	}
	attendeeTestJSONEqual(t, posts[0].Body, `{
		"bot_name": "Ghost Wispr test measurer",
		"meeting_url": "https://meet.google.com/abc-defg-hij",
		"metadata": {"measure_bot": "true", "nonce": "n-7"},
		"recording_settings": {"format": "none"},
		"transcription_settings": {"enabled": false},
		"websocket_settings": {"audio": {"url": "`+socket+`", "sample_rate": 24000}},
		"automatic_leave_settings": {
			"silence_timeout_seconds": 14400,
			"only_participant_in_meeting_timeout_seconds": 14400,
			"wait_for_host_to_start_meeting_timeout_seconds": 900,
			"waiting_room_timeout_seconds": 900
		},
		"google_meet_settings": {"use_login": true}
	}`)

	ev := calendar.Event{ID: "evt0001", MeetURL: "https://meet.google.com/abc-defg-hij", Start: time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC), End: time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC)}
	signedIn := botSettingsFor(ev, call.Texts{BotName: "Ghost Wispr test (recording)"}, "n-8", "wss://localhost:9443/attendee/audio/def", "http://localhost:9081/attendee/webhook", ev.Start)
	if signedIn.UseLogin {
		t.Fatal("botSettingsFor signs the bot in: only the callfault build's run spec does")
	}
	signedIn.UseLogin = true
	body, err := json.Marshal(signedIn)
	if err != nil {
		t.Fatal(err)
	}
	var b struct {
		Metadata           map[string]string `json:"metadata"`
		GoogleMeetSettings map[string]any    `json:"google_meet_settings"`
		WebsocketSettings  map[string]any    `json:"websocket_settings"`
		Webhooks           []any             `json:"webhooks"`
	}
	if err := json.Unmarshal(body, &b); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(b.GoogleMeetSettings, map[string]any{"use_login": true}) ||
		!reflect.DeepEqual(b.Metadata, map[string]string{"event_id": "evt0001", "nonce": "n-8"}) ||
		len(b.WebsocketSettings) != 2 || len(b.Webhooks) != 1 {
		t.Fatalf("a signed-in call's bot = %s, want use_login true and the call's bot's metadata, two sockets and its webhook", body)
	}
}
