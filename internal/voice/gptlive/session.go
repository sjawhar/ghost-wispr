// Package gptlive connects GPT-Live to the Responses backend delegation.
package gptlive

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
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
	// DefaultReasoningEffort and DefaultServiceTier are the backend's
	// reasoning effort and service tier when Config names none.
	DefaultReasoningEffort = "low"
	DefaultServiceTier     = "auto"

	startTimeout     = 10 * time.Second
	handshakeTimeout = 15 * time.Second
	writeTimeout     = 5 * time.Second
	closeWait        = 400 * time.Millisecond

	// GPT-Live's primary connection sends a 100 ms delta every 100 ms until
	// close, silence as exact zeros, and no event where a speech ends. A
	// speech is a run of that stream (D1): it opens at the first delta that
	// holds a loud 20 ms frame, one that peaks at loudPeak of 32767 (-30.3
	// dBFS) or more, and closes at the end of the delta in which speechQuiet
	// samples (Z, 2 s) with no loud frame complete.
	loudPeak    = 1000
	loudFrame   = 20 * SampleRate / 1000
	speechQuiet = 2 * SampleRate
	// The session keeps its dispositions and loud frames for at least
	// deliveryKept of the stream, and back to what every undecided word
	// reads: its window, its quiet and its run's anchor, which lie within
	// deliveryReach before its text arrived (D18). A word still undecided
	// deliveryLongest after its window's start is unknown.
	deliveryKept    = 30 * SampleRate
	deliveryReach   = 3 * SampleRate
	deliveryLongest = 10 * 60 * SampleRate
	// maxTranscriptMS bounds a fragment's start_ms and end_ms, so its window
	// stays far inside int64: a larger time is invalid (D15).
	maxTranscriptMS = int64(1) << 40
)

var (
	ErrUnknownCall = errors.New("gptlive: no such function call")
	ErrClosed      = errors.New("gptlive: conversation closed")
	// ErrDisconnected is the Err event of a session whose Live connection
	// ended before Close; it wraps the error the connection ended with: the
	// read's, with a WebSocket close frame's code and not its text
	// (withoutCloseText), or a write's the socket refused by itself. Which
	// one notices a lost connection first, and how (a close code, a reset, a
	// broken pipe), depends on how the network ends it.
	ErrDisconnected = errors.New("gptlive: Live connection ended")
)

// withoutCloseText is err with a WebSocket close frame's text taken out: a
// close reason can quote what the session sent, and the room's words are in
// that. Its code stays: it tells a server's close from a lost connection.
func withoutCloseText(err error) error {
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		return &websocket.CloseError{Code: closeErr.Code}
	}
	return err
}

// Output delivers queued callbacks to the listeners installed at delivery time.
// Owners must remain unique when a conversation is replaced on the same Output.
var speechOwners atomic.Uint64

// Config configures one GPT-Live voice.
type Config struct {
	URL          string
	Model        string
	BackendModel string
	// ReasoningEffort is the backend model's reasoning.effort in the
	// Responses delegation, and ServiceTier its service_tier; "" is
	// DefaultReasoningEffort and DefaultServiceTier.
	ReasoningEffort string
	ServiceTier     string
	Token           func(context.Context) (string, error)
	// Instructions are what GPT-Live is told, and BackendInstructions what
	// its backend is. The engine's parts (liveEngine, backendEngine) and the
	// backend's routes to the functions follow them.
	Instructions        string
	BackendInstructions string
	// Trace, when set, is given each output audio delta and each output
	// transcript delta that holds text, and every other server event, as
	// the reader takes them, in the order they came, and each firing of G-b,
	// as the reader decides it after the audio delta whose loud frame it fired
	// at, for ghost-wispr measure gptlive-timeline. It runs on the reader's
	// goroutine while the session's state is locked, so it must not block or
	// call the conversation. The unit sets none.
	Trace func(TraceEvent)
	// OpenBound gives each of Open's two waits a context of Open's that ends
	// d after the wait began: the connection's handshake, for
	// handshakeTimeout, and session.started, for startTimeout. nil is
	// context.WithTimeout, on the wall clock. The websocket dialer ends the
	// HTTP upgrade at that context's deadline, not at its cancellation. Tests
	// set it.
	OpenBound func(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc)
	// Dial, when set, makes the session's connection in place of the network
	// and any proxy, as an in-memory test server needs (memnet). The unit
	// sets none.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
}

// TraceKind says what a TraceEvent is.
type TraceKind int

const (
	TraceAudio      TraceKind = iota + 1 // an output audio delta
	TraceTranscript                      // an output transcript delta
	TraceServer                          // any other server event
	TraceGuard                           // G-b fired (guardLocked): Guard is the firing
)

// TraceEvent is one event of the primary connection as the reader took it.
// N is the primary stream's count of samples: before the delta, for audio,
// and when it came, for a transcript delta or another event; it counts every
// audio delta from the first, zeros included, whether or not the Output got
// it (D1). A TraceGuard's N is the count when G-b fired.
type TraceEvent struct {
	Kind TraceKind
	N    int64
	// Audio is a copy of an audio delta's PCM16 LE at SampleRate.
	Audio []byte
	// Text, StartMS, EndMS and EventID are a transcript delta's, as the wire
	// gave them: StartMS and EndMS are nil, and EventID "", when it gave none.
	Text           string
	StartMS, EndMS *int64
	EventID        string
	// Event is a TraceServer event's JSON as it came, those the session
	// does not read included; it is valid only during the call.
	Event []byte
	// Guard is a TraceGuard's firing.
	Guard GuardFiring
}

// GuardFiring is one firing of G-b in a session (guardLocked): the end of the
// loud frame it fired at, on the primary stream; the gap from the latest text
// to it, in ms; and how many undecided words it made unknown, 0 included,
// which the "voice delivery guard" log line leaves out.
type GuardFiring struct {
	FrameEnd int64
	GapMS    int64
	Words    int
}

// Voice opens one K1 GPT-Live conversation: a meeting's, or, with
// Config.Instructions, another voice's such as a phone call's.
type Voice struct {
	cfg    Config
	dialer websocket.Dialer
}

var _ voice.Voice = (*Voice)(nil)

