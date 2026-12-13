// Package gptlive connects GPT-Live to the Responses backend delegation.
package gptlive

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

const (
	DefaultURL   = "wss://api.openai.com/v1/live/sessions"
	DefaultModel = "gpt-live-1.1"
	SampleRate   = 24000

	startTimeout     = 10 * time.Second
	handshakeTimeout = 15 * time.Second
	writeTimeout     = 5 * time.Second
	closeWait        = 400 * time.Millisecond
	heldSpeechGap    = 100 * time.Millisecond
)

var (
	ErrUnknownCall  = errors.New("gptlive: no such function call")
	ErrClosed       = errors.New("gptlive: conversation closed")
	ErrDisconnected = errors.New("gptlive: Live connection ended")
)

// Output delivers queued callbacks to the listeners installed at delivery time.
// Owners must remain unique when a conversation is replaced on the same Output.
var speechOwners atomic.Uint64

// Config configures one GPT-Live voice.
type Config struct {
	URL          string
	Model        string
	BackendModel string
	Token        func(context.Context) (string, error)
}

// Voice opens one K1 GPT-Live conversation for a meeting.
type Voice struct {
	cfg    Config
	dialer websocket.Dialer
}

var _ voice.Voice = (*Voice)(nil)

// New makes the K1 GPT-Live voice.
func New(cfg Config) (*Voice, error) {
	if cfg.Token == nil {
		return nil, errors.New("gptlive: no access token source")
	}
	if cfg.URL == "" {
		cfg.URL = DefaultURL
	}
	if cfg.Model == "" {
		cfg.Model = DefaultModel
	}
	if cfg.BackendModel == "" {
		return nil, errors.New("gptlive: no Responses backend model")
	}
	return &Voice{cfg: cfg, dialer: websocket.Dialer{HandshakeTimeout: handshakeTimeout, Proxy: http.ProxyFromEnvironment}}, nil
}

func (*Voice) Engine() string     { return "gptlive" }
func (*Voice) KeepsSession() bool { return true }

// Open starts the Live session and its Responses delegation.
func (v *Voice) Open(ctx context.Context, start *voice.Start) (voice.Conversation, error) {
	if start == nil {
		return nil, errors.New("gptlive: no start")
	}
	if start.Out == nil {
		return nil, errors.New("gptlive: no audio output")
	}
	token, err := v.cfg.Token(ctx)
	if err != nil {
		return nil, fmt.Errorf("gptlive: access token: %w", err)
	}
	conn, response, err := v.dialer.DialContext(ctx, v.cfg.URL, http.Header{"Authorization": {"Bearer " + token}})
	if err != nil {
		if response != nil {
			return nil, fmt.Errorf("gptlive: connect: HTTP %d: %w", response.StatusCode, err)
		}
		return nil, fmt.Errorf("gptlive: connect: %w", err)
	}
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}

	s := newSession(ctx, start, conn)
	go s.read()
	if err := s.send(sessionStart{
		Type: evSessionStart,
		Session: sessionConfig{
			Model:        v.cfg.Model,
			Instructions: liveInstructions,
			Store:        false,
			Delegation: delegation{Type: "responses", Responses: responses{
				Model:             v.cfg.BackendModel,
				Instructions:      backendInstructions(start.Functions),
				Tools:             delegationTools(start.Functions),
				ToolChoice:        "auto",
				ParallelToolCalls: true,
			}},
			Audio: sessionAudio{Format: audioFormat{Type: "audio/pcm", Rate: SampleRate}},
			Input: seedInput(start.Seed),
		},
	}); err != nil {
		s.finish(err)
		return nil, fmt.Errorf("gptlive: start: %w", err)
	}

	timer := time.NewTimer(startTimeout)
	defer timer.Stop()
	select {
	case <-s.started:
		if s.ctx.Err() != nil {
			return nil, ErrClosed
		}
		go s.pumpAudio()
		return s, nil
	case err := <-s.startErr:
		s.finish(err)
		return nil, fmt.Errorf("gptlive: start: %w", err)
	case <-ctx.Done():
		s.finish(ctx.Err())
		return nil, ctx.Err()
	case <-timer.C:
		err := errors.New("gptlive: no session.started")
		s.finish(err)
		return nil, err
	}
}

func delegationTools(functions []tools.Function) []tool {
	out := make([]tool, 0, len(functions)+1)
	out = append(out, tool{Type: "web_search"})
	for i := range functions {
		function := &functions[i]
		out = append(out, tool{Type: "function", Name: function.Name, Description: function.Description, Parameters: function.Parameters})
	}
	return out
}

type session struct {
	start  voice.Start
	conn   *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc

	writer    chan struct{}
	closeOnce sync.Once
	started   chan struct{}
	startErr  chan error
	startOnce sync.Once
	closedAck chan struct{}

	mu               sync.Mutex
	closed           bool
	holdAudio        bool
	discardHeld      bool
	uncertain        bool // act-suppressed output may arrive until the next wake
	discarded        bool // an act hold discarded model text or audio
	playbackReady    bool // first HoldAudio installs the loop's playback state
	resampler        resampler
	current          *speech
	lastSpeech       *speech
	heldSpeech       uint64
	heldAudioAt      time.Time
	heldTailSpeech   uint64 // prior owner of contiguous audio after a bounded hold
	heldTailAt       time.Time
	endingSpeeches   map[uint64]bool
	pendingUncertain bool
	pendingSaid      []string
	pendingAt        time.Time
	heardText        strings.Builder
	heardAt          time.Time
	heldText         strings.Builder
	heldAt           time.Time
	saved            []voice.SeedTurn
	functions        map[string]bool
	delegations      map[string]*delegationState
	responses        map[string]*responseState
	calls            map[string]*callState
	removeSpeech     func()

	eventMu      sync.Mutex
	eventQueue   []voice.TalkEvent
	eventWake    chan struct{}
	eventClosing bool
	events       chan voice.TalkEvent
}

