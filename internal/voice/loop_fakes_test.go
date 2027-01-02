package voice

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
	"github.com/sjawhar/ghost-wispr/internal/meeting"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// A broken claim of the manager's stream panics in the loop's tests: an
// epoch decided twice, or an owner whose decision is no longer kept.
func init() { ownerFaultPanics = true }

// The loop's tests run against these fakes and a test clock: a fake Voice
// whose conversations record what the loop asks of them, a fake function set,
// a fake voice record, the real Tap and a real audio.Output on a paced fake
// device.

// testWait bounds a wait for something a test is owed: an event, a call, a
// closed session, a fake's held gate. Each such wait returns as soon as the
// thing comes, so the bound only guards a hang: a loaded host can hold the
// loop for seconds with nothing wrong.
const testWait = 60 * time.Second

// eventually fails if cond does not become true within testWait.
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

// waitFor fails if ch does not close within testWait.
func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(testWait):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// timingLine is one timing event as the loop reported it.
type timingLine struct {
	event, sessionID string
	at               monoclock.Stamp
	kv               []any
}

// pacedDeviceHeld is how much audio the paced device holds: the speaker's
// ALSA buffer (audio.OpenSpeakerStream), eight periods of 10 ms.
const pacedDeviceHeld = 80 * time.Millisecond

// pacedDevice takes each frame as fast as a 48 kHz device plays it, on the
// device's clock, which runs from its first frame whatever the writer's pace:
// a write returns once the device has played its frame, and one that comes
// late, by no more than the device holds, finds its frame due and returns at
// once, as the device played on from what it held. A write later than that
// finds the device run dry, and the device plays on from it. A sleep of a
// frame's time after each write instead lost each write's lateness: under
// load the speaker played at a third to a half of its speed, and an answer
// queued behind a speech's 2 s quiet tail started seconds late.
type pacedDevice struct {
	next time.Time // when the device plays the next frame written
}

func (d *pacedDevice) Write(frame []int16) error {
	if now := time.Now(); now.Sub(d.next) > pacedDeviceHeld {
		d.next = now
	}
	d.next = d.next.Add(time.Duration(len(frame)) * time.Second / 48000)
	time.Sleep(time.Until(d.next))
	return nil
}
func (*pacedDevice) Drop() (int, error) { return 0, nil }
func (*pacedDevice) Close() error       { return nil }

// fakeWaitingLight records each On and Off of LED 2.
type fakeWaitingLight struct {
	mu    sync.Mutex
	calls []string
}

func (l *fakeWaitingLight) On()  { l.record("on") }
func (l *fakeWaitingLight) Off() { l.record("off") }

func (l *fakeWaitingLight) record(call string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, call)
}

// lit reports whether the light's last call was On.
func (l *fakeWaitingLight) lit() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.calls) > 0 && l.calls[len(l.calls)-1] == "on"
}

func (l *fakeWaitingLight) callsCopy() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.calls)
}

// loopBase is the test clock's start.
var loopBase = time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

// fakeTalkVoice opens fakeTalks.
type fakeTalkVoice struct {
	engine string
	keeps  bool

	mu       sync.Mutex
	openErr  error
	lingers  bool          // conversations' events outlive Close until endEvents
	readGate chan struct{} // conversations read Start.Audio only once it closes; nil reads at once
	// openGate, while set, makes each Open wait for it to close or for its
	// context to end, which it returns.
	openGate  chan struct{}
	openCalls int
	openEnded chan openEnd // each gated Open's end
	talks     []*fakeTalk
	opened    chan *fakeTalk
}

// openEnd is how a gated Open ended.
type openEnd struct {
	err error
	at  time.Time // time.Now: the bubble's clock in a bubble, the wall clock outside one
}

func newFakeTalkVoice(keeps bool) *fakeTalkVoice {
	engine := config.VoiceEngineDGAgent
	if keeps {
		engine = config.VoiceEngineGPTLive
	}
	return &fakeTalkVoice{engine: engine, keeps: keeps, opened: make(chan *fakeTalk, 16), openEnded: make(chan openEnd, 8)}
}

func (v *fakeTalkVoice) Engine() string     { return v.engine }
func (v *fakeTalkVoice) KeepsSession() bool { return v.keeps }

func (v *fakeTalkVoice) Open(ctx context.Context, s *Start) (Conversation, error) {
	v.mu.Lock()
	v.openCalls++
	gate := v.openGate
	if err := v.openErr; err != nil {
		v.mu.Unlock()
		return nil, err
	}
	v.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			v.openEnded <- openEnd{err: ctx.Err(), at: time.Now()}
			return nil, ctx.Err()
		}
		v.openEnded <- openEnd{at: time.Now()}
	}
	v.mu.Lock()
	c := newFakeTalk(s, v.lingers, v.readGate)
	v.talks = append(v.talks, c)
	v.mu.Unlock()
	v.opened <- c
	return c, nil
}

// calls is how many times Open was called.
func (v *fakeTalkVoice) calls() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.openCalls
}

type fakeAnswer struct {
	callID string
	result tools.Result
}

