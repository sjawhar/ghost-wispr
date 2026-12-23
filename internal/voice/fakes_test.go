package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
)

// testWait bounds a wait for something a test is owed: an event, a call, a
// closed session, a fake's held gate. Each such wait returns as soon as the
// thing comes, so the bound only guards a hang, and it is the voice test
// servers' own (dgagenttest.Wait): a loaded host can hold the loop for
// seconds with nothing wrong.
const testWait = dgagenttest.Wait

var errFakeCancelled = errors.New("fake playback cancelled")

// fakeSpeaker is the speaker output: it records what each input plays and
// each Cancel, and reports speech on each input as audio.Output does.
type fakeSpeaker struct {
	mu        sync.Mutex
	writes    map[string]int       // frames written per input
	cancels   map[string]time.Time // last Cancel per input
	speaking  map[string]bool      // an input's speech is under way
	owners    map[string]any       // the owner of the playback that started an input's speech
	speeches  uint64               // speeches started so far, as audio.Output numbers them
	speech    map[string]uint64    // the number of an input's speech under way
	gen       map[string]int       // bumps on each Cancel, ending its playbacks
	finished  map[string]chan struct{}
	listeners map[int]func(audio.SpeechEvent)
	nextID    int
	began     chan string              // each Begin's input
	hold      map[string]chan struct{} // a Begin on this input waits until it closes
	// queued are the speech events not yet delivered, wake says some came,
	// and held, when set, holds the speaker's own delivery until it closes
	// (holdEvents): a FlushSpeech still delivers them. deliverMu keeps the
	// deliveries in order.
	queued    []audio.SpeechEvent
	wake      chan struct{}
	held      chan struct{}
	deliverMu sync.Mutex
	// cancelDelay holds each Cancel of an input back, as a late cancel does.
	cancelDelay map[string]time.Duration
	writePace   map[string]time.Duration // each Write on an input takes this long
	chimes      []*fakePlayback          // each playback begun on the chime input
	// drainsAtOnce makes a Drain on an input return at once, as if its
	// frames had played the moment they were queued: the chime input's
	// default, so a sound ends with its writes unless a test holds its tail
	// (holdDrain). Any other input drains at finish or Cancel.
	drainsAtOnce map[string]bool
	// barrier, set by a test, stops the speaker's own delivery once, as it
	// begins: before it takes deliverMu, reads the hold or takes the events.
	barrier *deliveryBarrier
}

// deliveryBarrier stops one delivery of the speaker's own: it closes entered,
// waits until release closes, and closes returned once that delivery has
// returned.
type deliveryBarrier struct {
	entered, release, returned chan struct{}
}

func newFakeSpeaker() *fakeSpeaker {
	s := &fakeSpeaker{
		writes:       map[string]int{},
		cancels:      map[string]time.Time{},
		speaking:     map[string]bool{},
		owners:       map[string]any{},
		gen:          map[string]int{},
		finished:     map[string]chan struct{}{},
		listeners:    map[int]func(audio.SpeechEvent){},
		began:        make(chan string, 64),
		wake:         make(chan struct{}, 1),
		drainsAtOnce: map[string]bool{audio.InputChime: true},
	}
	// Speech events reach listeners in order on a goroutine of the speaker's,
	// as audio.Output sends them: never inside Cancel or Write. While
	// holdEvents holds them, it delivers nothing; a FlushSpeech still does.
	go func() {
		for range s.wake {
			for !s.deliver(true) {
				s.mu.Lock()
				held := s.held
				s.mu.Unlock()
				if held != nil {
					<-held
				}
			}
		}
	}()
	return s
}

// FlushSpeech delivers every speech event queued so far, in order, on the
// caller's goroutine, as audio.Output's does, also while holdEvents holds
// the speaker's own delivery.
func (s *fakeSpeaker) FlushSpeech() { s.deliver(false) }

// deliver delivers every speech event queued so far, in order. With auto,
// the speaker's own delivery, it delivers nothing and reports false if
// holdEvents holds the events: the hold is read in the same step that takes
// the events, so none queued after holdEvents returned slips through.
func (s *fakeSpeaker) deliver(auto bool) bool {
	if auto {
		s.mu.Lock()
		b := s.barrier
		s.barrier = nil
		s.mu.Unlock()
		if b != nil {
			close(b.entered)
			<-b.release
			defer close(b.returned)
		}
	}
	s.deliverMu.Lock()
	defer s.deliverMu.Unlock()
	s.mu.Lock()
	if auto && s.held != nil {
		s.mu.Unlock()
		return false
	}
	events := s.queued
	s.queued = nil
	fns := make([]func(audio.SpeechEvent), 0, len(s.listeners))
	for _, fn := range s.listeners {
		fns = append(fns, fn)
	}
	s.mu.Unlock()
	for _, e := range events {
		for _, fn := range fns {
			fn(e)
		}
	}
	return true
}