type speech struct {
	id                uint64
	playback          *audio.Playback
	transcriptBounded bool   // guarded by session.mu
	uncertain         bool   // guarded by session.mu
	failed            bool   // guarded by session.mu; WriteAll and Drain share the fault
	outputEnded       uint64 // latest consumed Output end; guarded by session.mu

	mu          sync.Mutex
	frames      [][]byte
	queuedBytes int
	samples     int64  // total accepted PCM samples, including frames handed to play
	writes      uint64 // completed WriteAll calls; Drain rechecks under mu before retiring its watcher
	watching    bool
	texts       []string
	savedText   strings.Builder
	savedAt     time.Time
	started     bool
	savedIndex  int
	stopped     bool
	wake        chan struct{}
	done        chan struct{}
	once        sync.Once
}

type delegationState struct {
	handedAt   time.Time
	responseID string
	waiting    bool
}

type responseState struct {
	delegationID string
	terminal     bool
	failed       bool
	continued    bool
	calls        map[string]bool
	speechID     uint64
	carrierID    uint64 // audio observed while streaming; reconciled on completion
	speechDone   bool
}

type callState struct {
	responseID string
	answering  bool
	answered   bool
}

var _ voice.Conversation = (*session)(nil)

func newSession(parent context.Context, start *voice.Start, conn *websocket.Conn) *session {
	ctx, cancel := context.WithCancel(parent)
	functions := make(map[string]bool, len(start.Functions))
	for i := range start.Functions {
		functions[start.Functions[i].Name] = true
	}
	saved := append([]voice.SeedTurn(nil), start.Seed.Turns...)
	s := &session{
		start:       *start,
		conn:        conn,
		ctx:         ctx,
		cancel:      cancel,
		writer:      make(chan struct{}, 1),
		started:     make(chan struct{}),
		startErr:    make(chan error, 1),
		closedAck:   make(chan struct{}),
		saved:       saved,
		resampler:   resampler{to: SampleRate},
		functions:   functions,
		delegations: make(map[string]*delegationState),
		responses:   make(map[string]*responseState),
		calls:       make(map[string]*callState),
		eventWake:   make(chan struct{}, 1),
		events:      make(chan voice.TalkEvent, 64),
	}
	s.removeSpeech = start.Out.OnSpeech(s.onSpeech)
	go s.forwardEvents()
	context.AfterFunc(parent, func() { _ = s.Close() })
	return s
}

func (s *session) read() {
	for {
		_, raw, err := s.conn.ReadMessage()
		if err != nil {
			if s.ctx.Err() == nil {
				s.finish(ErrDisconnected)
			}
			return
		}
		var event serverEvent
		if err := json.Unmarshal(raw, &event); err != nil {
			s.backendError("invalid_event")
			continue
		}
		s.handle(&event)
	}
}

func (s *session) handle(event *serverEvent) {
	if s.ctx.Err() != nil && event.Type != evSessionClosed {
		return
	}
	switch event.Type {
	case evSessionStarted:
		s.startOnce.Do(func() { close(s.started) })
	case evSessionClosed:
		select {
		case <-s.closedAck:
		default:
			close(s.closedAck)
		}
		if s.ctx.Err() == nil {
			s.finish(nil)
		}
	case evDelegationCreated:
		s.delegationCreated(event)
	case evResponseEvent:
		s.responseEvent(event)
	case evInputTranscriptDelta:
		s.heard(event.Delta)
	case evOutputTranscriptDelta:
		s.said(event.Delta)
	case evOutputAudioDelta:
		s.outputAudio(event.Delta)
	case evError:
		code := event.Error.Code
		if code == "" {
			code = "backend_error"
		}
		select {
		case <-s.started:
			s.backendError(code)
		default:
			s.finish(fmt.Errorf("gptlive: backend %s", code))
		}
	}
}

func (s *session) delegationCreated(event *serverEvent) {
	if event.Delegation.Target != "responses" || event.Delegation.ID == "" {
		return
	}
	s.mu.Lock()
	if s.closed || s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	if _, found := s.delegations[event.Delegation.ID]; !found {
		s.delegations[event.Delegation.ID] = &delegationState{handedAt: time.Now()}
	}
	if event.Delegation.ResponseID != "" {
		delegation := s.delegations[event.Delegation.ID]
		delegation.responseID = event.Delegation.ResponseID
		s.responseLocked(event.Delegation.ResponseID, event.Delegation.ID)
	}
	s.mu.Unlock()
}

func (s *session) responseEvent(envelope *serverEvent) {
	var event responseEvent
	if err := json.Unmarshal(envelope.Event, &event); err != nil {
		s.backendError("invalid_response_event")
		return
	}
	switch event.Type {
	case evResponseCreated:
		s.responseCreated(envelope.DelegationID, event.Response.ID)
	case evResponseOutputItem:
		if event.Item.Type == "function_call" {
			s.functionCall(envelope.DelegationID, &event.Item)
		}
	case evResponseCompleted:
		s.responseTerminal(envelope.DelegationID, false, "")
	case evResponseFailed:
		code := event.Response.Error.Code
		if code == "" {
			code = event.Error.Code
		}
		s.responseTerminal(envelope.DelegationID, true, code)
	case evResponseIncomplete:
		reason := event.Response.IncompleteDetails.Reason
		if reason == "" {
			reason = event.Error.Code
		}
		s.responseTerminal(envelope.DelegationID, true, reason)
	}
}

