package phone

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

//go:embed page/index.html page/style.css page/app.js page/worklet.js
var page embed.FS

// LoginHeader is the header tailscale serve sets to the caller's login.
const LoginHeader = "Tailscale-User-Login"

// resumeWithin is how soon after a call ends a new one starts from its
// saved turns (a reload, a dropped connection).
const resumeWithin = 15 * time.Minute

// sendWait bounds one message's wait for the page's writer.
const sendWait = 5 * time.Second

// readIdle is how long the socket waits for any message from the page
// before it counts the page as gone: the page's player reports about every
// 43 ms, and the page pings every 15 s.
const readIdle = 60 * time.Second

// ServerConfig is what the phone's server uses.
type ServerConfig struct {
	// PathToken is the secret first path segment every request must carry.
	PathToken string
	// Logins are the logins (LoginHeader) allowed in.
	Logins []string
	// NewCall starts a call that sends to the page with send, from seed.
	NewCall func(ctx context.Context, send func(text bool, data []byte) error, seed voice.Seed) (*Call, error)
	// Engine names the voice, for /status.
	Engine string
	Logf   func(string, ...any)
}

// Server serves the phone page and its one call.
type Server struct {
	cfg    ServerConfig
	prefix string
	logins []string
	up     websocket.Upgrader

	// start is held by a socket from ending the call before it until its
	// own call is published: two sockets never both start one.
	start     sync.Mutex
	mu        sync.Mutex
	call      *Call
	conn      *websocket.Conn
	saved     []voice.SeedTurn
	endedAt   time.Time
	startedAt time.Time
	calls     int
}

// NewServer checks cfg and returns its server.
func NewServer(cfg ServerConfig) (*Server, error) {
	token := strings.Trim(cfg.PathToken, "/")
	if len(token) < 16 || strings.ContainsAny(token, "/?#%") {
		return nil, errors.New("phone: the path token must be at least 16 characters, with no / ? # or %")
	}
	var logins []string
	for _, l := range cfg.Logins {
		if l = strings.ToLower(strings.TrimSpace(l)); l != "" {
			logins = append(logins, l)
		}
	}
	if len(logins) == 0 {
		return nil, errors.New("phone: no login is allowed in")
	}
	if cfg.NewCall == nil {
		return nil, errors.New("phone: no call to start")
	}
	if cfg.Logf == nil {
		cfg.Logf = logf
	}
	s := &Server{cfg: cfg, prefix: "/" + token + "/", logins: logins}
	s.up = websocket.Upgrader{ReadBufferSize: 8192, WriteBufferSize: 16384, CheckOrigin: sameOrigin}
	return s, nil
}

// sameOrigin holds when the page that opens the socket came from the host
// the socket is on, over HTTPS: an HTTP page on the same name is another
// origin. Plain HTTP is taken only on this machine (127.0.0.1, ::1,
// localhost), where tests and the runbook's checks run.
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || !strings.EqualFold(u.Host, r.Host) {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		host := u.Hostname()
		return host == "127.0.0.1" || host == "::1" || strings.EqualFold(host, "localhost")
	}
	return false
}

// allowed says whether r carries an allowed login. tailscale serve sets the
// header and strips any the client sent.
func (s *Server) allowed(r *http.Request) bool {
	return slices.Contains(s.logins, strings.ToLower(strings.TrimSpace(r.Header.Get(LoginHeader))))
}

func (s *Server) headers(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	// Safari matches a wss URL to 'self' only in recent versions: name it.
	host := r.Host
	h.Set("Content-Security-Policy", "default-src 'self'; connect-src 'self' wss://"+host+" ws://"+host+"; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
}

// ServeHTTP serves the page, its scripts, its socket and its status, under
// the path token, to an allowed login. Anything else is a bare 404, so the
// server says nothing of itself to a caller without the token.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, s.prefix) || !s.allowed(r) {
		http.NotFound(w, r)
		return
	}
	switch rest := strings.TrimPrefix(r.URL.Path, s.prefix); rest {
	case "":
		s.file(w, r, "page/index.html", "text/html; charset=utf-8")
	case "style.css":
		s.file(w, r, "page/style.css", "text/css; charset=utf-8")
	case "app.js":
		s.file(w, r, "page/app.js", "text/javascript; charset=utf-8")
	case "worklet.js":
		s.file(w, r, "page/worklet.js", "text/javascript; charset=utf-8")
	case "status":
		s.headers(w, r)
		s.status(w)
	case "ws":
		s.headers(w, r)
		s.socket(w, r)
	default:
		http.NotFound(w, r) // bare, as for a caller without the token
	}
}

