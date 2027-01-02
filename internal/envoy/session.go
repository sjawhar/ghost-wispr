package envoy

// This file is the unit's Envoy session: what lets an agent's reply reach the
// unit. Envoy delivers a reply only to a session, so the unit registers as
// one, as every agent session's plugin does: it subscribes on NATS to its
// relay subject, registers with the listener for consumer delivery, and
// registers again every minute. Each relay frame is answered on its reply
// subject (received, then done or nak). The listener's HTTP API and the hub's
// NATS auth service take the unit's broker token when the unit names a broker
// (cmd/ghost-wispr newEnvoyCredential), traded under this session's id: on
// HTTP beside a DPoP proof of its key, on NATS beside a proof of that key over
// the server's nonce (SessionConfig.Credential, nats_credential.go). With no
// broker named neither carries a credential. The shapes follow the listener's wire
// package (sjawhar/legion packages/envoy/listenerwire) and the TypeScript
// client's consumer delivery (packages/envoy-client/src/consumer-delivery.ts).

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
)

// DeliverSubjectPrefix is the core NATS subject prefix a session's relay
// frames arrive on, followed by the session id.
const DeliverSubjectPrefix = "notifications.envoy.deliver."

// HeartbeatEvery is how often a session registers again. The listener calls a
// session live for 5 minutes after a registration and asks for one at least
// every 90 seconds.
const HeartbeatEvery = 60 * time.Second

// HubIdleConnTimeout is how long a connection to the listener may wait idle
// to be reused: under the listener's own idle limit, about 60 s (a probe on
// 2026-11-30: kept after 59 s idle, closed after 61 s), which is also
// HeartbeatEvery. Go's default keeps one 90 s, so a heartbeat reused a
// connection the listener was closing, and its POST failed with EOF, about
// 1 in 40 (dispatch://INFRA-6965).
const HubIdleConnTimeout = 30 * time.Second

// NewHubTransport is the HTTP transport for the listener: Go's default, with
// HubIdleConnTimeout.
func NewHubTransport() *http.Transport { return hubTransport(HubIdleConnTimeout) }

// hubTransport is Go's default transport, keeping an idle connection for idle.
func hubTransport(idle time.Duration) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.IdleConnTimeout = idle
	return t
}

// progressEvery is how often a frame the host still holds is answered
// progress, which restarts the listener's 60 s ack wait (the relay's
// "progress" reply, legion packages/envoy/cmd/listener/session_relay.go).
const progressEvery = 20 * time.Second

// deliverTimeout bounds the host's handling of one frame. progress keeps the
// listener waiting for it meanwhile.
const deliverTimeout = 2 * time.Minute

// SessionState is what a session's last registration says about it.
type SessionState string

const (
	StateLive         SessionState = "live"
	StateUnresponsive SessionState = "unresponsive"
	StateGone         SessionState = "gone"
)

// ValidSessionID refuses an id Envoy refuses or a URL path would read as
// more than one name: empty, or holding . * > / \ % ? # or whitespace. The
// error does not quote the id, which may come from a model's tool call.
func ValidSessionID(id string) error {
	if id == "" || strings.ContainsAny(id, ".*>/\\%?#") || strings.IndexFunc(id, func(r rune) bool { return r == ' ' || r == '\t' || r == '\n' || r == '\r' }) >= 0 {
		return errors.New("envoy: no session id: an id is not empty and holds none of . * > / \\ % ? # or whitespace")
	}
	return nil
}

// NATSURLFor is the hub's NATS address for its listener at listenerURL: the
// same host, port 4222.
func NATSURLFor(listenerURL string) (string, error) {
	parsed, err := url.Parse(listenerURL)
	if err != nil || parsed.Hostname() == "" {
		return "", fmt.Errorf("envoy: the listener URL %q names no host", listenerURL)
	}
	return "nats://" + net.JoinHostPort(parsed.Hostname(), "4222"), nil
}

// ListenerError is a listener answer that is no success, with the listener's
// error text and raw body for endpoints with structured refusal details.
type ListenerError struct {
	Path    string
	Status  int
	Message string
	Reason  string
	State   string
	Body    []byte
}

func (e *ListenerError) Error() string {
	text := fmt.Sprintf("envoy: %s answered %d: %s", e.Path, e.Status, e.Message)
	if e.Reason != "" {
		text += " (" + e.Reason + ")"
	}
	return text
}

// Listener calls an Envoy listener's HTTP API.
type Listener struct {
	base *url.URL
	http *http.Client
}

// NewListener returns a client of the listener at baseURL, such as
// http://listener.example:9020. httpClient nil uses one with a 10 s timeout
// and the hub transport (NewHubTransport).
func NewListener(baseURL string, httpClient *http.Client) (*Listener, error) {
	base, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || base.Scheme == "" || base.Host == "" {
		return nil, fmt.Errorf("envoy: the listener URL %q names no scheme and host", baseURL)
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second, Transport: NewHubTransport()}
	}
	return &Listener{base: base, http: httpClient}, nil
}