func (s *session) responseCreated(delegationID, responseID string) {
	if delegationID == "" || responseID == "" {
		s.backendError("missing_response_id")
		return
	}
	s.mu.Lock()
	if s.closed || s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	delegation := s.delegations[delegationID]
	if delegation == nil {
		s.mu.Unlock()
		s.backendError("unknown_delegation")
		return
	}
	delegation.responseID = responseID
	delegation.waiting = false
	s.responseLocked(responseID, delegationID)
	s.mu.Unlock()
}

func (s *session) responseLocked(responseID, delegationID string) *responseState {
	response := s.responses[responseID]
	if response == nil {
		response = &responseState{delegationID: delegationID, calls: make(map[string]bool)}
		s.responses[responseID] = response
	}
	if response.delegationID == "" {
		response.delegationID = delegationID
	}
	return response
}

func (s *session) functionCall(delegationID string, item *responseItem) {
	s.mu.Lock()
	if s.closed || s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	delegation := s.delegations[delegationID]
	if delegation == nil || delegation.responseID == "" {
		s.mu.Unlock()
		s.backendError("unknown_response")
		return
	}
	response := s.responses[delegation.responseID]
	if response == nil {
		s.mu.Unlock()
		s.backendError("unknown_response")
		return
	}
	if !s.functions[item.Name] {
		s.mu.Unlock()
		s.backendError("undeclared_function")
		return
	}
	response.calls[item.CallID] = false
	s.calls[item.CallID] = &callState{responseID: delegation.responseID}
	handedAt := delegation.handedAt
	s.mu.Unlock()

	now := time.Now()
	s.emit(&voice.TalkEvent{Kind: voice.Call, Call: tools.Call{ID: item.CallID, Name: item.Name, Args: decodedArguments(item.Arguments), SessionID: s.start.SessionID, At: now}, HandedAt: handedAt, CallID: item.CallID, At: now})
}

func decodedArguments(raw json.RawMessage) json.RawMessage {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return json.RawMessage(text)
	}
	return append(json.RawMessage(nil), raw...)
}

func (s *session) responseTerminal(delegationID string, failed bool, code string) {
	s.mu.Lock()
	if s.closed || s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	delegation := s.delegations[delegationID]
	if delegation == nil || delegation.responseID == "" {
		s.mu.Unlock()
		s.backendError("unknown_response")
		return
	}
	response := s.responses[delegation.responseID]
	if response == nil {
		s.mu.Unlock()
		s.backendError("unknown_response")
		return
	}
	s.lastSpeech = nil
	if s.current != nil {
		s.current.transcriptBounded = true
	}
	response.terminal = true
	response.failed = failed
	if failed {
		for callID := range response.calls {
			response.calls[callID] = true
			if call := s.calls[callID]; call != nil {
				call.answering, call.answered = false, true
			}
		}
	}
	if !failed && len(response.calls) == 0 && response.speechID == 0 && s.current != nil {
		if owner := s.speechOwnerLocked(s.current.id); owner == nil || owner == response || owner.delegationID == delegationID || response.carrierID == s.current.id {
			response.speechID = s.current.id
		}
	}
	continueResponse := !failed && s.continueLocked(response)
	s.releaseDelegationLocked(delegationID)
	s.mu.Unlock()

	if failed {
		s.backendError(code)
		return
	}
	if continueResponse {
		if err := s.send(responseCreate{Type: evResponseCreate}); err != nil && s.ctx.Err() == nil {
			s.finish(err)
		}
	}
}

func (s *session) continueLocked(response *responseState) bool {
	if response.continued || len(response.calls) == 0 {
		return false
	}
	for _, answered := range response.calls {
		if !answered {
			return false
		}
	}
	response.continued = true
	s.delegations[response.delegationID].waiting = true
	return true
}

func (s *session) releaseDelegationLocked(id string) {
	delegation := s.delegations[id]
	if delegation == nil || delegation.waiting {
		return
	}
	latest := s.responses[delegation.responseID]
	if latest == nil || (!latest.failed && (len(latest.calls) != 0 || !latest.speechDone)) {
		return
	}
	for _, response := range s.responses {
		if response.delegationID != id {
			continue
		}
		if !response.terminal {
			return
		}
		for _, answered := range response.calls {
			if !answered {
				return
			}
		}
	}
	delete(s.delegations, id)
}

// Audio has no delegation identifier. Associate each response with the speech
// received during its no-call answer phase, never an intermediate tool phase.
func (s *session) observeSpeechLocked(id uint64, dropped bool) {
	onlyDelegation := len(s.delegations) == 1
	var owner *responseState
	if dropped {
		owner = s.speechOwnerLocked(id)
	}
	for delegationID, delegation := range s.delegations {
		response := s.responses[delegation.responseID]
		if owner != nil && owner != response {
			continue
		}
		if delegation.waiting || response == nil || len(response.calls) != 0 || response.speechID != 0 && response.speechID != id {
			continue
		}
		response.carrierID = id
		if !response.terminal && !onlyDelegation {
			continue
		}
		response.speechID = id
		response.speechDone = response.speechDone || dropped
		s.releaseDelegationLocked(delegationID)
	}
}

func (s *session) speechOwnerLocked(id uint64) *responseState {
	// Response history outlives Pending. Tail frames keep their original
	// response owner even after its delegation or response phase ends.
	for _, response := range s.responses {
		if response.speechID == id {
			return response
		}
	}
	return nil
}

func (s *session) endSpeechLocked(id uint64, dropped bool) {
	for delegationID, delegation := range s.delegations {
		if response := s.responses[delegation.responseID]; response != nil && response.carrierID == id {
			response.carrierID = 0
		}
		if response := s.responses[delegation.responseID]; response != nil && response.speechID == id {
			if !response.terminal && !dropped {
				// Acknowledgement speech is not the answer to work that
				// has not completed. Its later answer needs a new owner.
				response.speechID = 0
				response.speechDone = false
				continue
			}
			response.speechDone = true
			s.releaseDelegationLocked(delegationID)
		}
	}
}