// New makes the K1 GPT-Live voice from a copy of cfg.
func New(cfg *Config) (*Voice, error) {
	c := *cfg
	if c.Token == nil {
		return nil, errors.New("gptlive: no access token source")
	}
	if c.URL == "" {
		c.URL = DefaultURL
	}
	if c.Model == "" {
		c.Model = DefaultModel
	}
	if c.BackendModel == "" {
		return nil, errors.New("gptlive: no Responses backend model")
	}
	c.ReasoningEffort = cmp.Or(c.ReasoningEffort, DefaultReasoningEffort)
	c.ServiceTier = cmp.Or(c.ServiceTier, DefaultServiceTier)
	if c.OpenBound == nil {
		c.OpenBound = context.WithTimeout
	}
	dialer := websocket.Dialer{Proxy: http.ProxyFromEnvironment}
	if c.Dial != nil {
		dialer.NetDialContext, dialer.Proxy = c.Dial, nil
	}
	return &Voice{cfg: c, dialer: dialer}, nil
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
	dialing, endDial := v.cfg.OpenBound(ctx, handshakeTimeout)
	conn, response, err := v.dialer.DialContext(dialing, v.cfg.URL, http.Header{"Authorization": {"Bearer " + token}})
	endDial()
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
	s.trace = v.cfg.Trace
	go s.read()
	if err := s.send(sessionStart{
		Type: evSessionStart,
		Session: sessionConfig{
			Model:        v.cfg.Model,
			Instructions: v.cfg.Instructions + "\n\n" + liveEngine(start.Functions),
			Store:        false,
			Delegation: delegation{Type: "responses", Responses: responses{
				Model:             v.cfg.BackendModel,
				Instructions:      backendInstructions(v.cfg.BackendInstructions, start.Functions),
				Tools:             delegationTools(start.Functions),
				ToolChoice:        "auto",
				ParallelToolCalls: true,
				Reasoning:         reasoning{Effort: v.cfg.ReasoningEffort},
				ServiceTier:       v.cfg.ServiceTier,
			}},
			Audio: sessionAudio{Format: audioFormat{Type: "audio/pcm", Rate: SampleRate}},
			Input: seedInput(start.Seed),
		},
	}); err != nil {
		s.finish(err)
		return nil, fmt.Errorf("gptlive: start: %w", err)
	}

	starting, endStart := v.cfg.OpenBound(ctx, startTimeout)
	defer endStart()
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
	case <-starting.Done():
		if err := ctx.Err(); err != nil {
			s.finish(err)
			return nil, err
		}
		noStart := fmt.Errorf("gptlive: no session.started: %w", context.Cause(starting))
		s.finish(noStart)
		return nil, noStart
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
	trace  func(TraceEvent) // Config.Trace; set before the reader starts

	writer chan struct{}
	// teardown runs the session's teardown once, for Close or finish.
	teardown  *voice.Once
	started   chan struct{}
	startErr  chan error
	startOnce sync.Once
	closedAck chan struct{}
	// clock runs Close's budget: the wall clock (voice.WallClock), or a test's.
	clock voice.LoopTime

	mu            sync.Mutex
	closed        bool
	holdAudio     bool
	playbackReady bool          // first HoldAudio installs the loop's playback state
	ready         chan struct{} // closed once the first HoldAudio's state is in force: a speech's play loop waits for it
	resampler     resampler
	// seg is the primary stream and its speeches (D1); segID is the id of
	// the speech it has open, held or not. While audio plays, the open
	// speech is current; while it is held, its deltas are counted under
	// segID and dropped.
	seg        segmenter
	segID      uint64
	current    *speech
	lastSpeech *speech
	heldSpeech uint64 // the speech held text belongs to (heldSpeechLocked)
	// recent is the last two deltas outside any speech, not held, oldest
	// first: a speech's pre-roll (D3).
	recent []recentDelta
	// speeches are those whose SpeechEnded is still to come, by id;
	// lastPlay is closed once the newest speech's play loop returns, which
	// the next one waits for.
	speeches map[uint64]*speech
	lastPlay chan struct{}
	// playing are the speeches some of whose audio the Output may still
	// hold, oldest first: queued, in its filter, on the device or in the
	// history a take-back plays again. One leaves once it can play nothing
	// more (mayPlay) and the Output holds none of its audio (Playback.Holds),
	// which it does only once the stream has moved past that audio by all a
	// take-back can give back, or a cut took it off. An Output speech's end is
	// no such proof: another owner's cut can end the speech the session's
	// audio shares. D1's close of a speech is not the end of its playback,
	// which Close still cuts. Its writers hold mu and store a new slice
	// (setPlayingLocked); Close reads it holding no lock (cutPlayback).
	playing atomic.Pointer[[]*speech]
	// The session's transcript (D18, D19): every output transcript fragment
	// from the first, the K1 fragment each is, the words TranscriptWords
	// rebuilds from them and each word's decision, the words each fragment
	// holds, the runs and the anchors their words decided (by first
	// fragment), the lettered fragments' arrivals, and the index of the
	// timeline's reset (-1 for none). Runs and words read the transcript
	// from its start, as the timeline instrument does.
	frags      []Fragment
	words      []Word
	wordStates []wordState
	fragWords  [][]int
	runs       []Run
	runOf      []int
	anchors    map[int]Anchored
	arrivals   []int64
	reset      int
	// loud is the stream's loud 20 ms frames with their speech, kept with
	// dispositions back to keptFrom; guardAfter is the end of the last loud
	// frame G-b has checked.
	loud       []LoudFrame
	keptFrom   int64
	guardAfter int64
	// lastLoudEnd is the end of the stream's last loud frame (0 before
	// any); gapWatch is a mid-answer gap whose resumed audio is under
	// watch (watchGapLocked), nil for none. noGapCount removes the count of
	// mid-answer gaps: no gap is watched, so none of its code runs (a test
	// compares the words' outcomes with and without it).
	lastLoudEnd      int64
	gapWatch         *midAnswerGap
	noGapCount       bool
	delivery         []*deliveryFragment
	deliveryKeys     map[string]struct{}
	pendingDelivery  map[*deliveryFragment]struct{}
	dispositions     []deliverySpan
	cutCause         map[*audio.Playback]deliveryDisposition
	settleWatches    map[settleWatch]bool
	pendingOwner     uint64
	noID             uint64
	missingTimeError bool
	resetError       bool
	heardText        strings.Builder
	heardAt          time.Time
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
	transcriptBounded bool // guarded by session.mu
	failed            bool // guarded by session.mu; WriteAll and Drain share the fault
	// Guarded by session.mu: first is the primary index of its first
	// submitted sample, its pre-roll's (D3), and lastLoud of its last loud
	// sample. closed: D1 closed it, no later delta joins it and its queue
	// plays out; cut: a hold or a failure cut it, at cutAt, and the end of
	// cutSpeech, the Output speech under way then, ends it. lastEnd is the
	// latest Output speech that ended under it, at lastEndAt; ended says its
	// SpeechEnded was emitted. after is closed once the speech before it
	// stopped playing, and played once its own play loop returns.
	first, lastLoud int64
	closed, cut     bool
	cutAt           time.Time
	cutSpeech       uint64
	lastEnd         uint64
	lastEndAt       time.Time
	ended           bool
	after, played   chan struct{}

	mu          sync.Mutex
	frames      [][]byte
	queuedBytes int
	samples     int64  // total accepted PCM samples, including frames handed to play
	writes      uint64 // completed WriteAll calls; Drain rechecks under mu before retiring its watcher
	watching    bool
	started     bool
	stopped     bool
	finished    bool // no more frames come: its play loop returns once its queue is empty
	wake        chan struct{}
	done        chan struct{}
	once        sync.Once
}

