// Package dgagent is the Deepgram voice: Deepgram's Voice Agent hears the
// room, keeps the turn with a model Deepgram runs, calls Ghost Wispr's
// functions, and speaks with Aura-2. Deepgram calls nothing on the unit,
// which has no public address: each function is declared client-side, so
// its calls come back down the session's own WebSocket, and the loop runs
// them on the Pi (R16).
//
// The session owns its WebSocket, as cmd/ghost-wispr's live transcription
// does.
package dgagent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"time"

	"github.com/dvonthenen/websocket"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/logging"
	"github.com/sjawhar/ghost-wispr/internal/netdial"
	"github.com/sjawhar/ghost-wispr/internal/providererr"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

const (
	// DefaultURL is Deepgram's Voice Agent endpoint.
	DefaultURL = "wss://agent.deepgram.com/v1/agent/converse"
	// InputRate is the room audio's rate: the tap gives 16 kHz mono.
	InputRate = 16000
	// OutputRate is the rate of the voice's speech, PCM16 mono, as the
	// session declares it to Deepgram and writes it to the Output.
	OutputRate = 24000
	// DefaultSpeakModel is the Aura-2 voice.
	DefaultSpeakModel = "aura-2-thalia-en"
)

var (
	// ErrDisconnected is the Err event of a session whose connection ended
	// before Close.
	ErrDisconnected = errors.New("deepgram voice agent disconnected")
	// ErrClosed is what a session's calls return after Close.
	ErrClosed = errors.New("voice session closed")
	// ErrUnknownCall is what Answer returns for a call the session does not
	// wait on: one it never had, or one Deepgram cancelled.
	ErrUnknownCall = errors.New("no function call waits for that id")
	// ErrContextFull is what Context returns for an update that would take
	// the prompt and History Deepgram holds past maxContext. The update is
	// not sent; the session keeps it, a note of its saved conversation
	// (Saved), for the next session's seed.
	ErrContextFull = errors.New("the context Deepgram holds is full; the update waits for the next session")
)

// DefaultThinkModel is the model that keeps the voice's turns, as
// provider/model, and fallbackThinkModel stands behind whichever model the
// setting names: Deepgram moves to it when the first fails a turn
// (/docs/voice-agent-llm-models, "Using multiple LLM providers"). R16 names
// both.
const (
	DefaultThinkModel  = "open_ai/gpt-5.6-luna"
	fallbackThinkModel = "google/gemini-3.5-flash"
)

// thinkModel is one model that keeps the voice's turns, one Deepgram hosts
// itself or runs for its customers: the unit has no public address, so it
// cannot serve a model of its own to Deepgram.
type thinkModel struct{ provider, model string }

// parseThinkModel reads a provider/model name with the config check's
// parser, so the two never disagree.
func parseThinkModel(name string) (thinkModel, error) {
	provider, model, err := config.ParseThinkModel(name)
	if err != nil {
		return thinkModel{}, fmt.Errorf("dgagent: %w", err)
	}
	return thinkModel{provider: provider, model: model}, nil
}

// handshakeTimeout bounds the dial and the Settings exchange.
const handshakeTimeout = 10 * time.Second

// writeTimeout bounds one write to the socket; a write that takes longer
// fails and ends the connection.
const writeTimeout = 5 * time.Second

// Config is the Deepgram voice's configuration.
type Config struct {
	APIKey     string // the unit's Deepgram key
	URL        string // DefaultURL when empty
	ThinkModel string // provider/model; DefaultThinkModel when empty
	SpeakModel string // DefaultSpeakModel when empty
	Keyterms   []string
	Logger     *slog.Logger
	// Instructions, unless blank, replace the meeting voice's own
	// instructions (meetingInstructions) at the head of the prompt, for a
	// voice that is not in a meeting, such as a phone call. The engine's
	// instructions (engineInstructions) and the routes to the functions
	// follow either. The unit sets none.
	Instructions string
	// OpenBound gives Open its handshake's context, which ends
	// handshakeTimeout after Open began; nil is context.WithTimeout, on the
	// wall clock. Tests set it.
	OpenBound func(context.Context, time.Duration) (context.Context, context.CancelFunc)

	// Timings a test may shorten; New fills in the defaults.
	keepAlive  time.Duration // how often the session tells Deepgram it is still there
	textSettle time.Duration // how long an answer's words may come after its audio is done

	// netDial makes the connection the WebSocket runs on; New fills in a
	// TCP dial. Tests set it.
	netDial func(ctx context.Context, network, addr string) (net.Conn, error)
}

// Timings, as Config's defaults.
const (
	// keepAlive is how often the session tells Deepgram it is still there,
	// so a stretch with no room audio, muted between exchanges or waiting on
	// a call, does not end it: Deepgram's Agent Keep Alive page asks for one
	// at least every 8 s (developers.deepgram.com/docs/agent-keep-alive).
	keepAlive = 5 * time.Second
	// textSettle is how long after the last word of an answer, or its
	// AgentAudioDone, more of its words may still come: Deepgram sends a
	// sentence's words just after the sentence's first audio, by 24 ms at
	// most over 146 sentences of the probe of 2026-11-19, so the last
	// sentence's words can come after AgentAudioDone. A call counts as
	// pending until then, and the loop closes no session that would lose
	// them.
	textSettle = 500 * time.Millisecond
)

// Agent is the Deepgram voice. It implements voice.Voice.
type Agent struct {
	cfg   Config
	think []thinkModel // in order: Deepgram falls back to the next
}