func appendFragment(text *strings.Builder, at *time.Time, fragment string, now time.Time) {
	if text.Len() == 0 {
		*at = now
	}
	text.WriteString(fragment)
}

func (s *session) flushHeardLocked() {
	if s.heardText.Len() == 0 {
		return
	}
	s.saved = append(s.saved, voice.SeedTurn{Role: "user", Text: s.heardText.String(), At: s.heardAt})
	s.heardText.Reset()
	s.heardAt = time.Time{}
}

func (s *session) appendHeldLocked(text string, at time.Time) {
	appendFragment(&s.heldText, &s.heldAt, text, at)
}

func (s *session) flushHeldLocked() {
	if s.heldText.Len() == 0 {
		return
	}
	s.saved = append(s.saved, voice.SeedTurn{Role: "assistant", Text: s.heldText.String(), At: s.heldAt})
	s.heldText.Reset()
	s.heldAt = time.Time{}
}

func (s *session) flushPendingLocked() {
	if len(s.pendingSaid) == 0 {
		return
	}
	id := speechOwners.Add(1)
	if !s.pendingUncertain {
		s.saved = append(s.saved, voice.SeedTurn{Role: "assistant", Text: strings.Join(s.pendingSaid, ""), At: s.pendingAt})
	}
	for _, text := range s.pendingSaid {
		s.emit(&voice.TalkEvent{Kind: voice.Said, Text: text, Speech: id, Uncertain: s.pendingUncertain, At: s.pendingAt})
	}
	s.pendingSaid = nil
	s.pendingAt = time.Time{}
	s.pendingUncertain = false
}

func (s *session) saveSpeechLocked(active *speech) {
	active.mu.Lock()
	defer active.mu.Unlock()
	if active.uncertain {
		active.savedText.Reset()
		active.savedAt = time.Time{}
		return
	}
	if active.savedText.Len() == 0 {
		return
	}
	if active.savedIndex < 0 {
		active.savedIndex = len(s.saved)
		s.saved = append(s.saved, voice.SeedTurn{Role: "assistant", Text: active.savedText.String(), At: active.savedAt})
	} else {
		s.saved[active.savedIndex].Text += active.savedText.String()
	}
	active.savedText.Reset()
	if len(active.texts) == 0 {
		active.savedAt = time.Time{}
	}
}

func (s *session) heard(text string) {
	if text == "" {
		return
	}
	now := time.Now()
	s.mu.Lock()
	if s.closed || s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.lastSpeech = nil
	appendFragment(&s.heardText, &s.heardAt, text, now)
	s.mu.Unlock()
	s.emit(&voice.TalkEvent{Kind: voice.Heard, Text: text, At: now})
}

func (s *session) said(text string) {
	if text == "" {
		return
	}
	now := time.Now()
	s.mu.Lock()
	if s.closed || s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	if s.discardHeld {
		s.discarded = true
		s.mu.Unlock()
		return
	}
	active := s.current
	if active == nil {
		if last := s.lastSpeech; last != nil {
			last.mu.Lock()
			if !last.uncertain {
				appendFragment(&last.savedText, &last.savedAt, text, now)
			}
			last.mu.Unlock()
			s.saveSpeechLocked(last)
			uncertain := last.uncertain
			s.mu.Unlock()
			s.emit(&voice.TalkEvent{Kind: voice.Said, Text: text, Speech: last.id, Uncertain: uncertain, At: now})
			return
		}
		if s.holdAudio || s.heldSpeech != 0 {
			id := s.heldSpeechLocked(now)
			if !s.uncertain {
				s.appendHeldLocked(text, now)
			}
			uncertain := s.uncertain
			s.mu.Unlock()
			s.emit(&voice.TalkEvent{Kind: voice.Said, Text: text, Speech: id, Uncertain: uncertain, At: now})
			return
		}
	}
	if active == nil || active.transcriptBounded {
		if len(s.pendingSaid) == 0 {
			if active != nil {
				s.saveSpeechLocked(active)
			}
			s.flushHeardLocked()
			s.pendingAt = now
			s.pendingUncertain = s.uncertain
		}
		s.pendingSaid = append(s.pendingSaid, text)
		s.mu.Unlock()
		return
	}
	active.mu.Lock()
	if !active.uncertain {
		appendFragment(&active.savedText, &active.savedAt, text, now)
	}
	if !active.started {
		active.texts = append(active.texts, text)
		active.mu.Unlock()
		s.mu.Unlock()
		return
	}
	id, uncertain := active.id, active.uncertain
	active.mu.Unlock()
	s.mu.Unlock()
	s.emit(&voice.TalkEvent{Kind: voice.Said, Text: text, Speech: id, Uncertain: uncertain, At: now})
}

// A held input has no Output callback. Use the same 100ms audio gap to
// separate its speeches, without treating backend completion as a boundary.
func (s *session) heldSpeechLocked(now time.Time) uint64 {
	if s.heldSpeech != 0 && (s.heldAudioAt.IsZero() || now.Sub(s.heldAudioAt) < heldSpeechGap) {
		return s.heldSpeech
	}
	s.flushHeldLocked()
	if len(s.pendingSaid) == 0 {
		s.flushHeardLocked()
	}
	s.heldSpeech = speechOwners.Add(1)
	s.heldAudioAt = time.Time{}
	return s.heldSpeech
}

// An interrupted carrier's tail does not start a fresh answer's audio clock.
func (s *session) heldAudioOwnerLocked(now time.Time) uint64 {
	if s.heldTailSpeech != 0 && now.Sub(s.heldTailAt) < heldSpeechGap {
		s.heldTailAt = now
		return s.heldTailSpeech
	}
	s.heldTailSpeech = 0
	s.heldTailAt = time.Time{}
	id := s.heldSpeechLocked(now)
	s.heldAudioAt = now
	return id
}

