package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The questions each think model must answer alone: one it answers in words,
// and one it answers by calling wispr_state. The unit's prompt has the voice
// speak only when someone calls Wispr.
const (
	liveThinkQuestion  = "Wispr, what is the capital of France?"
	liveThinkFunctionQ = "Wispr, is the recording light on right now?"
	liveThinkWait      = 45 * time.Second
)

// liveThinkModels checks that each think model voice C's Settings carry
// answers alone, with the unit's own function set: Deepgram's think step
// failed for both on the Pi (THINK_REQUEST_FAILED, then FAILED_TO_THINK;
// infra1027-reports voice-debug/s2-3-live RESULTS-think.md), while a session
// still opened, so opening one proves nothing. Voice C's session runs as the
// unit runs it, through a relay (thinkRelay) that keeps one think entry of
// its Settings, types the questions to Deepgram, and reads Deepgram's answer,
// Warnings and Errors, which the session does not report.
func liveThinkModels(ctx context.Context, t *testing.T, cfg *config.Config) {
	t.Helper()
	functions := liveUnitFunctions(t, cfg)
	c, err := voiceCConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	upstream := cmp.Or(c.URL, dgagent.DefaultURL)
	// The Settings' think entries, as the unit sends them, in Deepgram's order.
	probe := newThinkRelay(t, upstream, -1)
	conv := probe.open(ctx, t, c, functions)
	_ = conv.Close()
	entries := probe.entries()
	if len(entries) == 0 {
		t.Fatal("voice C's Settings carry no think entry")
	}
	for i, entry := range entries {
		t.Run("think "+entry+" alone", func(t *testing.T) {
			relay := newThinkRelay(t, upstream, i)
			conv := relay.open(ctx, t, c, functions)
			defer func() { _ = conv.Close() }()
			if got := relay.entries(); len(got) <= i || got[i] != entry {
				t.Fatalf("the session sent think entries %q, want %q at %d", got, entry, i)
			}
			relay.ask(t, liveThinkQuestion)
			answer, spoke := relay.answer(t)
			t.Logf("%s answered %q, with %d bytes of speech", entry, answer, spoke)
			relay.ask(t, liveThinkFunctionQ)
			called := relay.called(t)
			t.Logf("%s called %q", entry, called)
			if !slices.Contains(called, "wispr_state") {
				t.Errorf("%s called %q for %q, want wispr_state", entry, called, liveThinkFunctionQ)
			}
		})
	}
}

// liveUnitFunctions is the unit's function set, as main.go builds it
// (voiceFunctions over its Dispatch client and Envoy agents; see
// timelineProductFor), with stand-ins where a config gives no Dispatch token
// or Envoy URL: which dependencies are present decides what the set
// declares, and no function runs here.
func liveUnitFunctions(t *testing.T, cfg *config.Config) []tools.Function {
	t.Helper()
	c := *cfg
	c.DispatchToken = cmp.Or(c.DispatchToken, "live-think-check")
	c.Concierge.DispatchURL = cmp.Or(c.Concierge.DispatchURL, "https://dispatch.invalid")
	c.Concierge.EnvoyURL = cmp.Or(c.Concierge.EnvoyURL, "http://127.0.0.1:9")
	logger := slog.New(slog.DiscardHandler)
	set := voiceFunctions(unitDispatch(&c, logger), timelineNoRecord{}, nil, timelineNoRecord{}, newUnitAgents(&c, &envoyLifetime{}, logger), nil,
		voiceFunctionOptions{projectKeys: func() []string { return []string{"INFRA", "LINUX"} }})
	functions := set.Functions()
	names := make([]string, len(functions))
	for i := range functions {
		names[i] = functions[i].Name
	}
	t.Logf("the unit's %d functions: %s", len(functions), strings.Join(names, " "))
	if len(functions) != 14 || !slices.Contains(names, "wispr_state") {
		t.Fatalf("the unit's function set declares %d functions (%s), want the 14 the Pi's declares, wispr_state among them", len(functions), strings.Join(names, " "))
	}
	return functions
}

