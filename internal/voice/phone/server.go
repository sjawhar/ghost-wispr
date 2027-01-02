package phone

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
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
	// Login is the one login (LoginHeader) allowed in: the person the voice
	// acts for, whose Dispatch token it holds (Dispatch.Me).
	Login string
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
	up     websocket.Upgrader

	// start is held by a socket from ending the call before it until its
	// own call is published: two sockets never both start one. It also
	// protects stopping, so Close sees any call already being opened.
	start     sync.Mutex
	stopping  bool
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
	if login := cfg.Login; login == "" || strings.TrimSpace(login) != login {
		return nil, errors.New("phone: the allowed login is empty or has surrounding space")
	}
	if cfg.NewCall == nil {
		return nil, errors.New("phone: no call to start")
	}
	if cfg.Logf == nil {
		cfg.Logf = logf
	}
	s := &Server{cfg: cfg, prefix: "/" + token + "/"}
	s.up = websocket.Upgrader{ReadBufferSize: 8192, WriteBufferSize: 16384, CheckOrigin: sameOrigin}
	return s, nil
}

// publicHost uses the original host Tailscale Serve records when its Unix
// proxy rewrites Host to localhost. Like LoginHeader, this header is trusted
// because the command only accepts connections from tailscaled's UID.
func publicHost(r *http.Request) string {
	if host := r.Header.Get("X-Forwarded-Host"); host != "" {
		return host
	}
	return r.Host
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
	if err != nil || !strings.EqualFold(u.Host, publicHost(r)) {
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

// allowed says whether r carries the allowed login, byte for byte: a login
// in another case or spelling is another login. tailscale serve sets the
// header and strips any the client sent, and only tailscale serve reaches
// the server (cmd/inbox-voice listens on a Unix socket that admits its
// connections alone).
func (s *Server) allowed(r *http.Request) bool {
	return r.Header.Get(LoginHeader) == s.cfg.Login
}

func (s *Server) headers(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	// Safari matches a wss URL to 'self' only in recent versions: name it.
	host := publicHost(r)
	h.Set("Content-Security-Policy", "default-src 'self'; connect-src 'self' wss://"+host+" ws://"+host+"; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
}

// ServeHTTP serves the page, its scripts, its socket and its status, under
// the path token, to the allowed login. Anything else is a bare 404, so the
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
}

type outbound struct {
	text bool
	data []byte
}

// Close prevents new calls and waits for the current call to end. Call it
// after cancelling the HTTP server's context, which also stops an opening call.
func (s *Server) Close() {
	s.start.Lock()
	s.stopping = true
	s.mu.Lock()
	call, conn := s.call, s.conn
	s.mu.Unlock()
	s.start.Unlock()
	if call != nil {
		_ = conn.Close()
		call.Close()
	}
}

// socket runs one call over one WebSocket. A new socket ends the call before
// it: the page was reloaded or opened again.
func (s *Server) socket(w http.ResponseWriter, r *http.Request) {
	conn, err := s.up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(1 << 20)
	ctx, cancel := context.WithCancel(r.Context())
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
	if s.stopping || ctx.Err() != nil {
		s.start.Unlock()
		return
	}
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
		if ctx.Err() != nil {
			return
		}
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
			call.Speaker().Played(m.Gen, m.Frames)
		case "flushed":
			call.Speaker().Flushed(m.Gen, m.Frames)
		case "mute":
			call.Mute(m.On)
		case "mic_format":
			// A page opened before this build, whose microphone messages
			// have another form.
			call.page(&pageMessage{Type: "error", Text: "Reload this page: the voice was updated."})
			time.Sleep(200 * time.Millisecond) // for the writer to send it
			return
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