// SessionInfo is the registry's answer for one session.
type SessionInfo struct {
	SessionID string
	State     SessionState
	Title     string
	LastSeen  time.Time
}

// Lookup reads a session's state, including unresponsive sessions. A session
// the listener does not know, or knows as gone, is StateGone with no error.
func (l *Listener) Lookup(ctx context.Context, id string) (SessionInfo, error) {
	if err := ValidSessionID(id); err != nil {
		return SessionInfo{}, err
	}
	var answer struct {
		SessionID string `json:"session_id"`
		State     string `json:"state"`
		Title     string `json:"title"`
		LastSeen  int64  `json:"last_seen"`
	}
	err := l.do(ctx, http.MethodGet, "/v1/registry/"+id, url.Values{"include": {"unresponsive"}}, nil, &answer)
	var listenerErr *ListenerError
	if errors.As(err, &listenerErr) && listenerErr.Status == http.StatusNotFound {
		return SessionInfo{SessionID: id, State: StateGone}, nil
	}
	if err != nil {
		return SessionInfo{}, err
	}
	info := SessionInfo{SessionID: id, State: SessionState(answer.State), Title: answer.Title}
	if answer.LastSeen > 0 {
		info.LastSeen = time.UnixMilli(answer.LastSeen)
	}
	return info, nil
}

func (l *Listener) do(ctx context.Context, method, path string, query url.Values, body, into any) error {
	target := l.base.JoinPath(path)
	target.RawQuery = query.Encode()
	var reader io.Reader = http.NoBody
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("envoy: encode %s: %w", path, err)
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, target.String(), reader)
	if err != nil {
		return fmt.Errorf("envoy: build %s: %w", path, err)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := l.http.Do(request)
	if err != nil {
		return fmt.Errorf("envoy: %s %s: %w", method, path, err)
	}
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("envoy: read %s: %w", path, err)
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		var refusal struct {
			Error  string `json:"error"`
			Reason string `json:"reason"`
			State  string `json:"state"`
		}
		_ = json.Unmarshal(raw, &refusal)
		return &ListenerError{Path: path, Status: response.StatusCode, Message: refusal.Error, Reason: refusal.Reason, State: refusal.State, Body: raw}
	}
	if into == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("envoy: decode %s: %w", path, err)
	}
	return nil
}

// ResumePoint is a session's position in Envoy's stream: every frame up to
// Seq of stream StreamID is written. A registration sends it, so frames that
// arrived while the unit was down come after a restart.
type ResumePoint struct {
	StreamID string `json:"stream_id"`
	Seq      uint64 `json:"seq"`
}

// Message is one message delivered to the session.
type Message struct {
	EventID       string
	SourceSession string
	Topic         string
	InReplyTo     string
	Supersedes    string
	// Text is the whole message: the payload where the sender's message was
	// longer than its one-line summary, else the summary.
	Text     string
	IssuedAt time.Time
	// Dispatch is where an answer to this message goes in Dispatch; nil for
	// a message no Dispatch delivery carried.
	Dispatch *DispatchDelivery
	// Followed marks an event of Dispatch's that the session only follows,
	// which carries no delivery: nobody addressed the session, so nobody is
	// owed a notice that the room did not hear it.
	Followed bool
}

// DispatchDelivery names one attempt of Dispatch's to deliver a message, or a
// comment that mentions the session, as its frame names it. A delivery names
// no sender session, so this is the only way back to its writer. It is an
// address and no proof: Dispatch refuses an answer to an attempt it did not
// make to the session that answers.
type DispatchDelivery struct {
	Comment bool // a comment that mentions the session, not a message
	ID      string
	Attempt int
	Target  string // what the delivery was for: a comment's mention, or a message's target (session:<id> or role:<name>)
}

// SessionConfig configures the unit's Envoy session.
type SessionConfig struct {
	// SessionID is the unit's own session id, kept across restarts.
	SessionID string
	// NATSURL is the hub's NATS address; empty is the listener's host on
	// port 4222 (NATSURLFor).
	NATSURL                                 string
	Title, Dir, Host, Plugin, PluginVersion string
	// Capabilities are what the session advertises, such as the delivery
	// modes Dispatch sends a person's message with ("btw"); nil is none.
	Capabilities []string
	Resume       *ResumePoint
	// SaveResume keeps the resume point where the unit keeps its state.
	SaveResume func(ResumePoint) error
	// Deliver takes one message. It runs for each frame in stream order; an
	// error answers the frame nak, so the listener delivers it again.
	Deliver func(ctx context.Context, message *Message) error
	Logger  *slog.Logger
	// Credential is what the session's NATS connection presents to the hub's
	// auth service: a broker token and a proof of its key over each
	// connection's nonce (NATSCredential). It should be the credential the
	// listener's HTTP client presents, so both name one session and one key.
	// Nil presents none, and the hub makes the connection its shared
	// credential-free user. A session given one dials nothing until it holds
	// a token, and connects with no credential never.
	Credential NATSCredential
	// credentialRetry is the window after a failed token read in which each
	// redial fails at once (zero: defaultCredentialRetry). Tests shorten it.
	credentialRetry time.Duration
}

