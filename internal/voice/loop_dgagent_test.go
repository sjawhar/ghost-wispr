package voice_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// The rows here carry the names of c-dgagent's and c-tap's checks in
// verification.md that run on the exchange loop over the Deepgram voice's
// real session and dgagenttest's fake Voice Agent server, with the loop's
// test clock.

// --- the function set ---

// heldTools is the function set: dispatch_read and transcript, each call
// held until the test releases it or its context ends.
type heldTools struct {
	mu       sync.Mutex
	calls    []tools.Call
	ctxs     map[string]context.Context
	releases map[string]chan tools.Result
	ran      chan tools.Call
}

func newHeldTools() *heldTools {
	return &heldTools{ctxs: map[string]context.Context{}, releases: map[string]chan tools.Result{}, ran: make(chan tools.Call, 8)}
}

func (*heldTools) Functions() []tools.Function {
	params := json.RawMessage(`{"type":"object","properties":{"ref":{"type":"string"}},"additionalProperties":false}`)
	return []tools.Function{
		{Name: "dispatch_read", Description: "Read a Dispatch item.", Parameters: params},
		{Name: "transcript", Description: "Read the meeting's transcript.", Parameters: params},
	}
}

func (f *heldTools) release(id string) chan tools.Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := f.releases[id]
	if ch == nil {
		ch = make(chan tools.Result, 1)
		f.releases[id] = ch
	}
	return ch
}

//nolint:gocritic // hugeParam: Tools.Run's contract passes the call by value.
func (f *heldTools) Run(ctx context.Context, c tools.Call) tools.Result {
	release := f.release(c.ID)
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.ctxs[c.ID] = ctx
	f.mu.Unlock()
	f.ran <- c
	select {
	case r := <-release:
		return r
	case <-ctx.Done():
		return tools.Result{Output: `{"error":"cancelled"}`, Status: tools.StatusCancelled}
	}
}

func (*heldTools) Sending() bool { return false }
func (*heldTools) Cancel(string) {}

// answer releases call id with an ok result.
func (f *heldTools) answer(id string) {
	f.release(id) <- tools.Result{Output: `{"status":"in review"}`, Status: tools.StatusOK}
}

func (f *heldTools) waitRun(t *testing.T) tools.Call {
	t.Helper()
	select {
	case c := <-f.ran:
		return c
	case <-time.After(liveWait):
		t.Fatal("no function ran")
		return tools.Call{}
	}
}

func (f *heldTools) ctxOf(id string) context.Context {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ctxs[id]
}

// --- the fake Voice Agent server's side ---

// dgConn is one Voice Agent connection as the fake server keeps it: its
// Settings, and every message after them with when it came.
type dgConn struct {
	*dgagenttest.Conn
	settings dgagenttest.SettingsMessage
	obs      *observed

	mu     sync.Mutex
	frames []dgagenttest.Frame
}

func (c *dgConn) collect() {
	for {
		select {
		case f := <-c.Frames():
			c.keep(f)
		case <-c.Done():
			for {
				select {
				case f := <-c.Frames():
					c.keep(f)
				default:
					return
				}
			}
		}
	}
}

func (c *dgConn) keep(f dgagenttest.Frame) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.frames = append(c.frames, f)
}

// got is every text message of type kind so far.
func (c *dgConn) got(kind string) []dgagenttest.Frame {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []dgagenttest.Frame
	for _, f := range c.frames {
		if !f.Binary && f.Type == kind {
			out = append(out, f)
		}
	}
	return out
}

// responses is the id of every FunctionCallResponse so far.
func (c *dgConn) responses() []string {
	var ids []string
	for _, f := range c.got(dgagenttest.FunctionCallResponse) {
		var r dgagenttest.Response
		_ = json.Unmarshal(f.Raw, &r)
		ids = append(ids, r.ID)
	}
	return ids
}

// samples is every sample of room audio the server received.
func (c *dgConn) samples() []int16 {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []int16
	for _, f := range c.frames {
		if f.Binary {
			for j := 0; j+1 < len(f.Raw); j += 2 {
				out = append(out, int16(binary.LittleEndian.Uint16(f.Raw[j:])))
			}
		}
	}
	return out
}