// holdEvents holds the speaker's own delivery of speech events, as a busy
// machine can, until release is called; a FlushSpeech still delivers them.
func (s *fakeSpeaker) holdEvents() (release func()) {
	ch := make(chan struct{})
	s.mu.Lock()
	s.held = ch
	s.mu.Unlock()
	return sync.OnceFunc(func() {
		s.mu.Lock()
		s.held = nil
		s.mu.Unlock()
		close(ch)
	})
}

func (s *fakeSpeaker) Begin(input string, owner any) Playback {
	s.mu.Lock()
	hold := s.hold[input]
	s.mu.Unlock()
	if hold != nil {
		<-hold
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished[input] == nil {
		s.finished[input] = make(chan struct{})
	}
	select {
	case s.began <- input:
	default:
	}
	pb := &fakePlayback{s: s, input: input, owner: owner, gen: s.gen[input]}
	if input == audio.InputChime {
		s.chimes = append(s.chimes, pb)
	}
	return pb
}

// chimePlaybacks returns the playbacks begun on the chime input that wrote a
// frame, with their sound names and frame counts.
func (s *fakeSpeaker) chimePlaybacks() (names []string, frames []int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, pb := range s.chimes {
		if pb.first != nil {
			names = append(names, soundName(pb.first))
			frames = append(frames, pb.n)
		}
	}
	return names, frames
}

// soundsPlayed names each sound begun on the chime input that wrote a frame,
// in order, by its first frame.
func (s *fakeSpeaker) soundsPlayed() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	for _, pb := range s.chimes {
		if pb.first != nil {
			names = append(names, soundName(pb.first))
		}
	}
	return names
}

func soundName(first []byte) string {
	for name, pcm := range map[string][]byte{"wake": WakeChime(), "answer": AnswerChime(), "hand": HandChime(), "start": StartChime(), "error": ErrorChime()} {
		if len(pcm) >= len(first) && bytes.Equal(pcm[:len(first)], first) {
			return name
		}
	}
	return "unknown"
}

// holdBegins makes every Begin on input wait until release is called.
func (s *fakeSpeaker) holdBegins(input string) (release func()) {
	ch := make(chan struct{})
	s.mu.Lock()
	if s.hold == nil {
		s.hold = map[string]chan struct{}{}
	}
	s.hold[input] = ch
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		delete(s.hold, input)
		s.mu.Unlock()
		close(ch)
	}
}

// holdDrain makes a Drain on input wait for finish or Cancel, as the speaker
// does while the input's queued frames still play.
func (s *fakeSpeaker) holdDrain(input string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drainsAtOnce[input] = false
}

func (s *fakeSpeaker) Cancel(input string) {
	s.mu.Lock()
	delay := s.cancelDelay[input]
	s.mu.Unlock()
	time.Sleep(delay)
	s.mu.Lock()
	s.cancels[input] = time.Now()
	s.gen[input]++
	if ch := s.finished[input]; ch != nil {
		close(ch)
		s.finished[input] = nil
	}
	if s.speaking[input] {
		now := monoclock.Now()
		s.queueLocked(&audio.SpeechEvent{Input: input, Speech: s.speech[input], Started: false, At: now.Wall, AtMono: now.Mono, Cancelled: true, Owner: s.owners[input]})
	}
	s.speaking[input] = false
	delete(s.owners, input)
	s.mu.Unlock()
	s.signal()
}

func (s *fakeSpeaker) OnSpeech(fn func(audio.SpeechEvent)) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.nextID
	s.nextID++
	s.listeners[id] = fn
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.listeners, id)
	}
}

// emit queues a copy of e for the listeners.
func (s *fakeSpeaker) emit(e *audio.SpeechEvent) {
	s.mu.Lock()
	s.queueLocked(e)
	s.mu.Unlock()
	s.signal()
}