// Session is the unit's registered Envoy session.
type Session struct {
	*Listener
	cfg              SessionConfig
	logger           *slog.Logger
	clientInstanceID string
	// life ends with Close: the registrations and deliveries it waits for
	// (stopped) run under it.
	life    context.Context
	endLife context.CancelFunc

	mu    sync.Mutex
	epoch string
	// resume is the newest resume point, which a registration sends. stream,
	// written and held are the frames behind it: the stream the relay
	// delivers, the highest sequence answered done (or the consumer's start
	// less one), and the sequences answered nak, which come again.
	resume  *ResumePoint
	stream  string
	written uint64
	held    map[uint64]bool
	conn    *nats.Conn
	sub     *nats.Subscription
	stop    chan struct{}
	// stopped counts the heartbeat, the credential's keeper, each registration
	// a reconnect starts and each relay frame being handled: Close waits for
	// them, since each may save the resume point where the unit keeps its
	// state (SaveResume), or reconnect the connection.
	stopped sync.WaitGroup
	// credential is the NATS connection's use of cfg.Credential; nil with
	// none.
	credential *natsCredential
	closed     bool
	// saveMu orders the writes of the resume point, which run without mu
	// (flushResume); saved is the point last written, guarded by saveMu.
	// Close takes neither.
	saveMu sync.Mutex
	saved  *ResumePoint
	// heartbeatEvery and progressEvery are HeartbeatEvery and progressEvery;
	// a test shortens them.
	heartbeatEvery time.Duration
	progressEvery  time.Duration
}

func newSession(listener *Listener, cfg *SessionConfig) (*Session, error) {
	if err := ValidSessionID(cfg.SessionID); err != nil {
		return nil, err
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	life, endLife := context.WithCancel(context.Background())
	session := &Session{
		Listener:         listener,
		cfg:              *cfg,
		logger:           logger,
		clientInstanceID: randomID(),
		life:             life,
		endLife:          endLife,
		epoch:            randomID(),
		stop:             make(chan struct{}),
		heartbeatEvery:   HeartbeatEvery,
		progressEvery:    progressEvery,
	}
	if cfg.Resume != nil && cfg.Resume.StreamID != "" {
		resume := *cfg.Resume
		session.resume = &resume
		saved := resume
		session.saved = &saved
		session.stream, session.written = resume.StreamID, resume.Seq
	}
	return session, nil
}

// OpenSession connects to NATS, subscribes to the session's relay subject,
// registers, and keeps registering every HeartbeatEvery until Close. It
// fails when the first registration fails: a session the listener refused
// receives nothing. When it fails, nothing it started runs on: a
// registration a NATS reconnect began, or a relay frame being handled, is
// cancelled and waited for (abandon).
func OpenSession(ctx context.Context, listener *Listener, cfg *SessionConfig) (*Session, error) {
	session, err := newSession(listener, cfg)
	if err != nil {
		return nil, err
	}
	natsURL := cfg.NATSURL
	if natsURL == "" {
		if natsURL, err = NATSURLFor(listener.base.String()); err != nil {
			session.abandon(nil)
			return nil, err
		}
	}
	options := []nats.Option{
		nats.Name("ghost-wispr " + cfg.SessionID),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(2 * time.Second),
		// Every write and flush to NATS gives up after natsWriteTimeout, so a
		// peer that stops reading holds no publish, flush or close for the
		// client's default minute.
		nats.FlusherTimeout(natsWriteTimeout),
		nats.ReconnectHandler(func(*nats.Conn) { session.reconnected() }),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			if err != nil {
				session.logger.Warn("envoy session lost its NATS connection", "error", session.natsError(err))
			}
		}),
	}
	if cfg.Credential != nil {
		// The CONNECT is signed as nats.go dials, inside the hub's
		// authorization timeout of two seconds, so the token is taken first:
		// a trade there would outlast it.
		warm, cancel := context.WithTimeout(ctx, openTimeout)
		_, _, err := cfg.Credential.Fresh(warm)
		cancel()
		if err != nil {
			session.abandon(nil)
			return nil, fmt.Errorf("envoy: no broker token for the NATS connection: %w", err)
		}
		session.credential = newNATSCredential(cfg.Credential, session.logger, cfg.credentialRetry)
		options = append(options, session.credential.options()...)
	}
	conn, err := nats.Connect(natsURL, options...)
	if err != nil {
		err = session.natsError(err)
		if session.credential != nil && refusedCredential(err) {
			session.credential.refusedAtOpen()
		}
		session.abandon(nil)
		return nil, fmt.Errorf("envoy: connect to NATS at %s: %w", natsURL, err)
	}
	sub, err := conn.Subscribe(DeliverSubjectPrefix+cfg.SessionID, func(msg *nats.Msg) {
		session.relay(msg.Header, msg.Data, func(body string) {
			if err := msg.Respond([]byte(body)); err != nil {
				session.logger.Warn("envoy session could not answer a relay frame", "answer", body, "error", err)
			}
		})
	})
	if err != nil {
		session.abandon(conn)
		return nil, fmt.Errorf("envoy: subscribe to the relay subject: %w", err)
	}
	// The flush and the first registration bound themselves: NATS refuses a
	// flush on a context with no deadline, and a caller need not give one.
	openCtx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	if err := conn.FlushWithContext(openCtx); err != nil {
		session.abandon(conn)
		return nil, fmt.Errorf("envoy: flush the relay subscription: %w", err)
	}
	session.mu.Lock()
	session.conn, session.sub = conn, sub
	session.mu.Unlock()
	if err := session.register(openCtx); err != nil {
		session.abandon(conn)
		return nil, err
	}
	session.stopped.Add(1)
	go session.heartbeat()
	if session.credential != nil {
		session.stopped.Add(1)
		go func() {
			defer session.stopped.Done()
			session.credential.keep(session.life, session.stop, conn)
		}()
	}
	return session, nil
}