// recentDelta is a delta of the primary stream and the primary index of its
// first sample.
type recentDelta struct {
	pcm   []byte
	start int64
}

type deliveryDisposition uint8

const (
	deliverySkipped deliveryDisposition = iota
	deliverySubmitted
	deliveryPlainHeld
	deliveryDropped
)

// deliverySpan is what became of one 20 ms frame of a delta: skipped,
// submitted to playback at its first index there, held, or dropped.
type deliverySpan struct {
	start, end int64
	kind       deliveryDisposition
	playback   *audio.Playback
	first      int64
}

// deliveryFragment is one output transcript fragment as the voice reported
// it (Said): its key, text and arrival, the speech it was said under, its
// index in the session's transcript, and the speech and outcome its words
// decided.
type deliveryFragment struct {
	key         string
	text        string
	at          time.Time
	speech      uint64
	index       int
	finalSpeech uint64
	ambiguous   bool
	outcome     voice.Outcome
}

// wordState is one word's decision: its outcome (0 while undecided), its
// speech (Owner), the count of the transcript's fragments when it was
// decided (a fragment of the word that came later is unknown), and the
// primary stream's count then.
type wordState struct {
	outcome   voice.Outcome
	owner     uint64
	ambiguous bool
	frags     int
	at        int64
}

type settleWatch struct {
	playback *audio.Playback
	count    int64
}

func (s *session) decideFragmentLocked(f *deliveryFragment, outcome voice.Outcome) {
	if f.outcome != 0 {
		return
	}
	f.outcome = outcome
	delete(s.pendingDelivery, f)
	owner := f.finalSpeech
	if owner == 0 && !f.ambiguous {
		owner = f.speech
	}
	s.emit(&voice.TalkEvent{Kind: voice.Delivered, Speech: owner, Fragments: []string{f.key}, Outcome: outcome, AtClose: s.closed, At: time.Now()})
}

// addDispositionLocked records a delta's 20 ms frames from its start, and
// its loud frames under speech (0 until submitDispositionLocked or a drop
// names it).
func (s *session) addDispositionLocked(start int64, pcm []byte, kind deliveryDisposition, speech uint64) {
	samples := len(pcm) / 2
	for off := 0; off < samples; off += loudFrame {
		end := min(off+loudFrame, samples)
		for i := off; i < end; i++ {
			if v := int16(binary.LittleEndian.Uint16(pcm[2*i:])); v >= loudPeak || v <= -loudPeak {
				frame := LoudFrame{Span: Span{Start: start + int64(off), End: start + int64(end)}, Speech: speech}
				s.watchGapLocked(frame.Start)
				s.loud = append(s.loud, frame)
				s.lastLoudEnd = frame.End
				break
			}
		}
		s.dispositions = append(s.dispositions, deliverySpan{start: start + int64(off), end: start + int64(end), kind: kind})
	}
}

// speakLoudLocked names speech as the speech of the loud frames in
// [start, end).
func (s *session) speakLoudLocked(start, end int64, speech uint64) {
	for i := len(s.loud) - 1; i >= 0 && s.loud[i].End > start; i-- {
		if s.loud[i].Start >= start && s.loud[i].End <= end {
			s.loud[i].Speech = speech
		}
	}
}

func (s *session) submitDispositionLocked(start, end int64, playback *audio.Playback, first int64, speech uint64) {
	for i := len(s.dispositions) - 1; i >= 0; i-- {
		span := &s.dispositions[i]
		if span.end <= start {
			break
		}
		if span.start >= start && span.end <= end {
			span.kind, span.playback, span.first = deliverySubmitted, playback, first+span.start-start
		}
	}
	s.speakLoudLocked(start, end, speech)
}

func (s *session) enqueueDeliveryLocked(sp *speech, start int64, pcm []byte) bool {
	sp.mu.Lock()
	first := sp.samples
	sp.mu.Unlock()
	end := start + int64(len(pcm)/2)
	if !sp.enqueue(pcm) {
		for i := range s.dispositions {
			span := &s.dispositions[i]
			if span.start >= start && span.end <= end {
				span.kind = deliveryDropped
			}
		}
		s.speakLoudLocked(start, end, sp.id)
		return false
	}
	s.submitDispositionLocked(start, end, sp.playback, first, sp.id)
	return true
}

func (s *session) watchSettlementLocked(pb *audio.Playback, count int64) {
	w := settleWatch{playback: pb, count: count}
	if s.settleWatches == nil {
		s.settleWatches = make(map[settleWatch]bool)
	}
	if s.settleWatches[w] {
		return
	}
	s.settleWatches[w] = true
	go func() {
		_ = pb.WaitSettled(s.ctx, count)
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.settleWatches, w)
		if !s.closed && s.ctx.Err() == nil {
			s.decideDeliveryLocked()
		}
	}()
}

// segmenter is D1's rule on GPT-Live's primary stream. n counts the samples
// of every delta from the first, zeros included. A speech opens at the first
// delta that holds a loud 20 ms frame while none is open; quiet counts the
// samples since its last loud frame, and lastLoud is the primary index of its
// last loud sample. voiced says the last delta held a loud frame.
type segmenter struct {
	n        int64
	open     bool
	quiet    int64
	lastLoud int64
	voiced   bool
}

