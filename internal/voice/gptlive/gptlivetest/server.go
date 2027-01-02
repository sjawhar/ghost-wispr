// Package gptlivetest is a wire-level GPT-Live server for voice tests.
package gptlivetest

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/memnet"
)

const (
	SessionStart    = "session.start"
	SessionClose    = "session.close"
	SessionMute     = "session.input_audio.mute"
	SessionUnmute   = "session.input_audio.unmute"
	SessionThinking = "session.thinking.append"
	// SessionInstructions, like SessionThinking, needs an explicit null
	// delegation_id for the session's own context.
	SessionInstructions = "session.instructions.append"
	SessionAudioAppend  = "session.input_audio.append"
	ResponseItemCreate  = "response.item.create"
	ResponseCreate      = "response.create"

	// defaultWait bounds a wait for something a test is owed: a connection,
	// a client event, the stream's queued audio. The wait returns as soon as
	// that comes, so the bound is long enough for a race build on loaded
	// CPUs, as dgagenttest.Wait is.
	defaultWait         = 60 * time.Second
	liveSessionEndpoint = "/v1/live/sessions"
)

// NoOpenBound is gptlive.Config.OpenBound for a test: no bound on Open's
// waits, as a loaded host can carry the handshake past gptlive's 15 s or
// session.started past its 10 s; the test's own waits bound them instead.
func NoOpenBound(ctx context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
	return context.WithCancel(ctx)
}

// Tool is one Responses tool in the session declaration.
type Tool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// Responses is the backend delegation configuration.
type Responses struct {
	Model             string    `json:"model"`
	Instructions      string    `json:"instructions"`
	Tools             []Tool    `json:"tools"`
	ToolChoice        string    `json:"tool_choice"`
	ParallelToolCalls bool      `json:"parallel_tool_calls"`
	Reasoning         Reasoning `json:"reasoning"`
	ServiceTier       string    `json:"service_tier"`
}

// Reasoning is the backend model's reasoning configuration.
type Reasoning struct {
	Effort string `json:"effort"`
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
	dial     func(ctx context.Context, network, address string) (net.Conn, error)
	conns    chan *Conn
	upgrader websocket.Upgrader
}

// NewServer starts a server that expects the test bearer token.
func NewServer(t testing.TB) *Server {
	t.Helper()
	s := &Server{t: t, conns: make(chan *Conn, 4), dial: (&net.Dialer{}).DialContext}
	s.http = httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	t.Cleanup(s.http.Close)
	return s
}

// NewMemServer is NewServer on an in-memory network (memnet): a client
// reaches it only through Dial, and inside a testing/synctest bubble its
// connections block durably, as a socket's do not. Call it inside the bubble.
func NewMemServer(t testing.TB) *Server {
	t.Helper()
	listener := memnet.Listen()
	s := &Server{t: t, conns: make(chan *Conn, 4), dial: listener.Dial}
	s.http = &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(s.serveHTTP)}}
	s.http.Start()
	t.Cleanup(s.http.Close)
	return s
}