func (s *session) outputAudio(delta string) {
	pcm, err := base64.StdEncoding.DecodeString(delta)
	if err != nil || len(pcm) == 0 || len(pcm)%2 != 0 {
		return
	}
	s.mu.Lock()
	if s.closed || s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	if s.holdAudio {
		if s.discardHeld {
			s.discarded = true
		}
		id := s.heldAudioOwnerLocked(time.Now())
		s.observeSpeechLocked(id, true)
		s.mu.Unlock()
		return
	}
	active := s.current
	if active == nil {
		if len(s.pendingSaid) == 0 {
			s.flushHeardLocked()
		}
		s.flushHeldLocked()
		id := speechOwners.Add(1)
		active = &speech{id: id, savedIndex: -1, uncertain: s.uncertain, playback: s.start.Out.Begin(audio.InputVoice, id), wake: make(chan struct{}, 1), done: make(chan struct{})}
		s.heldSpeech = 0
		s.heldAudioAt = time.Time{}
		s.heldTailSpeech = 0
		s.heldTailAt = time.Time{}
		s.current = active
		s.lastSpeech = nil
		if s.playbackReady {
			go s.play(active)
		}
	}
	if active.transcriptBounded || len(s.pendingSaid) != 0 {
		bounded := active.transcriptBounded
		if bounded {
			s.saveSpeechLocked(active)
			if len(s.pendingSaid) == 0 {
				s.flushHeardLocked()
			}
		}
		active.mu.Lock()
		if bounded {
			active.savedIndex = -1
			active.transcriptBounded = false
		}
		texts, at, uncertain := s.pendingSaid, s.pendingAt, s.pendingUncertain
		if !uncertain {
			for _, text := range texts {
				appendFragment(&active.savedText, &active.savedAt, text, at)
			}
		}
		if !active.started && len(texts) != 0 {
			if len(active.texts) == 0 {
				active.texts = texts
			} else {
				active.texts = append(active.texts, texts...)
			}
			texts = nil
		}
		s.pendingSaid = nil
		s.pendingAt = time.Time{}
		s.pendingUncertain = false
		active.mu.Unlock()
		for _, text := range texts {
			s.emit(&voice.TalkEvent{Kind: voice.Said, Text: text, Speech: active.id, Uncertain: uncertain, At: at})
		}
	}
	s.observeSpeechLocked(active.id, false)
	if !active.enqueue(pcm) {
		// Drop subsequent deltas immediately while teardown cancels Output.
		// The socket reader must never wait on a blocked speaker.
		s.holdAudio = true
		active.stop()
		s.mu.Unlock()
		go s.finish(errors.New("gptlive: model audio backlog exceeded 120 seconds"))
		return
	}
	s.mu.Unlock()
}

func (s *session) play(active *speech) {
	for {
		frame, ok := active.next(s.ctx)
		if !ok {
			return
		}
		if err := active.playback.WriteAll(s.ctx, frame, audio.AudioFormat{SampleRate: SampleRate, Channels: 1, Encoding: audio.EncodingPCM16}); err != nil {
			s.playbackFailed(active, err)
			return
		}
		active.mu.Lock()
		active.writes++
		watching := active.watching
		active.watching = true
		active.mu.Unlock()
		if !watching {
			go s.watchPlayback(active)
		}
	}
}

func (s *session) watchPlayback(active *speech) {
	for {
		active.mu.Lock()
		writes := active.writes
		active.mu.Unlock()
		// A short write may finish queuing before the device fails to open.
		// Renewed audio needs the same watch after a previous Drain succeeded.
		if err := active.playback.Drain(s.ctx); err != nil {
			s.playbackFailed(active, err)
			return
		}
		active.mu.Lock()
		if active.writes == writes {
			// A concurrent WriteAll either advanced writes, so we Drain again,
			// or sees watching=false after it queues and starts a new watcher.
			active.watching = false
			active.mu.Unlock()
			return
		}
		active.mu.Unlock()
	}
}

func (s *session) playbackFailed(active *speech, err error) {
	if s.ctx.Err() != nil {
		return
	}
	cancelled := errors.Is(err, audio.ErrCancelled)
	var texts []string
	var at time.Time
	var uncertain bool
	s.mu.Lock()
	if active.failed || cancelled && s.current != active {
		s.mu.Unlock()
		return
	}
	if !cancelled {
		active.failed = true
	}
	if s.current == active {
		s.saveSpeechLocked(active)
		active.stop()
		s.current = nil
		s.lastSpeech = nil
		s.endSpeechLocked(active.id, true)
		active.mu.Lock()
		if active.started {
			if s.endingSpeeches == nil {
				s.endingSpeeches = make(map[uint64]bool)
			}
			s.endingSpeeches[active.id] = true
		}
		texts, at, uncertain = active.texts, active.savedAt, active.uncertain
		active.texts = nil
		active.mu.Unlock()
	}
	s.mu.Unlock()
	for _, text := range texts {
		s.emit(&voice.TalkEvent{Kind: voice.Said, Text: text, Speech: active.id, Uncertain: uncertain, At: at})
	}
	if !cancelled {
		s.backendError("audio_output_failed")
	}
}

const maxAudioBacklog = 120 * SampleRate * 2

func (speech *speech) enqueue(frame []byte) bool {
	speech.mu.Lock()
	defer speech.mu.Unlock()
	if speech.stopped || len(frame) > maxAudioBacklog-speech.queuedBytes {
		return false
	}
	speech.frames = append(speech.frames, frame)
	speech.queuedBytes += len(frame)
	speech.samples += int64(len(frame) / 2)
	signal(speech.wake)
	return true
}

