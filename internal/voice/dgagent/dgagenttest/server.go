// Package dgagenttest is a wire-level Deepgram Voice Agent server for voice
// tests (developers.deepgram.com/docs/voice-agent-message-flow and the pages
// it links). It owns its message names and their decoding, and imports no
// dgagent package, so dgagent's own tests and internal/voice's can both use
// it.
package dgagenttest

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// The client messages this server reads.
const (
	Settings             = "Settings"
	KeepAlive            = "KeepAlive"
	UpdatePrompt         = "UpdatePrompt"
	InjectUserMessage    = "InjectUserMessage"
	FunctionCallResponse = "FunctionCallResponse"
	InjectAgentMessage   = "InjectAgentMessage"

	endpoint = "/v1/agent/converse"
	// frameBuffer is how many client frames wait for a test to read them:
	// a session sends 4 frames of room audio a second, and a KeepAlive.
	frameBuffer = 4096
)

// Wait bounds a wait for something a test of a session on this server is
// owed: a connection, a frame, Open's return. The wait returns as soon as
// that comes, so the bound is long enough for a race build on loaded CPUs.
const Wait = 60 * time.Second

// NoOpenBound is dgagent.Config.OpenBound for a test: no bound on the
// handshake, as a loaded host can carry it past dgagent's 10 s; the test's
// own waits (Wait and the like) bound it instead.
func NoOpenBound(ctx context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
	return context.WithCancel(ctx)
}

// Frame is one message the client sent: a text message's type and JSON, or
// a binary message's PCM.
type Frame struct {
	Binary bool
	Type   string // a text message's "type"
	Raw    []byte // its JSON, or the PCM
	At     time.Time
}

// Function is one function of a think provider, as Settings declares it.
type Function struct {
	Name          string          `json:"name"`
	Description   string          `json:"description"`
	Parameters    json.RawMessage `json:"parameters"`
	DeferUntilEOT *bool           `json:"defer_until_eot"`
	Endpoint      json.RawMessage `json:"endpoint"`
}

// Think is one think provider of Settings, in Deepgram's fallback order.
// Provider.ReasoningMode is nil when the entry carries no reasoning_mode.
type Think struct {
	Provider struct {
		Type          string  `json:"type"`
		Model         string  `json:"model"`
		ReasoningMode *string `json:"reasoning_mode"`
	} `json:"provider"`
	Prompt    string          `json:"prompt"`
	Functions []Function      `json:"functions"`
	Endpoint  json.RawMessage `json:"endpoint"`
}

// History is one message of agent.context.messages.
type History struct {
	Type    string `json:"type"`
	Role    string `json:"role"`
	Content string `json:"content"`
}

// SettingsMessage is the part of Settings this server decodes; Raw holds
// all of it.
type SettingsMessage struct {
	Type      string `json:"type"`
	MIPOptOut bool   `json:"mip_opt_out"`
	Audio     struct {
		Input  map[string]any `json:"input"`
		Output map[string]any `json:"output"`
	} `json:"audio"`
	Agent struct {
		Listen struct {
			Provider map[string]any `json:"provider"`
		} `json:"listen"`
		Think []Think `json:"think"`
		Speak struct {
			Provider map[string]any `json:"provider"`
		} `json:"speak"`
		Context struct {
			Messages []History `json:"messages"`
		} `json:"context"`
	} `json:"agent"`
	Raw json.RawMessage `json:"-"`
}

// Response is a FunctionCallResponse the client sent.
type Response struct {
	Type             string `json:"type"`
	ID               string `json:"id"`
	Name             string `json:"name"`
	Content          string `json:"content"`
	ThoughtSignature string `json:"thought_signature"`
}

// Call is one function of a FunctionCallRequest.
type Call struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Arguments        string `json:"arguments"`
	ClientSide       bool   `json:"client_side"`
	ThoughtSignature string `json:"thought_signature,omitempty"`
}

