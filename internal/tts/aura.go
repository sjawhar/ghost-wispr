package tts

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/netdial"
	"github.com/sjawhar/ghost-wispr/internal/providererr"
	"github.com/sjawhar/ghost-wispr/internal/providers"
)

const (
	// auraRate is the rate Aura-2 is asked for, the rate every voice speaks
	// into the Output's mixer.
	auraRate = 24000
	// auraWriteTimeout bounds one write to the socket, and is the socket's
	// TCP_USER_TIMEOUT. A write that takes longer closes the socket.
	auraWriteTimeout = 5 * time.Second
	auraDialTimeout  = 15 * time.Second
	// auraMessages is how many of Deepgram's messages the reader holds for a
	// Stream that is waiting on the Output.
	auraMessages = 32
)

// auraStallTimeout is the longest a Stream waits for Deepgram's next audio
// after a Flush, or after the audio before, before it gives the socket up:
// no other message of Deepgram's (a Warning, Metadata) restarts the wait.
// A var so tests can shorten it.
var auraStallTimeout = 5 * time.Second

// auraSlowRate is the slowest Deepgram is taken to make a text's audio, in
// characters a second: a Speak waits on Deepgram at most the text's length
// at this rate and auraStallTimeout more in all (auraDeadline). A var so
// tests can shorten it.
var auraSlowRate = 10.0

// auraDeadline is how long, in all, a Speak of text may wait on Deepgram's
// messages after its Flush: no message extends it, so a socket that keeps
// sending a Warning, or audio with no Flushed, still ends (Sol's tenth
// review of sjawhar/ghost-wispr #361, finding 8: a Warning every 4 s kept
// a proposal's clip waiting for ever). The time emit takes, the Output's
// pace, is not waiting on Deepgram and does not count.
func auraDeadline(text string) time.Duration {
	return time.Duration(float64(utf8.RuneCountInString(text))/auraSlowRate*float64(time.Second)) + auraStallTimeout
}

var errAuraSocketClosed = errors.New("aura: socket closed")

var (
	auraFlush = []byte(`{"type":"Flush"}`)
	auraClose = []byte(`{"type":"Close"}`)
)

// Aura synthesises speech with Deepgram Aura-2 over its streaming WebSocket,
// /v1/speak, which takes Speak and Flush messages and sends headerless PCM16
// back as binary messages, then Flushed. Every socket asks Deepgram to keep
// the text out of its model training (mip_opt_out=true), and signs in with
// the provider's header at its dial.
type Aura struct {
	p     *providers.Provider
	url   string
	voice string
}

// newAura is Aura-2 on a Deepgram provider, at the WebSocket of the
// provider's url (providers.Provider.SocketURL). Each Aura-2 voice is a
// model: the socket asks for voice, or the model when voice is "".
func newAura(p *providers.Provider, model, voice string) (Voiced, error) {
	u, err := url.Parse(p.SocketURL())
	if err != nil {
		return nil, fmt.Errorf("aura: provider %q: url: %w", p.Name, err)
	}
	if u.Scheme != "ws" && u.Scheme != "wss" {
		return nil, fmt.Errorf("aura: provider %q: url scheme %q is not http, https, ws or wss", p.Name, u.Scheme)
	}
	voice = cmp.Or(voice, model)
	u.Path = strings.TrimRight(u.Path, "/") + "/v1/speak"
	u.RawQuery = url.Values{
		"model":       {voice},
		"encoding":    {"linear16"},
		"sample_rate": {strconv.Itoa(auraRate)},
		"mip_opt_out": {"true"},
	}.Encode()
	return &Aura{p: p, url: u.String(), voice: voice}, nil
}

// Voice is the Aura-2 voice the engine speaks in.
func (a *Aura) Voice() string { return a.voice }

// Model is the model the socket asks for: the voice, since each Aura-2
// voice is a model.
func (a *Aura) Model() string { return a.voice }

// Format is PCM16 mono at 24 kHz, as every socket asks for.
func (*Aura) Format() audio.AudioFormat {
	return audio.AudioFormat{SampleRate: auraRate, Channels: 1, Encoding: audio.EncodingPCM16}
}

