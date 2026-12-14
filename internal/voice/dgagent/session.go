package dgagent

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/dvonthenen/websocket"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// closeWait bounds Close's wait for the session's goroutines: the socket is
// reset at once, and K1 gives Close 500 ms.
const closeWait = 400 * time.Millisecond

// session is one Voice Agent conversation, for one exchange. It implements
// voice.Conversation.
//
// The room's audio goes to Deepgram as it comes while input flows, the
// agent's speech included, so the room can cut in: Deepgram then stops its
// reply (UserStartedSpeaking) and the session drops what of it has not
// played. Deepgram's model words its own answers from the functions it
// calls, and its speech plays as it comes, unless the loop holds the
// session's audio.
type session struct {
	log        *slog.Logger
	conn       *websocket.Conn
	sessionID  string
	audioIn    <-chan audio.Frame
	out        *audio.Output
	functions  map[string]bool
	keepAlive  time.Duration
	textSettle time.Duration

	ctx          context.Context // ends at Close or once the connection is lost
	cancel       context.CancelFunc
	closeOnce    sync.Once
	closed       atomic.Bool // the connection is closed
	writeMu      sync.Mutex
	muted        atomic.Bool
	workers      sync.WaitGroup
	unlink       func() bool // stops Open's context from closing the session
	removeSpeech func()

	mu      sync.Mutex
	ended   bool    // Close ran, or the connection was lost
	ready   bool    // the loop said once whether the audio is held: speech may begin
	hold    bool    // the loop holds the session's audio
	discard bool    // the hold is an act's: the agent's words are dropped too (HoldAudioMode)
	current *speech // the reply that takes the agent's audio and words now
	// last is the reply that ended last. Its words may come after its
	// AgentAudioDone, and the model begins no reply of its own: words before
	// the room's next turn or the next answer to a call are last's.
	last       *speech
	cut        bool         // the room spoke over current: its audio still in flight is dropped
	speeches   []*speech    // every reply of the session, in order
	queue      []speechItem // audio for the player, in order
	queued     int          // bytes in queue
	wake       chan struct{}
	calls      map[string]*call
	saved      []savedTurn // the seed's turns, then the session's (Saved)
	seedTurns  int         // how many of saved are the seed's
	warnedRate bool
	// newWords says the next words of the agent's begin a reply of their
	// own: a call's answer went to Deepgram, or the loop held the audio of
	// the reply under way, whose words from then on the room has not heard.
	// newAudio says the agent's next audio does too: a call's answer, which
	// Deepgram begins once it has the result. Neither applies while the
	// room's cut stands: what comes then is the cut reply's.
	newWords, newAudio bool
	// context is how many characters of prompt and History Deepgram holds:
	// the Settings', and every update's since (Context).
	context int

	eventMu      sync.Mutex
	eventQueue   []voice.TalkEvent
	eventWake    chan struct{}
	eventClosing bool
	events       chan voice.TalkEvent
}

// call is a client-side function call Deepgram waits on, from its
// FunctionCallRequest until its FunctionCallCancelled, or until its answer
// has ended: the AgentAudioDone after its FunctionCallResponse has come,
// and the answer's words, which can come after it, have settled (K1).
type call struct {
	fn        functionCall
	answering bool
	answered  bool      // its FunctionCallResponse was sent
	audioDone bool      // the AgentAudioDone after the response came
	said      bool      // the answer's words came
	settled   time.Time // the answer's words have settled by then
}

func (c *call) pending(now time.Time) bool {
	return !c.answered || !c.audioDone || !c.said || now.Before(c.settled)
}

var (
	_ voice.Conversation  = (*session)(nil)
	_ voice.AudioHoldMode = (*session)(nil)
)