// Server accepts Voice Agent sessions and hands each to the test.
type Server struct {
	http     *httptest.Server
	conns    chan *Conn
	upgrader websocket.Upgrader
}

// NewServer starts a server. Each connection gets Welcome, as Deepgram
// sends it, before the test takes it.
func NewServer(t testing.TB) *Server {
	t.Helper()
	s := &Server{conns: make(chan *Conn, 8)}
	s.http = httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	t.Cleanup(s.http.Close)
	return s
}

// URL is the Voice Agent endpoint.
func (s *Server) URL() string {
	return "ws" + strings.TrimPrefix(s.http.URL, "http") + endpoint
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != endpoint {
		http.Error(w, "no such path", http.StatusNotFound)
		return
	}
	ws, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	c := &Conn{header: r.Header.Clone(), ws: ws, frames: make(chan Frame, frameBuffer), done: make(chan struct{})}
	c.Send(map[string]any{"type": "Welcome", "request_id": "dgagenttest"})
	go c.read()
	s.conns <- c
}

// Connection waits for the next session's connection. The test fails if
// the session sent more frames than it read, as one dropped would read as
// one never sent.
func (s *Server) Connection(t testing.TB) *Conn {
	t.Helper()
	c, _ := s.ConnectionOrError(t, nil)
	return c
}

// ConnectionOrError is Connection, but returns the first error failed
// delivers when it comes before a connection: a test passes the errors of
// the Opens it waits on, so an Open that fails before it connects ends the
// wait with its error rather than at Wait.
func (s *Server) ConnectionOrError(t testing.TB, failed <-chan error) (*Conn, error) {
	t.Helper()
	select {
	case c := <-s.conns:
		t.Cleanup(func() {
			_ = c.ws.Close()
			if c.overflowed.Load() {
				t.Errorf("the session sent more than %d frames the test did not read", frameBuffer)
			}
		})
		return c, nil
	case err := <-failed:
		return nil, err
	case <-time.After(Wait):
		t.Fatal("no session connected to the Deepgram test server")
		return nil, nil
	}
}

// RequireNoConnection fails if a session connects within wait.
func (s *Server) RequireNoConnection(t testing.TB, wait time.Duration) {
	t.Helper()
	select {
	case c := <-s.conns:
		_ = c.ws.Close()
		t.Fatal("a session connected to the Deepgram test server")
	case <-time.After(wait):
	}
}

// Conn is the server side of one session's connection.
type Conn struct {
	header     http.Header
	ws         *websocket.Conn
	frames     chan Frame
	done       chan struct{}
	writeMu    sync.Mutex
	overflowed atomic.Bool // a frame found frames full
}

func (c *Conn) read() {
	defer close(c.done)
	for {
		kind, data, err := c.ws.ReadMessage()
		if err != nil {
			return
		}
		f := Frame{Binary: kind == websocket.BinaryMessage, Raw: data, At: time.Now()}
		if !f.Binary {
			var head struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(data, &head) != nil {
				head.Type = "(not JSON)"
			}
			f.Type = head.Type
		}
		select {
		case c.frames <- f:
		default:
			c.overflowed.Store(true)
		}
	}
}

// Header is the request header the session connected with.
func (c *Conn) Header() http.Header { return c.header }

// Frames delivers each message the session sent, KeepAlive and audio
// included. A test that reads it reads no frame with Expect.
func (c *Conn) Frames() <-chan Frame { return c.frames }

// Done closes when the session's side of the connection has gone.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Start reads Settings, answers SettingsApplied, and returns the Settings.
func (c *Conn) Start(t testing.TB) SettingsMessage {
	t.Helper()
	f := c.Expect(t, Settings)
	var s SettingsMessage
	if err := json.Unmarshal(f.Raw, &s); err != nil {
		t.Fatalf("Settings %s: %v", f.Raw, err)
	}
	s.Raw = f.Raw
	c.Send(map[string]any{"type": "SettingsApplied"})
	return s
}