func (speech *speech) next(ctx context.Context) ([]byte, bool) {
	for {
		speech.mu.Lock()
		if len(speech.frames) != 0 {
			frame := speech.frames[0]
			speech.frames = speech.frames[1:]
			speech.queuedBytes -= len(frame)
			speech.mu.Unlock()
			return frame, true
		}
		stopped := speech.stopped
		speech.mu.Unlock()
		if stopped {
			return nil, false
		}
		select {
		case <-speech.wake:
		case <-speech.done:
			return nil, false
		case <-ctx.Done():
			return nil, false
		}
	}
}

func (speech *speech) stop() {
	speech.once.Do(func() {
		speech.mu.Lock()
		speech.stopped = true
		speech.frames = nil
		speech.queuedBytes = 0
		speech.mu.Unlock()
		close(speech.done)
	})
}

//nolint:gocritic // audio.Output's callback contract passes SpeechEvent by value.
func (s *session) onSpeech(event audio.SpeechEvent) {
	id, ok := event.Owner.(uint64)
	if !ok {
		return
	}
	if event.Started {
		s.mu.Lock()
		active := s.current
		if active == nil || active.id != id {
			s.mu.Unlock()
			return
		}
		active.mu.Lock()
		active.started = true
		texts := append([]string(nil), active.texts...)
		active.texts = nil
		active.mu.Unlock()
		uncertain := active.uncertain
		s.mu.Unlock()
		s.emit(&voice.TalkEvent{Kind: voice.SpeechStarted, Speech: id, At: event.At})
		for _, text := range texts {
			s.emit(&voice.TalkEvent{Kind: voice.Said, Text: text, Speech: id, Uncertain: uncertain, At: event.At})
		}
		return
	}

	s.mu.Lock()
	if (s.current == nil || s.current.id != id) && s.heldSpeech != id {
		if !s.endingSpeeches[id] {
			s.mu.Unlock()
			return
		}
	}
	delete(s.endingSpeeches, id)
	if s.current != nil && s.current.id == id {
		active := s.current
		if event.Speech != 0 && event.Speech <= active.outputEnded {
			s.mu.Unlock()
			return
		}
		active.outputEnded = event.Speech
		generation, played, ended := active.playback.SpeechProgress()
		active.mu.Lock()
		renewed := !event.Cancelled && !ended && (generation > event.Speech || time.Duration(active.samples)*time.Second/SampleRate > played)
		active.mu.Unlock()
		// Natural completion does not invalidate Playback. More audio can
		// reuse it before this callback arrives, even before the mixer has
		// taken that audio. Retain only a still-valid playback: a Cancel or
		// failure before its next frame has no later end to retire it.
		if !renewed {
			s.saveSpeechLocked(active)
			active.stop()
			s.current = nil
			if !active.transcriptBounded {
				s.lastSpeech = active
			}
			s.endSpeechLocked(id, event.Cancelled)
		}
	}
	s.mu.Unlock()
	s.emit(&voice.TalkEvent{Kind: voice.SpeechEnded, Speech: id, At: event.At})
}

func (s *session) backendError(code string) {
	s.mu.Lock()
	closed := s.closed || s.ctx.Err() != nil
	s.mu.Unlock()
	if closed {
		return
	}
	if code == "" {
		code = "backend_error"
	}
	now := time.Now()
	s.emit(&voice.TalkEvent{Kind: voice.Err, Err: fmt.Errorf("gptlive: backend %s", code), At: now})
}

func (s *session) Mute(muted bool) error {
	if muted {
		return s.send(simpleEvent{Type: evInputAudioMute})
	}
	return s.send(simpleEvent{Type: evInputAudioUnmute})
}

func (s *session) Context(ctx context.Context, text string) error {
	for _, chunk := range conservativeChunks(text, 500) {
		if err := s.sendContext(ctx, thinkingAppend{Type: evThinkingAppend, Content: chunk}); err != nil {
			return err
		}
	}
	return nil
}

func conservativeChunks(text string, limit int) []string {
	if text == "" {
		return nil
	}
	chunks := make([]string, 0, len(text)/limit+1)
	for len(text) > limit {
		end := limit
		for !utf8.RuneStart(text[end]) {
			end--
		}
		chunks = append(chunks, text[:end])
		text = text[end:]
	}
	if text != "" {
		chunks = append(chunks, text)
	}
	return chunks
}

func (s *session) sendContext(parent context.Context, event any) error {
	if s.ctx.Err() != nil {
		return ErrClosed
	}
	ctx, cancel := context.WithTimeout(parent, writeTimeout)
	defer cancel()
	select {
	case s.writer <- struct{}{}:
	case <-ctx.Done():
		if s.ctx.Err() != nil {
			return ErrClosed
		}
		return ctx.Err()
	case <-s.ctx.Done():
		return ErrClosed
	}
	s.mu.Lock()
	closed := s.closed || s.ctx.Err() != nil
	s.mu.Unlock()
	if closed {
		<-s.writer
		return ErrClosed
	}
	if err := ctx.Err(); err != nil {
		<-s.writer
		return err
	}
	deadline, _ := ctx.Deadline()
	_ = s.conn.SetWriteDeadline(deadline)
	// Once writing begins, cancellation interrupts the transport. Gorilla
	// cannot reuse a connection after an interrupted or failed write.
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = s.conn.Close()
		close(interrupted)
	})
	err := s.conn.WriteJSON(event)
	if !stop() {
		<-interrupted
	}
	<-s.writer
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		if s.ctx.Err() == nil {
			s.finish(err)
		}
		if ctx.Err() != nil {
			return errors.Join(ctx.Err(), err)
		}
	}
	return err
}