func start(parent context.Context, cfg *Config, conn *websocket.Conn, st *voice.Start, used int) *session {
	ctx, cancel := context.WithCancel(context.Background())
	functions := make(map[string]bool, len(st.Functions))
	for i := range st.Functions {
		functions[st.Functions[i].Name] = true
	}
	s := &session{
		log:        cfg.Logger.With("session_id", st.SessionID),
		conn:       conn,
		sessionID:  st.SessionID,
		audioIn:    st.Audio,
		out:        st.Out,
		functions:  functions,
		keepAlive:  cfg.keepAlive,
		textSettle: cfg.textSettle,
		ctx:        ctx,
		cancel:     cancel,
		wake:       make(chan struct{}, 1),
		calls:      make(map[string]*call),
		saved:      make([]savedTurn, len(st.Seed.Turns)),
		seedTurns:  len(st.Seed.Turns),
		context:    used,
		eventWake:  make(chan struct{}, 1),
		events:     make(chan voice.TalkEvent, 64),
	}
	for i := range st.Seed.Turns {
		s.saved[i].SeedTurn = st.Seed.Turns[i]
	}
	s.removeSpeech = st.Out.OnSpeech(s.onSpeech)
	s.workers.Add(3) // before anything can Close the session and wait for them
	unlink := context.AfterFunc(parent, func() { _ = s.Close() })
	s.mu.Lock()
	s.unlink = unlink
	s.mu.Unlock()
	go s.forwardEvents()
	go s.read()
	go s.pump()
	go s.keepAliveLoop()
	return s
}

// Events reports what the voice does. The channel closes after Closed.
func (s *session) Events() <-chan voice.TalkEvent { return s.events }

// Mute stops, or starts again, the room's audio to Deepgram.
func (s *session) Mute(muted bool) error {
	if s.ctx.Err() != nil {
		return ErrClosed
	}
	s.muted.Store(muted)
	return nil
}

// Context adds text to the session's prompt with UpdatePrompt, which speaks
// nothing. Deepgram adds each update to the prompt and keeps it for the
// session's life, and the prompt and History may hold maxContext characters
// in all. An update that would take them past it is not sent: Context
// returns ErrContextFull, logs it without its words, and keeps its text, a
// note of the saved conversation (Saved), which the loop gives the next
// session's seed and that session puts in its prompt (seeded). The open
// session never holds it: Deepgram has no message that takes words out of
// its context, and this voice's session lasts one exchange (K1), so the next
// exchange's session is where it goes. A held reply also stays held in the
// meeting's record (voice.Seed.Held).
func (s *session) Context(ctx context.Context, text string) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	prompt := "\n\n" + text
	size := utf8.RuneCountInString(prompt)
	s.mu.Lock()
	used := s.context
	fits := used+size <= maxContext
	if fits {
		// Counted before it is sent, so updates sent at once cannot pass
		// the bound together. A failed write ends the session.
		s.context += size
	} else {
		s.noteLocked(strings.TrimSpace(text), time.Now())
	}
	s.mu.Unlock()
	if !fits {
		s.log.Warn(fullMessage, "characters", size, "context", used, "limit", maxContext)
		return fmt.Errorf("dgagent: an update of %d characters with %d of %d held: %w", size, used, maxContext, ErrContextFull)
	}
	return s.writeJSON(updatePrompt{Type: "UpdatePrompt", Prompt: prompt})
}

// fullMessage is the log record of an update Context kept back.
const fullMessage = "an update does not fit the context Deepgram holds; the next session's seed carries it"

// noteLocked keeps text, an update the session could not send, as a note of
// its saved conversation, once: Envoy delivers a reply again until it is
// taken. s.mu is held.
func (s *session) noteLocked(text string, at time.Time) {
	if !slices.ContainsFunc(s.saved[s.seedTurns:], func(t savedTurn) bool { return t.Role == noteRole && t.Text == text }) {
		s.saved = append(s.saved, savedTurn{SeedTurn: voice.SeedTurn{Role: noteRole, Text: text, At: at}})
	}
}