// fakeTalk is a Conversation that records each call the loop makes of it.
// Its events channel is unbuffered, so a send returns once the loop's reader
// took the event; a zero TalkEvent (barrier) returns once the loop handled
// every event before it.
type fakeTalk struct {
	start   *Start
	events  chan TalkEvent
	stop    chan struct{} // closed once its events end
	sendMu  sync.RWMutex
	endOnce sync.Once
	lingers bool

	mu           sync.Mutex
	mutes        []bool
	contexts     []string
	contextError string
	answers      []fakeAnswer // every Answer the loop began, those turned down too
	delivered    []fakeAnswer // answers completed without cancellation
	calls        map[string]*fakeCall
	held         bool
	holds        []bool
	pending      int
	saved        []SeedTurn
	closed       bool
	closedAt     time.Time // time.Now: the bubble's clock in a bubble, the wall clock outside one
	frames       []audio.Frame
	audioEnded   bool
	played       []string
	dropped      []string
	speech       uint64
	fragment     uint64
	speaking     chan struct{} // closed to end play's tone
	answerGate   chan struct{} // while set, each Answer waits for it to close
	answering    chan struct{} // gets a value as each gated Answer begins to wait
	answerDone   chan struct{} // when set, gets a value after each Answer that was not turned down returns
	unmuteGate   chan struct{} // while set, each Mute(false) waits for it to close
	closeGate    chan struct{} // while set, Close waits for it to close
	contextGate  chan struct{} // while set, each Context waits for it to close, its text taken
	pendingGate  chan struct{} // the next Pending takes it, and waits for it to close
	askedPending chan struct{} // closed once that Pending waits
}

// fakeCall is the answer of one call the voice made. As both voices do
// (gptlive's and dgagent's session.Answer), a call takes no other answer
// while one is under way or once one was delivered; a failed one leaves it
// open. A call the voice makes again with its ID is a new one.
type fakeCall struct{ answering, answered bool }

// callLocked is call id's answer state. The caller holds c.mu.
func (c *fakeTalk) callLocked(id string) *fakeCall {
	if c.calls[id] == nil {
		c.calls[id] = &fakeCall{}
	}
	return c.calls[id]
}

func newFakeTalk(s *Start, lingers bool, gate chan struct{}) *fakeTalk {
	c := &fakeTalk{start: s, events: make(chan TalkEvent), stop: make(chan struct{}), lingers: lingers, calls: map[string]*fakeCall{}}
	go func() {
		if gate != nil {
			<-gate
		}
		for f := range s.Audio {
			c.mu.Lock()
			c.frames = append(c.frames, f)
			c.mu.Unlock()
		}
		c.mu.Lock()
		c.audioEnded = true
		c.mu.Unlock()
	}()
	return c
}

func (c *fakeTalk) Mute(muted bool) error {
	c.mu.Lock()
	gate := c.unmuteGate
	c.mu.Unlock()
	if gate != nil && !muted {
		select {
		case <-gate:
		case <-time.After(testWait):
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mutes = append(c.mutes, muted)
	return nil
}

// gate returns a gate for a fake's wait, set by set, and its release.
func (c *fakeTalk) gate(set func(chan struct{})) (release func()) {
	g := make(chan struct{})
	c.mu.Lock()
	set(g)
	c.mu.Unlock()
	return sync.OnceFunc(func() { close(g) })
}

func (c *fakeTalk) Context(_ context.Context, text string) error {
	c.mu.Lock()
	gate := c.contextGate
	defer func() { // once c.mu is free
		if gate != nil {
			select {
			case <-gate:
			case <-time.After(testWait):
			}
		}
	}()
	defer c.mu.Unlock()
	c.contexts = append(c.contexts, text)
	if c.contextError != "" && strings.Contains(text, c.contextError) {
		c.contextError = ""
		return fmt.Errorf("injected context failure")
	}
	return nil
}

// Answer turns down an answer to a call whose answer is under way or was
// delivered (fakeCall). An answer stays under way until Answer returns, after
// its value on answerDone.
func (c *fakeTalk) Answer(ctx context.Context, callID string, r tools.Result) error {
	c.mu.Lock()
	c.answers = append(c.answers, fakeAnswer{callID: callID, result: r})
	call := c.callLocked(callID)
	if call.answering || call.answered {
		c.mu.Unlock()
		return fmt.Errorf("call %s is already answered", callID)
	}
	call.answering = true
	gate, answering, done := c.answerGate, c.answering, c.answerDone
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		call.answering = false
		c.mu.Unlock()
	}()
	if done != nil {
		defer func() { done <- struct{}{} }()
	}
	if gate != nil {
		answering <- struct{}{}
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.delivered = append(c.delivered, fakeAnswer{callID: callID, result: r})
	call.answered = true
	c.mu.Unlock()
	return nil
}

func (c *fakeTalk) deliveredAnswersNow() []fakeAnswer {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.delivered)
}

func (c *fakeTalk) waitAnswerDone(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	done := c.answerDone
	c.mu.Unlock()
	select {
	case <-done:
	case <-time.After(testWait):
		t.Fatal("the in-flight Answer did not return")
	}
}

// blockAnswers makes each Answer wait until the returned release.
func (c *fakeTalk) blockAnswers() (release func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.answerGate, c.answering = make(chan struct{}), make(chan struct{}, 8)
	return sync.OnceFunc(func() { close(c.answerGate) })
}

// waitAnswering waits until an Answer is waiting on blockAnswers' gate.
func (c *fakeTalk) waitAnswering(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	answering := c.answering
	c.mu.Unlock()
	select {
	case <-answering:
	case <-time.After(testWait):
		t.Fatal("no Answer reached the voice")
	}
}

func (c *fakeTalk) HoldAudio(hold bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.held = hold
	c.holds = append(c.holds, hold)
}

func (c *fakeTalk) Events() <-chan TalkEvent { return c.events }

func (c *fakeTalk) Pending() int {
	c.mu.Lock()
	gate, asked := c.pendingGate, c.askedPending
	c.pendingGate, c.askedPending = nil, nil
	c.mu.Unlock()
	if gate != nil {
		close(asked)
		<-gate
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pending
}

func (c *fakeTalk) Saved() []SeedTurn {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.saved)
}

func (c *fakeTalk) Close() error {
	c.mu.Lock()
	gate := c.closeGate
	c.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-time.After(testWait):
		}
	}
	c.mu.Lock()
	if !c.closed {
		c.closed, c.closedAt = true, time.Now()
	}
	c.mu.Unlock()
	if !c.lingers {
		c.endEvents()
	}
	return nil
}