// queueLocked queues a copy of e under s.mu, in one step with the state
// change it reports, as audio.Output does; signal then wakes the delivery.
func (s *fakeSpeaker) queueLocked(e *audio.SpeechEvent) {
	s.queued = append(s.queued, *e)
}

func (s *fakeSpeaker) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// paceWrites makes every Write on input take d, as the device plays it.
func (s *fakeSpeaker) paceWrites(input string, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writePace == nil {
		s.writePace = map[string]time.Duration{}
	}
	s.writePace[input] = d
}

// delayCancels makes every Cancel of input wait d before it acts, as a cancel
// sent late from another goroutine does.
func (s *fakeSpeaker) delayCancels(input string, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancelDelay == nil {
		s.cancelDelay = map[string]time.Duration{}
	}
	s.cancelDelay[input] = d
}

// finish plays out what input holds: its playbacks drain, and its speech
// ends.
func (s *fakeSpeaker) finish(input string) {
	s.drain(input)
	s.endSpeech(input)
}

// drain lets input's playbacks drain, with its speech not yet ended: as
// audio.Output does, whose speech ends speechEndHold after its last audio.
func (s *fakeSpeaker) drain(input string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ch := s.finished[input]; ch != nil {
		close(ch)
		s.finished[input] = nil
	}
}

// endSpeech ends input's speech, if it was under way.
func (s *fakeSpeaker) endSpeech(input string) {
	s.mu.Lock()
	if s.speaking[input] {
		now := monoclock.Now()
		s.queueLocked(&audio.SpeechEvent{Input: input, Speech: s.speech[input], Started: false, At: now.Wall, AtMono: now.Mono, Owner: s.owners[input]})
	}
	s.speaking[input] = false
	delete(s.owners, input)
	s.mu.Unlock()
	s.signal()
}

func (s *fakeSpeaker) cancelledAt(input string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	at, ok := s.cancels[input]
	return at, ok
}

func (s *fakeSpeaker) written(input string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writes[input]
}

type fakePlayback struct {
	s     *fakeSpeaker
	input string
	owner any // Begin's owner
	gen   int
	first []byte // its first frame written
	n     int    // frames written
}

func (p *fakePlayback) Write(ctx context.Context, frame []byte, format audio.AudioFormat) error {
	s := p.s
	s.mu.Lock()
	pace := s.writePace[p.input]
	s.mu.Unlock()
	time.Sleep(pace)
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	if s.gen[p.input] != p.gen {
		s.mu.Unlock()
		return errFakeCancelled
	}
	s.writes[p.input]++
	p.n++
	if p.first == nil {
		p.first = append([]byte(nil), frame...)
	}
	if s.finished[p.input] == nil {
		s.finished[p.input] = make(chan struct{})
	}
	if !s.speaking[p.input] {
		s.owners[p.input] = p.owner // the speech is this playback's owner's, as audio.Output's is
		if s.speech == nil {
			s.speech = make(map[string]uint64)
		}
		s.speeches++
		s.speech[p.input] = s.speeches
		now := monoclock.Now()
		s.queueLocked(&audio.SpeechEvent{Input: p.input, Speech: s.speech[p.input], Started: true, At: now.Wall, AtMono: now.Mono, Owner: p.owner})
	}
	s.speaking[p.input] = true
	s.mu.Unlock()
	s.signal()
	return nil
}