// Answer sends call callID's result in one FunctionCallResponse, with the
// request's thought_signature when it had one.
//
//nolint:gocritic // voice.Conversation fixes Result as a value argument.
func (s *session) Answer(ctx context.Context, callID string, r tools.Result) error {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return ErrClosed
	}
	c := s.calls[callID]
	switch {
	case c == nil:
		s.mu.Unlock()
		return fmt.Errorf("dgagent: answer %s: %w", plainID(callID), ErrUnknownCall)
	case c.answering || c.answered:
		s.mu.Unlock()
		return fmt.Errorf("dgagent: call %s is already answered", plainID(callID))
	}
	c.answering = true
	// The answer is a reply of its own: what Deepgram sends next, words or
	// audio, begins it, and no late word of an earlier reply is due. The
	// reply under way stays current until then, so a cut of the room's
	// still finds it and drops its audio in flight (newWords, newAudio).
	s.newWords, s.newAudio = true, true
	s.last = nil
	s.mu.Unlock()
	err := ctx.Err()
	if err == nil {
		err = s.writeJSON(functionCallResponse{
			Type: "FunctionCallResponse", ID: c.fn.ID, Name: c.fn.Name, Content: r.Output, ThoughtSignature: c.fn.ThoughtSignature,
		})
	}
	s.mu.Lock()
	c.answering, c.answered = false, err == nil
	s.mu.Unlock()
	return err
}

// Pending counts the calls whose answer has not ended.
func (s *session) Pending() int {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.calls {
		if c.pending(now) {
			n++
		}
	}
	return n
}

// Saved is the conversation so far: the seed's turns, then what Deepgram
// heard the room say and what the agent said, a turn of each role at a time,
// and a note (noteRole) of each update the session could not send (Context).
// A reply an act's hold cut is not in it (HoldAudioMode).
func (s *session) Saved() []voice.SeedTurn {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]voice.SeedTurn, 0, len(s.saved))
	for i := range s.saved {
		t := s.saved[i].SeedTurn
		if n := len(out); i > s.seedTurns && t.Role != noteRole && out[n-1].Role == t.Role {
			out[n-1].Text += " " + t.Text
			continue
		}
		out = append(out, t)
	}
	return out
}

// savedTurn is a turn of the saved conversation, and the reply whose words
// it holds: the agent's words are saved a reply at a time, so that an act's
// hold that cuts a reply takes out its words alone (forgetLocked). Saved
// joins the turns of a role that follow each other.
type savedTurn struct {
	voice.SeedTurn
	speech *speech // nil for the room's words and the notes
}

// saveLocked adds text, the room's words or those of reply sp, to the saved
// conversation: to the session's last turn when it is role's and sp's, else
// as a turn of its own. s.mu is held.
func (s *session) saveLocked(role, text string, at time.Time, sp *speech) {
	if n := len(s.saved); n > s.seedTurns && s.saved[n-1].Role == role && s.saved[n-1].speech == sp {
		s.saved[n-1].Text += " " + text
		return
	}
	s.saved = append(s.saved, savedTurn{SeedTurn: voice.SeedTurn{Role: role, Text: text, At: at}, speech: sp})
}

// forgetLocked takes the words of reply sp out of the saved conversation:
// the room may not have heard them. s.mu is held.
func (s *session) forgetLocked(sp *speech) {
	s.saved = slices.DeleteFunc(s.saved, func(t savedTurn) bool { return t.speech == sp })
}

// Close ends the session: the socket closes at once, the agent's speech
// stops, no call is answered after it, and the events end with Closed. It
// returns within 500 ms.
func (s *session) Close() error {
	began := time.Now()
	s.finish(nil)
	done := make(chan struct{})
	go func() {
		s.workers.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(closeWait - time.Since(began)):
	}
	return nil
}

// finish ends the session once, for Close (cause nil) or because the
// connection was lost (cause).
func (s *session) finish(cause error) {
	s.closeOnce.Do(func() {
		s.cancel()
		s.mu.Lock()
		s.ended = true
		stopped := s.dropAllLocked()
		clear(s.calls)
		s.mu.Unlock()
		if cause == nil {
			// WriteControl may run beside a write that waits on the
			// network: it does not wait for it.
			_ = s.conn.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(20*time.Millisecond))
		}
		s.abort()
		s.stopSpeeches(stopped)
		s.removeSpeech()
		s.mu.Lock()
		unlink := s.unlink
		s.mu.Unlock()
		if unlink != nil {
			unlink()
		}
		s.eventMu.Lock()
		if cause != nil {
			s.eventQueue = append(s.eventQueue, voice.TalkEvent{Kind: voice.Err, Err: cause, At: time.Now()})
		}
		s.eventQueue = append(s.eventQueue, voice.TalkEvent{Kind: voice.Closed, Err: cause, At: time.Now()})
		s.eventClosing = true
		signal(s.eventWake)
		s.eventMu.Unlock()
	})
}