// endEvents ends the conversation's events, as a vendor's socket does.
func (c *fakeTalk) endEvents() {
	c.endOnce.Do(func() {
		close(c.stop)
		c.sendMu.Lock()
		close(c.events)
		c.sendMu.Unlock()
	})
}

// send hands e to the loop's reader and returns once the loop handled it, so
// a test's next step (a clock advance) cannot run before it: it reports
// whether the loop took e.
//
//nolint:gocritic // hugeParam: the events channel carries TalkEvent by value.
func (c *fakeTalk) send(e TalkEvent) bool {
	auto := e.Kind == Said && e.Fragment == ""
	outcome := OutcomeConfirmed
	if auto {
		c.mu.Lock()
		c.fragment++
		e.Fragment = fmt.Sprintf("fake-%d", c.fragment)
		if c.held {
			outcome = OutcomeHeld
		}
		c.mu.Unlock()
	}
	if !c.deliver(e) {
		return false
	}
	if auto && !c.deliver(TalkEvent{Kind: Delivered, Speech: e.Speech, Fragments: []string{e.Fragment}, Outcome: outcome}) {
		return false
	}
	c.deliver(TalkEvent{}) // taken once the loop handled preceding events
	return true
}

// deliver hands e to the loop's reader, and reports whether it took it. The
// reader takes an event only once it handled the one before. A call is a new
// one to answer (fakeCall).
//
//nolint:gocritic // hugeParam: the events channel carries TalkEvent by value.
func (c *fakeTalk) deliver(e TalkEvent) bool {
	if e.Kind == Call {
		c.mu.Lock()
		c.calls[e.Call.ID] = &fakeCall{}
		c.mu.Unlock()
	}
	c.sendMu.RLock()
	defer c.sendMu.RUnlock()
	select {
	case <-c.stop:
		return false
	default:
	}
	select {
	case c.events <- e:
		return true
	case <-c.stop:
		return false
	case <-time.After(testWait):
		return false
	}
}

// offer hands e to the loop's reader if it takes it within wait, and reports
// whether it did. Unlike deliver, a reader that is still handling the event
// before, perhaps waiting for a lock its caller holds, is not waited for.
//
//nolint:gocritic // hugeParam: the events channel carries TalkEvent by value.
func (c *fakeTalk) offer(e TalkEvent, wait time.Duration) bool {
	c.sendMu.RLock()
	defer c.sendMu.RUnlock()
	select {
	case <-c.stop:
		return false
	default:
	}
	select {
	case c.events <- e:
		return true
	case <-c.stop:
		return false
	case <-time.After(wait):
		return false
	}
}

// barrier returns once the loop handled every event sent before it.
func (c *fakeTalk) barrier(t *testing.T) {
	t.Helper()
	if !c.deliver(TalkEvent{}) {
		t.Fatal("the loop did not read the conversation's events")
	}
}

// toldAtOpen returns once the loop told the voice the held results as it
// opened c, a voice that keeps its session. That tell reads the record only
// once c's queue runs it: late, it holds what the test did since, and a test
// that looks for a later context would take it for that one. The open queues
// it before anything else, so the first context c gets is this one.
func (c *fakeTalk) toldAtOpen(t *testing.T) {
	t.Helper()
	eventually(t, "the held results told at the open", func() bool { return len(c.contextsNow()) > 0 })
}

func (c *fakeTalk) setPending(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pending = n
}

func (c *fakeTalk) setSaved(turns ...SeedTurn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.saved = turns
}

func (c *fakeTalk) nextSpeech() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.speech++
	return c.speech
}

// say speaks text as the voice does: its speech starts, its words are said
// and its speech ends. Its audio reaches the Output only while no hold is
// taken (HoldAudio), and say records whether it played or was dropped.
func (c *fakeTalk) say(t *testing.T, text string) {
	t.Helper()
	id := c.nextSpeech()
	if !c.send(TalkEvent{Kind: SpeechStarted, Speech: id}) {
		t.Fatal("the loop did not take the speech's start")
	}
	c.mu.Lock()
	held := c.held
	if held {
		c.dropped = append(c.dropped, text)
	} else {
		c.played = append(c.played, text)
	}
	c.mu.Unlock()
	if !held && c.start.Out != nil {
		pb := c.start.Out.Begin(audio.InputVoice, id)
		ctx, cancel := context.WithTimeout(context.Background(), testWait)
		_ = pb.WriteAll(ctx, make([]byte, 2*24000/10), ChimeFormat) // 100 ms
		_ = pb.Drain(ctx)
		cancel()
	}
	if !c.send(TalkEvent{Kind: Said, Text: text, Speech: id}) {
		t.Fatal("the loop did not take the speech's words")
	}
	if !c.send(TalkEvent{Kind: SpeechEnded, Speech: id}) {
		t.Fatal("the loop did not take the speech's end")
	}
}