// thinkRelay is a WebSocket relay between voice C's session and Deepgram's
// Voice Agent. It passes every message on as it comes, but keeps think entry
// keep alone in the Settings the session sends (every entry when keep < 0),
// types questions to Deepgram as InjectUserMessage, and keeps what Deepgram
// sends for the test to read.
type thinkRelay struct {
	upstream string
	keep     int
	srv      *httptest.Server
	msgs     chan relayMessage
	mu       sync.Mutex
	up       *websocket.Conn
	think    []string // provider/model of each think entry the session sent
	warnings []string
}

// relayMessage is one message of Deepgram's, as the relay read it: a text
// message's fields, or Audio bytes of speech.
type relayMessage struct {
	Type        string `json:"type"`
	Role        string `json:"role"`
	Content     string `json:"content"`
	Code        string `json:"code"`
	Description string `json:"description"`
	Functions   []struct {
		Name string `json:"name"`
	} `json:"functions"`
	Audio int `json:"-"`
	Err   error
}

func newThinkRelay(t *testing.T, upstream string, keep int) *thinkRelay {
	r := &thinkRelay{upstream: upstream, keep: keep, msgs: make(chan relayMessage, 4096)}
	r.srv = httptest.NewServer(http.HandlerFunc(r.serve))
	t.Cleanup(r.srv.Close)
	return r
}

// open opens voice C's session through the relay, with the unit's functions
// and a speaker that plays nothing.
func (r *thinkRelay) open(ctx context.Context, t *testing.T, c *dgagent.Config, functions []tools.Function) voice.Conversation {
	t.Helper()
	cc := *c
	cc.URL = "ws" + strings.TrimPrefix(r.srv.URL, "http") + "/v1/agent/converse"
	v, err := dgagent.New(&cc)
	if err != nil {
		t.Fatal(err)
	}
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, context.Canceled }})
	t.Cleanup(func() { _ = out.Close() })
	// The session lives as long as the context Open takes (dgagent), so it
	// takes the test's own; Open bounds its handshake itself.
	conv, err := v.Open(ctx, &voice.Start{SessionID: "live-think", Out: out, Functions: functions})
	if err != nil {
		t.Fatalf("voice C did not open: %v; Deepgram said %s", err, r.said())
	}
	go func() {
		for range conv.Events() { //nolint:revive // the events are drained; the relay reads Deepgram's own messages
		}
	}()
	return conv
}

var relayUpgrader = websocket.Upgrader{}

func (r *thinkRelay) serve(w http.ResponseWriter, req *http.Request) {
	down, err := relayUpgrader.Upgrade(w, req, nil)
	if err != nil {
		return
	}
	defer func() { _ = down.Close() }()
	dctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	up, resp, err := websocket.DefaultDialer.DialContext(dctx, r.upstream, http.Header{"Authorization": req.Header.Values("Authorization")})
	cancel()
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		err = fmt.Errorf("the relay could not reach Deepgram: %w", err)
		r.mu.Lock()
		r.warnings = append(r.warnings, err.Error())
		r.mu.Unlock()
		r.msgs <- relayMessage{Err: err}
		return
	}
	defer func() { _ = up.Close() }()
	r.mu.Lock()
	r.up = up
	r.mu.Unlock()
	go func() { // Deepgram → the session
		defer func() { _ = down.Close() }()
		for {
			kind, data, err := up.ReadMessage()
			if err != nil {
				r.msgs <- relayMessage{Err: err}
				return
			}
			m := relayMessage{Audio: len(data)}
			if kind == websocket.TextMessage {
				m = relayMessage{}
				_ = json.Unmarshal(data, &m)
				if m.Type == "Warning" {
					r.mu.Lock()
					r.warnings = append(r.warnings, m.Code+": "+m.Description)
					r.mu.Unlock()
				}
			}
			r.msgs <- m
			if down.WriteMessage(kind, data) != nil {
				return
			}
		}
	}()
	for { // the session → Deepgram
		kind, data, err := down.ReadMessage()
		if err != nil {
			return
		}
		if kind == websocket.TextMessage {
			data = r.settings(data)
		}
		r.mu.Lock()
		err = up.WriteMessage(kind, data)
		r.mu.Unlock()
		if err != nil {
			return
		}
	}
}