// abort closes the connection at once, with a reset so no unsent audio keeps
// it alive in the kernel; a write blocked on it returns. It closes the TCP
// connection under a TLS one itself: closing the TLS first sends close_notify,
// which waits up to 5 s on a network that takes no more data.
func (s *session) abort() {
	if !s.closed.CompareAndSwap(false, true) {
		return
	}
	nc := s.conn.NetConn()
	if tc, ok := nc.(*tls.Conn); ok {
		nc = tc.NetConn()
	}
	if tcp, ok := nc.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	_ = nc.Close()
}

func (s *session) write(kind int, data []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.closed.Load() {
		return ErrClosed
	}
	// The websocket fork only stores the deadline here; WriteMessage
	// applies it, and reports a closed connection.
	_ = s.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	if err := s.conn.WriteMessage(kind, data); err != nil {
		s.abort()
		return fmt.Errorf("dgagent: write: %w", err)
	}
	return nil
}

func (s *session) writeJSON(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.write(websocket.TextMessage, data)
}

// emit queues an event for Events: the reader never waits on the loop.
func (s *session) emit(e *voice.TalkEvent) {
	s.eventMu.Lock()
	defer s.eventMu.Unlock()
	if !s.eventClosing {
		s.eventQueue = append(s.eventQueue, *e)
		signal(s.eventWake)
	}
}