// startSpeaking starts a speech that goes on until endSpeaking, playing a
// tone on the Output while no hold is taken.
func (c *fakeTalk) startSpeaking(t *testing.T) uint64 {
	t.Helper()
	id := c.nextSpeech()
	if !c.send(TalkEvent{Kind: SpeechStarted, Speech: id}) {
		t.Fatal("the loop did not take the speech's start")
	}
	c.mu.Lock()
	held := c.held
	stop := make(chan struct{})
	c.speaking = stop
	c.mu.Unlock()
	if !held && c.start.Out != nil {
		pb := c.start.Out.Begin(audio.InputVoice, id)
		go func() {
			frame := make([]byte, 2*24000/50) // 20 ms
			for i := range frame {
				frame[i] = byte(i)
			}
			for {
				select {
				case <-stop:
					return
				default:
				}
				if pb.Write(context.Background(), frame, ChimeFormat) != nil {
					return
				}
			}
		}()
	}
	return id
}

func (c *fakeTalk) endSpeaking(t *testing.T, id uint64) {
	t.Helper()
	c.stopTone()
	if !c.send(TalkEvent{Kind: SpeechEnded, Speech: id}) {
		t.Fatal("the loop did not take the speech's end")
	}
}

// stopTone ends the tone startSpeaking plays, and reports nothing.
func (c *fakeTalk) stopTone() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.speaking != nil {
		close(c.speaking)
		c.speaking = nil
	}
}

// call sends a function call of the voice.
func (c *fakeTalk) call(t *testing.T, id string, handedAt time.Time) {
	t.Helper()
	if !c.send(TalkEvent{Kind: Call, Call: tools.Call{ID: id, Name: "dispatch_read", Args: json.RawMessage(`{"ref":"dispatch://INFRA-1027"}`)}, HandedAt: handedAt}) {
		t.Fatalf("the loop did not take call %s", id)
	}
}

func (c *fakeTalk) mutesNow() []bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.mutes)
}

func (c *fakeTalk) contextsNow() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.contexts)
}

func (c *fakeTalk) answersNow() []fakeAnswer {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.answers)
}

// wantAsked fails t unless the loop began n answers of c. Those that c took
// (deliveredAnswersNow) cannot show a second answer to one call: c turns it down.
func (c *fakeTalk) wantAsked(t *testing.T, n int) {
	t.Helper()
	if asked := c.answersNow(); len(asked) != n {
		t.Errorf("the voice was asked to answer %+v, want %d answer(s)", asked, n)
	}
}

func (c *fakeTalk) isHeld() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.held
}

func (c *fakeTalk) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *fakeTalk) muted() bool {
	m := c.mutesNow()
	return len(m) > 0 && m[len(m)-1]
}

func (c *fakeTalk) spoken() (played, dropped []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.played), slices.Clone(c.dropped)
}

// samples is every sample the conversation read from Start.Audio.
func (c *fakeTalk) samples() []int16 {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []int16
	for _, f := range c.frames {
		out = append(out, f.PCM...)
	}
	return out
}

func (c *fakeTalk) audioClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.audioEnded
}

// fakeLoopTools is the function set the loop calls. Each Run answers ok at
// once, unless hold is set: then it waits for release or its context.
type fakeLoopTools struct {
	mu       sync.Mutex
	hold     bool
	results  map[string]chan tools.Result
	runs     []tools.Call
	ran      chan tools.Call
	ctxs     map[string]context.Context
	cancels  []string
	function []tools.Function
}

func newFakeLoopTools() *fakeLoopTools {
	return &fakeLoopTools{
		results:  map[string]chan tools.Result{},
		ran:      make(chan tools.Call, 32),
		ctxs:     map[string]context.Context{},
		function: []tools.Function{{Name: "dispatch_read", Description: "Read a Dispatch item.", Parameters: json.RawMessage(`{"type":"object"}`)}},
	}
}

func (f *fakeLoopTools) Functions() []tools.Function {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.function)
}

//nolint:gocritic // hugeParam: Tools.Run's contract passes the call by value.
func (f *fakeLoopTools) Run(ctx context.Context, c tools.Call) tools.Result {
	f.mu.Lock()
	f.runs = append(f.runs, c)
	f.ctxs[c.ID] = ctx
	hold := f.hold
	ch := f.results[c.ID]
	if hold && ch == nil {
		ch = make(chan tools.Result, 1)
		f.results[c.ID] = ch
	}
	f.mu.Unlock()
	f.ran <- c
	if !hold {
		return tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK}
	}
	select {
	case r := <-ch:
		return r
	case <-ctx.Done():
		return tools.Result{Output: `{"error":"cancelled"}`, Status: tools.StatusCancelled}
	}
}

// release ends held call id with r.
func (f *fakeLoopTools) release(id string, r tools.Result) {
	f.mu.Lock()
	ch := f.results[id]
	if ch == nil {
		ch = make(chan tools.Result, 1)
		f.results[id] = ch
	}
	f.mu.Unlock()
	ch <- r
}

func (f *fakeLoopTools) Sending() bool { return false }

func (f *fakeLoopTools) Cancel(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancels = append(f.cancels, id)
}

func (f *fakeLoopTools) runsNow() []tools.Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.runs)
}

func (f *fakeLoopTools) cancelsNow() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.cancels)
}

func (f *fakeLoopTools) ctxOf(id string) context.Context {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ctxs[id]
}