// closed reports whether the session's side of the connection has gone.
func (c *dgConn) closed() bool {
	select {
	case <-c.Done():
		return true
	default:
		return false
	}
}

// answer has the agent say text in 100 ms of audio, and returns once the
// loop handled the speech's end.
func (c *dgConn) answer(t *testing.T, text string) {
	t.Helper()
	n := c.obs.count(voice.SpeechEnded)
	c.ConversationText("assistant", text)
	c.Samples(tone(100 * time.Millisecond))
	c.AgentAudioDone()
	waitUntil(t, "the loop to handle the end of the agent's "+text, func() bool { return c.obs.count(voice.SpeechEnded) > n })
}

// call has the agent call dispatch_read as id.
func (c *dgConn) call(id string) {
	c.FunctionCallRequest(dgagenttest.Call{ID: id, Name: "dispatch_read", Arguments: `{"ref":"dispatch://INFRA-1027"}`, ClientSide: true})
}

// --- the loop's side ---

// dgVoice is the Deepgram voice, each conversation observed, or wrapped by
// wrap for a check's control.
type dgVoice struct {
	*dgagent.Agent
	r *dgRig
}

func (v dgVoice) Open(ctx context.Context, s *voice.Start) (voice.Conversation, error) {
	v.r.mu.Lock()
	failed := v.r.openFailed
	v.r.mu.Unlock()
	c, err := v.Agent.Open(ctx, s)
	if err != nil {
		v.r.failedOpens.Add(1)
		select {
		case failed <- err:
		default:
		}
		return nil, err
	}
	o := observe(c, v.r.ignoreHold, false)
	v.r.opened <- o
	var conv voice.Conversation = o
	if v.r.wrap != nil {
		conv = v.r.wrap(o)
	}
	return &closeReturns{Conversation: conv, done: o.closeDone}, nil
}

// closesAtTheEnd is a conversation that closes itself as its exchange ends
// (its input muted): the control of a voice that does not stay open for a
// pending call.
type closesAtTheEnd struct{ *observed }

func (c closesAtTheEnd) Mute(muted bool) error {
	if muted {
		return c.Close()
	}
	return c.observed.Mute(false)
}

// dgRig is the exchange loop over the Deepgram voice's real session and the
// fake Voice Agent server, in recorder session sess-1, on the loop's clock.
type dgRig struct {
	t         *testing.T
	clock     *fakeclock.Clock
	server    *dgagenttest.Server
	out       *audio.Output
	tap       *voice.Tap
	tools     *heldTools
	rec       voice.Recorder
	waiting   voice.WaitingLight
	functions voice.Tools
	device    audio.PlaybackStream // the Output's stream; nil is a paced device with no position account, so no audible end
	l         *voice.Loop
	opened    chan *observed
	wrap      func(*observed) voice.Conversation
	// ignoreHold breaks the session on purpose, for a check's control: it
	// ignores HoldAudio(true).
	ignoreHold  bool
	failedOpens atomic.Int64

	mu sync.Mutex
	// openFailed has the error of each Open of the loop that began while it
	// was set; connection sets a new one, so its wait sees no earlier
	// Open's error.
	openFailed chan error
	closings   int
	start      float64
	lines      []string
	told       []string // each wake_told line: its session and its fields
	speeches   []audio.SpeechEvent
}

func newDGRig(t *testing.T, change func(*dgRig)) *dgRig {
	t.Helper()
	r := &dgRig{
		t: t, clock: fakeclock.New(t, time.Now()), server: dgagenttest.NewServer(t), tap: voice.NewTap(),
		tools: newHeldTools(), opened: make(chan *observed, 4),
	}
	r.functions = r.tools
	if change != nil {
		change(r)
	}
	a, err := dgagent.New(&dgagent.Config{APIKey: "fake", URL: r.server.URL(), OpenBound: dgagenttest.NoOpenBound})
	if err != nil {
		t.Fatal(err)
	}
	if r.device == nil {
		r.device = &voice.PacedDevice{}
	}
	r.out = audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return r.device, 48000, nil }})
	t.Cleanup(func() { _ = r.out.Close() })
	t.Cleanup(r.out.OnSpeech(func(e audio.SpeechEvent) {
		if e.Input != audio.InputVoice {
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		r.speeches = append(r.speeches, e)
	}))
	r.l = voice.NewLoopOn(&voice.LoopConfig{
		Voice:          func() (voice.Voice, error) { return dgVoice{Agent: a, r: r}, nil },
		Recorder:       r.rec,
		Waiting:        r.waiting,
		Tools:          r.functions,
		Tap:            r.tap,
		Output:         r.out,
		Detector:       transcript.New([]string{"Wispr", "Ghost Wispr"}),
		Red:            func() bool { return true },
		Session:        func() string { return "sess-1" },
		SessionMark:    func() (string, uint64) { return "sess-1", 1 },
		SessionOfStart: func(uint64) string { return "sess-1" },
		Timing: func(event, session string, _ monoclock.Stamp, kv ...any) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.lines = append(r.lines, event)
			if event == "wake_told" {
				r.told = append(r.told, fmt.Sprintf("%s: %v", session, kv))
			}
		},
	}, r.clock)
	t.Cleanup(r.l.Close)
	return r
}