func (p *fakePlayback) Drain(ctx context.Context) error {
	s := p.s
	s.mu.Lock()
	if s.gen[p.input] != p.gen {
		s.mu.Unlock()
		return errFakeCancelled
	}
	if s.drainsAtOnce[p.input] {
		s.mu.Unlock()
		return nil
	}
	ch := s.finished[p.input]
	s.mu.Unlock()
	if ch == nil {
		return nil
	}
	select {
	case <-ch:
	case <-ctx.Done():
		return ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gen[p.input] != p.gen {
		return errFakeCancelled
	}
	return nil
}

// fakeVoice opens fakeSessions that play each Say on the exchange's Out.
type fakeVoice struct {
	mu       sync.Mutex
	sessions []*fakeSession
	opened   chan *fakeSession
	openErr  error
	sayErr   error  // every Say of a session opened while set fails with it
	onOpen   func() // runs at the start of each Open, when set
}

func newFakeVoice() *fakeVoice { return &fakeVoice{opened: make(chan *fakeSession, 16)} }

// Engine names the fake voice for the question log (NamedEngine).
func (*fakeVoice) Engine() string { return "fake" }

func (v *fakeVoice) failOpens(err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.openErr = err
}

func (v *fakeVoice) Open(ctx context.Context, x *Exchange) (SupervisedSession, error) {
	v.mu.Lock()
	err, onOpen := v.openErr, v.onOpen
	v.mu.Unlock()
	if onOpen != nil {
		onOpen()
	}
	if err != nil {
		return nil, err
	}
	v.mu.Lock()
	s := &fakeSession{x: *x, events: make(chan Event, 64), said: make(chan string, 16), sayErr: v.sayErr}
	v.sessions = append(v.sessions, s)
	v.mu.Unlock()
	v.opened <- s
	return s, nil
}

func (v *fakeVoice) failSays(err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sayErr = err
}

type fakeSession struct {
	x      Exchange
	events chan Event
	said   chan string

	mu          sync.Mutex
	interrupted time.Time
	closedAt    time.Time
	closed      bool
	eventsDone  bool
	says        []string
	modes       []SayMode
	sayErr      error
	// endLate is how long after the speaker has played a speech the
	// session reports its end (EventSpeechEnded), as a vendor's own report
	// can trail the speaker's.
	endLate time.Duration
}

func (s *fakeSession) Say(ctx context.Context, text string, mode SayMode) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("session closed")
	}
	if s.sayErr != nil {
		s.mu.Unlock()
		return s.sayErr
	}
	s.says = append(s.says, text)
	s.modes = append(s.modes, mode)
	endLate := s.endLate
	s.mu.Unlock()
	s.send(EventAgentText, text)
	pb := s.x.Out.Begin()
	if err := pb.Write(ctx, make([]byte, 960), audio.AudioFormat{SampleRate: 24000, Channels: 1, Encoding: audio.EncodingPCM16}); err != nil {
		return err
	}
	s.send(EventSpeechStarted, "")
	s.said <- text
	go func() {
		_ = pb.Drain(context.Background())
		time.Sleep(endLate)
		s.send(EventSpeechEnded, "")
	}()
	return nil
}

func (s *fakeSession) send(kind EventKind, text string) {
	e := Event{Kind: kind, Text: text}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.eventsDone {
		return
	}
	select {
	case s.events <- e:
	default:
	}
}

func (s *fakeSession) Deliver(context.Context, string, json.RawMessage) error { return nil }

func (s *fakeSession) Interrupt() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.interrupted.IsZero() {
		s.interrupted = time.Now()
	}
}

func (s *fakeSession) Events() <-chan Event { return s.events }

func (s *fakeSession) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		s.closedAt = time.Now()
		s.endEventsLocked()
	}
	return nil
}

func (s *fakeSession) endEventsLocked() {
	if !s.eventsDone {
		s.eventsDone = true
		close(s.events)
	}
}

// fail reports a failure, as a vendor whose connection dropped does.
func (s *fakeSession) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.eventsDone {
		s.events <- Event{Kind: EventErr, Err: err}
	}
}

// die ends the session's events with no Close, as a voice that ended by
// itself does.
func (s *fakeSession) die() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endEventsLocked()
}

func (s *fakeSession) state() (interrupted, closedAt time.Time, closed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.interrupted, s.closedAt, s.closed
}

// saysCopy returns the texts the session was asked to say, in order.
func (s *fakeSession) saysCopy() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.says...)
}

// fakeConcierge answers each turn with its lines, or holds the turn until
// its context ends when hold is set.
type fakeConcierge struct {
	lines   []string
	hold    bool
	answers chan PendingAnswer

	mu        sync.Mutex
	turns     []string
	exchanges []Exchange
	cancelled chan time.Time
	spoken    []string
	asked     chan string
	heard     []heardCall
	// answerErr is what each Answer returns once its lines are said.
	answerErr  error
	neverMinds []string
	// working is how many working questions NeverMind has to cancel.
	working int
	// neverMindErr is what each NeverMind fails with; neverMindHold, when
	// set, makes each NeverMind wait for a value on it before it answers.
	neverMindErr  error
	neverMindHold chan struct{}
	// acks are said in Ack mode before the lines, which wait for afterAcks
	// when it is set.
	acks      []string
	afterAcks chan struct{}
	// ackMode, when set, is the mode the acks are said in (Ack else).
	ackMode SayMode
	// afterLines, when set, holds Answer's return, after its lines are
	// said, until it is closed.
	afterLines chan struct{}
	// toolsUnreachable makes every tool answer as with Dispatch out of reach.
	toolsUnreachable bool
	// turnErrs, when set, is what Answer returns for each turn it holds,
	// saying nothing, as the Concierge does for side talk.
	turnErrs map[string]error
	// outcome and issueKey are set on each exchange once its lines are
	// said, as the Concierge sets Exchange.Outcome and IssueKey.
	outcome  QuestionOutcome
	issueKey string
}