// waitRun returns the next call Run got.
func (f *fakeLoopTools) waitRun(t *testing.T) tools.Call {
	t.Helper()
	select {
	case c := <-f.ran:
		return c
	case <-time.After(testWait):
		t.Fatal("no function ran")
		return tools.Call{}
	}
}

// fakeLoopRecorder is the voice record.
type fakeLoopRecorder struct {
	mu    sync.Mutex
	items []storage.VoiceItem
	next  int64
	// erasures are the spans line deletes erased each session's words in, as
	// the store keeps them (VoiceErasures); erasuresErr fails their read.
	erasures    map[string][]storage.ErasedSpan
	erasuresErr error
}

// VoiceErasures reads the fake's erasure rows of sessionID.
func (r *fakeLoopRecorder) VoiceErasures(sessionID string) ([]storage.ErasedSpan, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.erasuresErr != nil {
		return nil, r.erasuresErr
	}
	return slices.Clone(r.erasures[sessionID]), nil
}

// addErasure records that a line delete erased sessionID's words in span.
func (r *fakeLoopRecorder) addErasure(sessionID string, span storage.ErasedSpan) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.erasures == nil {
		r.erasures = map[string][]storage.ErasedSpan{}
	}
	r.erasures[sessionID] = append(r.erasures[sessionID], span)
}

// failErasures makes each later read of the erasure rows fail with err.
func (r *fakeLoopRecorder) failErasures(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.erasuresErr = err
}

//nolint:gocritic // hugeParam: Recorder's contract passes the row by value.
func (r *fakeLoopRecorder) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next++
	item.ID = r.next
	r.items = append(r.items, item)
	return item.ID, true, nil
}

func (r *fakeLoopRecorder) SetVoiceItem(id int64, u *storage.VoiceItemUpdate) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.items {
		if r.items[i].ID == id {
			if u.Status != "" {
				r.items[i].Status = u.Status
			}
			if u.Link != "" {
				r.items[i].Link = u.Link
			}
			if u.Reason != "" {
				r.items[i].Reason = u.Reason
			}
			if u.Text != "" && r.items[i].Kind == "write" {
				r.items[i].Text = u.Text
			}
			return nil
		}
	}
	return fmt.Errorf("no voice item %d", id)
}

func (r *fakeLoopRecorder) SetVoiceItemText(id int64, text string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.items {
		if r.items[i].ID == id && r.items[i].Kind == "said" {
			r.items[i].Text = text
			return nil
		}
	}
	return nil
}

func (r *fakeLoopRecorder) VoiceItems(sessionID string) ([]storage.VoiceItem, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []storage.VoiceItem
	for i := range r.items {
		if r.items[i].SessionID == sessionID {
			out = append(out, r.items[i])
		}
	}
	SortVoiceItems(out)
	return out, nil
}

// SortVoiceItems puts a session's rows in the order the store lists them in:
// by exchange, then time, then id.
func SortVoiceItems(items []storage.VoiceItem) {
	slices.SortFunc(items, func(a, b storage.VoiceItem) int {
		return cmp.Or(cmp.Compare(a.Exchange, b.Exchange), a.At.Compare(b.At), cmp.Compare(a.ID, b.ID))
	})
}

func (r *fakeLoopRecorder) SetVoiceDelivery(id int64, text, status string, held bool, exchange int, speech uint64, from, to time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.items {
		item := &r.items[i]
		if item.ID == id && item.Kind == "said" && item.Status == storage.VoiceDeliveryPending {
			item.Text, item.Status, item.Held = text, status, held
			item.Exchange, item.Speech, item.HeardFrom, item.HeardTo = exchange, speech, &from, &to
			return true, nil
		}
	}
	return false, nil
}

func (*fakeLoopRecorder) ClearHeld(string) error { return nil }

func (r *fakeLoopRecorder) ClearHeldResult(ids []int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.items {
		if slices.Contains(ids, r.items[i].ID) {
			r.items[i].Held = false
		}
	}
	return nil
}

func (*fakeLoopRecorder) VoiceItemByEvent(string) (storage.VoiceItem, bool, error) {
	return storage.VoiceItem{}, false, nil
}

func (*fakeLoopRecorder) VoiceReplyByEvent(string) (storage.VoiceItem, bool, error) {
	return storage.VoiceItem{}, false, nil
}

func (r *fakeLoopRecorder) MarkVoiceReplyAnnounced(id int64, at time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.items {
		item := &r.items[i]
		if item.ID == id && item.Kind == "reply" && item.Held && item.AnnouncedAt == nil {
			item.AnnouncedAt = &at
			return true, nil
		}
	}
	return false, nil
}

// all is every row, in the order they were added.
func (r *fakeLoopRecorder) all() []storage.VoiceItem {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.items)
}

// rows is every row of kind, in the order they were added.
func (r *fakeLoopRecorder) rows(kind string) []storage.VoiceItem {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []storage.VoiceItem
	for i := range r.items {
		if r.items[i].Kind == kind {
			out = append(out, r.items[i])
		}
	}
	return out
}