// hear gives the loop a final transcript of text that arrives now, its words
// captured 0.2 s apart.
func (r *dgRig) hear(text string) {
	r.mu.Lock()
	closings, start := r.closings, r.start
	r.start += 5
	r.mu.Unlock()
	now := r.clock.Now()
	fields := strings.Fields(text)
	tr := &voice.Transcript{Text: text, IsFinal: true, SpeechFinal: true, Closings: closings, GateOpen: true, At: now, Mono: monoclock.Now().Mono}
	for i, w := range fields {
		at := now.Add(-time.Duration(len(fields)-i) * 200 * time.Millisecond)
		ws := start + 0.2*float64(i)
		tr.Words = append(tr.Words, voice.Word{Text: w, Start: ws, End: ws + 0.15, At: at})
	}
	if len(tr.Words) > 0 {
		tr.From, tr.FromExact = tr.Words[0].At, true
	}
	r.l.OnTranscript(tr)
}

// wake says "Wispr, question" and returns the session it opens.
func (r *dgRig) wake(question string) *dgConn {
	r.t.Helper()
	conn, failed, err := r.connection(question)
	if err != nil {
		r.t.Fatalf("the loop's Open failed: %v", err)
	}
	c := &dgConn{Conn: conn, settings: conn.Start(r.t)}
	select {
	case c.obs = <-r.opened:
	case err := <-failed:
		r.t.Fatalf("the loop's Open failed: %v", err)
	case <-time.After(liveWait):
		r.t.Fatal("the loop did not get the opened session")
	}
	go c.collect()
	return c
}

// connection says "Wispr, question" and waits for the session the loop's
// Open connects, or for that Open's error when it fails before it connects.
// failed has the errors of the Opens that began since.
func (r *dgRig) connection(question string) (conn *dgagenttest.Conn, failed <-chan error, err error) {
	r.t.Helper()
	ch := make(chan error, 4)
	r.mu.Lock()
	r.openFailed = ch
	r.mu.Unlock()
	r.hear("Wispr, " + question)
	conn, err = r.server.ConnectionOrError(r.t, ch)
	return conn, ch, err
}

// quietPastWork runs the clock past the wait that ends an exchange whose
// voice still works after the last speech in it.
func (r *dgRig) quietPastWork() { r.clock.Advance(voice.LoopWorkWait + 100*time.Millisecond) }

func (r *dgRig) closeGate() {
	r.mu.Lock()
	r.closings++
	n := r.closings
	r.mu.Unlock()
	r.l.GateClosed(n)
}

// writeTap writes n samples of marker base to the tap, in 250 ms buffers, as
// the microphone loop gives them: each marked captured when its audio ends,
// the last now on the rig's clock, which times the words too.
func (r *dgRig) writeTap(n int, base int16) {
	r.t.Helper()
	for off := 0; off < n; off += voice.TapRate / 4 {
		size := min(voice.TapRate/4, n-off)
		b := make([]byte, 2*size)
		for i := range size {
			binary.LittleEndian.PutUint16(b[2*i:], uint16(base+int16(i%1000)))
		}
		r.tap.MarkCaptured(r.clock.Now().Add(-time.Duration(n-off-size) * time.Second / voice.TapRate))
		if _, err := r.tap.Write(b); err != nil {
			r.t.Fatal(err)
		}
	}
}