// settings is the session's message data, with think entry keep alone when
// it is the Settings; it keeps each entry's provider/model.
func (r *thinkRelay) settings(data []byte) []byte {
	var m map[string]json.RawMessage
	var kind string
	if json.Unmarshal(data, &m) != nil || json.Unmarshal(m["type"], &kind) != nil || kind != "Settings" {
		return data
	}
	var agent map[string]json.RawMessage
	var think []json.RawMessage
	if json.Unmarshal(m["agent"], &agent) != nil || json.Unmarshal(agent["think"], &think) != nil {
		return data
	}
	names := make([]string, len(think))
	for i, entry := range think {
		var e struct {
			Provider struct{ Type, Model string } `json:"provider"`
		}
		_ = json.Unmarshal(entry, &e)
		names[i] = e.Provider.Type + "/" + e.Provider.Model
	}
	r.mu.Lock()
	r.think = names
	r.mu.Unlock()
	if r.keep < 0 || r.keep >= len(think) {
		return data
	}
	var err error
	if agent["think"], err = json.Marshal(think[r.keep : r.keep+1]); err != nil {
		return data
	}
	if m["agent"], err = json.Marshal(agent); err != nil {
		return data
	}
	out, err := json.Marshal(m)
	if err != nil {
		return data
	}
	return out
}

func (r *thinkRelay) entries() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.think)
}

// said is Deepgram's Warnings so far, for a failure.
func (r *thinkRelay) said() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.warnings) == 0 {
		return "no Warning"
	}
	return fmt.Sprintf("%d Warnings: %s", len(r.warnings), strings.Join(r.warnings, " | "))
}

// ask types question to Deepgram, as the room's words.
func (r *thinkRelay) ask(t *testing.T, question string) {
	t.Helper()
	data, err := json.Marshal(map[string]string{"type": "InjectUserMessage", "content": question})
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.up == nil {
		t.Fatal("the relay has no connection to Deepgram")
	}
	if err := r.up.WriteMessage(websocket.TextMessage, data); err != nil {
		t.Fatalf("type %q: %v", question, err)
	}
}

// next is Deepgram's next message, failing the test on Deepgram's Error, the
// connection's end, or no message by deadline.
func (r *thinkRelay) next(t *testing.T, deadline <-chan time.Time, what string) relayMessage {
	t.Helper()
	select {
	case m := <-r.msgs:
		switch {
		case m.Err != nil:
			t.Fatalf("waiting for %s: %v; Deepgram said %s", what, m.Err, r.said())
		case m.Type == "Error":
			t.Fatalf("waiting for %s: Deepgram's Error %s: %s; before it, %s", what, m.Code, m.Description, r.said())
		}
		return m
	case <-deadline:
		t.Fatalf("no %s within %v; Deepgram said %s", what, liveThinkWait, r.said())
	}
	return relayMessage{}
}

// answer waits for the voice's answer, its words or its speech, then for the
// end of its speech: the text of the answer and the bytes of speech.
func (r *thinkRelay) answer(t *testing.T) (string, int) {
	t.Helper()
	deadline := time.After(liveThinkWait)
	var text strings.Builder
	spoke := 0
	for {
		m := r.next(t, deadline, "an answer")
		switch {
		case m.Type == "ConversationText" && m.Role == "assistant":
			text.WriteString(m.Content)
		case m.Type == "" && m.Audio > 0:
			spoke += m.Audio
		case m.Type == "FunctionCallRequest":
			t.Fatalf("the voice called %v for %q, want an answer", m.Functions, liveThinkQuestion)
		case m.Type == "AgentAudioDone" && (text.Len() > 0 || spoke > 0):
			return text.String(), spoke
		}
	}
}

// called waits for Deepgram's FunctionCallRequest and returns the names of
// the functions it calls.
func (r *thinkRelay) called(t *testing.T) []string {
	t.Helper()
	deadline := time.After(liveThinkWait)
	for {
		if m := r.next(t, deadline, "a FunctionCallRequest"); m.Type == "FunctionCallRequest" {
			names := make([]string, len(m.Functions))
			for i, f := range m.Functions {
				names[i] = f.Name
			}
			return names
		}
	}
}