// loopRig is a loop over the fakes.
type loopRig struct {
	t     *testing.T
	l     *Loop
	clock *fakeclock.Clock
	voice *fakeTalkVoice
	tools *fakeLoopTools
	rec   *fakeLoopRecorder
	tap   *Tap
	out   *audio.Output
	// onAudible, set by a change, stands for the Output's audible events,
	// which the paced device cannot give (loopOptions.onAudible).
	onAudible func(func(audio.AudibleEvent)) (remove func())
	// syncJournal, set by bubbleRig, has the loop write its log and timing
	// lines on their caller (loopOptions.syncJournal).
	syncJournal bool

	mu       sync.Mutex
	enabled  bool
	closings int
	// session is the rig's model of the meeting recording now, "" between
	// two: a result it makes is placed in it, or, with none, undecided in
	// epoch, which the next start decides (started). seq counts the starts.
	session  string
	seq      uint64
	epoch    uint64
	start    float64
	lines    []timingLine
	notes    []string
	logs     []string
	holdLog  func(line string) // set by change: called with each log line as it is written
	speechMu sync.Mutex
	speeches []audio.SpeechEvent
}

// newLoopRig is a loop over a voice that keeps its session (keeps) or opens
// one per exchange, in recorder session sess-1; change, if set, changes its
// config.
func newLoopRig(t *testing.T, keeps bool, change func(*LoopConfig, *loopRig)) *loopRig {
	t.Helper()
	r := &loopRig{
		t: t, clock: fakeclock.New(t, loopBase), voice: newFakeTalkVoice(keeps), tools: newFakeLoopTools(), rec: &fakeLoopRecorder{},
		tap: NewTap(), enabled: true, session: "sess-1", seq: 1, epoch: 1,
	}
	r.out = audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return &pacedDevice{}, 48000, nil }})
	t.Cleanup(func() { _ = r.out.Close() })
	remove := r.out.OnSpeech(func(e audio.SpeechEvent) {
		r.speechMu.Lock()
		defer r.speechMu.Unlock()
		r.speeches = append(r.speeches, e)
	})
	t.Cleanup(remove)
	cfg := &LoopConfig{
		Voice:    func() (Voice, error) { return r.voice, nil },
		Enabled:  func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.enabled },
		Tools:    r.tools,
		Recorder: r.rec,
		Tap:      r.tap,
		Output:   r.out,
		Detector: transcript.New([]string{"Wispr", "Ghost Wispr"}),
		Barrier:  func(run func()) { r.l.Apply(meeting.Barrier{Run: run}) },
		Timing:   r.timing,
		Notify: func(kind, sessionID string) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.notes = append(r.notes, kind+":"+sessionID)
		},
		Clock: r.clock,
	}
	if change != nil {
		change(cfg, r)
	}
	r.l = newLoop(cfg, loopOptions{after: r.clock.AfterFunc, logf: r.logf, onAudible: r.onAudible, syncJournal: r.syncJournal})
	t.Cleanup(r.l.Close)
	if r.session != "" { // the meeting recording as the test begins
		r.l.Apply(meeting.Started{Session: r.session, Seq: r.seq, SettledAt: r.clock.Now()})
	}
	return r
}

// bubbleRig is newLoopRig for a test run in a testing/synctest bubble: its
// loop writes its log and timing lines on their caller, as the process's
// journal worker, which lives as long as the process, cannot run in a bubble
// that must end. In a bubble the clock moves only when every goroutine in it
// waits: a wait on a timer counts, a goroutine the host runs late does not.
func bubbleRig(t *testing.T, keeps bool, change func(*LoopConfig, *loopRig)) *loopRig {
	t.Helper()
	return newLoopRig(t, keeps, func(cfg *LoopConfig, r *loopRig) {
		r.syncJournal = true
		if change != nil {
			change(cfg, r)
		}
	})
}

func (r *loopRig) timing(event, sessionID string, at monoclock.Stamp, kv ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, timingLine{event: event, sessionID: sessionID, at: at, kv: kv})
}

func (r *loopRig) logf(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if r.holdLog != nil {
		r.holdLog(line)
	}
	r.mu.Lock()
	r.logs = append(r.logs, line)
	r.mu.Unlock()
}

// flush waits until the loop's journal has written every line so far. A
// bubbleRig's loop writes its lines on their caller: it waits for nothing.
func (r *loopRig) flush() {
	r.t.Helper()
	if !r.syncJournal {
		flushJournal(r.t)
	}
}

// timingLines is every timing line so far, once the loop's journal has
// written them.
func (r *loopRig) timingLines() []timingLine {
	r.flush()
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.lines)
}

func (r *loopRig) timingEvents() []string {
	var out []string
	for _, l := range r.timingLines() {
		out = append(out, l.event)
	}
	return out
}

// count is how many timing lines of event were written.
func (r *loopRig) count(event string) int {
	n := 0
	for _, e := range r.timingEvents() {
		if e == event {
			n++
		}
	}
	return n
}

// waitSounds returns once l has played out or stopped each sound it began, and
// nothing it runs can begin another: its effects queue is empty, also of what
// one effect queued for another, and its other goroutines have returned. A
// sound logs its first frame (answer_chime for an answer sound) before its
// goroutine returns, so a count after this misses none, where a count made at
// once misses an answer sound queued behind another.
//
// A conversation's own goroutines run on, so while one is open this waits only
// for the sounds and the queue, and with no sound playing it can return before
// one that a goroutine is about to begin: call it then while a sound plays, and
// where no cut (a wake, voice-off, a session's end) comes before a sound logs.
// After l.Close the queue runs nothing, and this fails.
func waitSounds(t *testing.T, l *Loop) {
	t.Helper()
	l.effects.mu.Lock()
	closed := l.effects.closed
	l.effects.mu.Unlock()
	if closed {
		t.Fatal("waitSounds on a closed loop, whose queue runs nothing")
	}
	eventually(t, "the loop's sounds to end, its effects queue to empty and its other goroutines to return", func() bool {
		idle := make(chan bool, 1)
		l.effects.push(func() { // the queue runs this, so no other effect
			// First the goroutines: with none but the queue's own, which
			// newLoop starts, nothing adds a sound or an effect after this.
			l.gs.mu.Lock()
			alone := l.gs.running == 1
			l.gs.mu.Unlock()
			l.mu.Lock()
			talking, playing := len(l.talks) > 0, len(l.sounds) > 0
			l.mu.Unlock()
			l.effects.mu.Lock()
			queued := len(l.effects.fs) > 0
			l.effects.mu.Unlock()
			// While talking, a sound that a goroutine has yet to begin is missed.
			idle <- (alone || talking) && !playing && !queued
		})
		select {
		case ok := <-idle:
			return ok
		case <-time.After(testWait):
			return false
		}
	})
}