func (c *fakeConcierge) Heard(ctx context.Context, x *Exchange, words string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.heard = append(c.heard, heardCall{ctx: ctx, x: *x, words: words})
}

func (c *fakeConcierge) heardCalls() []heardCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]heardCall(nil), c.heard...)
}

func newFakeConcierge(lines ...string) *fakeConcierge {
	return &fakeConcierge{lines: lines, answers: make(chan PendingAnswer, 8), cancelled: make(chan time.Time, 8), asked: make(chan string, 8)}
}

func (c *fakeConcierge) Tools(x *Exchange) SupervisedTools {
	return fakeTools{unreachable: c.toolsUnreachable}
}

func (c *fakeConcierge) Answer(ctx context.Context, x *Exchange, turn string, say SayFunc) error {
	c.mu.Lock()
	c.turns = append(c.turns, turn)
	c.exchanges = append(c.exchanges, *x)
	c.mu.Unlock()
	c.asked <- turn
	c.mu.Lock()
	turnErr, saysNothing := c.turnErrs[turn]
	c.mu.Unlock()
	if saysNothing {
		return turnErr
	}
	for _, a := range c.acks {
		mode := Ack
		if c.ackMode != 0 {
			mode = c.ackMode
		}
		if err := say(ctx, a, mode); err != nil {
			return err
		}
	}
	if c.afterAcks != nil {
		select {
		case <-c.afterAcks:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for _, l := range c.lines {
		if err := say(ctx, l, Fact); err != nil {
			c.cancelled <- time.Now()
			return err
		}
	}
	c.mu.Lock()
	x.Outcome, x.IssueKey = c.outcome, c.issueKey
	c.mu.Unlock()
	if c.afterLines != nil {
		select {
		case <-c.afterLines:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	c.mu.Lock()
	hold := c.hold
	c.mu.Unlock()
	if hold {
		<-ctx.Done()
		c.cancelled <- time.Now()
		return ctx.Err()
	}
	return c.answerErr
}

// setHold sets hold while answers may run.
func (c *fakeConcierge) setHold(on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hold = on
}

func (c *fakeConcierge) Answers() <-chan PendingAnswer { return c.answers }

func (c *fakeConcierge) Spoken(ctx context.Context, taskID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.spoken = append(c.spoken, taskID)
	return nil
}

func (c *fakeConcierge) QuestionsAsked() uint64 { return 0 }

func (c *fakeConcierge) NeverMind(ctx context.Context, sessionID string, _ uint64) (bool, error) {
	c.mu.Lock()
	c.neverMinds = append(c.neverMinds, sessionID)
	hold := c.neverMindHold
	c.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.neverMindErr != nil {
		return false, c.neverMindErr
	}
	if c.working == 0 {
		return false, nil
	}
	c.working--
	return true, nil
}

func (c *fakeConcierge) neverMindCalls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.neverMinds...)
}

func (c *fakeConcierge) spokenIDs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.spoken...)
}

// fakeTools answers every tool with {}, or, with unreachable set, as the
// Concierge answers when Dispatch is out of reach: its result and an error
// that wraps ErrUnreachable.
type fakeTools struct{ unreachable bool }

func (t fakeTools) Run(context.Context, ToolCall) (json.RawMessage, error) {
	if t.unreachable {
		return json.RawMessage(`{"error":"I cannot reach Dispatch yet."}`), fmt.Errorf("concierge: %w", ErrUnreachable)
	}
	return json.RawMessage(`{}`), nil
}

// events records the /ws notifications.
type events struct {
	mu   sync.Mutex
	list []string
	ch   chan string
}

func newEvents() *events { return &events{ch: make(chan string, 64)} }

func (e *events) notify(kind, sessionID string) {
	e.mu.Lock()
	e.list = append(e.list, kind+":"+sessionID)
	e.mu.Unlock()
	e.ch <- kind + ":" + sessionID
}

func (e *events) all() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.list...)
}