// Dial is the dial hook a client of the server takes (gptlive.Config.Dial):
// the network's for a NewServer server, the in-memory network's for a
// NewMemServer server.
func (s *Server) Dial() func(ctx context.Context, network, address string) (net.Conn, error) {
	return s.dial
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

// Connection waits for the next client connection. The test's cleanup closes
// the server's side of it.
func (s *Server) Connection(t testing.TB) *Conn {
	t.Helper()
	conn, _ := s.ConnectionOrError(t, nil)
	return conn
}

// ConnectionOrError is Connection, but returns the first error failed
// delivers when it comes before a connection: a test passes the errors of
// the Opens it waits on, so an Open that fails before it connects ends the
// wait with its error rather than at defaultWait.
func (s *Server) ConnectionOrError(t testing.TB, failed <-chan error) (*Conn, error) {
	t.Helper()
	select {
	case conn := <-s.conns:
		t.Cleanup(conn.closeServerSide)
		return conn, nil
	case err := <-failed:
		return nil, err
	case <-time.After(defaultWait):
		t.Fatal("no connection reached the GPT-Live test server")
		return nil, nil
	}
}

// ConnectionBefore is Connection, but waits up to wait, and returns nil, with
// no failure, when stop closes before a client connects: a test that serves
// every session a client opens waits for the next one while the client may
// still be busy, or done.
func (s *Server) ConnectionBefore(t testing.TB, stop <-chan struct{}, wait time.Duration) *Conn {
	t.Helper()
	select {
	case conn := <-s.conns:
		t.Cleanup(conn.closeServerSide)
		return conn
	case <-stop:
		return nil
	case <-time.After(wait):
		t.Fatal("no connection reached the GPT-Live test server")
		return nil
	}
}

// RequireNoConnection fails if a client connects within wait.
func (s *Server) RequireNoConnection(t testing.TB, wait time.Duration) {
	t.Helper()
	select {
	case conn := <-s.conns:
		conn.closeServerSide()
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
	// closed says the test closed the server's side (its cleanup, or Drop):
	// a send after it, as a reply to the client's session.close racing the
	// test's end, goes nowhere and is no error. Guarded by writeMu.
	closed         bool
	primarySamples int64 // guarded by writeMu

	streamMu  sync.Mutex
	streaming bool
	flowing   bool          // the stream's goroutine runs: it ends at StopStream or the connection's end
	queued    []int16       // audio the stream sends next, then zeros (Stream)
	unsent    int           // samples queued and not yet written to the socket
	sent      chan struct{} // closed, and replaced, at each delta the stream writes, and when it ends
	stop      chan struct{}
	stopped   chan struct{}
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
	if (event.Type == SessionThinking || event.Type == SessionInstructions) && string(decoded.DelegationID) != "null" {
		return ClientEvent{}, fmt.Errorf("%s requires explicit null delegation_id: %s", event.Type, raw)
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
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed {
		return
	}
	if err := c.ws.WriteJSON(audioDelta(samples)); err != nil {
		c.t.Errorf("GPT-Live test server write: %v", err)
		return
	}
	c.primarySamples += int64(len(samples))
}

// PrimarySamples counts the output samples sent on this connection.
func (c *Conn) PrimarySamples() int64 {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.primarySamples
}

func audioDelta(samples []int16) map[string]any {
	bytes := make([]byte, len(samples)*2)
	for i, sample := range samples {
		binary.LittleEndian.PutUint16(bytes[2*i:], uint16(sample))
	}
	return map[string]any{"type": "session.output_audio.delta", "delta": base64.StdEncoding.EncodeToString(bytes)}
}

// StreamDelta is how much audio one delta of the stream holds, and how often
// the stream sends one: 100 ms, 2400 samples at 24 kHz, as GPT-Live's primary
// connection does.
const (
	StreamDelta        = 100 * time.Millisecond
	streamDeltaSamples = 2400
)

// Stream starts the stream mode: one 100 ms output audio delta every 100 ms,
// as GPT-Live's primary connection sends from session.started until close,
// silence as exact zeros. Each delta holds the next audio QueueAudio queued,
// padded with zeros, or zeros when none is queued. It runs until StopStream,
// the connection's end, or the test's end. Transcript and other events sent
// meanwhile interleave with its deltas in the order they are sent.
func (c *Conn) Stream(t testing.TB) {
	t.Helper()
	c.StreamEvery(t, StreamDelta)
}

// StreamEvery is Stream with one delta, still 100 ms of audio, sent every
// every: a client that counts samples, and not the wall clock, sees the same
// stream in less time.
func (c *Conn) StreamEvery(t testing.TB, every time.Duration) {
	t.Helper()
	c.streamMu.Lock()
	if c.streaming {
		c.streamMu.Unlock()
		t.Fatal("the GPT-Live test stream is already running")
	}
	c.streaming, c.flowing, c.sent = true, true, make(chan struct{})
	c.stop, c.stopped = make(chan struct{}), make(chan struct{})
	stop, stopped := c.stop, c.stopped
	c.streamMu.Unlock()
	t.Cleanup(c.StopStream)
	go func() {
		defer close(stopped)
		defer func() {
			c.streamMu.Lock()
			c.flowing = false
			c.wakeLocked()
			c.streamMu.Unlock()
		}()
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			delta, queued := c.nextDelta()
			// The client may close the socket at any time: the stream ends
			// with it, with no error.
			c.writeMu.Lock()
			err := c.ws.WriteJSON(audioDelta(delta))
			if err == nil {
				c.primarySamples += int64(len(delta))
			}
			c.writeMu.Unlock()
			if err != nil {
				return
			}
			c.streamMu.Lock()
			c.unsent -= queued
			c.wakeLocked()
			c.streamMu.Unlock()
			select {
			case <-ticker.C:
			case <-stop:
				return
			case <-c.done:
				return
			}
		}
	}()
}

// QueueAudio queues samples for the stream's next deltas (Stream).
func (c *Conn) QueueAudio(samples []int16) {
	c.streamMu.Lock()
	defer c.streamMu.Unlock()
	c.queued = append(c.queued, samples...)
	c.unsent += len(samples)
}

// WaitSent waits until the stream has written every sample queued so far to
// the socket, so that an event sent after it reaches the client after them.
func (c *Conn) WaitSent(t testing.TB) {
	t.Helper()
	c.WaitSentBefore(t, nil)
}

// WaitSentBefore is WaitSent, but returns false, with no failure, when stop
// closes first: a client that ended its session takes no more of the stream.
// Each delta the stream writes wakes it, so it returns at the delta that
// sends the last sample queued, not later.
func (c *Conn) WaitSentBefore(t testing.TB, stop <-chan struct{}) bool {
	t.Helper()
	c.streamMu.Lock()
	deadline := time.NewTimer(defaultWait + time.Duration(c.unsent/streamDeltaSamples+1)*StreamDelta)
	c.streamMu.Unlock()
	defer deadline.Stop()
	for {
		c.streamMu.Lock()
		unsent, flowing, sent := c.unsent, c.flowing, c.sent
		c.streamMu.Unlock()
		select {
		case <-stop:
			return false
		default:
		}
		if unsent <= 0 {
			return true
		}
		if !flowing {
			t.Fatalf("the GPT-Live test stream ended with %d queued samples unsent", unsent)
		}
		select {
		case <-stop:
			return false
		case <-sent:
		case <-deadline.C:
			t.Fatalf("the GPT-Live test stream did not send %d queued samples", unsent)
		}
	}
}

// WaitPrimaryBefore waits until the connection has sent at samples of output
// audio, each delta the stream writes waking it, and returns false when stop
// closes or the stream ends first.
func (c *Conn) WaitPrimaryBefore(at int64, stop <-chan struct{}) bool {
	for {
		c.streamMu.Lock()
		flowing, sent := c.flowing, c.sent
		c.streamMu.Unlock()
		if c.PrimarySamples() >= at {
			return true
		}
		if !flowing {
			return false
		}
		select {
		case <-stop:
			return false
		case <-sent:
		}
	}
}

// wakeLocked wakes every wait on the stream (WaitSentBefore,
// WaitPrimaryBefore). The caller holds streamMu.
func (c *Conn) wakeLocked() {
	close(c.sent)
	c.sent = make(chan struct{})
}

// StopStream stops the stream mode and waits until it sends no more.
func (c *Conn) StopStream() {
	c.streamMu.Lock()
	if !c.streaming {
		c.streamMu.Unlock()
		return
	}
	c.streaming = false
	close(c.stop)
	stopped := c.stopped
	c.streamMu.Unlock()
	<-stopped
}

// nextDelta is the stream's next delta, and how many queued samples it holds.
func (c *Conn) nextDelta() ([]int16, int) {
	c.streamMu.Lock()
	defer c.streamMu.Unlock()
	delta := make([]int16, streamDeltaSamples)
	n := copy(delta, c.queued)
	c.queued = c.queued[n:]
	return delta, n
}

// OutputTranscript gives a model transcript delta to the client, with no
// place on the session's timeline.
func (c *Conn) OutputTranscript(text string) {
	c.send(map[string]any{"type": "session.output_transcript.delta", "delta": text})
}

// OutputTranscriptAt gives a model transcript delta to the client as the wire
// does: with its place on the session's timeline, startMS to endMS, and its
// event_id.
func (c *Conn) OutputTranscriptAt(text string, startMS, endMS int64, eventID string) {
	c.send(map[string]any{"type": "session.output_transcript.delta", "delta": text, "start_ms": startMS, "end_ms": endMS, "event_id": eventID})
}

// SessionClosed confirms the session.close request. A client whose close
// outlasted its own deadline has ended the connection already, so a reply it
// cannot take is no error.
func (c *Conn) SessionClosed() {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if !c.closed {
		_ = c.ws.WriteJSON(map[string]any{"type": "session.closed"})
	}
}

// Error rejects a start or reports a session error without closing the socket.
func (c *Conn) Error(code string) {
	c.send(map[string]any{"type": "error", "error": map[string]any{"code": code}})
}

// Send gives the client any server event as the wire would, such as one
// the session does not read (session.usage.updated, info).
func (c *Conn) Send(event any) { c.send(event) }

// Done closes when the client tears down the connection.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Events delivers each client event in turn, once Start has taken
// session.start: a test that reads it reads no other event with Expect.
func (c *Conn) Events() <-chan ClientEvent { return c.events }

// Drop ends the connection with no session.closed, as a lost connection does.
func (c *Conn) Drop() { c.closeServerSide() }

// CloseWith ends the connection with a WebSocket close frame of code and
// text, and no session.closed, as a server that ends the connection does.
func (c *Conn) CloseWith(code int, text string) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.closed = true
	_ = c.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, text), time.Now().Add(time.Second))
	_ = c.ws.Close()
}

// closeServerSide closes the server's side of the connection, after which a
// send goes nowhere.
func (c *Conn) closeServerSide() {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.closed = true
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
	if c.closed {
		return
	}
	if err := c.ws.WriteJSON(event); err != nil {
		c.t.Errorf("GPT-Live test server write: %v", err)
	}
}
