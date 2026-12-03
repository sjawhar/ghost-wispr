// Package gptlivetest is a wire-level GPT-Live server for voice tests.
package gptlivetest

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const (
	SessionStart       = "session.start"
	SessionClose       = "session.close"
	SessionMute        = "session.input_audio.mute"
	SessionUnmute      = "session.input_audio.unmute"
	SessionThinking    = "session.thinking.append"
	SessionAudioAppend = "session.input_audio.append"
	ResponseItemCreate = "response.item.create"
	ResponseCreate     = "response.create"

	defaultWait         = 3 * time.Second
	liveSessionEndpoint = "/v1/live/sessions"
)

// Tool is one Responses tool in the session declaration.
type Tool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// Responses is the backend delegation configuration.
type Responses struct {
	Model             string `json:"model"`
	Instructions      string `json:"instructions"`
	Tools             []Tool `json:"tools"`
	ToolChoice        string `json:"tool_choice"`
	ParallelToolCalls bool   `json:"parallel_tool_calls"`
}

// Delegation is the Live session delegation configuration.
type Delegation struct {
	Type      string    `json:"type"`
	Responses Responses `json:"responses"`
}

// Input is one message sent to seed the delegated Responses conversation.
type Input struct {
	Role        string
	ContentType string
	Text        string
}

// Session is the part of session.start this fake decodes.
type Session struct {
	Model        string     `json:"model"`
	Instructions string     `json:"instructions"`
	Delegation   Delegation `json:"delegation"`
	Input        []Input    `json:"-"`
}

// Item is a function-call or function-call-output item.
type Item struct {
	Type      string          `json:"type"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Output    string          `json:"output"`
}

// ClientEvent is a client event decoded by this server. It deliberately owns
// its event shapes instead of importing the client package it drives.
type ClientEvent struct {
	Type         string          `json:"type"`
	DelegationID *string         `json:"delegation_id"`
	Content      string          `json:"content"`
	Audio        string          `json:"audio"`
	Session      Session         `json:"session"`
	Item         Item            `json:"item"`
	Raw          json.RawMessage `json:"-"`
}

// Server accepts GPT-Live WebSocket sessions and exposes their wire events.
type Server struct {
	t        testing.TB
	http     *httptest.Server
	conns    chan *Conn
	upgrader websocket.Upgrader
}

// NewServer starts a server that expects the test bearer token.
func NewServer(t testing.TB) *Server {
	t.Helper()
	s := &Server{t: t, conns: make(chan *Conn, 4)}
	s.http = httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	t.Cleanup(s.http.Close)
	return s
}

// URL is the WebSocket endpoint for a GPT-Live session.
func (s *Server) URL() string {
	return "ws" + strings.TrimPrefix(s.http.URL, "http") + liveSessionEndpoint
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != liveSessionEndpoint {
		http.Error(w, "no such path", http.StatusNotFound)
		return
	}
	if r.URL.RawQuery != "" {
		http.Error(w, "Live takes no query parameters", http.StatusBadRequest)
		return
	}
	if r.Header.Get("Authorization") != "Bearer access-token" {
		http.Error(w, "invalid bearer", http.StatusUnauthorized)
		return
	}
	ws, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	conn := &Conn{t: s.t, ws: ws, events: make(chan ClientEvent, 128), done: make(chan struct{})}
	go conn.read()
	s.conns <- conn
}

// Connection waits for the next client connection.
func (s *Server) Connection(t testing.TB) *Conn {
	t.Helper()
	select {
	case conn := <-s.conns:
		t.Cleanup(func() { _ = conn.ws.Close() })
		return conn
	case <-time.After(defaultWait):
		t.Fatal("no connection reached the GPT-Live test server")
		return nil
	}
}

// RequireNoConnection fails if a client connects within wait.
func (s *Server) RequireNoConnection(t testing.TB, wait time.Duration) {
	t.Helper()
	select {
	case conn := <-s.conns:
		_ = conn.ws.Close()
		t.Fatal("a client connected to the GPT-Live test server")
	case <-time.After(wait):
	}
}

// Conn is the server side of one GPT-Live WebSocket session.
type Conn struct {
	t       testing.TB
	ws      *websocket.Conn
	events  chan ClientEvent
	done    chan struct{}
	writeMu sync.Mutex
}

func (c *Conn) read() {
	defer close(c.done)
	for {
		kind, raw, err := c.ws.ReadMessage()
		if err != nil {
			return
		}
		if kind != websocket.TextMessage {
			c.t.Errorf("GPT-Live client sent WebSocket message kind %d, want text", kind)
			continue
		}
		event, err := decodeClientEvent(raw)
		if err != nil {
			c.t.Errorf("GPT-Live client sent invalid JSON: %v", err)
			continue
		}
		c.events <- event
	}
}

func decodeClientEvent(raw []byte) (ClientEvent, error) {
	var event ClientEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return ClientEvent{}, err
	}
	event.Raw = append(event.Raw[:0], raw...)
	var decoded struct {
		DelegationID json.RawMessage            `json:"delegation_id"`
		Item         map[string]json.RawMessage `json:"item"`
		Session      struct {
			Input []struct {
				Role    string `json:"role"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"input"`
		} `json:"session"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return ClientEvent{}, err
	}
	if event.Type == SessionThinking && string(decoded.DelegationID) != "null" {
		return ClientEvent{}, fmt.Errorf("thinking context requires explicit null delegation_id: %s", raw)
	}
	if event.Type == ResponseItemCreate && (event.Item.Type != "function_call_output" || len(decoded.Item) != 3 || decoded.Item["call_id"] == nil || decoded.Item["output"] == nil) {
		return ClientEvent{}, fmt.Errorf("function output requires function_call_output, call_id and output only: %s", raw)
	}
	for _, input := range decoded.Session.Input {
		for _, content := range input.Content {
			event.Session.Input = append(event.Session.Input, Input{Role: input.Role, ContentType: content.Type, Text: content.Text})
		}
	}
	return event, nil
}