//nolint:gocritic // voice.Conversation fixes Result as a value argument.
func (s *session) Answer(ctx context.Context, callID string, result tools.Result) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrClosed
	}
	call := s.calls[callID]
	if call == nil {
		s.mu.Unlock()
		return ErrUnknownCall
	}
	if call.answered || call.answering {
		s.mu.Unlock()
		return errors.New("gptlive: function call already answered")
	}
	call.answering = true
	s.mu.Unlock()

	if err := s.sendContext(ctx, responseItemCreate{Type: evResponseItemCreate, Item: responseItem{Type: "function_call_output", CallID: callID, Output: result.Output}}); err != nil {
		s.mu.Lock()
		call.answering = false
		s.mu.Unlock()
		return err
	}

	s.mu.Lock()
	response := s.responses[call.responseID]
	if response == nil || response.failed {
		call.answering = false
		s.mu.Unlock()
		return nil
	}
	call.answering, call.answered = false, true
	response.calls[callID] = true
	continueResponse := response.terminal && s.continueLocked(response)
	s.mu.Unlock()
	if continueResponse {
		if err := s.sendContext(ctx, responseCreate{Type: evResponseCreate}); err != nil {
			s.finish(err)
			return err
		}
	}
	return nil
}

func (s *session) HoldAudio(hold bool) {
	s.HoldAudioMode(hold, false)
}

func (s *session) HoldAudioMode(hold, discard bool) {
	var id, oldID, cutID uint64
	var texts, oldTexts []string
	var oldAt time.Time
	var textsUncertain, oldUncertain, tell bool
	s.mu.Lock()
	wasReady, wasHeld, wasDiscard := s.playbackReady, s.holdAudio, s.discardHeld
	if hold && discard && !wasDiscard {
		s.uncertain = true
		s.heldSpeech = 0
		s.heldAudioAt = time.Time{}
		s.heldTailSpeech = 0
		s.heldTailAt = time.Time{}
	}
	if wasDiscard && (!hold || !discard) {
		tell, s.discarded = s.discarded, false
	}
	if wasReady && wasHeld && !wasDiscard && !hold && s.uncertain {
		s.flushPendingLocked()
		s.uncertain = false
	}
	s.discardHeld = hold && discard
	if wasReady && wasHeld == hold {
		s.mu.Unlock()
		if tell {
			go s.tellDiscarded()
		}
		return
	}
	s.playbackReady = true
	s.holdAudio = hold
	active := s.current
	if hold {
		s.lastSpeech = nil
		if active != nil {
			bounded := active.transcriptBounded
			active.transcriptBounded = true
			active.mu.Lock()
			if active.started {
				if s.endingSpeeches == nil {
					s.endingSpeeches = make(map[uint64]bool)
				}
				s.endingSpeeches[active.id] = true
			}
			switch {
			case discard:
				if active.started {
					cutID = active.id
				}
				if active.savedIndex >= 0 && active.savedIndex < len(s.saved) {
					s.saved[active.savedIndex].Text = ""
				}
				active.uncertain = true
				active.savedText.Reset()
				active.savedAt = time.Time{}
				s.discarded = true
			case bounded:
				oldID, oldTexts, oldAt, oldUncertain = active.id, active.texts, active.savedAt, active.uncertain
			default:
				id = active.id
				s.heldSpeech = id
				s.heldAudioAt = time.Now()
				s.heldTailSpeech = 0
				s.heldTailAt = time.Time{}
				texts, textsUncertain = active.texts, active.uncertain
				if active.savedText.Len() != 0 && !active.uncertain {
					s.appendHeldLocked(active.savedText.String(), active.savedAt)
					active.savedText.Reset()
					active.savedAt = time.Time{}
				}
			}
			active.texts = nil
			active.mu.Unlock()
			if bounded {
				s.saveSpeechLocked(active)
				s.heldSpeech = 0
				s.heldTailSpeech = active.id
				s.heldAudioAt = time.Time{}
				s.heldTailAt = time.Now()
			}
			active.stop()
			s.current = nil
			s.endSpeechLocked(active.id, true)
		}
		if len(s.pendingSaid) != 0 {
			if discard {
				s.discarded = true
			} else {
				now := s.pendingAt
				id = s.heldSpeechLocked(now)
				if len(texts) == 0 {
					texts, textsUncertain = s.pendingSaid, s.pendingUncertain
				} else {
					texts = append(texts, s.pendingSaid...)
					textsUncertain = textsUncertain || s.pendingUncertain
				}
				if !s.pendingUncertain {
					for _, text := range s.pendingSaid {
						s.appendHeldLocked(text, now)
					}
				}
			}
			s.pendingSaid = nil
			s.pendingAt = time.Time{}
			s.pendingUncertain = false
		}
	} else {
		if !wasReady && active != nil {
			go s.play(active)
		}
		s.flushHeldLocked()
		s.heldSpeech = 0
		s.heldAudioAt = time.Time{}
		s.heldTailSpeech = 0
		s.heldTailAt = time.Time{}
	}
	s.mu.Unlock()
	if cutID != 0 {
		s.emit(&voice.TalkEvent{Kind: voice.SpeechUncertain, Speech: cutID, At: time.Now()})
	}
	for _, text := range oldTexts {
		s.emit(&voice.TalkEvent{Kind: voice.Said, Text: text, Speech: oldID, Uncertain: oldUncertain, At: oldAt})
	}
	for _, text := range texts {
		s.emit(&voice.TalkEvent{Kind: voice.Said, Text: text, Speech: id, Uncertain: textsUncertain, At: time.Now()})
	}
	if hold && active != nil {
		s.start.Out.Cancel(audio.InputVoice)
	}
	if tell {
		go s.tellDiscarded()
	}
}