// add counts the next delta, PCM16 LE in 20 ms frames from its start, and
// reports whether it lies in a speech, and whether it opened that speech or
// closed it: a delta in which speechQuiet samples with no loud frame complete
// is the last of its speech.
func (g *segmenter) add(pcm []byte) (inside, opened, closed bool) {
	start, samples := g.n, len(pcm)/2
	g.n += int64(samples)
	g.voiced = false
	for off := 0; off < samples; off += loudFrame {
		end := min(off+loudFrame, samples)
		last := -1
		for i := off; i < end; i++ {
			if v := int16(binary.LittleEndian.Uint16(pcm[2*i:])); v >= loudPeak || v <= -loudPeak {
				last = i
			}
		}
		switch {
		case last >= 0:
			opened = opened || !g.open
			g.open, g.quiet, g.lastLoud, g.voiced = true, 0, start+int64(last), true
		case g.open:
			g.quiet += int64(end - off)
		}
	}
	if !g.open {
		return false, false, false
	}
	if g.quiet >= speechQuiet {
		g.open = false
		return true, opened, true
	}
	return true, opened, false
}

// firstVoiced is the offset of the first 20 ms frame of pcm, from its start,
// that holds a nonzero sample, in samples, or -1 when none does.
func firstVoiced(pcm []byte) int {
	for i := 0; i+1 < len(pcm); i += 2 {
		if pcm[i] != 0 || pcm[i+1] != 0 {
			return i / 2 / loudFrame * loudFrame
		}
	}
	return -1
}

// delegationState is one Responses delegation. phaseAt is the primary
// stream's count of samples when its current phase began: the delegation, or
// the continuation its answered calls asked for. Only voiced audio from then
// on can be that phase's answer (responseTerminal).
type delegationState struct {
	handedAt   time.Time
	responseID string
	waiting    bool
	phaseAt    int64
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

var (
	_ voice.Conversation = (*session)(nil)
	_ voice.Instructs    = (*session)(nil)
)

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
		teardown:    voice.NewOnce(),
		clock:       voice.WallClock{},
		ready:       make(chan struct{}),
		recent:      make([]recentDelta, 0, 2),
		reset:       -1,
		speeches:    make(map[uint64]*speech),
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
				s.finish(fmt.Errorf("%w: %w", ErrDisconnected, withoutCloseText(err)))
			}
			return
		}
		var event serverEvent
		err = json.Unmarshal(raw, &event)
		if s.trace != nil && event.Type != evOutputAudioDelta && event.Type != evOutputTranscriptDelta {
			s.traceServer(raw)
		}
		if err != nil {
			s.backendError("invalid_event")
			continue
		}
		s.handle(&event)
	}
}