// rig is a Supervisor wired to fakes, recording on a gate that is open with
// closings count 0.
type rig struct {
	t         *testing.T
	s         *Supervisor
	speaker   *fakeSpeaker
	voice     *fakeVoice
	concierge *fakeConcierge
	events    *events
	tap       *Tap

	mu         sync.Mutex
	red        bool
	enabled    bool
	voiceErr   error // the next exchanges' voice cannot be built
	closings   int
	session    string            // the current settled session, "" for none
	sessionSeq uint64            // settled session starts so far
	starts     map[uint64]string // each settled start's id, by sequence number
	start      float64           // the next transcript's socket time
	timings    []string
	timingAt   map[string]time.Time
	timingMono map[string]int64
	lines      []timingLine
}

// timingLine is one timing event as the Supervisor reported it.
type timingLine struct {
	event, sessionID string
	at               monoclock.Stamp
	kv               []any
}

func newRig(t *testing.T, c *fakeConcierge) *rig {
	t.Helper()
	return newRigWith(t, c, nil)
}

// newRigWith is newRig with change applied to the Supervisor's config.
func newRigWith(t *testing.T, c *fakeConcierge, change func(*SupervisorConfig, *rig)) *rig {
	t.Helper()
	r := &rig{t: t, speaker: newFakeSpeaker(), voice: newFakeVoice(), concierge: c, events: newEvents(), tap: NewTap(), red: true, enabled: true, session: "sess-1", sessionSeq: 1, starts: map[uint64]string{1: "sess-1"}}
	cfg := &SupervisorConfig{
		Voice: func() (SupervisedVoice, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.voiceErr != nil {
				return nil, r.voiceErr
			}
			return r.voice, nil
		},
		Concierge:   c,
		Speaker:     r.speaker,
		WakePhrases: []string{"Wispr", "Ghost Wispr"},
		Session: func() string {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.session
		},
		SessionMark: func() (string, uint64) {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.session, r.sessionSeq
		},
		SessionOfStart: func(seq uint64) string {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.starts[seq]
		},
		Red: func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.red
		},
		Enabled: func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.enabled
		},
		Notify:       r.events.notify,
		Tap:          r.tap,
		TurnWait:     300 * time.Millisecond,
		SilenceWait:  200 * time.Millisecond,
		SoundGap:     100 * time.Millisecond,
		FollowUpWait: 200 * time.Millisecond,
		ReplayWindow: 300 * time.Millisecond,
		Timing:       r.timing,
		Logf:         t.Logf,
	}
	if change != nil {
		change(cfg, r)
	}
	r.s = NewSupervisor(cfg)
	t.Cleanup(r.s.Close)
	return r
}

// timing records the Supervisor's timing events, and when each said it was,
// on both clocks.
func (r *rig) timing(event, sessionID string, at monoclock.Stamp, kv ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.timings = append(r.timings, event)
	r.lines = append(r.lines, timingLine{event: event, sessionID: sessionID, at: at, kv: kv})
	if r.timingAt == nil {
		r.timingAt, r.timingMono = map[string]time.Time{}, map[string]int64{}
	}
	if _, ok := r.timingAt[event]; !ok {
		r.timingAt[event], r.timingMono[event] = at.Wall, at.Mono
	}
}

// timingLines is every timing event reported so far, in order, once the
// Supervisor's journal has written them.
func (r *rig) timingLines() []timingLine {
	flushJournal(r.t)
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]timingLine(nil), r.lines...)
}

// setSession ends the current session when id is "", or else settles a new
// session start, id, as the session manager does, without running the
// session-started hook: the hook comes late, or never.
func (r *rig) setSession(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.session = id
	if id != "" {
		r.sessionSeq++
		r.starts[r.sessionSeq] = id
	}
}

// startSession settles a new session start, id, and runs the session-started
// hook for it at once, as the manager does: it returns the start's sequence.
func (r *rig) startSession(id string) uint64 {
	r.setSession(id)
	r.mu.Lock()
	seq := r.sessionSeq
	r.mu.Unlock()
	r.s.SessionStarted(id, seq)
	return seq
}

// timingMonoOf is timing event's first CLOCK_MONOTONIC reading, 0 if it did
// not come.
func (r *rig) timingMonoOf(event string) int64 {
	flushJournal(r.t)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.timingMono[event]
}

// timingOf is when timing event first said it was, zero if it did not come.
func (r *rig) timingOf(event string) time.Time {
	flushJournal(r.t)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.timingAt[event]
}