// Next returns the next text message that is not a KeepAlive, skipping
// audio, or false when none comes within wait.
func (c *Conn) Next(wait time.Duration) (Frame, bool) {
	deadline := time.After(wait)
	for {
		select {
		case f := <-c.frames:
			if f.Binary || f.Type == KeepAlive {
				continue
			}
			return f, true
		case <-deadline:
			return Frame{}, false
		}
	}
}

// Expect returns the next text message that is not a KeepAlive, and fails
// unless it is of type want.
func (c *Conn) Expect(t testing.TB, want string) Frame {
	t.Helper()
	f, ok := c.Next(Wait)
	if !ok {
		t.Fatalf("the session sent no %s", want)
	}
	if f.Type != want {
		t.Fatalf("the session sent %s, want %s: %s", f.Type, want, f.Raw)
	}
	return f
}

// ExpectResponse returns the next FunctionCallResponse.
func (c *Conn) ExpectResponse(t testing.TB) Response {
	t.Helper()
	f := c.Expect(t, FunctionCallResponse)
	var r Response
	if err := json.Unmarshal(f.Raw, &r); err != nil {
		t.Fatalf("FunctionCallResponse %s: %v", f.Raw, err)
	}
	return r
}

// RequireNone fails if the session sends a text message of type kind
// within wait.
func (c *Conn) RequireNone(t testing.TB, kind string, wait time.Duration) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for {
		f, ok := c.Next(time.Until(deadline))
		if !ok {
			return
		}
		if f.Type == kind {
			t.Fatalf("the session sent %s, want none: %s", kind, f.Raw)
		}
	}
}

// Send writes v to the session as one JSON message.
func (c *Conn) Send(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.ws.WriteMessage(websocket.TextMessage, data)
}

// Audio writes pcm, the agent's PCM16 speech, as one binary message.
func (c *Conn) Audio(pcm []byte) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.ws.WriteMessage(websocket.BinaryMessage, pcm)
}

// Samples writes samples as one binary message of PCM16 little-endian.
func (c *Conn) Samples(samples []int16) {
	pcm := make([]byte, 2*len(samples))
	for i, v := range samples {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(v))
	}
	c.Audio(pcm)
}

// ConversationText reports words of role, "user" or "assistant".
func (c *Conn) ConversationText(role, content string) {
	c.Send(map[string]any{"type": "ConversationText", "role": role, "content": content})
}

// UserStartedSpeaking says the room began to speak.
func (c *Conn) UserStartedSpeaking() { c.Send(map[string]any{"type": "UserStartedSpeaking"}) }

// AgentAudioDone says the agent's audio of its reply has all been sent.
func (c *Conn) AgentAudioDone() { c.Send(map[string]any{"type": "AgentAudioDone"}) }

// InjectionRefused says Deepgram did not speak the last InjectAgentMessage,
// as it does while the room or the agent is mid-turn.
func (c *Conn) InjectionRefused() { c.Send(map[string]any{"type": "InjectionRefused"}) }

// FunctionCallRequest asks the client to run calls.
func (c *Conn) FunctionCallRequest(calls ...Call) {
	c.Send(map[string]any{"type": "FunctionCallRequest", "functions": calls})
}

// FunctionCallCancelled withdraws the calls ids.
func (c *Conn) FunctionCallCancelled(ids ...string) {
	functions := make([]map[string]string, len(ids))
	for i, id := range ids {
		functions[i] = map[string]string{"id": id, "name": "withdrawn"}
	}
	c.Send(map[string]any{"type": "FunctionCallCancelled", "functions": functions})
}

// Error reports an error with code and description.
func (c *Conn) Error(code, description string) {
	c.Send(map[string]any{"type": "Error", "code": code, "description": description})
}

// Drop ends the connection with no close frame, as a lost network does.
func (c *Conn) Drop() {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.ws.Close()
}

// DropWith ends the connection with a close frame of code and text, as
// Deepgram does when it ends a session.
func (c *Conn) DropWith(code int, text string) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, text), time.Now().Add(time.Second))
	_ = c.ws.Close()
}