// traceServer gives Trace a server event that is neither an output audio nor
// an output transcript delta, which their handlers trace, as it came.
func (s *session) traceServer(raw []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.trace(TraceEvent{Kind: TraceServer, N: s.seg.n, Event: raw})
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
		s.said(event)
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
		s.delegations[event.Delegation.ID] = &delegationState{handedAt: time.Now(), phaseAt: s.seg.n}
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
	now := time.Now()
	slog.Info("gptlive function call", "name", item.Name, "at", now)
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
	// A completed answer with no owned speech takes the speech under way only
	// if its voiced audio came in this phase: an acknowledgement of an earlier
	// phase, its quiet tail still playing, is not the answer, or its end
	// would release the delegation before the answer played.
	if !failed && len(response.calls) == 0 && response.speechID == 0 && s.current != nil &&
		(s.current.lastLoud >= delegation.phaseAt || response.carrierID == s.current.id) {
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
	delegation := s.delegations[response.delegationID]
	delegation.waiting, delegation.phaseAt = true, s.seg.n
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

func (s *session) said(event *serverEvent) {
	if event.Delta == "" {
		return
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return
	}
	fragment := Fragment{Text: event.Delta, StartMS: event.StartMS, EndMS: event.EndMS, EventID: event.EventID, N: s.seg.n}
	if s.trace != nil {
		s.trace(TraceEvent{Kind: TraceTranscript, N: s.seg.n, Text: event.Delta, StartMS: event.StartMS, EndMS: event.EndMS, EventID: event.EventID})
	}
	s.flushHeardLocked()
	speechID := s.pendingOwner
	switch {
	case s.current != nil:
		speechID = s.current.id
	case s.holdAudio:
		speechID = s.heldSpeechLocked()
	case s.lastSpeech != nil:
		speechID = s.lastSpeech.id
	}
	if speechID == 0 {
		speechID = speechOwners.Add(1)
		s.pendingOwner = speechID
	}
	key := event.EventID
	missing := event.StartMS == nil || event.EndMS == nil || key == ""
	if _, duplicate := s.deliveryKeys[key]; duplicate {
		// Its words cannot be told from the first's (D19).
		missing, fragment.EventID = true, ""
	}
	if !missing && (*event.StartMS < 0 || *event.EndMS < *event.StartMS || *event.EndMS > maxTranscriptMS) {
		missing, fragment.StartMS, fragment.EndMS = true, nil, nil
	}
	if s.deliveryKeys == nil {
		s.deliveryKeys = make(map[string]struct{})
	}
	if missing {
		for {
			s.noID++
			key = "noid-" + strconv.FormatUint(s.noID, 10)
			if _, exists := s.deliveryKeys[key]; !exists {
				break
			}
		}
	}
	s.deliveryKeys[key] = struct{}{}
	f := &deliveryFragment{key: key, text: event.Delta, at: now, speech: speechID}
	s.addTranscriptLocked(fragment, f)
	s.delivery = append(s.delivery, f)
	if s.pendingDelivery == nil {
		s.pendingDelivery = make(map[*deliveryFragment]struct{})
	}
	s.pendingDelivery[f] = struct{}{}
	s.emit(&voice.TalkEvent{Kind: voice.Said, Text: event.Delta, Speech: speechID, Fragment: key, At: now})
	switch {
	case missing:
		if !s.missingTimeError {
			s.missingTimeError = true
			s.emit(&voice.TalkEvent{Kind: voice.Err, Err: errors.New("gptlive: transcript fragment has no valid timeline"), At: now})
		}
		s.decideFragmentLocked(f, voice.OutcomeUnknown)
	case s.reset >= 0:
		if !s.resetError {
			s.resetError = true
			s.emit(&voice.TalkEvent{Kind: voice.Err, Err: errors.New("gptlive: transcript timeline reset"), At: now})
		}
		s.decideFragmentLocked(f, voice.OutcomeUnknown)
	}
	s.decideDeliveryLocked()
}

// heldSpeechLocked is the speech held text belongs to: the one held text or
// held audio began, or else a new one. A held speech ends at a release, or
// when its audio has had no loud frame for speechQuiet (outputAudio).
func (s *session) heldSpeechLocked() uint64 {
	if s.heldSpeech != 0 {
		return s.heldSpeech
	}
	s.flushHeardLocked()
	s.heldSpeech = s.pendingOwner
	if s.heldSpeech == 0 {
		s.heldSpeech = speechOwners.Add(1)
	}
	s.pendingOwner = 0
	return s.heldSpeech
}

// addTranscriptLocked adds an output transcript fragment, which the K1
// fragment f reports, to the session's transcript, and rebuilds its words,
// their runs, and the words each fragment holds (D18, D19).
func (s *session) addTranscriptLocked(fragment Fragment, f *deliveryFragment) {
	f.index = len(s.frags)
	s.frags = append(s.frags, fragment)
	if fragment.Lettered() {
		s.arrivals = append(s.arrivals, fragment.N)
	}
	s.reset = Reset(s.frags)
	s.words = TranscriptWords(s.frags)
	for len(s.wordStates) < len(s.words) {
		s.wordStates = append(s.wordStates, wordState{})
	}
	s.runs = DeliveryRule.Runs(s.frags, s.words)
	s.runOf = slices.Grow(s.runOf[:0], len(s.words))[:len(s.words)]
	for r := range s.runs {
		for _, w := range s.runs[r].Words {
			s.runOf[w] = r
		}
	}
	for len(s.fragWords) < len(s.frags) {
		s.fragWords = append(s.fragWords, nil)
	}
	for j := range s.fragWords {
		s.fragWords[j] = s.fragWords[j][:0]
	}
	for w := range s.words {
		for _, j := range s.words[w].Fragments {
			s.fragWords[j] = append(s.fragWords[j], w)
		}
	}
	if fragment.Lettered() {
		s.gapTextLocked(f.index)
	}
}

// outputAudio takes one delta of the primary stream. Every delta counts on
// the primary clock (D1). While audio plays, a delta in a speech goes to its
// Playback, its zeros too (D2), and one outside any speech goes nowhere; the
// delta that opens a speech brings the two before it, from their first
// voiced frame (D3). While audio is held, a delta is counted and dropped,
// under its held speech's id when it lies in one.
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
	// A speech whose audio joined an Output speech still under way, as one
	// opening while the last one's tail plays, has no Output start of its
	// own: it starts when the stream took its first sample (startIfTaken). A
	// closed speech whose last loud sample the stream had not yet taken ends
	// once it has (endIfDueLocked).
	for _, sp := range s.speeches {
		s.startIfTakenLocked(sp)
		s.endIfDueLocked(sp)
	}
	s.setPlayingLocked(slices.DeleteFunc(slices.Clone(s.playingNow()), s.outOfOutput))
	start := s.seg.n
	if s.trace != nil {
		s.trace(TraceEvent{Kind: TraceAudio, N: start, Audio: slices.Clone(pcm)})
	}
	inside, opened, closed := s.seg.add(pcm)
	if s.holdAudio {
		if opened {
			s.segID = s.heldSpeechLocked()
		}
		s.addDispositionLocked(start, pcm, deliveryPlainHeld, s.segID)
		// Only voiced audio is an answer's: the quiet of a speech's last 2 s
		// carries no delegation's answer.
		if inside && s.seg.voiced {
			s.observeSpeechLocked(s.segID, true)
		}
		if closed && s.heldSpeech == s.segID {
			s.heldSpeech = 0
		}
		s.decideDeliveryLocked()
		s.mu.Unlock()
		return
	}
	s.addDispositionLocked(start, pcm, deliverySkipped, 0)
	if !inside {
		if len(s.recent) == cap(s.recent) {
			s.recent = append(s.recent[:0], s.recent[1:]...)
		}
		s.recent = append(s.recent, recentDelta{pcm: pcm, start: start})
		s.decideDeliveryLocked()
		s.mu.Unlock()
		return
	}
	active := s.current
	if active == nil {
		active = s.openSpeechLocked(start)
	}
	if s.seg.voiced && active.transcriptBounded {
		active.transcriptBounded = false
		s.flushHeardLocked()
	}
	if s.seg.voiced {
		s.observeSpeechLocked(active.id, false)
	}
	if !s.enqueueDeliveryLocked(active, start, pcm) {
		s.decideDeliveryLocked()
		s.backlogLocked(active)
		return
	}
	active.lastLoud = s.seg.lastLoud
	if closed {
		// Its queued samples play out; no later delta joins it.
		active.finish()
		active.closed = true
		s.current = nil
		if !active.transcriptBounded {
			s.lastSpeech = active
		}
		s.endIfDueLocked(active)
	}
	s.decideDeliveryLocked()
	s.mu.Unlock()
}

// openSpeechLocked opens a speech at the delta whose first sample is the
// primary stream's start: its Playback begins with the pre-roll (D3), the
// up-to-two deltas just before it that lay outside any speech and were not
// held, from their first voiced 20 ms frame.
func (s *session) openSpeechLocked(start int64) *speech {
	s.flushHeardLocked()
	id := s.pendingOwner
	if id == 0 {
		id = speechOwners.Add(1)
	}
	s.pendingOwner = 0
	active := &speech{
		id: id, playback: s.start.Out.Begin(audio.InputVoice, id),
		first: start, after: s.lastPlay, played: make(chan struct{}),
		wake: make(chan struct{}, 1), done: make(chan struct{}),
	}
	s.lastPlay = active.played
	s.setPlayingLocked(append(slices.Clone(s.playingNow()), active))
	// The deltas that end where the next begins, back from the opening one.
	from, next := len(s.recent), start
	for from > 0 && s.recent[from-1].start+int64(len(s.recent[from-1].pcm)/2) == next {
		from--
		next = s.recent[from].start
	}
	voiced := false
	for _, d := range s.recent[from:] {
		if voiced {
			s.enqueueDeliveryLocked(active, d.start, d.pcm)
			continue
		}
		if off := firstVoiced(d.pcm); off >= 0 {
			voiced, active.first = true, d.start+int64(off)
			s.enqueueDeliveryLocked(active, d.start+int64(off), d.pcm[2*off:])
		}
	}
	s.recent = s.recent[:0]
	s.heldSpeech = 0
	s.current = active
	s.lastSpeech = nil
	s.segID = id
	s.speeches[id] = active
	go s.play(active)
	return active
}

// backlogLocked drops the rest of the stream once a speech's queue passes
// maxAudioBacklog, and closes the session: the socket reader must never wait
// on a blocked speaker. The caller holds mu, which it releases.
func (s *session) backlogLocked(active *speech) {
	s.holdAudio = true
	active.stop()
	s.mu.Unlock()
	go s.finish(errors.New("gptlive: model audio backlog exceeded 120 seconds"))
}

// play writes the speech's queue to its Playback once playback is ready
// (HoldAudio) and the speech before it stopped playing, until the speech
// stops or its last frame is written.
func (s *session) play(active *speech) {
	defer close(active.played)
	for _, wait := range []chan struct{}{s.ready, active.after} {
		if wait == nil {
			continue
		}
		select {
		case <-wait:
		case <-active.done:
			return
		case <-s.ctx.Done():
			return
		}
	}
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
	defer s.settleCut(active)
	cancelled := errors.Is(err, audio.ErrCancelled)
	s.mu.Lock()
	if active.failed || cancelled && s.current != active && !active.closed {
		s.mu.Unlock()
		return
	}
	if !cancelled {
		active.failed = true
	}
	if s.current == active {
		// The failure cuts the speech: the next loud delta opens another.
		active.stop()
		s.current = nil
		s.lastSpeech = nil
		s.seg.open = false
		s.endSpeechLocked(active.id, true)
		s.cutLocked(active)
	} else {
		s.endIfDueLocked(active)
	}
	s.decideDeliveryLocked()
	s.mu.Unlock()
	if !cancelled {
		s.backendError("audio_output_failed")
	}
}

// cutLocked ends sp at a hold or a failure that cuts it: a speech whose audio
// started on the Output ends when the Output speech under way ends, by the
// Cancel or by itself, at that end's At (onSpeech), or at once if it had
// already ended (or at the cut, settleCut, if none will come); one whose
// audio never started emits no events. The caller holds mu.
func (s *session) cutLocked(sp *speech) {
	// The write can finish before Output dispatches its start callback.
	s.startIfTakenLocked(sp)
	if sp.ended {
		return
	}
	sp.cut, sp.cutAt = true, time.Now()
	sp.mu.Lock()
	started := sp.started
	sp.mu.Unlock()
	if !started {
		delete(s.speeches, sp.id)
		return
	}
	generation, _, _ := sp.playback.SpeechProgress()
	if sp.lastEnd >= generation {
		// Nothing of it was under way on the Output to cut.
		at := sp.lastEndAt
		if at.IsZero() {
			at = time.Now()
		}
		s.speechEndedLocked(sp, at)
		return
	}
	sp.cutSpeech = generation
}

// settleCut ends a speech a hold or a failure cut whose Output end has not
// come once its Playback has settled: the Output queues the end of the speech
// a Cancel or failure cut before the Playback's Drain returns, so a speech
// still waiting once those events are delivered had no Output speech under way
// that will end (its first write never returned), and ends at the cut.
func (s *session) settleCut(active *speech) {
	s.mu.Lock()
	waiting := active.cut && !active.ended && s.speeches[active.id] == active
	s.mu.Unlock()
	if !waiting {
		return
	}
	_ = active.playback.Drain(s.ctx)
	s.start.Out.FlushSpeech()
	s.mu.Lock()
	defer s.mu.Unlock()
	if active.cut && !active.ended && s.speeches[active.id] == active {
		s.speechEndedLocked(active, active.cutAt)
	}
}

// endIfDueLocked ends a speech D1 closed once its audio started on the
// Output and the stream took the frame with its last loud sample, at that
// frame's time (D4): the stream has played that sample. A closed speech whose
// Playback a Cancel, a failure or Close ended first ends at the last Output
// end under it, or now; one whose audio never started emits no events. The
// caller holds mu.
func (s *session) endIfDueLocked(sp *speech) {
	if !sp.closed || sp.cut || sp.ended {
		return
	}
	sp.mu.Lock()
	started := sp.started
	sp.mu.Unlock()
	if !started {
		if at, _, ok := sp.playback.SampleTaken(0); ok {
			s.startedLocked(sp, at)
			return
		}
	}
	if at, _, ok := sp.playback.SampleTaken(sp.lastLoud - sp.first); ok && started {
		s.speechEndedLocked(sp, at)
		return
	}
	if _, _, gone := sp.playback.SpeechProgress(); !gone && !sp.failed {
		return
	}
	if !started {
		delete(s.speeches, sp.id)
		s.endSpeechLocked(sp.id, true)
		return
	}
	at := sp.lastEndAt
	if at.IsZero() {
		at = time.Now()
	}
	s.speechEndedLocked(sp, at)
}

// speechEndedLocked emits sp's SpeechEnded, once, at at. A speech D1 closed
// releases the delegation its audio answered here (endSpeechLocked); a cut
// released it at the cut. The caller holds mu.
func (s *session) speechEndedLocked(sp *speech, at time.Time) {
	if sp.ended {
		return
	}
	sp.ended = true
	delete(s.speeches, sp.id)
	if !sp.cut {
		s.endSpeechLocked(sp.id, false)
	}
	s.emit(&voice.TalkEvent{Kind: voice.SpeechEnded, Speech: sp.id, At: at})
	s.decideDeliveryLocked()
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
		over := speech.stopped || speech.finished
		speech.mu.Unlock()
		if over {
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

// finish says no more frames come: the play loop writes what is queued and
// returns.
func (speech *speech) finish() {
	speech.mu.Lock()
	speech.finished = true
	speech.mu.Unlock()
	signal(speech.wake)
}

// mayPlay reports whether some of the speech's audio may still wait to be
// taken by the stream: its play loop has not returned, or the stream has not
// taken its last sample, and no Cancel, failure or Close ended its Playback.
func (speech *speech) mayPlay() bool {
	if _, _, ended := speech.playback.SpeechProgress(); ended {
		return false
	}
	select {
	case <-speech.played:
	default:
		return true
	}
	speech.mu.Lock()
	n, watching := speech.samples, speech.watching
	speech.mu.Unlock()
	if n == 0 {
		return false
	}
	if _, _, taken := speech.playback.SampleTaken(n - 1); taken {
		return false
	}
	// Its last write's Drain still waits on the stream.
	return watching
}

// onSpeech takes the Output's events of the session's speeches. The first
// start of a speech's audio is its SpeechStarted; a later one, after a gap in
// delivery left the Output nothing to play, is none, and the Output's end
// that gap brought ends nothing: D1 decides where a speech ends
// (outputAudio). The end of the Output speech a cut came in ends a cut speech
// (cutLocked).
//
//nolint:gocritic // audio.Output's callback contract passes SpeechEvent by value.
func (s *session) onSpeech(event audio.SpeechEvent) {
	id, ok := event.Owner.(uint64)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sp := s.speeches[id]
	if sp == nil {
		return
	}
	if event.Started {
		s.startedLocked(sp, event.At)
		return
	}
	if event.Speech > sp.lastEnd {
		sp.lastEnd, sp.lastEndAt = event.Speech, event.At
	}
	if sp.cut && event.Speech >= sp.cutSpeech {
		s.speechEndedLocked(sp, event.At)
		return
	}
	s.endIfDueLocked(sp)
}

// startedLocked emits sp's SpeechStarted once. The caller holds mu.
func (s *session) startedLocked(sp *speech, at time.Time) {
	sp.mu.Lock()
	if sp.started {
		sp.mu.Unlock()
		return
	}
	sp.started = true
	sp.mu.Unlock()
	s.emit(&voice.TalkEvent{Kind: voice.SpeechStarted, Speech: sp.id, At: at})
	s.endIfDueLocked(sp)
}

// startIfTakenLocked starts sp once the stream took the frame of its first
// sample, which it reports as the speech's start: the Output gives no start of
// its own to a Playback whose audio joins an Output speech still under way,
// as the speech before's tail. The caller holds mu.
func (s *session) startIfTakenLocked(sp *speech) {
	if sp.cut {
		return
	}
	sp.mu.Lock()
	started := sp.started
	sp.mu.Unlock()
	if started || sp.playback == nil {
		return
	}
	if at, _, ok := sp.playback.SampleTaken(0); ok {
		s.startedLocked(sp, at)
	}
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

// Instruct adds text to the session's instructions
// (session.instructions.append): the loop's notice when the model let the
// room's answer pass with nothing said. GPT-Live speaks no words as written
// but from an audio clip, so its model words what it then says, and it may
// say nothing. The event holds at most 500 tokens; the loop's notice is far
// shorter.
func (s *session) Instruct(ctx context.Context, text string) error {
	return s.sendContext(ctx, instructionsAppend{Type: evInstructionsAppend, Content: text})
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
			if refusedByItself(ctx, err, deadline) {
				// The socket refused the write by itself: the Live
				// connection is lost, as when the reader finds it so.
				s.finish(fmt.Errorf("%w: %w", ErrDisconnected, err))
			} else {
				s.finish(err)
			}
		}
		if ctx.Err() != nil {
			return errors.Join(ctx.Err(), err)
		}
	}
	return err
}

// refusedByItself reports whether the socket refused a write by itself, as a
// lost connection does, with neither its deadline nor ctx at an end. The
// socket's deadline and ctx's timer fall due at once, deadline, and either
// can come first: a transport timeout, or any error once deadline has
// passed, is the deadline's, however ctx reads.
func refusedByItself(ctx context.Context, err error, deadline time.Time) bool {
	if ctx.Err() != nil || errors.Is(err, os.ErrDeadlineExceeded) || !time.Now().Before(deadline) {
		return false
	}
	var timeout net.Error
	return !errors.As(err, &timeout) || !timeout.Timeout()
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
	call.answering, call.answered = false, true
	response := s.responses[call.responseID]
	if response == nil || response.failed {
		// The output went, but a failed response, or one the close cleared, is not continued.
		s.mu.Unlock()
		return nil
	}
	response.calls[callID] = true
	continueResponse := response.terminal && s.continueLocked(response)
	s.mu.Unlock()
	if continueResponse {
		if err := s.sendContext(ctx, responseCreate{Type: evResponseCreate}); err != nil {
			s.finish(err) // no error of Answer's: the output went
		}
	}
	return nil
}

// HoldAudio holds or releases the voice's audio. A hold that starts in a
// speech cuts what of it plays (the Output's Cancel) and keeps its id for the
// held part (D5); a release closes the held speech, and the next loud delta
// opens a new one, which plays.
func (s *session) HoldAudio(hold bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	wasReady, wasHeld := s.playbackReady, s.holdAudio
	if !wasReady {
		s.playbackReady = true
		// Playback is ready once the hold or release is in force, still under
		// mu: a play loop the startup gate kept waiting wakes to find a speech
		// the hold cut already stopped, and writes none of it.
		defer close(s.ready)
	}
	s.holdAudio = hold
	if wasReady && wasHeld == hold {
		s.decideDeliveryLocked()
		return
	}
	active := s.current
	if !hold {
		s.heldSpeech = 0
		if active == nil {
			s.seg.open = false
		}
		s.decideDeliveryLocked()
		return
	}
	s.lastSpeech = nil
	s.recent = s.recent[:0]
	if active != nil {
		if active.transcriptBounded {
			s.heldSpeech = 0
		} else {
			s.heldSpeech = active.id
		}
		active.stop()
		s.current = nil
		s.endSpeechLocked(active.id, true)
		s.cutLocked(active)
	}
	others := s.othersLocked()
	for _, sp := range others {
		sp.stop()
		s.endSpeechLocked(sp.id, true)
		s.cutLocked(sp)
	}
	if s.cutCause == nil {
		s.cutCause = make(map[*audio.Playback]deliveryDisposition)
	}
	cut := active != nil || len(others) != 0
	for i := range s.dispositions {
		span := &s.dispositions[i]
		if span.kind != deliverySubmitted {
			continue
		}
		settled, gone := span.playback.Settled()
		if !gone {
			s.cutCause[span.playback] = deliveryPlainHeld
			cut = cut || settled < span.first+span.end-span.start
		}
	}
	if cut {
		s.start.Out.Cancel(audio.InputVoice)
	}
	s.decideDeliveryLocked()
}

// othersLocked is the speeches besides the current one whose SpeechEnded is
// still to come and which no cut ended, oldest first: speeches D1 closed
// whose audio has not all played. The caller holds mu.
func (s *session) othersLocked() []*speech {
	var out []*speech
	for _, sp := range s.speeches {
		if sp != s.current && !sp.cut {
			out = append(out, sp)
		}
	}
	slices.SortFunc(out, func(a, b *speech) int { return cmp.Compare(a.id, b.id) })
	return out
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
	type savedEntry struct {
		turn voice.SeedTurn
		run  int
	}
	entries := make([]savedEntry, 0, len(s.saved)+len(s.delivery)+1)
	for _, turn := range s.saved {
		if turn.Text != "" {
			entries = append(entries, savedEntry{turn: turn})
		}
	}
	run, previousSpeech := 0, uint64(0)
	continuing := false
	for _, f := range s.delivery {
		if f.outcome != voice.OutcomeConfirmed {
			continuing = false
			continue
		}
		owner := f.finalSpeech
		if owner == 0 {
			owner = f.speech
		}
		if !continuing || previousSpeech != owner {
			run++
		}
		continuing, previousSpeech = true, owner
		entries = append(entries, savedEntry{turn: voice.SeedTurn{Role: "assistant", Text: f.text, At: f.at}, run: run})
	}
	if s.heardText.Len() != 0 {
		entries = append(entries, savedEntry{turn: voice.SeedTurn{Role: "user", Text: s.heardText.String(), At: s.heardAt}})
	}
	slices.SortStableFunc(entries, func(a, b savedEntry) int { return a.turn.At.Compare(b.turn.At) })
	out := make([]voice.SeedTurn, 0, len(entries))
	lastRun := 0
	for _, e := range entries {
		if e.run != 0 && e.run == lastRun && len(out) > 0 {
			out[len(out)-1].Text += e.turn.Text
		} else {
			out = append(out, e.turn)
		}
		lastRun = e.run
	}
	return out
}

// Close ends the session within K1's 500 ms bound. Nothing of it plays once
// Close returns: it cuts the session's playback first (cutPlayback), which
// takes no lock of the session's or its speeches', before it asks the server
// to close, and returns at its deadline even if the rest of the teardown
// (finishLocked) is still under way.
func (s *session) Close() error {
	// The write, acknowledgement and teardown share this deadline, on the
	// session's clock. The remaining 100 ms of K1's 500 ms bound is for
	// scheduling and return.
	deadline := s.clock.Now().Add(closeWait)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	budget := s.clock.AfterFunc(closeWait, cancel)
	defer budget.Stop()
	s.cancel()
	s.cutPlayback()
	done := make(chan error, 1)
	go func() {
		var result error
		s.teardown.Do(func() {
			result = s.trySendCloseFor(min(100*time.Millisecond, deadline.Sub(s.clock.Now())))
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

// cutPlayback drops every sample of the session's speeches the Output still
// holds, wherever it is, and ends their playbacks (CancelPlaybacks): no
// speech of the session plays once it returns, but the frame the stream is
// writing, and another owner's playback on the speaker plays on. Their play
// loops stop by themselves: the session's context, cancelled first, ends
// their waits and fails their writes, as it does those of a speech begun
// since the list was read. It takes no lock of the session's or its
// speeches', only the Output's: whatever holds those locks, as a teardown or
// a hold does while it waits on the event queue, cannot keep Close past its
// bound. Fragments not yet decided are left to finishLocked, which decides
// them unknown: what the cut drops never settles (Playback.Settled).
func (s *session) cutPlayback() {
	s.start.Out.CancelPlaybacks(playbacksOf(s.playingNow())...)
}

// playbacksOf is the playbacks of speeches.
func playbacksOf(speeches []*speech) []*audio.Playback {
	playbacks := make([]*audio.Playback, len(speeches))
	for i, sp := range speeches {
		playbacks[i] = sp.playback
	}
	return playbacks
}

// outOfOutput reports whether none of sp's audio can be left on the Output:
// it can play nothing more (mayPlay), and the Output holds none of it
// (Playback.Holds).
func (s *session) outOfOutput(sp *speech) bool {
	return !sp.mayPlay() && !sp.playback.Holds()
}

// playingNow is the speeches playing lists.
func (s *session) playingNow() []*speech {
	if p := s.playing.Load(); p != nil {
		return *p
	}
	return nil
}

// setPlayingLocked lists speeches as playing. The caller holds mu, and no
// other holds speeches: Close reads the list without a lock.
func (s *session) setPlayingLocked(speeches []*speech) {
	s.playing.Store(&speeches)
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
	deadline := s.clock.Now().Add(timeout)
	expired := make(chan struct{})
	timer := s.clock.AfterFunc(timeout, func() { close(expired) })
	defer timer.Stop()
	select {
	case s.writer <- struct{}{}:
		defer func() { <-s.writer }()
	case <-expired:
		return fmt.Errorf("gptlive: waiting for socket writer: %w", context.DeadlineExceeded)
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return ErrClosed
	}
	// The socket's deadline is on the session's clock too: a test that runs
	// Close on its own clock gives the socket that clock.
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
	s.teardown.Do(func() { s.finishLocked(err) })
}

func (s *session) finishLocked(err error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	for f := range s.pendingDelivery {
		s.decideFragmentLocked(f, voice.OutcomeUnknown)
	}
	if g := s.gapWatch; g != nil {
		s.reportGapLocked(g)
	}
	clear(s.delegations)
	clear(s.responses)
	clear(s.calls)
	active := s.current
	s.current = nil
	// The close cuts the session's audio still to play, wherever the Output
	// holds it (CancelPlaybacks): the open speech's, and any a speech D1
	// closed left on the speaker. Another owner's playback plays on. It cuts
	// before it stops listing the speeches, so a Close that reads the list
	// (cutPlayback) finds the speeches or finds their audio cut. The context
	// ends first: a play loop whose write the cut fails then reports nothing
	// (playbackFailed).
	s.cancel()
	playing := s.playingNow()
	for _, sp := range playing {
		sp.stop()
	}
	s.start.Out.CancelPlaybacks(playbacksOf(playing)...)
	s.setPlayingLocked(nil)
	// It ends every speech still to end: its Output end, past the listener's
	// removal, will not come.
	now := time.Now()
	for _, sp := range s.speeches {
		sp.stop()
		sp.mu.Lock()
		started := sp.started
		sp.mu.Unlock()
		if started && !sp.ended {
			sp.ended = true
			s.emit(&voice.TalkEvent{Kind: voice.SpeechEnded, Speech: sp.id, At: now})
		}
	}
	clear(s.speeches)
	if active != nil {
		active.stop()
	}
	s.flushHeardLocked()
	s.mu.Unlock()
	_ = s.conn.Close()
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