// forwardEvents hands the queued events to Events in order, and closes it
// after Closed.
func (s *session) forwardEvents() {
	defer close(s.events)
	for {
		s.eventMu.Lock()
		if len(s.eventQueue) == 0 {
			closing := s.eventClosing
			s.eventMu.Unlock()
			if closing {
				return
			}
			<-s.eventWake
			continue
		}
		e := s.eventQueue[0]
		s.eventQueue[0] = voice.TalkEvent{}
		s.eventQueue = s.eventQueue[1:]
		s.eventMu.Unlock()
		s.events <- e
	}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// read hands Deepgram's messages to the session until the connection ends.
func (s *session) read() {
	defer s.workers.Done()
	for {
		kind, data, err := s.conn.ReadMessage()
		if err != nil {
			s.lost(err)
			return
		}
		if kind == websocket.BinaryMessage {
			s.agentAudio(data)
			continue
		}
		var m serverMessage
		if json.Unmarshal(data, &m) != nil {
			s.log.Warn("unreadable Voice Agent message")
			continue
		}
		if m.Type == "LatencyReport" && m.STTLatency == nil {
			s.logLatency(data)
		}
		s.handle(&m)
	}
}

func (s *session) handle(m *serverMessage) {
	switch m.Type {
	case "ConversationText":
		switch m.Role {
		case "user":
			s.heard(m.Content)
		case "assistant":
			s.said(m.Content)
		}
	case "FunctionCallRequest":
		for i := range m.Functions {
			if m.Functions[i].ClientSide {
				s.callRequested(&m.Functions[i])
			}
		}
	case "FunctionCallCancelled":
		for i := range m.Functions {
			s.callCancelled(m.Functions[i].ID)
		}
	case "AgentAudioDone":
		s.audioDone()
	case "UserStartedSpeaking":
		s.userSpoke()
	case "Warning":
		s.logProblem(slog.LevelWarn, "Voice Agent warning", m)
	case "Error":
		s.logProblem(slog.LevelError, "Voice Agent error", m)
		s.emit(&voice.TalkEvent{Kind: voice.Err, Err: m.err(), At: time.Now()})
	}
}

// lost ends the session once its connection has ended; Close's own end is
// no loss.
func (s *session) lost(err error) {
	if s.ctx.Err() != nil {
		s.finish(nil)
		return
	}
	err = withoutCloseText(err)
	s.log.Warn("Voice Agent connection ended", "error", err)
	s.finish(fmt.Errorf("%w: %w", ErrDisconnected, err))
}

// heard takes words Deepgram heard the room say: the reply the room spoke
// over has ended, and no late word of an earlier reply is due.
func (s *session) heard(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	now := time.Now()
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	if s.cut {
		s.cut, s.current = false, nil
	}
	s.last = nil
	s.saveLocked("user", text, now, nil)
	s.mu.Unlock()
	s.emit(&voice.TalkEvent{Kind: voice.Heard, Text: text, At: now})
}

// said takes words of the agent's: those of the reply whose audio comes
// now, else the late words of the reply that ended last, else the first of
// a reply whose audio has not come; after a call's answer, or once the loop
// held the reply under way, the first of a reply of their own (newWords),
// which goes on with the held reply, though its AgentAudioDone came since.
// Answered calls note them. While an act's hold lasts they are dropped, and
// change nothing of their reply's: the hold judged, as it began, whether the
// room heard each reply, and a reply begun while it lasts is uncertain
// (HoldAudioMode).
func (s *session) said(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	now := time.Now()
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	// A late sentence can still belong to the interrupted reply. Only its
	// audio-done message or a heard user turn establishes the next boundary.
	sp := s.current
	switch {
	case s.newWords && !s.cut:
		// After a hold with no answer since, the words go on with the held
		// reply, whose audio stays dropped; after an answer, they begin it.
		held := sp
		if held == nil {
			held = s.last
		}
		if s.newAudio || held == nil || !held.dropped {
			held = nil
		}
		sp = s.newReplyLocked(held)
		if held != nil && held.ended {
			// The held reply's audio has all come: the words are the last
			// reply's, and the agent's next audio begins a reply of its own.
			sp.ended = true
			s.current, s.last = nil, sp
		}
	case sp != nil:
	case s.last != nil:
		sp = s.last
	default:
		sp = s.replyLocked()
	}
	for _, c := range s.calls {
		if c.answered && c.pending(now) {
			c.said = true
			c.settled = later(c.settled, now.Add(s.textSettle))
		}
	}
	if s.discard {
		s.mu.Unlock()
		return
	}
	uncertain := sp.uncertain
	if !uncertain {
		// An uncertain reply's words stay out of the next session's seed.
		s.saveLocked("assistant", text, now, sp)
	}
	// Deepgram reports a reply a sentence at a time, with no space between
	// them, and the loop joins a speech's Said events as they come.
	said := text
	if sp.said {
		said = " " + text
	}
	sp.said = true
	s.mu.Unlock()
	s.emit(&voice.TalkEvent{Kind: voice.Said, Text: said, Speech: sp.id, Uncertain: uncertain, At: now})
}

// audioDone takes Deepgram's AgentAudioDone: the reply's audio has all
// come, and the answered calls' answers have no more audio.
func (s *session) audioDone() {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cut = false
	if sp := s.current; sp != nil {
		sp.ended = true
		s.current, s.last = nil, sp
	}
	for _, c := range s.calls {
		if c.answered && !c.audioDone {
			c.audioDone = true
			c.settled = later(c.settled, now.Add(s.textSettle))
		}
	}
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// userSpoke takes Deepgram's UserStartedSpeaking: it stops its reply, and
// the session stops playing the agent's audio and drops what of it waits
// (/docs/voice-agent-user-started-speaking). The stopped reply's audio
// still in flight is dropped as it comes.
func (s *session) userSpoke() {
	s.mu.Lock()
	s.last = nil
	if sp := s.current; sp != nil && !sp.ended {
		s.cut = true
	}
	stopped := s.dropAllLocked()
	s.mu.Unlock()
	s.stopSpeeches(stopped)
}

// callRequested takes one client-side function of a FunctionCallRequest: a
// call the loop runs, with its arguments as Deepgram sent them, or, for a
// function the session was not given, an error answered at once. Arguments
// that are not JSON, or none, go to the loop too, as GPT-Live's do: the
// function set refuses the call, and records a write with them
// (tools.Set.Run). Each call is logged at its arrival with its name, never
// its arguments, as GPT-Live's are. A call whose id repeats one still
// running is a call of its own to the loop, so the function set's guard
// refuses it.
func (s *session) callRequested(f *functionCall) {
	now := time.Now()
	s.log.Info("dgagent function call", "name", plain(f.Name), "at", now)
	if !s.functions[f.Name] {
		s.log.Warn("Deepgram called a function the session does not declare", "call_id", plainID(f.ID), "function", plain(f.Name))
		go s.respondError(*f, "there is no function "+f.Name)
		return
	}
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.calls[f.ID] = &call{fn: *f}
	s.mu.Unlock()
	s.emit(&voice.TalkEvent{
		Kind: voice.Call, CallID: f.ID, At: now,
		Call: tools.Call{ID: f.ID, Name: f.Name, Args: json.RawMessage(f.Arguments), SessionID: s.sessionID, At: now},
	})
}

// respondError answers call f with an error the model reads.
func (s *session) respondError(f functionCall, msg string) {
	content, _ := json.Marshal(map[string]string{"error": msg})
	_ = s.writeJSON(functionCallResponse{
		Type: "FunctionCallResponse", ID: f.ID, Name: f.Name, Content: string(content), ThoughtSignature: f.ThoughtSignature,
	})
}

// callCancelled withdraws a call Deepgram cancelled: nothing answers it.
func (s *session) callCancelled(id string) {
	s.mu.Lock()
	c := s.calls[id]
	delete(s.calls, id)
	s.mu.Unlock()
	if c != nil {
		s.emit(&voice.TalkEvent{Kind: voice.Cancelled, CallID: id, At: time.Now()})
	}
}

// logProblem logs a Deepgram error or warning by its code only, and that
// only when it is a plain token (plain). Its free-text description can quote
// the room's words or the Settings, and no deletion path reaches a log.
func (s *session) logProblem(level slog.Level, msg string, m *serverMessage) {
	s.log.Log(context.Background(), level, msg, "code", plain(m.Code))
}

// latencyFields are the figures of a LatencyReport Deepgram documents
// (/docs/voice-agent-latency-report), in seconds. A report's other fields are
// not logged: a field's name is Deepgram's text too, and a room word can
// stand before "_latency".
var latencyFields = []string{
	"stt_latency", "ttt_token_latency", "ttt_text_latency", "ttt_tool_latency",
	"ttt_thinking_latency", "tts_latency", "total_latency",
}

// logLatency logs the figures of one of Deepgram's latency reports for a
// turn: each documented figure (latencyFields) that is a number, and nothing
// else.
func (s *session) logLatency(data []byte) {
	var report map[string]any
	if json.Unmarshal(data, &report) != nil {
		return
	}
	attrs := make([]any, 0, 2*len(latencyFields))
	for _, name := range latencyFields {
		if f, ok := report[name].(float64); ok {
			attrs = append(attrs, name, f)
		}
	}
	s.log.Debug("Voice Agent latency", attrs...)
}

// keepAliveLoop tells Deepgram the session is still there.
func (s *session) keepAliveLoop() {
	defer s.workers.Done()
	ticker := time.NewTicker(s.keepAlive)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			if err := s.write(websocket.TextMessage, []byte(`{"type":"KeepAlive"}`)); err != nil {
				return
			}
		}
	}
}