func (s *Server) file(w http.ResponseWriter, r *http.Request, name, kind string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	data, err := page.ReadFile(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.headers(w, r)
	w.Header().Set("Content-Type", kind)
	_, _ = w.Write(data)
}

func (s *Server) status(w http.ResponseWriter) {
	s.mu.Lock()
	out := map[string]any{"engine": s.cfg.Engine, "in_call": s.call != nil, "calls": s.calls}
	if s.call != nil {
		out["call_started"] = s.startedAt.UTC().Format(time.RFC3339)
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// inbound is one JSON message from the page.
type inbound struct {
	Type   string `json:"type"`
	Gen    int64  `json:"gen"`
	Frames int64  `json:"frames"`
	On     bool   `json:"on"`
	Act    string `json:"act"`
	// ID is the note an ack is for.
	ID string `json:"id"`
	// Input, Output and Base are a latency message's latencies, in
	// seconds: the microphone's input latency, and the audio context's
	// output and base latencies (nil for one the browser did not give).
	Input  *float64 `json:"input"`
	Output *float64 `json:"output"`
	Base   *float64 `json:"base"`
	// At and Now are a play report's stamps, on the page's AudioContext
	// clock: when the last frame it reports rendered is audible, and when
	// the page made the report (nil from a page that sends none; Report).
	// Stamped is a mic_format message's word that each microphone message
	// begins with its stamp (Call.Mic).
	// Idle is a play report's seconds of its generation that the page's
	// output played nothing of what it was sent (ReportIdle).
	At      *float64 `json:"at"`
	Now     *float64 `json:"now"`
	Idle    *float64 `json:"idle"`
	Stamped bool     `json:"stamped"`
	// Route is a route message's report of the page's audio route
	// (Call.Route).
	Route *routeReport `json:"route"`
}

type outbound struct {
	text bool
	data []byte
}

// socket runs one call over one WebSocket. A new socket ends the call before
// it: the page was reloaded or opened again.
func (s *Server) socket(w http.ResponseWriter, r *http.Request) {
	conn, err := s.up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(1 << 20)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// However the socket's work ends (the writer fails, the call ends, the
	// page goes), the connection closes, and the read below returns.
	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	out := make(chan outbound, 512)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case <-ctx.Done():
				return
			case m := <-out:
				kind := websocket.BinaryMessage
				if m.text {
					kind = websocket.TextMessage
				}
				_ = conn.SetWriteDeadline(time.Now().Add(sendWait))
				if err := conn.WriteMessage(kind, m.data); err != nil {
					cancel()
					return
				}
			}
		}
	}()
	send := func(text bool, data []byte) error {
		select {
		case out <- outbound{text: text, data: data}:
			return nil
		case <-ctx.Done():
			return net.ErrClosed
		case <-time.After(sendWait):
			return errors.New("phone: the page does not take messages")
		}
	}

	s.start.Lock()
	s.mu.Lock()
	old, oldConn := s.call, s.conn
	s.mu.Unlock()
	if old != nil {
		_ = oldConn.Close()
		old.Close()
		s.ended(old)
	}
	s.mu.Lock()
	var seed voice.Seed
	if len(s.saved) > 0 && time.Since(s.endedAt) < resumeWithin {
		seed.Turns = s.saved
	}
	s.mu.Unlock()

	call, err := s.cfg.NewCall(ctx, send, seed)
	if err != nil {
		s.start.Unlock()
		s.cfg.Logf("phone: start a call: %v", err)
		msg, _ := json.Marshal(pageMessage{Type: "error", Text: "The voice did not start: " + err.Error()})
		_ = send(true, msg)
		time.Sleep(200 * time.Millisecond)
		cancel()
		<-writerDone
		return
	}
	s.mu.Lock()
	s.call, s.conn, s.startedAt = call, conn, time.Now()
	s.calls++
	s.mu.Unlock()
	s.start.Unlock()

	go func() {
		select {
		case <-call.Done():
			cancel()
		case <-ctx.Done():
		}
	}()
	s.read(conn, call)
	cancel()
	call.Close()
	<-writerDone
	_ = conn.Close()
	s.ended(call)
}

func (s *Server) read(conn *websocket.Conn, call *Call) {
	for {
		_ = conn.SetReadDeadline(time.Now().Add(readIdle))
		kind, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if kind == websocket.BinaryMessage {
			call.Mic(data)
			continue
		}
		var m inbound
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		switch m.Type {
		case "played":
			call.Speaker().ReportIdle(m.Gen, m.Frames, m.At, m.Now, m.Idle)
		case "mic_format":
			call.StampMic(m.Stamped)
		case "flushed":
			call.Speaker().Flushed(m.Gen, m.Frames)
		case "pause":
			call.Speaker().Pause(m.On)
		case "mute":
			call.Mute(m.On)
		case "latency":
			call.Latency(m.Input, m.Output, m.Base)
		case "route":
			if m.Route != nil {
				call.Route(m.Route)
			}
		case "route_changing":
			call.RouteChanging()
		case "undo":
			call.Undo(m.Act)
		case "ack":
			call.Ack(m.ID)
		}
	}
}

// ended keeps a call's saved turns for the next call, once.
func (s *Server) ended(call *Call) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.call != call {
		return
	}
	s.saved, s.endedAt = call.Saved(), time.Now()
	s.call, s.conn = nil, nil
}