// abandon ends a session OpenSession could not open, which no caller can
// Close: it admits no more work (closed), cancels what runs (a registration
// a NATS reconnect began, a relay frame being handled, each of which may save
// the resume point), closes conn, which may be nil, and waits for that work.
// It removes no registration, since the first one failed.
func (s *Session) abandon(conn *nats.Conn) {
	s.mu.Lock()
	s.closed = true
	close(s.stop)
	s.mu.Unlock()
	s.endLife()
	if conn != nil {
		conn.Close()
	}
	s.stopped.Wait()
}

// openTimeout bounds OpenSession's flush of the relay subscription and its
// first registration.
const openTimeout = 15 * time.Second

// natsWriteTimeout bounds each write and flush to the NATS connection
// (nats.FlusherTimeout).
const natsWriteTimeout = 5 * time.Second

// ID is the session's id.
func (s *Session) ID() string { return s.cfg.SessionID }

// enter counts one piece of the session's work that Close waits for
// (stopped), unless Close has run, and reports whether it may start.
func (s *Session) enter() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.stopped.Add(1)
	return true
}

// reconnected registers a new NATS connection at once, as a new epoch, so the
// listener relays to it; Close waits for that registration. After Close it
// registers nothing. The connection's credential counted its admission where
// it read the server's answer (handshakeConn), at the attempt itself.
func (s *Session) reconnected() {
	epoch := randomID() // read from the operating system, without s.mu
	s.mu.Lock()
	s.epoch = epoch
	s.mu.Unlock()
	if !s.enter() {
		return
	}
	go func() {
		defer s.stopped.Done()
		s.registerLogged()
	}()
}

// natsError is err as the session prints it: described (describeNATSError)
// when the connection presents a credential, which a server's words could
// repeat; as it is with none.
func (s *Session) natsError(err error) error {
	if s.credential == nil {
		return err
	}
	return describeNATSError(err)
}

// relay handles one relay frame (handle) as work Close waits for. After Close
// it answers nothing: the listener delivers the frame again to the next
// session.
func (s *Session) relay(header nats.Header, data []byte, respond func(string)) {
	if !s.enter() {
		return
	}
	defer s.stopped.Done()
	s.handle(header, data, respond)
}

func (s *Session) heartbeat() {
	defer s.stopped.Done()
	ticker := time.NewTicker(s.heartbeatEvery)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			s.registerLogged()
		}
	}
}

func (s *Session) registerLogged() {
	ctx, cancel := context.WithTimeout(s.life, 15*time.Second)
	defer cancel()
	if err := s.register(ctx); err != nil && s.life.Err() == nil {
		s.logger.Warn("envoy session registration failed; the next one is in a minute", "error", err)
	}
}

// register sends one registration and keeps the floor of the resume point
// its answer names.
func (s *Session) register(ctx context.Context) error {
	s.mu.Lock()
	delivery := map[string]any{"consumer": true, "epoch": s.epoch}
	if s.resume != nil {
		delivery["resume"] = map[string]any{"stream_id": s.resume.StreamID, "seq": s.resume.Seq}
	}
	s.mu.Unlock()
	body := map[string]any{
		"session_id":         s.cfg.SessionID,
		"dir":                s.cfg.Dir,
		"topics":             []string{},
		"title":              s.cfg.Title,
		"capabilities":       append([]string{}, s.cfg.Capabilities...),
		"host":               s.cfg.Host,
		"plugin":             s.cfg.Plugin,
		"plugin_version":     s.cfg.PluginVersion,
		"client_instance_id": s.clientInstanceID,
		"delivery":           delivery,
	}
	var answer struct {
		Delivery *struct {
			StreamID      string `json:"stream_id"`
			ConsumerStart uint64 `json:"consumer_start"`
			Gap           *bool  `json:"gap"`
		} `json:"delivery"`
	}
	if err := s.do(ctx, http.MethodPost, "/v1/interests/subscribe", nil, body, &answer); err != nil {
		return err
	}
	if answer.Delivery == nil || answer.Delivery.StreamID == "" {
		return nil
	}
	if answer.Delivery.Gap != nil && *answer.Delivery.Gap {
		s.logger.Warn("envoy says messages sent to this session while it was away are gone")
	}
	s.mu.Lock()
	// An answer with no consumer start, an older listener's, says nothing
	// of where this session is in the stream, so it moves nothing.
	if answer.Delivery.ConsumerStart == 0 {
		s.mu.Unlock()
		return nil
	}
	floor := answer.Delivery.ConsumerStart - 1
	if s.switchStream(answer.Delivery.StreamID) || floor > s.written {
		s.written = max(s.written, floor)
		s.noteResume()
	}
	s.mu.Unlock()
	s.flushResume()
	return nil
}