// oneAnswerSound fails unless the loop played exactly one answer sound,
// counted once every sound it began has ended (waitSounds). what names, in the
// failure, what the sound is for.
func (r *loopRig) oneAnswerSound(what string) {
	r.t.Helper()
	eventually(r.t, "the answer sound of "+what, func() bool { return r.count("answer_chime") > 0 })
	waitSounds(r.t, r.l)
	if n := r.count("answer_chime"); n != 1 {
		r.t.Fatalf("%s played %d answer sounds, want one", what, n)
	}
}

func (r *loopRig) waitTiming(events ...string) {
	r.t.Helper()
	eventually(r.t, fmt.Sprintf("timing lines %v", events), func() bool {
		got := r.timingEvents()
		for _, e := range events {
			if !slices.Contains(got, e) {
				return false
			}
		}
		return true
	})
}

func (r *loopRig) notesNow() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.notes)
}

// logsNow is every log line so far, once the loop's journal has written them.
func (r *loopRig) logsNow() []string {
	r.flush()
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.logs)
}

func (r *loopRig) voiceSpeeches() []audio.SpeechEvent {
	r.speechMu.Lock()
	defer r.speechMu.Unlock()
	var out []audio.SpeechEvent
	for _, e := range r.speeches {
		if e.Input == audio.InputVoice {
			out = append(out, e)
		}
	}
	return out
}

// setSession starts id as the meeting recording, or, with "", has none
// record from now on, as while a start is under way: the rig places the
// results it makes then undecided, in the epoch the next start decides. It
// tells the loop no end: that is endSession's.
func (r *loopRig) setSession(id string) {
	if id != "" {
		r.started(id)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.session = ""
}

// startSession starts id as the meeting recording (started).
func (r *loopRig) startSession(id string) { r.started(id) }

// endSession ends the meeting recording now, and tells the loop (ended).
func (r *loopRig) endSession() {
	r.mu.Lock()
	id := r.session
	r.mu.Unlock()
	r.ended(id)
}

// started has id start recording: the loop gets its Started fact, which
// decides epochs, or, with none given, the rig's open epoch, whose words go to
// id; the next results of the room are id's.
func (r *loopRig) started(id string, epochs ...uint64) {
	r.mu.Lock()
	r.session = id
	r.seq++
	if len(epochs) == 0 {
		epochs = []uint64{r.epoch}
		r.epoch++
	}
	f := meeting.Started{Session: id, Seq: r.seq, SettledAt: r.clock.Now(), Epochs: epochs}
	r.mu.Unlock()
	r.l.Apply(f)
}

// settled decides the rig's open epoch for id (none with ""), why, as a failed
// end, a pause or a drop does, and opens the next epoch.
func (r *loopRig) settled(id string, why meeting.Why) {
	r.mu.Lock()
	f := meeting.Settled{Session: id, Epoch: r.epoch, Why: why}
	r.epoch++
	r.mu.Unlock()
	r.l.Apply(f)
}

// ended tells the loop that id is no longer the meeting recording.
func (r *loopRig) ended(id string) {
	r.mu.Lock()
	if r.session == id {
		r.session = ""
	}
	r.mu.Unlock()
	r.l.Apply(meeting.Ended{Session: id})
}

// closed tells the loop that no word can go to id any more.
func (r *loopRig) closed(id string) { r.l.Apply(meeting.Closed{Session: id}) }

// deleted tells the loop that the end of id discarded it.
func (r *loopRig) deleted(id string) { r.l.Apply(meeting.Deleted{Session: id}) }

// lost tells the loop that the words of id captured in spans were not stored.
func (r *loopRig) lost(id string, spans ...meeting.Span) {
	r.l.Apply(meeting.Lost{Session: id, Spans: spans})
}

// placement is where the rig's model puts a result's words now: in the meeting
// recording, or undecided in the open epoch.
func (r *loopRig) placement() meeting.Placement {
	r.mu.Lock()
	defer r.mu.Unlock()
	o := meeting.Owner{Kind: meeting.Decided, Session: r.session}
	if r.session == "" {
		o = meeting.Owner{Kind: meeting.Undecided, Epoch: r.epoch}
	}
	return meeting.Placement{Meeting: o, Before: o, After: o}
}

// heard delivers tr placed at p.
func (r *loopRig) heard(tr *Transcript, p meeting.Placement) {
	tr.Placement = p
	r.l.Heard(tr)
}

// allSpan is a span that holds every word of the test, and allSpans a line
// delete of all of a meeting's words. elsewhereSpans is a line deleted
// elsewhere in the meeting: it holds none of the test's words.
var (
	allSpan        = meeting.Span{To: loopBase.Add(24 * time.Hour)}
	allSpans       = []meeting.Span{allSpan}
	elsewhereSpans = []meeting.Span{{From: loopBase.Add(-50 * time.Minute), To: loopBase.Add(-49 * time.Minute)}}
)

// recording is the meeting the rig's model has recording now, "" for none.
func (r *loopRig) recording() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.session
}