// Stream speaks text over a socket of its own, which it closes once the text
// is spoken, emit fails or ctx ends.
func (a *Aura) Stream(ctx context.Context, text string, emit func(pcm []byte) error) error {
	s, err := a.dial(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()
	return s.stream(ctx, text, emit)
}

// AuraConn is one /v1/speak socket kept open for many texts: a caller that
// speaks now and then (the phone's proposals) keeps one warm, so a text's
// first audio comes without a dial (about 130 ms over a warm socket, 300 ms
// over REST, measured with aura-2-thalia-en).
type AuraConn struct {
	s *auraSocket
}

// Open dials one socket, which Speak uses until Close.
func (a *Aura) Open(ctx context.Context) (*AuraConn, error) {
	s, err := a.dial(ctx)
	if err != nil {
		return nil, err
	}
	return &AuraConn{s: s}, nil
}

// Speak sends text and a Flush on the socket, and emits the audio Deepgram
// sends back as it comes, until its Flushed. After an error (ctx ended,
// emit failed, the socket failed or stalled) the socket may still hold the
// rest of the text's audio: the caller closes it, and opens another.
func (c *AuraConn) Speak(ctx context.Context, text string, emit func(pcm []byte) error) error {
	return c.s.stream(ctx, text, emit)
}

// Close tells Deepgram the socket ends, and closes it.
func (c *AuraConn) Close() error { return c.s.Close() }

// auraSocket is one /v1/speak WebSocket. It owns the TCP connection, as
// cmd/ghost-wispr's live-transcription socket does: every write has a
// deadline, the connection has TCP_USER_TIMEOUT so the kernel gives up on
// unacknowledged data in the same time, and a failed write resets and closes
// the connection, which ends the reader. One reader goroutine hands
// Deepgram's messages on in order.
type auraSocket struct {
	conn    *websocket.Conn
	raw     net.Conn
	writeMu sync.Mutex
	closed  atomic.Bool
	stop    chan struct{} // closed by abort: the reader hands nothing more on
	msgs    chan auraMessage
	done    chan struct{} // closed when the reader returns
	err     error         // why the reader returned, when not closed by us; read after done
}

// auraMessage is one of Deepgram's messages: audio, or a text message's type.
type auraMessage struct {
	binary  bool
	audio   []byte
	kind    string // Flushed, Cleared, Metadata or Warning
	warning string
}

type auraSpeak struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func (a *Aura) dial(ctx context.Context) (*auraSocket, error) {
	var raw net.Conn
	tcp := &net.Dialer{Timeout: auraDialTimeout, Control: netdial.TCPUserTimeout(auraWriteTimeout)}
	dialer := websocket.Dialer{
		HandshakeTimeout: auraDialTimeout,
		NetDialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := tcp.DialContext(ctx, network, address)
			raw = conn
			return conn, err
		},
	}
	header, err := a.p.Header(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		return nil, fmt.Errorf("aura: sign in: %w", err)
	}
	conn, response, err := dialer.DialContext(ctx, a.url, header)
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		if response != nil {
			// Deepgram's status text and dg-error header can quote the text
			// asked for: the error keeps the status code, as the provider's
			// answer (providererr), which the speak API's warning names.
			return nil, fmt.Errorf("aura: connect: %w: %w", err, providererr.New(a.p.Name, response.StatusCode, "", ""))
		}
		return nil, fmt.Errorf("aura: connect: %w", providererr.From(a.p.Name, err))
	}
	s := &auraSocket{
		conn: conn,
		raw:  raw,
		stop: make(chan struct{}),
		msgs: make(chan auraMessage, auraMessages),
		done: make(chan struct{}),
	}
	go s.read()
	return s, nil
}