// switchStream makes id the stream the session is in, and reports whether it
// was another: nothing of the old stream counts then. s.mu is held.
func (s *Session) switchStream(id string) bool {
	if s.stream == id {
		return false
	}
	s.stream, s.written, s.held = id, 0, nil
	return true
}

// noteResume keeps the resume point when it changed: below the lowest frame
// held, else the highest written. s.mu is held. It writes nothing: the
// caller writes it with flushResume once it has released s.mu.
func (s *Session) noteResume() {
	point := ResumePoint{StreamID: s.stream, Seq: s.written}
	for seq := range s.held {
		point.Seq = min(point.Seq, seq-1)
	}
	if s.resume == nil || *s.resume != point {
		s.resume = &point
	}
}

// flushResume writes the session's resume point where the unit keeps its
// state (SaveResume), unless it is the one last written. The write, which
// can wait for the store, runs without s.mu, so neither Close nor a frame's
// handling waits behind it; saveMu orders the writes, and each writes the
// point as it is then, so the store ends with the newest.
func (s *Session) flushResume() {
	if s.cfg.SaveResume == nil {
		return
	}
	s.saveMu.Lock()
	s.mu.Lock()
	point := s.resume
	s.mu.Unlock()
	if point == nil || (s.saved != nil && *s.saved == *point) {
		s.saveMu.Unlock()
		return
	}
	err := s.cfg.SaveResume(*point)
	if err == nil {
		s.saved = point
	}
	s.saveMu.Unlock()
	if err != nil { // logged without saveMu: a log write can wait
		s.logger.Warn("envoy session could not save its resume point", "error", err)
	}
}

// dispatchText is what a host is given for a Dispatch delivery, where source,
// payload and summary are an envelope's. Dispatch sends two shapes of
// payload. A message addressed to this session comes inside an event frame,
// {"event":{"payload":{"body":...}},"delivery":{...}}; an event the session
// only follows, such as a comment on an issue it filed, comes as the event
// itself, {"type":...,"payload":{"body":...}}, with no event key and no
// delivery. A host that says what it is given out loud, as Ghost Wispr's
// voice does, would otherwise say either JSON in the room.
//
// So no payload of Dispatch's that is shaped like a frame is spoken raw,
// whatever the types inside it: a frame is JSON the hub built, and a person's
// words are a string inside it. It gives its body where every step down to it
// is the type the hub sends, from the event it names, or from the payload
// itself where it names none; else, for a person's answer to an ask, the
// answer the event carries (askAnswered); else the summary the hub rendered
// beside it, which is all an event with no words has; else no words, which
// the hub does not send, as its envelope schema refuses an empty
// payload_summary. A payload that is no JSON object is a sender's own text,
// and stays as it came.
//
// A body Dispatch cut at its limit says so in the words it gives, because the
// frame that carried the flag is gone. The listener's own client reads the
// body the same way, but takes only a frame that names a delivery and falls
// back to no summary (@sjawhar/pi-envoy, readDispatchPayload); both
// differences are on purpose, since a frame of Dispatch's that names no
// delivery still carries a person's words, and a host that speaks what it is
// given has nothing better to say for an event that carries none.
func dispatchText(source, payload, summary string) (string, bool) {
	if source != "dispatch" {
		return "", false
	}
	if !frameShaped(payload) {
		return "", false
	}
	data := []byte(payload)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		// A frame the reader cannot take apart is still a frame, and takes the
		// summary rather than going to the room as JSON. encoding/json gives
		// up past 10,000 levels of nesting, which a frame can reach in a field
		// this reading never looks at, and a limit of the reader is no reason
		// to say the words it was there to keep out.
		return summary, true
	}
	event, named := frameEvent(fields)
	if !named {
		// An event the session only follows is the event, so its own payload
		// carries the body.
		event = data
	}
	// A body of white space alone is nothing to say, and takes the summary as
	// an unreadable one does.
	if body, cut := frameBody(event); strings.TrimSpace(body) != "" {
		if cut {
			return body + " (the message was cut here)", true
		}
		return body, true
	}
	if _, answer := askAnswered(event); strings.TrimSpace(answer) != "" {
		return answer, true
	}
	return summary, true
}