// place has tr placed where the rig's model puts a result's words as it
// arrives (placement).
func (r *loopRig) place(tr *Transcript) *Transcript {
	tr.Placement = r.placement()
	return tr
}

// startHook tells the loop that id started, unless the rig already did
// (started): a start's fact comes once, as the manager settles it.
func (r *loopRig) startHook(id string) {
	r.mu.Lock()
	told := r.session == id
	r.mu.Unlock()
	if !told {
		r.started(id)
	}
}

func (r *loopRig) setEnabled(on bool) {
	r.mu.Lock()
	r.enabled = on
	r.mu.Unlock()
	r.l.EnabledChanged()
}

// closeGate closes the capture gate, as a pause or a light hold does.
func (r *loopRig) closeGate() {
	r.mu.Lock()
	r.closings++
	n := r.closings
	r.mu.Unlock()
	r.l.GateClosed(n)
}

// result is a transcript of text that arrives now, its words captured 0.2 s
// apart, the last ending captured just before it arrived.
func (r *loopRig) result(text string, final bool) *Transcript {
	r.mu.Lock()
	closings, start := r.closings, r.start
	if final {
		r.start += 5
	}
	r.mu.Unlock()
	now := r.clock.Now()
	fields := strings.Fields(text)
	tr := &Transcript{Text: text, IsFinal: final, SpeechFinal: final, Closings: closings, GateOpen: true, At: now, Mono: monoclock.Now().Mono, Placement: r.placement()}
	for i, w := range fields {
		at := now.Add(-time.Duration(len(fields)-i) * 200 * time.Millisecond)
		ws := start + 0.2*float64(i)
		tr.Words = append(tr.Words, Word{Text: w, Start: ws, End: ws + 0.15, At: at})
	}
	if len(tr.Words) > 0 {
		tr.From, tr.FromExact = tr.Words[0].At, true
	}
	return tr
}

// hear delivers a result of text.
func (r *loopRig) hear(text string, final bool) {
	r.l.Heard(r.result(text, final))
}

// waitOpen returns the next conversation the voice opened.
func (r *loopRig) waitOpen() *fakeTalk {
	r.t.Helper()
	select {
	case c := <-r.voice.opened:
		return c
	case <-time.After(testWait):
		r.t.Fatal("no conversation opened")
		return nil
	}
}

// wake opens an exchange with "Wispr, question" and returns its new
// conversation.
func (r *loopRig) wake(question string) *fakeTalk {
	r.t.Helper()
	r.hear("Wispr, "+question, true)
	return r.waitOpen()
}

// talkOf is the loop's conversation of c, waited for: a voice opens c before
// the loop has it.
func (r *loopRig) talkOf(t *testing.T, c *fakeTalk) *talk {
	t.Helper()
	var tk *talk
	eventually(t, "the loop to have c as a conversation", func() bool {
		r.l.mu.Lock()
		defer r.l.mu.Unlock()
		if i := slices.IndexFunc(r.l.talks, func(x *talk) bool { return x.conv == c }); i >= 0 {
			tk = r.l.talks[i]
		}
		return tk != nil
	})
	return tk
}

// opsDone waits until c's conversation has run all that is in its operation
// queue, such as a wake's telling, which writes what waits before it reads the
// record.
func (r *loopRig) opsDone(t *testing.T, c *fakeTalk) {
	t.Helper()
	done := make(chan struct{})
	r.talkOf(t, c).ops.push(func() { close(done) })
	select {
	case <-done:
	case <-time.After(testWait):
		t.Fatal("c's conversation did not run what is in its operation queue")
	}
}

// exchangeOpen reports whether an exchange is open.
func (r *loopRig) exchangeOpen() bool {
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	return r.l.ex != nil
}

// noOpen fails if a conversation opens within d.
func (r *loopRig) noOpen(what string, d time.Duration) {
	r.t.Helper()
	select {
	case <-r.voice.opened:
		r.t.Fatal(what)
	case <-time.After(d):
	}
}

// writeTap writes n samples of marker base to the tap, as the microphone
// does, in 250 ms buffers.
func (r *loopRig) writeTap(n int, base int16) {
	r.t.Helper()
	for off := 0; off < n; off += TapRate / 4 {
		if _, err := r.tap.Write(pcmBytes(min(TapRate/4, n-off), base)); err != nil {
			r.t.Fatal(err)
		}
	}
}

// hasMarker reports whether samples hold a sample of marker base (base to
// base+999, as pcmBytes writes them).
func hasMarker(samples []int16, base int16) bool {
	return slices.ContainsFunc(samples, func(s int16) bool { return s >= base && int(s) < int(base)+1000 })
}

// turn is a saved conversation turn.
func turn(role, text string) SeedTurn { return SeedTurn{Role: role, Text: text, At: loopBase} }

// seedHas reports whether s holds text in a saved turn or in its recent text.
func seedHas(s Seed, text string) bool {
	for _, t := range s.Turns {
		if strings.Contains(t.Text, text) {
			return true
		}
	}
	for _, t := range s.Recent {
		if strings.Contains(t.Text, text) {
			return true
		}
	}
	return false
}