// stream sends text and a Flush, and emits the audio Deepgram sends back
// until its Flushed. When ctx ends or emit fails, it returns at once; the
// caller closes the socket, which drops the rest of the text. It fails,
// and aborts the socket, when no audio came for auraStallTimeout, and when
// it waited on Deepgram for auraDeadline in all.
func (s *auraSocket) stream(ctx context.Context, text string, emit func(pcm []byte) error) error {
	speak, err := json.Marshal(auraSpeak{Type: "Speak", Text: text})
	if err != nil {
		return fmt.Errorf("aura: %w", err)
	}
	if err := s.send(speak); err != nil {
		return err
	}
	if err := s.send(auraFlush); err != nil {
		return err
	}
	stall := time.NewTimer(auraStallTimeout)
	defer stall.Stop()
	most := auraDeadline(text)
	left := most
	limit := time.NewTimer(left)
	defer limit.Stop()
	var warning string
	handle := func(m auraMessage) (flushed bool, err error) {
		switch {
		case m.binary:
			limit.Stop()
			err := emit(m.audio)
			limit.Reset(left)
			if err != nil {
				return false, err
			}
			stall.Reset(auraStallTimeout)
		case m.kind == "Flushed":
			return true, nil
		case m.kind == "Warning":
			warning = m.warning
		}
		return false, nil
	}
	for {
		var m auraMessage
		waited := time.Now()
		select {
		case m = <-s.msgs:
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-s.done:
			// What the reader handed on before it ended comes first.
			select {
			case m = <-s.msgs:
			default:
				return s.endErr()
			}
		case <-stall.C:
			s.abort()
			if warning != "" {
				return fmt.Errorf("aura: no audio for %s after Deepgram warned (%s)", auraStallTimeout, warning)
			}
			return fmt.Errorf("aura: no audio for %s after a Flush", auraStallTimeout)
		case <-limit.C:
			s.abort()
			if warning != "" {
				return fmt.Errorf("aura: the text's audio did not end within %s after Deepgram warned (%s)", most, warning)
			}
			return fmt.Errorf("aura: the text's audio did not end within %s", most)
		}
		left -= time.Since(waited)
		if flushed, err := handle(m); flushed || err != nil {
			return err
		}
	}
}

func (s *auraSocket) send(msg []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.closed.Load() {
		return errAuraSocketClosed
	}
	if err := s.conn.SetWriteDeadline(time.Now().Add(auraWriteTimeout)); err != nil {
		s.abort()
		return fmt.Errorf("aura: write: %w", err)
	}
	if err := s.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
		s.abort()
		return fmt.Errorf("aura: write: %w", err)
	}
	return nil
}

// endErr is why the reader ended. Call it only after done. A close Deepgram
// sent keeps its code alone: its reason can quote the text spoken.
func (s *auraSocket) endErr() error {
	var closed *websocket.CloseError
	switch {
	case errors.As(s.err, &closed):
		return fmt.Errorf("aura: deepgram closed the socket with code %d", closed.Code)
	case s.err != nil:
		return fmt.Errorf("aura: %w", s.err)
	}
	return errAuraSocketClosed
}

// Close tells Deepgram the socket ends, unless a write is in progress, which
// can be one stuck on a stalled peer, and closes the connection.
func (s *auraSocket) Close() error {
	if s.writeMu.TryLock() {
		if !s.closed.Load() {
			_ = s.conn.SetWriteDeadline(time.Now().Add(time.Second))
			_ = s.conn.WriteMessage(websocket.TextMessage, auraClose)
		}
		s.writeMu.Unlock()
	}
	s.abort()
	<-s.done
	return nil
}

// abort closes the connection at once: a reset, so nothing unsent keeps the
// socket alive in the kernel. A write blocked on it returns, and so does the
// reader.
func (s *auraSocket) abort() {
	if !s.closed.CompareAndSwap(false, true) {
		return
	}
	close(s.stop)
	if tcp, ok := s.raw.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	_ = s.conn.Close()
}

// read hands Deepgram's messages on until the connection ends.
func (s *auraSocket) read() {
	defer close(s.done)
	for {
		kind, data, err := s.conn.ReadMessage()
		if err != nil {
			if !s.closed.Load() && !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
				s.err = err
			}
			s.abort()
			return
		}
		m := auraMessage{binary: true, audio: data}
		if kind != websocket.BinaryMessage {
			var head struct {
				Type        string `json:"type"`
				Description string `json:"description"`
				Code        string `json:"code"`
			}
			if json.Unmarshal(data, &head) != nil {
				continue
			}
			m = auraMessage{kind: head.Type}
			if head.Type == "Warning" {
				// Deepgram's description can quote the text spoken; its
				// code, when it is a plain token, cannot.
				m.warning = cmp.Or(providererr.Token(head.Code), "no code")
			}
		}
		select {
		case s.msgs <- m:
		case <-s.stop:
			return
		}
	}
}