func (r *dgRig) voiceStarts() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, e := range r.speeches {
		if e.Started {
			n++
		}
	}
	return n
}

func (r *dgRig) cancelledSpeech() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.ContainsFunc(r.speeches, func(e audio.SpeechEvent) bool { return !e.Started && e.Cancelled })
}

// timing is every timing line so far, once the loop's journal has written
// them (#290: the loop writes its lines from the journal's goroutine).
func (r *dgRig) timing() []string {
	if !voice.FlushJournal(liveWait) {
		r.t.Fatal("the journal did not write the loop's lines within liveWait")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.lines)
}

// wakeTold is every wake_told line so far.
func (r *dgRig) wakeTold() []string {
	r.timing()
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.told)
}

// refusedTools is heldTools with one function whose schema a google think
// entry cannot carry (enum), so the Deepgram voice refuses its Settings
// before it connects, until allowed is set.
type refusedTools struct {
	*heldTools
	allowed atomic.Bool
}

func (f *refusedTools) Functions() []tools.Function {
	if f.allowed.Load() {
		return f.heldTools.Functions()
	}
	params := json.RawMessage(`{"type":"object","properties":{"kind":{"type":"string","enum":["a"]}}}`)
	return []tools.Function{{Name: "refused", Description: "A function Deepgram's google entry cannot declare.", Parameters: params}}
}

// TestTheRigsWaitEndsWithAnOpenThatFailsBeforeItConnects fails if the rig's
// wait for a session outlasts an Open that failed before it connected: the
// wait must end with that Open's error, not at liveWait.
func TestTheRigsWaitEndsWithAnOpenThatFailsBeforeItConnects(t *testing.T) {
	r := newDGRig(t, func(r *dgRig) { r.functions = &refusedTools{heldTools: r.tools} })
	if _, _, err := r.connection("what is happening?"); err == nil || !strings.Contains(err.Error(), `"enum"`) {
		t.Fatalf("the rig's wait for a session ended with %v, want the Open's refusal of the enum keyword", err)
	}
}

// TestTheRigsWaitIsNotEndedByAnEarlierOpensError fails if the rig's wait
// for a session ends with the error of an Open that failed before the wait
// began, so that a test fails on a fault that is not its own.
func TestTheRigsWaitIsNotEndedByAnEarlierOpensError(t *testing.T) {
	refusing := &refusedTools{}
	r := newDGRig(t, func(r *dgRig) {
		refusing.heldTools = r.tools
		r.functions = refusing
	})
	r.hear("Wispr, what is happening?")
	waitUntil(t, "the refused Open", func() bool { return r.failedOpens.Load() == 1 })
	refusing.allowed.Store(true)
	c := r.wake("and when does it ship?")
	if c.obs == nil {
		t.Fatal("control: the second wake opened no session")
	}
}

// --- c-dgagent ---

// lateResultReachesTheAgent has the agent call a function, say a word and
// fall quiet while the call runs, until its exchange ends past the work wait,
// and the result come 15 s after that end: it says what kept the result from
// Deepgram, or played the agent's answer to it on the speaker, or "" when the
// result reached it on the open session, the answer was held, and the
// session closed once it was said. It reads the speaker once the session has
// decided the answer's delivery, by its fragment key, which it decides once
// it has all of the answer's audio and, if it plays it, once that audio has
// played, and once a marker played after that decision has ended
// (playMarker).
func lateResultReachesTheAgent(t *testing.T, r *dgRig) string {
	t.Helper()
	c := r.wake("what is happening with INFRA-1027?")
	c.call("fc_1")
	r.tools.waitRun(t)
	c.answer(t, "Let me check.")
	r.quietPastWork()
	waitUntil(t, "the exchange to end", c.obs.held)
	r.clock.Advance(15 * time.Second)
	if c.closed() {
		return "the session closed before the result came, 15 s after its exchange ended"
	}
	r.tools.answer("fc_1")
	deadline := time.Now().Add(liveWait)
	for !slices.Contains(c.responses(), "fc_1") {
		if c.closed() || time.Now().After(deadline) {
			return "fc_1's result, 15 s after its exchange ended, never reached Deepgram"
		}
		time.Sleep(5 * time.Millisecond)
	}
	// The answer comes past the exchange's end: held, its words reported,
	// and nothing of it on the speaker.
	n, started := c.obs.count(voice.Said), r.voiceStarts()
	c.ConversationText("assistant", "It is in review.")
	c.Samples(tone(100 * time.Millisecond))
	c.AgentAudioDone()
	var key string
	waitUntil(t, "the loop to handle the held answer's words", func() bool { key = c.obs.saidAfter(n); return key != "" })
	c.obs.delivered(t, key)
	playMarker(t, r.out)
	if r.voiceStarts() > started {
		return `the late answer "It is in review." played after its exchange ended`
	}
	r.clock.Advance(time.Second) // past the answer's words settling (real time)
	waitUntil(t, "the answer to end the call", func() bool { return c.obs.Pending() == 0 })
	r.clock.Advance(voice.LoopCheckEvery)
	select {
	case <-c.Done():
	case <-time.After(liveWait):
		return "the session stayed open once nothing was pending"
	}
	return ""
}