// dispatchAskID is the ask a person's answer in a payload of Dispatch's
// answers (askAnswered), read as dispatchText reads the payload: from the
// event it names, or from the payload itself where it names none. It is
// empty for any other payload.
func dispatchAskID(source, payload string) string {
	if source != "dispatch" || !frameShaped(payload) {
		return ""
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(payload), &fields); err != nil {
		return ""
	}
	event, named := frameEvent(fields)
	if !named {
		event = json.RawMessage(payload)
	}
	askID, _ := askAnswered(event)
	return askID
}

// askAnswered reads a person's answer to an ask, an ask.answered event of
// Dispatch's, which Dispatch sends the ask's author as an event it follows:
// the id of the ask the event's payload carries, and the answer in
// Dispatch's one line (its model.AskAnswer.Line), the labels chosen with ", "
// between them, then " - " and the typed text, either half alone where the
// other is empty. The summary beside the event holds that line cut at 120
// runes, and is cut again at 160, with nothing added to show either cut, so
// the words come from the answer itself. Any other event gives neither, and
// an answer whose fields are not the types the hub sends gives no line.
func askAnswered(event json.RawMessage) (askID, line string) {
	var carried struct {
		Type    json.RawMessage `json:"type"`
		Payload json.RawMessage `json:"payload"`
	}
	var kind string
	if json.Unmarshal(event, &carried) != nil || json.Unmarshal(carried.Type, &kind) != nil || kind != "ask.answered" {
		return "", ""
	}
	var ask struct {
		ID     json.RawMessage `json:"id"`
		Answer json.RawMessage `json:"answer"`
	}
	if json.Unmarshal(carried.Payload, &ask) != nil || json.Unmarshal(ask.ID, &askID) != nil {
		return "", ""
	}
	var answer *struct {
		Selected []string `json:"selected"`
		Text     *string  `json:"text"`
	}
	if json.Unmarshal(ask.Answer, &answer) != nil || answer == nil {
		return askID, ""
	}
	selected := strings.Join(answer.Selected, ", ")
	written := ""
	if answer.Text != nil {
		written = *answer.Text
	}
	switch {
	case written == "":
		return askID, selected
	case selected == "":
		return askID, written
	default:
		return askID, selected + " - " + written
	}
}

// dispatchFrame reads a payload of Dispatch's: the delivery it names, nil
// where it names none, and whether it is an event the session only follows,
// which is a payload of Dispatch's that names no delivery at all, or a
// person's answer to an ask in any frame: nobody addressed the session, and
// the voice cannot tell the person who answered. A delivery whose fields the
// reader cannot use gives no address, but is still a delivery: someone
// addressed the session. The address names the target the delivery was for,
// which Dispatch's reply route takes for every answer: the delivery's
// target, or, for a direct message, whose delivery names none, the message's
// own target.
func dispatchFrame(source, payload string) (*DispatchDelivery, bool) {
	if source != "dispatch" || !frameShaped(payload) {
		return nil, false
	}
	if dispatchAskID(source, payload) != "" {
		return nil, true
	}
	var frame struct {
		Event struct {
			Payload struct {
				ID     string `json:"id"`
				Target string `json:"target"`
			} `json:"payload"`
		} `json:"event"`
		Delivery *struct {
			Attempt   int    `json:"attempt"`
			CommentID string `json:"comment_id"`
			Target    string `json:"target"`
		} `json:"delivery"`
	}
	if err := json.Unmarshal([]byte(payload), &frame); err != nil {
		return nil, false
	}
	if frame.Delivery == nil {
		return nil, true
	}
	if frame.Delivery.Attempt < 1 {
		return nil, false
	}
	if frame.Delivery.CommentID != "" {
		return &DispatchDelivery{Comment: true, ID: frame.Delivery.CommentID, Attempt: frame.Delivery.Attempt, Target: frame.Delivery.Target}, false
	}
	if frame.Event.Payload.ID == "" {
		return nil, false
	}
	target := frame.Delivery.Target
	if target == "" {
		target = frame.Event.Payload.Target
	}
	return &DispatchDelivery{ID: frame.Event.Payload.ID, Attempt: frame.Delivery.Attempt, Target: target}, false
}

// frameShaped reports whether a Dispatch payload is shaped like a frame: a
// JSON object, by its first byte alone, after the white space JSON allows and
// a byte order mark some writers put there. The shape is read before the
// reading, so that whether a payload may be spoken raw never rests on whether
// the reader could take it apart: a frame too deep for encoding/json is still
// a frame, and anything else, from plain words to a top-level array, is the
// sender's own text and stays as it came.
func frameShaped(payload string) bool {
	const jsonSpace = " \t\r\n"
	trimmed := strings.TrimLeft(payload, jsonSpace)
	trimmed = strings.TrimLeft(strings.TrimPrefix(trimmed, "\ufeff"), jsonSpace)
	return strings.HasPrefix(trimmed, "{")
}