func (r *rig) timingEvents() []string {
	flushJournal(r.t)
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.timings...)
}

func (r *rig) setEnabled(on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.enabled = on
}

func (r *rig) setRed(red bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.red = red
}

// closeGate closes the capture gate, as a pause or a light hold does.
func (r *rig) closeGate() {
	r.mu.Lock()
	r.closings++
	n := r.closings
	r.mu.Unlock()
	r.s.GateClosed(n)
}

// heard feeds a transcript of text, words 0.2 s apart, as Deepgram sends it:
// interim results and the final of one segment share their words' times, and
// the next segment starts later.
func (r *rig) heard(text string, final, speechFinal bool) {
	r.t.Helper()
	r.mu.Lock()
	closings := r.closings
	start := r.start
	if final {
		r.start += 5
	}
	r.mu.Unlock()
	tr := transcriptOf(text, start, final, speechFinal, closings)
	r.s.OnTranscript(&tr)
}

func transcriptOf(text string, start float64, final, speechFinal bool, closings int) Transcript {
	now := monoclock.Now()
	t := Transcript{Text: text, IsFinal: final, SpeechFinal: speechFinal, Closings: closings, GateOpen: true, At: now.Wall, Mono: now.Mono}
	for i, w := range strings.Fields(text) {
		ws := start + 0.2*float64(i)
		t.Words = append(t.Words, Word{Text: w, Speaker: 0, Start: ws, End: ws + 0.15})
	}
	return t
}

// ask opens an exchange with a question, and waits for the Concierge to get
// the turn.
func (r *rig) ask(question string) *fakeSession {
	r.t.Helper()
	r.heard("Wispr, "+question, true, true)
	s := r.waitSession()
	r.waitTurn()
	return s
}

// waitSession returns the next session the fake voice opened, once the
// Supervisor has taken it: the fake publishes it before its Open returns, and
// the Supervisor installs it only after, so a test that runs a tool at once
// would find no voice open (Sol's review of #133 at 99f652f).
func (r *rig) waitSession() *fakeSession {
	r.t.Helper()
	var s *fakeSession
	select {
	case s = <-r.voice.opened:
	case <-time.After(testWait):
		r.t.Fatal("no voice session opened")
		return nil
	}
	r.s.mu.Lock()
	ex := r.s.ex
	r.s.mu.Unlock()
	if ex != nil {
		select {
		case <-ex.opened:
		case <-time.After(testWait):
			r.t.Fatal("the Supervisor did not finish opening the voice")
		}
	}
	return s
}

func (r *rig) waitTurn() string {
	r.t.Helper()
	select {
	case turn := <-r.concierge.asked:
		return turn
	case <-time.After(testWait):
		r.t.Fatal("the Concierge got no turn")
		return ""
	}
}

// waitSpeaking waits until the Supervisor has heard that the voice input
// speaks: speech events reach it on the speaker's goroutine, after the write.
func (r *rig) waitSpeaking() {
	r.t.Helper()
	eventually(r.t, "the voice input speaking", func() bool {
		r.s.mu.Lock()
		defer r.s.mu.Unlock()
		return r.s.voiceSpeaking
	})
}

func (r *rig) waitEvent(want string) {
	r.t.Helper()
	deadline := time.After(testWait)
	for {
		select {
		case got := <-r.events.ch:
			if got == want {
				return
			}
		case <-deadline:
			r.t.Fatalf("no event %q; events %v", want, r.events.all())
		}
	}
}