// TestASessionStaysOpenWhileACallIsPending fails if the Deepgram session
// closes at its exchange's end while a call is pending, so a result that
// comes 15 s after that end never reaches the model, or if the answer to it
// plays, or the session stays open once it answered. Its
// controls are a session that closes as its exchange ends, whose lost result
// the check must name, and one that ignores HoldAudio, whose played answer it
// must name.
func TestASessionStaysOpenWhileACallIsPending(t *testing.T) {
	if got := lateResultReachesTheAgent(t, newDGRig(t, nil)); got != "" {
		t.Fatal(got)
	}
	t.Run("control: a session closed at its exchange's end", func(t *testing.T) {
		got := lateResultReachesTheAgent(t, newDGRig(t, func(r *dgRig) {
			r.wrap = func(o *observed) voice.Conversation { return closesAtTheEnd{o} }
		}))
		if !strings.Contains(got, "fc_1") && !strings.Contains(got, "closed") {
			t.Fatalf("the check passed a session closed at its exchange's end: %q", got)
		}
	})
	t.Run("control: a session that ignores HoldAudio", func(t *testing.T) {
		got := lateResultReachesTheAgent(t, newDGRig(t, func(r *dgRig) { r.ignoreHold = true }))
		if !strings.Contains(got, "played") {
			t.Fatalf("the check passed a session whose late answer played: %q", got)
		}
	})
}

// TestAFollowUp7sAfterTheAgentIsHeard fails if a follow-up with no wake
// phrase, 7.4 s after the agent's last word, does not reach Deepgram, or a
// call's heard text, or if the room's audio stops 9 s after it.
func TestAFollowUp7sAfterTheAgentIsHeard(t *testing.T) {
	r := newDGRig(t, nil)
	c := r.wake("what is happening?")
	c.answer(t, "It is in review.")
	r.clock.Advance(7400 * time.Millisecond)
	r.hear("And when does it ship?")
	r.writeTap(voice.TapRate/4, 30000)
	waitUntil(t, "the follow-up's audio at Deepgram", func() bool { return hasMarker(c.samples(), 30000) })
	c.call("fc_1")
	if call := r.tools.waitRun(t); !strings.Contains(call.Heard, "when does it ship") {
		t.Errorf("the call heard %q, want the follow-up in it", call.Heard)
	}
	r.clock.Advance(9 * time.Second)
	r.writeTap(voice.TapRate/4, -30000)
	waitUntil(t, "the room's audio 9 s after the follow-up", func() bool { return hasMarker(c.samples(), -30000) })
}