var (
	_ voice.Voice      = (*Agent)(nil)
	_ voice.WholeTurns = (*Agent)(nil)
)

// Engine names the voice as voice.engine does.
func (*Agent) Engine() string { return config.VoiceEngineDGAgent }

// KeepsSession is false: the Deepgram voice opens a session for each
// exchange (K1).
func (*Agent) KeepsSession() bool { return false }

// WholeTurns is true: Deepgram ends each turn of the room's speech with one
// ConversationText (role user), which the session gives as one Heard, and
// says when the room began to speak (UserStartedSpeaking), which it gives
// as UserSpeechStarted.
func (*Agent) WholeTurns() bool { return true }

// New returns the Deepgram voice with cfg's defaults filled in. It keeps its
// own copy of cfg's lists, so a change the caller makes to cfg afterwards
// does not reach the voice.
func New(cfg *Config) (*Agent, error) {
	c := *cfg
	if c.APIKey == "" {
		return nil, errors.New("dgagent: no Deepgram API key")
	}
	c.URL = cmp.Or(c.URL, DefaultURL)
	first, err := parseThinkModel(cmp.Or(c.ThinkModel, DefaultThinkModel))
	if err != nil {
		return nil, err
	}
	think := []thinkModel{first}
	if fallback, _ := parseThinkModel(fallbackThinkModel); fallback != first {
		think = append(think, fallback)
	}
	c.Keyterms = slices.Clone(c.Keyterms)
	c.SpeakModel = cmp.Or(c.SpeakModel, DefaultSpeakModel)
	c.Logger = logging.WithModule(c.Logger, "dgagent")
	c.keepAlive = cmp.Or(c.keepAlive, keepAlive)
	c.textSettle = cmp.Or(c.textSettle, textSettle)
	if c.OpenBound == nil {
		c.OpenBound = context.WithTimeout
	}
	if c.netDial == nil {
		// TCP_USER_TIMEOUT ends the connection once sent data stays
		// unacknowledged as long as a write may take, as the unit's other
		// Deepgram sockets do.
		c.netDial = (&net.Dialer{Control: netdial.TCPUserTimeout(writeTimeout)}).DialContext
	}
	return &Agent{cfg: c, think: think}, nil
}

// Open connects a Voice Agent session for s, applies its Settings, and
// returns once Deepgram has applied them. The session lasts until Close, or
// until ctx ends.
func (a *Agent) Open(ctx context.Context, s *voice.Start) (voice.Conversation, error) {
	if s == nil {
		return nil, errors.New("dgagent: no start")
	}
	if s.Out == nil {
		return nil, errors.New("dgagent: the start has no Output to speak through")
	}
	// Settings a think entry cannot carry are refused before any connection.
	st, err := a.settings(s)
	if err != nil {
		return nil, err
	}
	opening, cancel := a.cfg.OpenBound(ctx, handshakeTimeout)
	defer cancel()
	header := http.Header{}
	header.Set("Authorization", "token "+a.cfg.APIKey)
	// opening alone bounds the handshake: the dialer adds no timeout.
	dialer := websocket.Dialer{NetDialContext: a.cfg.netDial}
	conn, resp, err := dialer.DialContext(opening, a.cfg.URL, header)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		// A refusal's reason phrase is Deepgram's text, and so is an answer
		// net/http could not read: the error keeps the status alone
		// (providererr).
		if resp != nil {
			return nil, fmt.Errorf("dgagent: connect: Deepgram answered HTTP %d: %w", resp.StatusCode, err)
		}
		return nil, fmt.Errorf("dgagent: connect: %w", providererr.From("deepgram", err))
	}
	// A read blocked on the handshake returns when opening ends.
	stop := context.AfterFunc(opening, func() { _ = conn.Close() })
	used, err := a.handshake(conn, &st)
	if fired := !stop(); fired || err != nil {
		_ = conn.Close()
		if fired {
			// The read failed because opening ended: say so, not only how.
			err = errors.Join(context.Cause(opening), err)
		}
		return nil, fmt.Errorf("dgagent: open: %w", err)
	}
	return start(ctx, &a.cfg, conn, s, used), nil
}

// handshake waits for Welcome, sends st and waits for SettingsApplied, the
// order the docs require (/docs/voice-agent-message-flow), and returns how
// many characters of prompt and History the Settings gave Deepgram. The
// Settings hold the room's words and are never logged.
func (a *Agent) handshake(conn *websocket.Conn, st *settings) (int, error) {
	if err := await(conn, "Welcome"); err != nil {
		return 0, err
	}
	data, err := json.Marshal(st)
	if err != nil {
		return 0, err
	}
	_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
		return 0, fmt.Errorf("send Settings: %w", err)
	}
	return st.context(), await(conn, "SettingsApplied")
}

// await reads until a message of type want, failing on Deepgram's Error.
func await(conn *websocket.Conn, want string) error {
	for {
		kind, data, err := conn.ReadMessage()
		if err != nil {
			return fmt.Errorf("waiting for %s: %w", want, withoutCloseText(err))
		}
		if kind != websocket.TextMessage {
			continue
		}
		var m serverMessage
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		switch m.Type {
		case want:
			return nil
		case "Error":
			return fmt.Errorf("waiting for %s: %w", want, m.err())
		}
	}
}

// withoutCloseText is err with the text of a close frame Deepgram sent
// taken out, keeping its code: the text is Deepgram's free text, which may
// quote what the session sent, and the room's words are in that.
func withoutCloseText(err error) error {
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		return &websocket.CloseError{Code: closeErr.Code}
	}
	return err
}