// Start receives session.start and makes the session ready.
func (c *Conn) Start(t testing.TB) ClientEvent {
	t.Helper()
	event := c.Expect(t, SessionStart)
	c.send(map[string]any{"type": "session.started", "session": map[string]any{"id": "test-session"}})
	return event
}

// Expect returns the next client event of type want.
func (c *Conn) Expect(t testing.TB, want string) ClientEvent {
	t.Helper()
	select {
	case event := <-c.events:
		if event.Type != want {
			t.Fatalf("client event %q, want %q: %s", event.Type, want, event.Raw)
		}
		return event
	case <-time.After(defaultWait):
		t.Fatalf("the client sent no %s", want)
		return ClientEvent{}
	}
}

// RequireNoResponseCreate fails if response.create arrives before missingCall
// receives an output.
func (c *Conn) RequireNoResponseCreate(t testing.TB, missingCall string, wait time.Duration) {
	t.Helper()
	select {
	case event := <-c.events:
		if event.Type == ResponseCreate {
			t.Fatalf("the response continued before call %s had a result", missingCall)
		}
		t.Fatalf("client event %q while waiting for call %s's result", event.Type, missingCall)
	case <-time.After(wait):
	}
}

// DelegationCreated begins a Responses delegation and names its first response.
func (c *Conn) DelegationCreated(id, responseID string) time.Time {
	at := time.Now()
	c.send(map[string]any{
		"type":       "session.delegation.created",
		"delegation": map[string]any{"id": id, "target": "responses", "response_id": responseID},
	})
	return at
}

// ResponseCreated associates a real nested Responses response with a delegation.
func (c *Conn) ResponseCreated(delegationID, responseID string) {
	c.responseEvent(delegationID, map[string]any{
		"type":     "response.created",
		"response": map[string]any{"id": responseID},
	})
}

// FunctionCall gives one completed backend function-call item to the client.
func (c *Conn) FunctionCall(delegationID, callID, name string, arguments json.RawMessage) {
	c.responseEvent(delegationID, map[string]any{
		"type": "response.output_item.done",
		"item": map[string]any{"type": "function_call", "call_id": callID, "name": name, "arguments": string(arguments)},
	})
}

// WebSearch gives one completed web-search item to the client.
func (c *Conn) WebSearch(delegationID string) {
	c.responseEvent(delegationID, map[string]any{
		"type": "response.output_item.done",
		"item": map[string]any{"type": "web_search_call", "id": "search-1"},
	})
}

// ResponseCompleted marks the response current for one delegation complete.
func (c *Conn) ResponseCompleted(delegationID string) {
	c.responseEvent(delegationID, map[string]any{"type": "response.completed"})
}

// ResponseFailed puts the documented failure code under response.error.
func (c *Conn) ResponseFailed(delegationID, code string) {
	c.responseEvent(delegationID, map[string]any{"type": "response.failed", "response": map[string]any{"error": map[string]any{"code": code}}})
}

// ResponseIncomplete puts the documented reason under response.incomplete_details.
func (c *Conn) ResponseIncomplete(delegationID, reason string) {
	c.responseEvent(delegationID, map[string]any{"type": "response.incomplete", "response": map[string]any{"incomplete_details": map[string]any{"reason": reason}}})
}

// InputTranscript gives the Live session a room transcript delta.
func (c *Conn) InputTranscript(text string) {
	c.send(map[string]any{"type": "session.input_transcript.delta", "delta": text})
}

// OutputAudio gives a model audio delta to the client.
func (c *Conn) OutputAudio(samples []int16) {
	bytes := make([]byte, len(samples)*2)
	for i, sample := range samples {
		binary.LittleEndian.PutUint16(bytes[2*i:], uint16(sample))
	}
	c.send(map[string]any{"type": "session.output_audio.delta", "delta": base64.StdEncoding.EncodeToString(bytes)})
}

// OutputTranscript gives a model transcript delta to the client.
func (c *Conn) OutputTranscript(text string) {
	c.send(map[string]any{"type": "session.output_transcript.delta", "delta": text})
}

// SessionClosed confirms the session.close request.
func (c *Conn) SessionClosed() { c.send(map[string]any{"type": "session.closed"}) }

// Error rejects a start or reports a session error without closing the socket.
func (c *Conn) Error(code string) {
	c.send(map[string]any{"type": "error", "error": map[string]any{"code": code}})
}

// Done closes when the client tears down the connection.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Events delivers each client event in turn, once Start has taken
// session.start: a test that reads it reads no other event with Expect.
func (c *Conn) Events() <-chan ClientEvent { return c.events }

// Drop ends the connection with no session.closed, as a lost connection does.
func (c *Conn) Drop() {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.ws.Close()
}

// RequireQuiet rejects any client message during wait.
func (c *Conn) RequireQuiet(t testing.TB, wait time.Duration) {
	t.Helper()
	select {
	case event := <-c.events:
		t.Fatalf("unexpected client event %q: %s", event.Type, event.Raw)
	case <-time.After(wait):
	}
}

func (c *Conn) responseEvent(delegationID string, event any) {
	message := map[string]any{"type": "response.event", "event": event}
	if delegationID != "" {
		message["delegation_id"] = delegationID
	}
	c.send(message)
}

func (c *Conn) send(event any) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.ws.WriteJSON(event); err != nil {
		c.t.Errorf("GPT-Live test server write: %v", err)
	}
}