func (s *session) tellDiscarded() {
	_ = s.Context(s.ctx, "The room did not hear the model speech suppressed during the write. Do not assume it was heard.")
}

func (s *session) Events() <-chan voice.TalkEvent { return s.events }

func (s *session) Pending() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.delegations)
}

func (s *session) Saved() []voice.SeedTurn {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]voice.SeedTurn, 0, len(s.saved))
	for _, turn := range s.saved {
		if turn.Text != "" {
			out = append(out, turn)
		}
	}
	if s.heldText.Len() != 0 {
		out = append(out, voice.SeedTurn{Role: "assistant", Text: s.heldText.String(), At: s.heldAt})
	}
	if s.current != nil {
		s.current.mu.Lock()
		if !s.current.uncertain && s.current.savedText.Len() != 0 {
			out = append(out, voice.SeedTurn{Role: "assistant", Text: s.current.savedText.String(), At: s.current.savedAt})
		}
		s.current.mu.Unlock()
	}
	if !s.pendingUncertain && len(s.pendingSaid) != 0 {
		out = append(out, voice.SeedTurn{Role: "assistant", Text: strings.Join(s.pendingSaid, ""), At: s.pendingAt})
	}
	if s.heardText.Len() != 0 {
		out = append(out, voice.SeedTurn{Role: "user", Text: s.heardText.String(), At: s.heardAt})
	}
	return out
}

func (s *session) Close() error {
	// The write, acknowledgement and teardown share this deadline. The
	// remaining 100 ms of K1's 500 ms bound is for scheduling and return.
	deadline := time.Now().Add(closeWait)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	s.cancel()
	done := make(chan error, 1)
	go func() {
		var result error
		s.closeOnce.Do(func() {
			result = s.trySendCloseFor(min(100*time.Millisecond, time.Until(deadline)))
			if result == nil {
				select {
				case <-s.closedAck:
				case <-ctx.Done():
				}
			}
			s.finishLocked(nil)
		})
		done <- result
	}()
	select {
	case result := <-done:
		return result
	case <-ctx.Done():
		// Local teardown can wait on Output locks, but the consent close
		// must not wait on the speaker or an event consumer.
		_ = s.conn.Close()
		return nil
	}
}

func (s *session) pumpAudio() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case frame, ok := <-s.start.Audio:
			if !ok || s.ctx.Err() != nil {
				return
			}
			pcm := s.resampler.convert(frame)
			if len(pcm) == 0 {
				continue
			}
			if err := s.send(inputAudioAppend{Type: evInputAudioAppend, Audio: encodePCM(pcm)}); err != nil {
				if s.ctx.Err() == nil {
					s.finish(err)
				}
				return
			}
		}
	}
}

func encodePCM(samples []int16) string {
	bytes := make([]byte, len(samples)*2)
	for i, sample := range samples {
		binary.LittleEndian.PutUint16(bytes[2*i:], uint16(sample))
	}
	return base64.StdEncoding.EncodeToString(bytes)
}

// Session cancellation stops new writes; an in-flight internal write may
// finish so Close can send the protocol close on the same connection.
func (s *session) send(event any) error { return s.sendContext(context.Background(), event) }

func (s *session) trySendCloseFor(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case s.writer <- struct{}{}:
		defer func() { <-s.writer }()
	case <-timer.C:
		return fmt.Errorf("gptlive: waiting for socket writer: %w", context.DeadlineExceeded)
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return ErrClosed
	}
	_ = s.conn.SetWriteDeadline(deadline)
	return s.conn.WriteJSON(simpleEvent{Type: evSessionClose})
}

func (s *session) emit(event *voice.TalkEvent) {
	s.eventMu.Lock()
	if !s.eventClosing {
		s.eventQueue = append(s.eventQueue, *event)
		signal(s.eventWake)
	}
	s.eventMu.Unlock()
}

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
		event := s.eventQueue[0]
		s.eventQueue = s.eventQueue[1:]
		s.eventMu.Unlock()
		s.events <- event
	}
}

func (s *session) finish(err error) {
	s.closeOnce.Do(func() { s.finishLocked(err) })
}

func (s *session) finishLocked(err error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	clear(s.delegations)
	clear(s.responses)
	clear(s.calls)
	clear(s.endingSpeeches)
	active := s.current
	s.current = nil
	if active != nil {
		active.mu.Lock()
		texts, at := active.texts, active.savedAt
		active.texts = nil
		active.mu.Unlock()
		s.saveSpeechLocked(active)
		active.stop()
		for _, text := range texts {
			s.emit(&voice.TalkEvent{Kind: voice.Said, Text: text, Speech: active.id, Uncertain: active.uncertain, At: at})
		}
	}
	s.flushHeldLocked()
	s.flushPendingLocked()
	s.flushHeardLocked()
	s.mu.Unlock()
	s.cancel()
	_ = s.conn.Close()
	if active != nil {
		s.start.Out.Cancel(audio.InputVoice)
	}
	if s.removeSpeech != nil {
		s.removeSpeech()
	}
	startErr := err
	if startErr == nil {
		startErr = ErrClosed
	}
	select {
	case s.startErr <- startErr:
	default:
	}
	var terminalErr *voice.TalkEvent
	if err != nil && !errors.Is(err, context.Canceled) {
		terminalErr = &voice.TalkEvent{Kind: voice.Err, Err: err, At: time.Now()}
	}
	s.eventMu.Lock()
	if terminalErr != nil {
		s.eventQueue = append(s.eventQueue, *terminalErr)
	}
	s.eventQueue = append(s.eventQueue, voice.TalkEvent{Kind: voice.Closed, At: time.Now()})
	s.eventClosing = true
	signal(s.eventWake)
	s.eventMu.Unlock()
}

func signal(channel chan struct{}) {
	select {
	case channel <- struct{}{}:
	default:
	}
}