// pump sends the room's audio to Deepgram as it comes, the agent's speech
// included, unless the session is muted, when it drops it.
func (s *session) pump() {
	defer s.workers.Done()
	var pcm []byte
	for {
		var f audio.Frame
		var ok bool
		select {
		case <-s.ctx.Done():
			return
		case f, ok = <-s.audioIn:
			if !ok {
				return
			}
		}
		if s.muted.Load() {
			continue
		}
		if f.Rate != InputRate || f.Channels != 1 {
			s.mu.Lock()
			warned := s.warnedRate
			s.warnedRate = true
			s.mu.Unlock()
			if !warned {
				s.log.Error("room audio is not 16 kHz mono; dropping it", "rate", f.Rate, "channels", f.Channels)
			}
			continue
		}
		pcm = encodePCM16(pcm[:0], f.PCM)
		if s.write(websocket.BinaryMessage, pcm) != nil {
			return
		}
	}
}

// encodePCM16 appends samples to b as PCM16 little-endian.
func encodePCM16(b []byte, samples []int16) []byte {
	for _, v := range samples {
		b = append(b, byte(v), byte(v>>8))
	}
	return b
}

// errAudioOutput is the Err event of speech the Output could not play.
var errAudioOutput = errors.New("dgagent: the speaker refused the voice's speech")