// TestAChainedLateCallKeepsItsExchange fails if a call the agent chains
// after its first call's result, once that exchange ended and a second one
// runs on a second session, takes the newer exchange or its heard text.
func TestAChainedLateCallKeepsItsExchange(t *testing.T) {
	r := newDGRig(t, nil)
	first := r.wake("what is happening with INFRA-1027?")
	first.call("fc_1")
	call1 := r.tools.waitRun(t)
	r.quietPastWork()
	waitUntil(t, "the first exchange to end", first.obs.held)
	second := r.wake("and what is the budget?")
	if first.closed() {
		t.Fatal("control: the first session closed; both must be open")
	}
	r.tools.answer("fc_1")
	waitUntil(t, "fc_1's result at Deepgram", func() bool { return slices.Contains(first.responses(), "fc_1") })
	first.call("fc_2") // chained on fc_1's result
	call2 := r.tools.waitRun(t)
	if call2.ID != "fc_2" {
		t.Fatalf("ran %s, want fc_2", call2.ID)
	}
	if call2.Exchange != call1.Exchange || call2.Heard != call1.Heard || !call2.HeardFrom.Equal(call1.HeardFrom) {
		t.Errorf("fc_2 took exchange %d heard %q from %v, want fc_1's exchange %d heard %q from %v",
			call2.Exchange, call2.Heard, call2.HeardFrom, call1.Exchange, call1.Heard, call1.HeardFrom)
	}
	if strings.Contains(call2.Heard, "budget") {
		t.Errorf("fc_2 heard the second exchange's %q", call2.Heard)
	}
	second.call("fc_3")
	if call3 := r.tools.waitRun(t); call3.Exchange == call1.Exchange || !strings.Contains(call3.Heard, "budget") {
		t.Errorf("control: the second session's call took exchange %d heard %q, want the second exchange, apart from fc_1's %d",
			call3.Exchange, call3.Heard, call1.Exchange)
	}
	if second.closed() {
		t.Error("the second session closed")
	}
}

// --- c-tap ---

// deepgramClosesOnConsent is c-tap's Deepgram row of
// TestExchangeClosesOnEveryConsentEvent, the rig's conversations wrapped by
// wrap when it is set. With the loop's clock standing still, it fails the
// test where the consent event do leaves the session's socket open, its
// speech playing, its running call alive, a call answered or no stop line,
// and it says which of the agent's audio began on the speaker after do, or ""
// when none did. It compares no elapsed time: the loop's own 500 ms are
// checked in package voice's bubbles (TestExchangeClosesOnEveryConsentEvent
// there), and that Close lets no time pass before the socket closes in
// dgagent.TestCloseResetsTheSocketBeforeAnyWait. The speaker takes no frame
// after the first of the agent's speech until the session's Close has
// returned (heldSpeaker), as in liveClosesOnConsent.
func deepgramClosesOnConsent(t *testing.T, do func(*dgRig), wrap func(*dgRig) func(*observed) voice.Conversation) string {
	t.Helper()
	speaker := &heldSpeaker{release: make(chan struct{})}
	r := newDGRig(t, func(r *dgRig) {
		r.device = speaker
		if wrap != nil {
			r.wrap = wrap(r)
		}
	})
	t.Cleanup(speaker.let)
	arm := speaker.armAfterWake(t, r.out)
	c := r.wake("what is happening?")
	c.call("fc_1")
	r.tools.waitRun(t)
	c.ConversationText("assistant", "Here is a long answer.")
	arm()
	c.Samples(tone(3 * time.Second))
	waitUntil(t, "the agent speaking on the speaker", func() bool { return r.voiceStarts() > 0 })
	do(r)
	select {
	case <-c.Done():
	case <-time.After(liveWait):
		t.Fatal("the session's socket stayed open after the consent event")
	}
	select {
	case <-c.obs.closeDone:
	case <-time.After(liveWait):
		t.Fatal("the loop's Close of the session did not return")
	}
	speaker.let()
	waitUntil(t, "the speaker to cut the agent's speech", r.cancelledSpeech)
	waitUntil(t, "the running call's context to end", func() bool { return r.tools.ctxOf("fc_1").Err() != nil })
	if got := c.responses(); len(got) > 0 {
		t.Errorf("a call was answered after the consent event: %v", got)
	}
	if !slices.Contains(r.timing(), "stop") {
		t.Errorf("timing lines %v, want a stop line", r.timing())
	}
	playMarker(t, r.out)
	if n := r.voiceStarts(); n > 1 {
		return fmt.Sprintf("%d speeches of the agent's audio began on the speaker after the consent event", n-1)
	}
	return ""
}

// deepgramConsentEvents are the consent events of c-tap.
var deepgramConsentEvents = []struct {
	name string
	do   func(*dgRig)
}{
	{"gate closing", func(r *dgRig) { r.closeGate() }},
	{"Jabra press", func(r *dgRig) { r.l.Stop("Jabra button") }},
	{"shutdown", func(r *dgRig) { r.l.Close() }},
}