func waitSaid(t *testing.T, s *fakeSession) string {
	t.Helper()
	select {
	case text := <-s.said:
		return text
	case <-time.After(testWait):
		t.Fatal("the voice said nothing")
		return ""
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// never fails if cond becomes true within d.
func never(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			t.Fatalf("%s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestHoldEventsStopsTheFakeSpeakersOwnDelivery fails if the fake speaker's
// own delivery hands out an event queued after holdEvents returned, when that
// delivery had begun just before: it read the hold, found none, and was then
// held up before it took the events (Sol's review of #133 at 4b7f919). Tests
// that hold events to stand for a slow delivery then lost that state. The
// delivery is stopped by a barrier as it begins, which the test observes, so
// the order needs no sleep (Sol's review of #133 at aaa8e0f found a sleep
// that let a late delivery pass); a FlushSpeech still delivers the held
// event.
func TestHoldEventsStopsTheFakeSpeakersOwnDelivery(t *testing.T) {
	runParallel(t)
	s := newFakeSpeaker()
	var mu sync.Mutex
	var got []string
	defer s.OnSpeech(func(e audio.SpeechEvent) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, e.Input)
	})()
	delivered := func(input string) bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Contains(got, input)
	}
	b := &deliveryBarrier{entered: make(chan struct{}), release: make(chan struct{}), returned: make(chan struct{})}
	letGo := sync.OnceFunc(func() { close(b.release) })
	t.Cleanup(letGo)
	s.mu.Lock()
	s.barrier = b
	s.mu.Unlock()
	s.emit(&audio.SpeechEvent{Input: "before", Started: true})
	select {
	case <-b.entered: // the speaker's own delivery has begun
	case <-time.After(testWait):
		t.Fatal("control: the speaker's own delivery never began")
	}
	release := s.holdEvents()
	defer release()
	s.emit(&audio.SpeechEvent{Input: "after", Started: true})
	letGo()
	select {
	case <-b.returned:
	case <-time.After(testWait):
		t.Fatal("control: the speaker's own delivery never returned")
	}
	if delivered("after") {
		t.Fatal("the speaker's own delivery handed out an event queued during the hold")
	}
	s.FlushSpeech()
	if !delivered("after") {
		t.Fatal("control: FlushSpeech did not deliver the held event")
	}
}

// TestAHoldAfterTheDeliveryWaitsOnItsLockHoldsTheEvent fails if the fake
// speaker's own delivery, already past its barrier and waiting on deliverMu
// when holdEvents is called, then hands out an event queued during the hold:
// a delivery that read the hold before waiting on the lock still held its
// stale answer (Sol's review of #133 at 4238ad3 found the barrier test alone
// blind to that order). The test waits until the delivery's goroutine is
// seen blocked in deliver on a mutex; a stack that never shows it is a
// failed control, not a pass. It reads the whole dump of every goroutine
// (allStacks): the dump passed a 1 MiB buffer in a -count=20 run of the
// package, and the test failed as cut short.
func TestAHoldAfterTheDeliveryWaitsOnItsLockHoldsTheEvent(t *testing.T) {
	s := newFakeSpeaker()
	var mu sync.Mutex
	after := false
	defer s.OnSpeech(func(e audio.SpeechEvent) {
		mu.Lock()
		defer mu.Unlock()
		if e.Input == "after" {
			after = true
		}
	})()
	delivered := func() bool { mu.Lock(); defer mu.Unlock(); return after }
	b := &deliveryBarrier{entered: make(chan struct{}), release: make(chan struct{}), returned: make(chan struct{})}
	letGo := sync.OnceFunc(func() { close(b.release) })
	t.Cleanup(letGo)
	s.mu.Lock()
	s.barrier = b
	s.mu.Unlock()
	s.deliverMu.Lock()
	unlock := sync.OnceFunc(s.deliverMu.Unlock)
	t.Cleanup(unlock)
	s.emit(&audio.SpeechEvent{Input: "before", Started: true})
	select {
	case <-b.entered:
	case <-time.After(testWait):
		t.Fatal("control: the speaker's own delivery never began")
	}
	letGo()
	eventually(t, "the speaker's own delivery to wait on deliverMu", func() bool {
		for _, g := range strings.Split(allStacks(), "\n\n") {
			if strings.Contains(g, "(*fakeSpeaker).deliver(") && strings.Contains(g, "SemacquireMutex") {
				return true
			}
		}
		return false
	})
	release := s.holdEvents()
	defer release()
	s.emit(&audio.SpeechEvent{Input: "after", Started: true})
	unlock()
	select {
	case <-b.returned:
	case <-time.After(testWait):
		t.Fatal("control: the speaker's own delivery never returned")
	}
	if delivered() {
		t.Fatal("the speaker's own delivery handed out an event queued during the hold")
	}
	s.FlushSpeech()
	if !delivered() {
		t.Fatal("control: FlushSpeech did not deliver the held event")
	}
}

// allStacks is the stack of every goroutine, whole: runtime.Stack cuts the
// dump at its buffer's end, so a dump that fills it is read again into one
// twice as large.
func allStacks() string {
	buf := make([]byte, 1<<20)
	for {
		if n := runtime.Stack(buf, true); n < len(buf) {
			return string(buf[:n])
		}
		buf = make([]byte, 2*len(buf))
	}
}