// frameEvent is the event a payload's fields name, and whether they name one
// at all, which is what makes the payload a frame. A key of another case
// counts, as it does for every field below it: Go's own decoder matches a
// field name without its case, and a seam that matched one way at the top and
// the other below it would speak a frame raw for a capital letter alone. The
// key itself wins over any other case of it, and among those the first by
// name, so that a payload naming two of them is read the same way every time:
// a map has no order of its own, and a host that said one message on one run
// and another on the next could not be told what it had said.
func frameEvent(fields map[string]json.RawMessage) (json.RawMessage, bool) {
	if event, named := fields["event"]; named {
		return event, true
	}
	chosen := ""
	for name := range fields {
		if strings.EqualFold(name, "event") && (chosen == "" || name < chosen) {
			chosen = name
		}
	}
	if chosen == "" {
		return nil, false
	}
	return fields[chosen], true
}

// frameBody is the words a Dispatch event carries, and whether Dispatch cut
// them. Every step is read as it came, so a field of another type gives no
// words rather than failing the frame: the caller then has the summary to say.
// The cut flag marks the words only where it is the JSON true, since the hub
// alone decides what it writes there. Below the event, Go's own decode settles
// a field named twice, by the last of them in the document, where frameEvent
// settles the event key by name: the two rules differ, and neither is reached
// by a frame of the hub's, whose schema names one payload and one body.
func frameBody(event json.RawMessage) (string, bool) {
	var carried struct {
		Payload *struct {
			Body json.RawMessage `json:"body"`
			Cut  json.RawMessage `json:"body_truncated"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(event, &carried); err != nil || carried.Payload == nil {
		return "", false
	}
	var body string
	if err := json.Unmarshal(carried.Payload.Body, &body); err != nil {
		return "", false
	}
	return body, string(bytes.TrimSpace(carried.Payload.Cut)) == "true"
}

// handle answers one relay message: a probe done at once, a frame that does
// not decode done (a redelivery cannot fix it), and a frame received, then
// progress every progressEvery while Deliver holds it, then done once Deliver
// wrote it or nak when it could not. respond is called from one goroutine at
// a time.
func (s *Session) handle(header nats.Header, data []byte, respond func(string)) {
	if header.Get("Envoy-Probe") == "1" {
		respond("done")
		return
	}
	streamID := header.Get("Envoy-Stream-Id")
	seq, err := strconv.ParseUint(header.Get("Envoy-Stream-Seq"), 10, 64)
	if err != nil || seq == 0 || streamID == "" || header.Get("Envoy-Subject") == "" {
		s.logger.Warn("envoy session dropped a relay frame with bad headers")
		respond("done")
		return
	}
	respond("received")
	var envelope struct {
		EventID        string `json:"event_id"`
		Source         string `json:"source"`
		SourceSession  string `json:"source_session"`
		Topic          string `json:"topic"`
		InReplyTo      string `json:"in_reply_to"`
		Supersedes     string `json:"supersedes"`
		PayloadSummary string `json:"payload_summary"`
		Payload        string `json:"payload"`
		IssuedAt       int64  `json:"issued_at"`
		Sender         *struct {
			SessionID string `json:"session_id"`
		} `json:"sender"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil || envelope.EventID == "" {
		s.logger.Warn("envoy session dropped a relay frame that carries no envelope", "seq", seq)
		respond("done")
		s.wrote(streamID, seq)
		return
	}
	message := Message{
		EventID: envelope.EventID, SourceSession: envelope.SourceSession, Topic: envelope.Topic,
		InReplyTo: envelope.InReplyTo, Supersedes: envelope.Supersedes, Text: envelope.PayloadSummary,
	}
	if envelope.Payload != "" {
		message.Text = envelope.Payload
	}
	// The envelope's source decides only how the message is read and where
	// an answer to it goes, never whether it is believed: the listener takes
	// the source dispatch from Dispatch's own credential alone (its api.go,
	// dispatchFieldRefusal).
	if text, ok := dispatchText(envelope.Source, envelope.Payload, envelope.PayloadSummary); ok {
		message.Text = text
	}
	message.Dispatch, message.Followed = dispatchFrame(envelope.Source, envelope.Payload)
	// A person's answer answers the ask: Dispatch names the ask as the
	// envelope's in_reply_to, and where an envelope names nothing there, the
	// ask its event carries is the one it answers.
	if message.InReplyTo == "" {
		message.InReplyTo = dispatchAskID(envelope.Source, envelope.Payload)
	}
	if message.SourceSession == "" && envelope.Sender != nil {
		message.SourceSession = envelope.Sender.SessionID
	}
	if envelope.IssuedAt > 0 {
		message.IssuedAt = time.UnixMilli(envelope.IssuedAt)
	}
	if s.cfg.Deliver != nil {
		ctx, cancel := context.WithTimeout(s.life, deliverTimeout)
		held, progressed := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(progressed)
			ticker := time.NewTicker(s.progressEvery)
			defer ticker.Stop()
			for {
				select {
				case <-held:
					return
				case <-ticker.C:
					respond("progress")
				}
			}
		}()
		err := s.cfg.Deliver(ctx, &message)
		close(held)
		<-progressed
		cancel()
		if err != nil {
			s.logger.Warn("envoy session could not take a message; it comes again", "event_id", message.EventID, "error", err)
			s.hold(streamID, seq)
			respond("nak")
			return
		}
	}
	respond("done")
	s.wrote(streamID, seq)
}

// hold records a frame answered nak: it comes again, so the resume point
// stays below it.
func (s *Session) hold(streamID string, seq uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.switchStream(streamID)
	if s.held == nil {
		s.held = map[uint64]bool{}
	}
	s.held[seq] = true
}

// wrote moves the resume point past a frame the session answered done.
func (s *Session) wrote(streamID string, seq uint64) {
	s.mu.Lock()
	s.switchStream(streamID)
	delete(s.held, seq)
	s.written = max(s.written, seq)
	s.noteResume()
	s.mu.Unlock()
	s.flushResume()
}

// SendRequest is a message to one session.
type SendRequest struct {
	Target  string
	Message string
	Reply   Reply
	// IdempotencyKey names this message: a resend under it is dropped as a
	// repeat.
	IdempotencyKey string
	InReplyTo      string
	// Supersedes is the event id of an earlier message this one replaces.
	Supersedes string
}

// SendResult is the listener's answer to a send.
type SendResult struct {
	EventID        string
	RecipientState SessionState
	// State is connected or stopped: whether the recipient's process held
	// its subscription when the message was stored.
	State string
	// Duplicate: Envoy already held a message under the request's
	// idempotency key, so it stored nothing, and EventID names no message.
	Duplicate bool
}

// Send sends a message from this session with the reply policy in request.
func (s *Session) Send(ctx context.Context, request *SendRequest) (SendResult, error) {
	if err := ValidSessionID(request.Target); err != nil {
		return SendResult{}, err
	}
	expectsReply, urgency := request.Reply.fields()
	body := map[string]any{
		"source":          "agent",
		"source_session":  s.cfg.SessionID,
		"target_session":  request.Target,
		"message":         request.Message,
		"idempotency_key": request.IdempotencyKey,
		"expects_reply":   expectsReply,
		"urgency":         urgency,
	}
	if request.InReplyTo != "" {
		body["in_reply_to"] = request.InReplyTo
	}
	if request.Supersedes != "" {
		body["supersedes"] = request.Supersedes
	}
	var answer struct {
		EventID        string `json:"event_id"`
		RecipientState string `json:"recipient_state"`
		State          string `json:"state"`
		Duplicate      bool   `json:"duplicate"`
	}
	if err := s.do(ctx, http.MethodPost, "/v1/messages/send", nil, body, &answer); err != nil {
		return SendResult{}, err
	}
	if answer.EventID == "" {
		return SendResult{}, errors.New("envoy: the send answered no event id")
	}
	return SendResult{EventID: answer.EventID, RecipientState: SessionState(answer.RecipientState), State: answer.State, Duplicate: answer.Duplicate}, nil
}

// Close stops the heartbeat and cancels the session's work. It waits within
// ctx for registrations and relay frames to finish before deregistering. If
// the deadline expires, it attempts deregistration behind the caller, then
// repeats it after the work ends in case a registration was in flight.
// Both deletes name this client instance so they cannot remove a newer one.
// A store write still under way after shutdown is refused by the closed store.
// The NATS close is also bounded by ctx (closeConn).
func (s *Session) Close(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	close(s.stop)
	conn := s.conn
	s.mu.Unlock()
	s.endLife()
	defer s.closeConn(ctx, conn)
	ended := make(chan struct{})
	go func() {
		s.stopped.Wait()
		close(ended)
	}()
	select {
	case <-ended:
		if ctx.Err() == nil {
			err := s.do(ctx, http.MethodDelete, "/v1/sessions/"+s.cfg.SessionID, url.Values{"client_instance_id": {s.clientInstanceID}}, nil, nil)
			if ctx.Err() == nil {
				return err
			}
		}
	case <-ctx.Done():
	}
	go func() {
		remove := func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := s.do(cleanupCtx, http.MethodDelete, "/v1/sessions/"+s.cfg.SessionID, url.Values{"client_instance_id": {s.clientInstanceID}}, nil, nil); err != nil {
				s.logger.Warn("envoy session could not remove its registration after close", "error", err)
			}
		}
		remove()
		<-ended
		remove()
	}()
	return fmt.Errorf("envoy: the session's close exceeded its deadline: %w", context.Cause(ctx))
}

// closeConn closes conn, which may be nil, and waits for the close within
// ctx. NATS's Close flushes what is queued, under the connection's lock,
// which a write to a peer that stopped reading also holds; at ctx's end the
// close goes on behind it, and the process's exit ends it if it is still
// waiting.
func (s *Session) closeConn(ctx context.Context, conn *nats.Conn) {
	if conn == nil {
		return
	}
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		conn.Close()
	}()
	select {
	case <-closed:
	case <-ctx.Done():
		s.logger.Warn("envoy session's NATS connection still closing at its close's deadline; it closes behind it", "error", context.Cause(ctx))
	}
}

func randomID() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}
