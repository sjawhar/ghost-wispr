package voice_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
	"github.com/sjawhar/ghost-wispr/internal/meeting"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// The rows here carry the names of c-exchange's and c-tap's checks in
// verification.md, run on the exchange loop over GPT-Live's real session and
// gptlivetest's fake Live server, with the loop's test clock. Package voice
// holds the same names over fake voices of both lifecycles.

// liveWait bounds a wait for something a test over a real voice session is
// owed: an event, a call, a journal line, a closed socket, the end of a
// speech. Each such wait returns as soon as the thing comes, so the bound
// only guards a hang: a loaded host can hold the loop or a session for
// seconds with nothing wrong.
const liveWait = 60 * time.Second

// waitUntil waits up to liveWait for cond.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(liveWait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// --- the conversation as the loop sees it ---

// observed is the real session as the loop gets it: each event it sends is
// followed by a zero event, which the loop takes only once it handled the
// one before, so a test knows what the loop has handled. ignoreHold and
// muteOnSpeech break it on purpose, for the checks' controls.
type observed struct {
	voice.Conversation
	out          chan voice.TalkEvent
	ignoreHold   bool
	muteOnSpeech bool
	// closeDone closes once the loop's Close of the conversation, its
	// control's wrapper included, has returned (closeReturns).
	closeDone chan struct{}

	mu      sync.Mutex
	handled []voice.TalkEventKind
	events  []voice.TalkEvent
	holds   []bool
}

func observe(c voice.Conversation, ignoreHold, muteOnSpeech bool) *observed {
	o := &observed{Conversation: c, out: make(chan voice.TalkEvent), ignoreHold: ignoreHold, muteOnSpeech: muteOnSpeech, closeDone: make(chan struct{})}
	go func() {
		defer close(o.out)
		for e := range c.Events() {
			if o.muteOnSpeech && e.Kind == voice.SpeechStarted {
				_ = c.Mute(true)
			}
			o.out <- e
			o.out <- voice.TalkEvent{}
			o.mu.Lock()
			o.events = append(o.events, e)
			o.handled = append(o.handled, e.Kind)
			o.mu.Unlock()
		}
	}()
	return o
}

func (o *observed) Events() <-chan voice.TalkEvent { return o.out }

func (o *observed) HoldAudio(hold bool) {
	o.mu.Lock()
	o.holds = append(o.holds, hold)
	o.mu.Unlock()
	if hold && o.ignoreHold {
		return
	}
	o.Conversation.HoldAudio(hold)
}

// count is how many events of kind the loop has handled.
func (o *observed) count(kind voice.TalkEventKind) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for _, k := range o.handled {
		if k == kind {
			n++
		}
	}
	return n
}

// saidAfter is the fragment key of the Said event the loop handled after
// its first n, or "" while it has handled no more.
func (o *observed) saidAfter(n int) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i := range o.events {
		if o.events[i].Kind != voice.Said {
			continue
		}
		if n == 0 {
			return o.events[i].Fragment
		}
		n--
	}
	return ""
}

// outcomeOf is the session's decision on the fragment key, or 0 while the
// loop has handled none.
func (o *observed) outcomeOf(key string) voice.Outcome {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i := range o.events {
		if e := &o.events[i]; e.Kind == voice.Delivered && slices.Contains(e.Fragments, key) {
			return e.Outcome
		}
	}
	return 0
}

// delivered waits for the session's decision on the fragment key, and
// returns it.
func (o *observed) delivered(t *testing.T, key string) voice.Outcome {
	t.Helper()
	waitUntil(t, "delivery of "+key, func() bool { return o.outcomeOf(key) != 0 })
	return o.outcomeOf(key)
}

func (o *observed) held() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.holds) > 0 && o.holds[len(o.holds)-1]
}

// liveVoice is GPT-Live's real voice, each conversation observed.
type liveVoice struct {
	*gptlive.Voice
	r *liveRig
}

func (v liveVoice) Open(ctx context.Context, s *voice.Start) (voice.Conversation, error) {
	v.r.mu.Lock()
	failed := v.r.openFailed
	v.r.mu.Unlock()
	c, err := v.Voice.Open(ctx, s)
	if err != nil {
		select {
		case failed <- err:
		default:
		}
		return nil, err
	}
	if v.r.installing != nil {
		v.r.installing <- c
		<-v.r.installGate
	}
	o := observe(c, v.r.ignoreHold, v.r.muteOnSpeech)
	v.r.opened <- o
	var conv voice.Conversation = o
	if v.r.wrap != nil {
		conv = v.r.wrap(o)
	}
	return &closeReturns{Conversation: conv, done: o.closeDone}, nil
}

// closeReturns closes done once Close has returned: after that, nothing of
// the conversation, or of a control's wrapper around it, writes to the
// speaker.
type closeReturns struct {
	voice.Conversation
	done chan struct{}
	once sync.Once
}

func (c *closeReturns) Close() error {
	err := c.Conversation.Close()
	c.once.Do(func() { close(c.done) })
	return err
}

// --- the fake Live server's side ---

// liveConn is one GPT-Live connection as the fake server keeps it: its
// session.start, and every client event after it with when it came.
type liveConn struct {
	*gptlivetest.Conn
	start gptlivetest.ClientEvent
	obs   *observed

	mu       sync.Mutex
	events   []gptlivetest.ClientEvent
	at       []time.Time
	fragment uint64
}

func (c *liveConn) collect() {
	for {
		select {
		case e := <-c.Events():
			c.mu.Lock()
			c.events = append(c.events, e)
			c.at = append(c.at, time.Now())
			c.mu.Unlock()
			if e.Type == gptlivetest.SessionClose {
				c.SessionClosed()
			}
		case <-c.Done():
			return
		}
	}
}

// got is every client event of type kind so far.
func (c *liveConn) got(kind string) []gptlivetest.ClientEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []gptlivetest.ClientEvent
	for i := range c.events {
		if c.events[i].Type == kind {
			out = append(out, c.events[i])
		}
	}
	return out
}

// firstAt is when the first client event of type kind came; zero if none.
func (c *liveConn) firstAt(kind string) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.events {
		if c.events[i].Type == kind {
			return c.at[i]
		}
	}
	return time.Time{}
}

func (c *liveConn) waitFor(t *testing.T, what, kind string, n int) {
	t.Helper()
	waitUntil(t, what, func() bool { return len(c.got(kind)) >= n })
}

// contexts is the text of every session.thinking.append so far.
func (c *liveConn) contexts() []string {
	var out []string
	events := c.got(gptlivetest.SessionThinking)
	for i := range events {
		out = append(out, events[i].Content)
	}
	return out
}

// samples is every sample of room audio the server received.
func (c *liveConn) samples(t *testing.T) []int16 {
	t.Helper()
	var out []int16
	events := c.got(gptlivetest.SessionAudioAppend)
	for i := range events {
		pcm, err := base64.StdEncoding.DecodeString(events[i].Audio)
		if err != nil {
			t.Fatalf("room audio %q: %v", events[i].Audio, err)
		}
		for j := 0; j+1 < len(pcm); j += 2 {
			out = append(out, int16(binary.LittleEndian.Uint16(pcm[j:])))
		}
	}
	return out
}

// inputHas reports whether session.start's input holds text.
func (c *liveConn) inputHas(text string) bool {
	return slices.ContainsFunc(c.start.Session.Input, func(in gptlivetest.Input) bool { return strings.Contains(in.Text, text) })
}

// tone is d of GPT-Live's audio, 24 kHz PCM16.
func tone(d time.Duration) []int16 {
	s := make([]int16, int(d/time.Millisecond)*gptlive.SampleRate/1000)
	for i := range s {
		s[i] = int16(3000 + i%500)
	}
	return s
}

// answer has GPT-Live say text in 100 ms of loud audio on its stream, and
// returns once the loop handled the speech's end, which D1 puts at the delta
// in which 2 s of stream with no loud frame complete.
func (c *liveConn) answer(t *testing.T, text string) {
	t.Helper()
	n := c.obs.count(voice.SpeechEnded)
	c.timedText(text, 0)
	c.QueueAudio(tone(100 * time.Millisecond))
	waitUntil(t, "the loop to handle the end of GPT-Live's "+text, func() bool { return c.obs.count(voice.SpeechEnded) > n })
}

// speak has GPT-Live start to say text in d of loud audio on its stream, and
// returns once the loop handled the speech's start.
func (c *liveConn) speak(t *testing.T, text string, d time.Duration) {
	t.Helper()
	n := c.obs.count(voice.SpeechStarted)
	c.timedText(text, 0)
	c.QueueAudio(tone(d))
	waitUntil(t, "the loop to handle the start of GPT-Live's "+text, func() bool { return c.obs.count(voice.SpeechStarted) > n })
}

// timedText anchors a transcript on the fake connection's primary clock.
func (c *liveConn) timedText(text string, leadMS int64) string {
	start := max(int64(0), c.PrimarySamples()/24-leadMS)
	c.mu.Lock()
	c.fragment++
	key := fmt.Sprintf("live-fragment-%d", c.fragment)
	c.mu.Unlock()
	c.OutputTranscriptAt(text, start, start+100, key)
	return key
}

func (c *liveConn) waitDelivery(t *testing.T, key string, want voice.Outcome) {
	t.Helper()
	if got := c.obs.delivered(t, key); got != want {
		t.Fatalf("delivery of %s = %v, want %v", key, got, want)
	}
}

// fence has what the loop told GPT-Live so far reach the server: the loop's
// talks run what they queued (FlushTalks), and a context the session sends
// after that comes, behind all of it on the socket.
func (r *liveRig) fence(t *testing.T, c *liveConn) {
	t.Helper()
	if !voice.FlushTalks(r.l, liveWait) {
		t.Fatal("the loop's talks did not run what they queued")
	}
	r.mu.Lock()
	r.fences++
	text := fmt.Sprintf("fence %d", r.fences)
	r.mu.Unlock()
	if err := c.obs.Context(context.Background(), text); err != nil {
		t.Fatalf("send the fence: %v", err)
	}
	waitUntil(t, "the fence to reach the server", func() bool { return slices.Contains(c.contexts(), text) })
}

func (c *liveConn) timedAnswer(t *testing.T, text string, want voice.Outcome) {
	t.Helper()
	ended := c.obs.count(voice.SpeechEnded)
	waitUntil(t, "the primary clock to reach 600 ms", func() bool { return c.PrimarySamples() >= 600*24 })
	key := c.timedText(text, 600)
	c.QueueAudio(tone(100 * time.Millisecond))
	c.WaitSent(t)
	c.waitDelivery(t, key, want)
	if want == voice.OutcomeConfirmed {
		waitUntil(t, "the played answer to end", func() bool { return c.obs.count(voice.SpeechEnded) > ended })
	}
}

func TestTimedAnswerFixtureDistinguishesPlayedAndHeld(t *testing.T) {
	t.Run("played", func(t *testing.T) {
		r := newLiveRig(t, nil)
		c := r.wake("what happened?")
		c.timedAnswer(t, "Played control.", voice.OutcomeConfirmed)
		for _, turn := range c.obs.Saved() {
			if turn.Role == "assistant" && turn.Text == "Played control." {
				return
			}
		}
		t.Fatalf("confirmed control absent from Saved: %+v", c.obs.Saved())
	})
	t.Run("held", func(t *testing.T) {
		r := newLiveRig(t, nil)
		c := r.wake("what happened?")
		c.DelegationCreated("work", "response")
		r.quietPastWork()
		waitUntil(t, "held output", c.obs.held)
		c.timedAnswer(t, "Held control.", voice.OutcomeHeld)
		for _, turn := range c.obs.Saved() {
			if strings.Contains(turn.Text, "Held control.") {
				t.Fatalf("held control entered Saved: %+v", turn)
			}
		}
	})
}

// noneOf fails if a client event of type kind comes within d.
func (c *liveConn) noneOf(t *testing.T, what, kind string, d time.Duration) {
	t.Helper()
	before := len(c.got(kind))
	time.Sleep(d)
	if got := c.got(kind); len(got) > before {
		t.Fatalf("%s: the server received %s: %s", what, kind, got[before].Raw)
	}
}

// --- the loop's side ---

// liveTools is the function set: dispatch_read, answered ok at once unless
// hold is set, when it waits for its context.
type liveTools struct {
	mu   sync.Mutex
	hold bool
	runs []tools.Call
	ctxs map[string]context.Context
	ran  chan tools.Call
}

func (*liveTools) Functions() []tools.Function {
	return []tools.Function{{
		Name: "dispatch_read", Description: "Read a Dispatch item.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"ref":{"type":"string"}},"required":["ref"],"additionalProperties":false}`),
	}}
}

//nolint:gocritic // hugeParam: Tools.Run's contract passes the call by value.
func (f *liveTools) Run(ctx context.Context, c tools.Call) tools.Result {
	f.mu.Lock()
	f.runs = append(f.runs, c)
	f.ctxs[c.ID] = ctx
	hold := f.hold
	f.mu.Unlock()
	f.ran <- c
	if hold {
		<-ctx.Done()
		return tools.Result{Output: `{"error":"cancelled"}`, Status: tools.StatusCancelled}
	}
	return tools.Result{Output: `{"status":"in review"}`, Status: tools.StatusOK}
}

func (*liveTools) Sending() bool { return false }
func (*liveTools) Cancel(string) {}

func (f *liveTools) waitRun(t *testing.T) tools.Call {
	t.Helper()
	select {
	case c := <-f.ran:
		return c
	case <-time.After(liveWait):
		t.Fatal("no function ran")
		return tools.Call{}
	}
}

func (f *liveTools) ctxOf(id string) context.Context {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ctxs[id]
}

// liveRig is the exchange loop over GPT-Live's real session and the fake
// Live server, in recorder session sess-1, on the loop's test clock.
type liveRig struct {
	t            *testing.T
	clock        *fakeclock.Clock
	server       *gptlivetest.Server
	out          *audio.Output
	device       audio.PlaybackStream // the Output's stream; nil is a paced device
	tap          *voice.Tap
	tools        *liveTools
	actTools     voice.Tools
	rec          voice.Recorder
	waiting      voice.WaitingLight
	l            *voice.Loop
	opened       chan *observed
	ignoreHold   bool
	muteOnSpeech bool
	installing   chan voice.Conversation
	installGate  chan struct{}
	// wrap, if set, wraps each conversation, for a check's control.
	wrap func(*observed) voice.Conversation
	// token is GPT-Live's access token source.
	token func(context.Context) (string, error)
	// gpt is the voice that the next wake finds set (setVoice).
	gpt *gptlive.Voice
	// bubble, set by a change in a test that runs in a testing/synctest
	// bubble, makes the rig fit for one: GPT-Live's server is in memory
	// (gptlivetest.NewMemServer) and the loop writes its journal on its
	// caller (voice.NewBubbleLoopOn).
	bubble bool

	mu sync.Mutex
	// openFailed has the error of each Open of the loop that began while it
	// was set; connection sets a new one, so its wait sees no earlier
	// Open's error.
	openFailed chan error
	// session is the rig's model of the meeting recording, "" between two;
	// epoch is the open epoch of the room's words with none (liveRig.placement).
	session  string
	seq      uint64
	epoch    uint64
	start    float64
	closings int
	lines    []string
	told     []string // each wake_told line: its session and its fields
	speeches []audio.SpeechEvent
	fences   int
}

// newLiveRig is the rig; change, if set, changes it before the loop starts.
func newLiveRig(t *testing.T, change func(*liveRig)) *liveRig {
	t.Helper()
	r := &liveRig{
		t: t, clock: fakeclock.New(t, time.Now()), tap: voice.NewTap(),
		tools:  &liveTools{ctxs: map[string]context.Context{}, ran: make(chan tools.Call, 8)},
		opened: make(chan *observed, 4), session: "sess-1", seq: 1, epoch: 1,
	}
	r.token = func(context.Context) (string, error) { return "access-token", nil }
	if change != nil {
		change(r)
	}
	newServer, newLoop := gptlivetest.NewServer, voice.NewLoopOn
	if r.bubble {
		newServer, newLoop = gptlivetest.NewMemServer, voice.NewBubbleLoopOn
	}
	r.server = newServer(t)
	r.setVoice()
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
	configuredTools := voice.Tools(r.tools)
	if r.actTools != nil {
		configuredTools = r.actTools
	}
	r.l = newLoop(&voice.LoopConfig{
		Voice: func() (voice.Voice, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			return liveVoice{Voice: r.gpt, r: r}, nil
		},
		Tools:    configuredTools,
		Recorder: r.rec,
		Waiting:  r.waiting,
		Red:      func() bool { return true },
		Tap:      r.tap,
		Output:   r.out,
		Detector: transcript.New([]string{"Wispr", "Ghost Wispr"}),
		Barrier:  func(run func()) { r.l.Apply(meeting.Barrier{Run: run}) },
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
	if r.session != "" {
		r.l.Apply(meeting.Started{Session: r.session, Seq: r.seq, SettledAt: r.clock.Now()})
	}
	return r
}

// result is a transcript of text that arrives now, its words captured 0.2 s
// apart, the last ending captured just before it arrived.
func (r *liveRig) result(text string, final bool) *voice.Transcript {
	r.mu.Lock()
	closings, start := r.closings, r.start
	if final {
		r.start += 5
	}
	r.mu.Unlock()
	now := r.clock.Now()
	fields := strings.Fields(text)
	tr := &voice.Transcript{Text: text, IsFinal: final, SpeechFinal: final, Closings: closings, GateOpen: true, At: now, Mono: monoclock.Now().Mono}
	for i, w := range fields {
		at := now.Add(-time.Duration(len(fields)-i) * 200 * time.Millisecond)
		ws := start + 0.2*float64(i)
		tr.Words = append(tr.Words, voice.Word{Text: w, Start: ws, End: ws + 0.15, At: at})
	}
	if len(tr.Words) > 0 {
		tr.From, tr.FromExact = tr.Words[0].At, true
	}
	tr.Placement = r.placement()
	return tr
}

// placedIn places a result's words, and a wake in it, in meeting id.
func placedIn(id string) meeting.Placement {
	o := meeting.Owner{Kind: meeting.Decided, Session: id}
	return meeting.Placement{Meeting: o, Before: o, After: o}
}

// placement is where the rig's model puts a result's words now: in the meeting
// recording, or undecided in the open epoch, which the next start decides.
func (r *liveRig) placement() meeting.Placement {
	r.mu.Lock()
	defer r.mu.Unlock()
	o := meeting.Owner{Kind: meeting.Decided, Session: r.session}
	if r.session == "" {
		o = meeting.Owner{Kind: meeting.Undecided, Epoch: r.epoch}
	}
	return meeting.Placement{Meeting: o, Before: o, After: o}
}

func (r *liveRig) hear(text string) { r.l.Heard(r.result(text, true)) }

// setVoice sets another voice than the one set, as a change of the settings
// does: the next wake opens it.
func (r *liveRig) setVoice() {
	r.t.Helper()
	v, err := gptlive.New(&gptlive.Config{URL: r.server.URL(), Dial: r.server.Dial(), BackendModel: "gpt-backend-example", OpenBound: gptlivetest.NoOpenBound, Token: r.token})
	if err != nil {
		r.t.Fatal(err)
	}
	r.mu.Lock()
	r.gpt = v
	r.mu.Unlock()
}

// wake says "Wispr, question" and returns the session it opens: it takes
// the GPT-Live connection, starts its session, and starts its stream.
// GPT-Live's primary connection sends a 100 ms output audio delta every
// 100 ms from session.started until close, silence as zeros (D1).
func (r *liveRig) wake(question string) *liveConn {
	r.t.Helper()
	conn, failed, err := r.connection(question)
	if err != nil {
		r.t.Fatalf("the loop's Open failed: %v", err)
	}
	c := &liveConn{Conn: conn, start: conn.Start(r.t)}
	conn.Stream(r.t)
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

// connection says "Wispr, question" and waits for the GPT-Live connection
// the loop's Open makes, or for that Open's error when it fails before it
// connects. failed has the errors of the Opens that began since.
func (r *liveRig) connection(question string) (conn *gptlivetest.Conn, failed <-chan error, err error) {
	r.t.Helper()
	ch := make(chan error, 4)
	r.mu.Lock()
	r.openFailed = ch
	r.mu.Unlock()
	r.hear("Wispr, " + question)
	conn, err = r.server.ConnectionOrError(r.t, ch)
	return conn, ch, err
}

// TestTheGPTLiveRigsWaitEndsWithAnOpenThatFailsBeforeItConnects fails if
// the GPT-Live rig's wait for a session outlasts an Open that failed before
// it connected: the wait must end with that Open's error, not at liveWait.
func TestTheGPTLiveRigsWaitEndsWithAnOpenThatFailsBeforeItConnects(t *testing.T) {
	r := newLiveRig(t, func(r *liveRig) {
		r.token = func(context.Context) (string, error) { return "", errors.New("no token in this test") }
	})
	if _, _, err := r.connection("what is happening?"); err == nil || !strings.Contains(err.Error(), "no token in this test") {
		t.Fatalf("the rig's wait for a session ended with %v, want the Open's token error", err)
	}
}

// quiet runs the clock past the quiet that ends an exchange.
func (r *liveRig) quiet() { r.clock.Advance(voice.ExchangeQuietWait + 100*time.Millisecond) }

// quietPastWork runs the clock past the wait that ends an exchange whose
// voice still works after the last speech in it.
func (r *liveRig) quietPastWork() { r.clock.Advance(voice.LoopWorkWait + 100*time.Millisecond) }

func (r *liveRig) closeGate() {
	r.mu.Lock()
	r.closings++
	n := r.closings
	r.mu.Unlock()
	r.l.GateClosed(n)
}

func (r *liveRig) endSession() {
	r.mu.Lock()
	id := r.session
	r.session = ""
	r.mu.Unlock()
	r.l.Apply(meeting.Ended{Session: id})
}

// startSession has id start recording: its fact decides the open epoch.
func (r *liveRig) startSession(id string) {
	r.mu.Lock()
	r.session = id
	r.seq++
	f := meeting.Started{Session: id, Seq: r.seq, SettledAt: r.clock.Now(), Epochs: []uint64{r.epoch}}
	r.epoch++
	r.mu.Unlock()
	r.l.Apply(f)
}

// voiceStarts is how many speeches of the voice input the speaker began.
func (r *liveRig) voiceStarts() int {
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

// voiceQuiet reports whether the speaker ended every speech of the voice
// input it began.
func (r *liveRig) voiceQuiet() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, e := range r.speeches {
		if e.Started {
			n++
		} else {
			n--
		}
	}
	return n == 0
}

func (r *liveRig) cancelledSpeech() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.ContainsFunc(r.speeches, func(e audio.SpeechEvent) bool { return !e.Started && e.Cancelled })
}

func (r *liveRig) timing() []string {
	if !r.bubble && !voice.FlushJournal(liveWait) {
		r.t.Fatal("the journal did not write the loop's lines within liveWait")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.lines)
}

// wakeTold is every wake_told line so far.
func (r *liveRig) wakeTold() []string {
	r.timing()
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.told)
}

// count is how many timing lines of event were written.
func (r *liveRig) count(event string) int {
	n := 0
	for _, e := range r.timing() {
		if e == event {
			n++
		}
	}
	return n
}

// writeTap writes n samples of marker base to the tap, in 250 ms buffers.
func (r *liveRig) writeTap(n int, base int16) {
	r.t.Helper()
	for off := 0; off < n; off += voice.TapRate / 4 {
		size := min(voice.TapRate/4, n-off)
		b := make([]byte, 2*size)
		for i := range size {
			binary.LittleEndian.PutUint16(b[2*i:], uint16(base+int16(i%1000)))
		}
		if _, err := r.tap.Write(b); err != nil {
			r.t.Fatal(err)
		}
	}
}

// hasMarker reports whether samples hold a sample of marker base (base to
// base+999, as writeTap writes them).
func hasMarker(samples []int16, base int16) bool {
	return slices.ContainsFunc(samples, func(s int16) bool { return s >= base && int(s) < int(base)+1000 })
}

// --- c-exchange ---

// TestAWakeOpensOrUnmutesTheSession fails if a wake does not open GPT-Live's
// session with the saved conversation and the room's last two minutes in
// session.input, or if a later wake opens another session instead of
// unmuting the one it has.
func TestAWakeOpensOrUnmutesTheSession(t *testing.T) {
	voice.RunParallel(t)
	r := newLiveRig(t, nil)
	r.hear("RECENT-MARK the budget is due.")
	r.clock.Advance(30 * time.Second)
	first := r.wake("what is happening?")
	first.InputTranscript("SAVED-MARK what is happening?")
	// The clock jumps to the end of the exchange, which on the unit comes 10 s
	// after the answer: by then GPT-Live's session has decided that the room
	// heard it. An end before that decision makes the answer one held back.
	first.timedAnswer(t, "It is in review.", voice.OutcomeConfirmed)
	r.quiet()
	first.waitFor(t, "the first session's input muted", gptlivetest.SessionMute, 1)
	first.SessionClosed() // OpenAI ends it
	waitUntil(t, "the loop to handle the first session's end", func() bool { return first.obs.count(voice.Closed) > 0 })
	c := r.wake("and when does it ship?")
	if !c.inputHas("SAVED-MARK") || !c.inputHas("RECENT-MARK") {
		t.Errorf("session.input %+v lacks the saved turn or the room's recent text", c.start.Session.Input)
	}
	if c.start.Session.Model != gptlive.DefaultModel || c.start.Session.Delegation.Type != "responses" ||
		!slices.ContainsFunc(c.start.Session.Delegation.Responses.Tools, func(tool gptlivetest.Tool) bool { return tool.Name == "dispatch_read" }) {
		t.Errorf("session.start %s, want %s with Responses delegation and the function set's functions", c.start.Raw, gptlive.DefaultModel)
	}
	waitUntil(t, "the held-results context at the open", func() bool { return slices.Contains(c.contexts(), voice.HeldResultsContext(nil)) })
	c.timedAnswer(t, "On Friday.", voice.OutcomeConfirmed)
	r.quiet()
	c.waitFor(t, "the input muted after the exchange", gptlivetest.SessionMute, 1)
	r.hear("Wispr, and who reviews it?")
	r.server.RequireNoConnection(t, 200*time.Millisecond)
	c.waitFor(t, "the input unmuted at the second wake", gptlivetest.SessionUnmute, 1)
	waitUntil(t, "the held-results context at the unmute", func() bool {
		n := 0
		for _, text := range c.contexts() {
			if text == voice.HeldResultsContext(nil) {
				n++
			}
		}
		return n == 2
	})
}

// TestQuietMutesInput fails if GPT-Live's input is not muted
// (session.input_audio.mute) 10 s after its last word with no room speech,
// or is muted sooner.
func TestQuietMutesInput(t *testing.T) {
	voice.RunParallel(t)
	r := newLiveRig(t, nil)
	c := r.wake("what is happening?")
	c.answer(t, "It is in review.")
	r.clock.Advance(voice.ExchangeQuietWait - 100*time.Millisecond)
	c.noneOf(t, "9.9 s after GPT-Live's last word", gptlivetest.SessionMute, 100*time.Millisecond)
	r.clock.Advance(200 * time.Millisecond)
	c.waitFor(t, "session.input_audio.mute 10 s after GPT-Live's last word", gptlivetest.SessionMute, 1)
}

// TestTheFirstWordsAfterTheWakeReachTheSession fails if the room audio of the
// wake and the words after it, said before their transcript came, does not
// reach GPT-Live's server, or if audio from before the wake word does.
func TestTheFirstWordsAfterTheWakeReachTheSession(t *testing.T) {
	voice.RunParallel(t)
	r := newLiveRig(t, nil)
	r.writeTap(voice.TapRate, 10000) // before the wake word
	r.writeTap(voice.TapRate, 20000) // the wake and the question, before their transcript
	c := r.wake("what is happening?")
	r.writeTap(voice.TapRate/4, -20000) // said after the transcript came
	waitUntil(t, "the question's audio and what follows it at the server", func() bool {
		s := c.samples(t)
		return hasMarker(s, 20000) && hasMarker(s, -20000)
	})
	if hasMarker(c.samples(t), 10000) {
		t.Error("GPT-Live's server got room audio from before the wake word")
	}
}

// appendSizes is how many samples each session.input_audio.append the server
// received holds.
func (c *liveConn) appendSizes(t *testing.T) []int {
	t.Helper()
	var out []int
	events := c.got(gptlivetest.SessionAudioAppend)
	for i := range events {
		pcm, err := base64.StdEncoding.DecodeString(events[i].Audio)
		if err != nil {
			t.Fatalf("room audio %q: %v", events[i].Audio, err)
		}
		out = append(out, len(pcm)/2)
	}
	return out
}

// TestTheRoomReachesGPTLiveIn20msAppendsEach20ms fails if the room's audio,
// which the microphone writes in 250 ms buffers, does not reach GPT-Live's
// server through the unit's voice path (the tap, the exchange loop, GPT-Live's
// session) as 20 ms appends, one each 20 ms of the tap's clock, as ghost-wispr
// measure gptlive-timeline's 20 ms way sends them. Two buffers, written 250 ms
// apart, must give no append at a write and exactly one more of 20 ms (480
// samples at 24 kHz, the stream's first one short in gptlive's resampler) at
// each 20 ms of the clock from the first: 12 for the first buffer, one across
// the two at 260 ms, and 12 for the second, 25 in all by 500 ms. On 250 ms
// buffers GPT-Live sent its text ahead of its audio in 118 of 125 answers, on
// 20 ms frames in 1 of 95 (INFRA-4592, run-d23buf-20261218-0035).
func TestTheRoomReachesGPTLiveIn20msAppendsEach20ms(t *testing.T) {
	voice.RunParallel(t)
	r := newLiveRig(t, func(r *liveRig) { r.tap = voice.NewTapOn(r.clock) })
	c := r.wake("what is happening?") // nothing written before: no replay
	const step = 10 * time.Millisecond
	// due is when each frame is due from the first write: the first buffer's
	// 12 at 20 ms each, then each 20 ms from the one across the two buffers.
	var due []time.Duration
	for k := 1; k <= 25; k++ {
		due = append(due, time.Duration(k)*voice.TapFrameEvery)
	}
	for at := time.Duration(0); at <= 520*time.Millisecond; at += step {
		if at%(250*time.Millisecond) == 0 && at < 500*time.Millisecond {
			r.writeTap(voice.TapRate/4, 10000)
		}
		want := 0
		for _, d := range due {
			if d <= at {
				want++
			}
		}
		waitUntil(t, fmt.Sprintf("%d appends at the server %v on", want, at), func() bool { return len(c.appendSizes(t)) >= want })
		got := c.appendSizes(t)
		if len(got) != want {
			t.Fatalf("%v after the first of two 250 ms buffers written 250 ms apart, GPT-Live's server got %d appends (%v samples), want %d: one each %v", at, len(got), got, want, voice.TapFrameEvery)
		}
		for j, n := range got {
			if n != 480 && (j > 0 || n != 479) {
				t.Fatalf("append %d holds %d samples, want 480 (20 ms at 24 kHz; the stream's first 479): %v", j+1, n, got)
			}
		}
		r.clock.Advance(step)
	}
	if s := c.samples(t); !hasMarker(s, 10000) {
		t.Error("the appends hold none of the room's marked audio")
	}
}

// TestAFollowUp7sAfterWisprIsHeard fails if a follow-up with no wake phrase,
// 7.4 s after GPT-Live's last word, does not reach its server, or a call's
// heard text, or if the input mutes 9 s after it.
func TestAFollowUp7sAfterWisprIsHeard(t *testing.T) {
	voice.RunParallel(t)
	r := newLiveRig(t, nil)
	c := r.wake("what is happening?")
	c.answer(t, "It is in review.")
	r.clock.Advance(7400 * time.Millisecond)
	r.hear("And when does it ship?")
	r.writeTap(voice.TapRate/4, 30000)
	waitUntil(t, "the follow-up's audio at the server", func() bool { return hasMarker(c.samples(t), 30000) })
	c.DelegationCreated("d1", "r1")
	c.FunctionCall("d1", "c1", "dispatch_read", json.RawMessage(`{"ref":"dispatch://INFRA-1027"}`))
	if call := r.tools.waitRun(t); !strings.Contains(call.Heard, "when does it ship") {
		t.Errorf("the call heard %q, want the follow-up in it", call.Heard)
	}
	r.clock.Advance(9 * time.Second)
	c.noneOf(t, "9 s after the follow-up", gptlivetest.SessionMute, 100*time.Millisecond)
}

// inputStaysOpen speaks 2 s of GPT-Live's audio and runs the clock 30 s
// while it plays: it says which mute reached the server while GPT-Live spoke,
// or "" when none did and the input muted once GPT-Live was quiet. It reads
// the mutes once all the loop told GPT-Live by then has reached the server
// (fence).
func inputStaysOpen(t *testing.T, r *liveRig) string {
	t.Helper()
	c := r.wake("what is happening?")
	c.speak(t, "Here is a long answer.", 2*time.Second)
	r.clock.Advance(30 * time.Second)
	r.fence(t, c)
	if muted := c.got(gptlivetest.SessionMute); len(muted) > 0 {
		return fmt.Sprintf("%s while GPT-Live spoke", muted[0].Raw)
	}
	waitUntil(t, "the end of GPT-Live's speech", func() bool { return c.obs.count(voice.SpeechEnded) > 0 })
	r.quiet()
	c.waitFor(t, "the input muted once GPT-Live was quiet", gptlivetest.SessionMute, 1)
	return ""
}

// TestInputStaysOpenWhileWisprSpeaks fails if GPT-Live's input is muted while
// it speaks, however long. Its control mutes the input as each speech starts:
// the check must name that mute.
func TestInputStaysOpenWhileWisprSpeaks(t *testing.T) {
	voice.RunParallel(t)
	if got := inputStaysOpen(t, newLiveRig(t, nil)); got != "" {
		t.Fatal(got)
	}
	t.Run("control: a mute while GPT-Live speaks", func(t *testing.T) {
		got := inputStaysOpen(t, newLiveRig(t, func(r *liveRig) { r.muteOnSpeech = true }))
		if !strings.Contains(got, gptlivetest.SessionMute) {
			t.Fatalf("the check passed a session that muted its input while GPT-Live spoke: %q", got)
		}
	})
}

// droppedOutsideTheExchange has GPT-Live speak an answer after its exchange
// ended: it says what of that answer reached the speaker, or "" when none did
// and GPT-Live was told the room has not heard it. A GPT-Live speech plays
// its 2 s quiet tail (D1, D2), and audio that follows that tail with no gap
// joins its speech on the speaker, where voiceStarts cannot see it: the late
// answer comes once the speaker ended the first speech. It reads the speaker
// once the session has decided the answer's delivery, which a session that
// plays the answer decides only once its audio has played, and once a marker
// played after that decision has ended (playMarker).
func droppedOutsideTheExchange(t *testing.T, r *liveRig) string {
	t.Helper()
	c := r.wake("what is happening?")
	c.DelegationCreated("d1", "r1")
	c.answer(t, "Let me check.")
	r.quietPastWork()
	c.waitFor(t, "the input muted once the exchange ended", gptlivetest.SessionMute, 1)
	waitUntil(t, "the audio held once the exchange ended", c.obs.held)
	waitUntil(t, "the speaker to end GPT-Live's first speech", r.voiceQuiet)
	started := r.voiceStarts()
	n := c.obs.count(voice.Said)
	waitUntil(t, "the primary clock to reach 600 ms", func() bool { return c.PrimarySamples() >= 600*24 })
	// A later response's text starts with a space, as on the wire, so that
	// its first word does not join the acknowledgement's last (D19).
	key := c.timedText(" It ships on Friday.", 600)
	c.QueueAudio(tone(100 * time.Millisecond))
	c.WaitSent(t)
	waitUntil(t, "the loop to handle GPT-Live's late words", func() bool { return c.obs.count(voice.Said) > n })
	outcome := c.obs.delivered(t, key)
	playMarker(t, r.out)
	if r.voiceStarts() > started {
		return `the speaker played GPT-Live's "It ships on Friday." after the exchange ended`
	}
	if outcome != voice.OutcomeHeld {
		t.Fatalf("delivery of %s = %v, want %v", key, outcome, voice.OutcomeHeld)
	}
	waitUntil(t, "GPT-Live told the room has not heard its answer", func() bool {
		return slices.Contains(c.contexts(), voice.HeldAnswerContext)
	})
	return ""
}

// TestSpeechOutsideAnExchangeIsDroppedAndHeld checks the held record as well
// as the audio gate. The control ignores HoldAudio and must name the leak.
func TestSpeechOutsideAnExchangeIsDroppedAndHeld(t *testing.T) {
	voice.RunParallel(t)
	rec := &liveHeldRecord{}
	r := newLiveRig(t, func(r *liveRig) { r.rec = rec })
	if got := droppedOutsideTheExchange(t, r); got != "" {
		t.Fatal(got)
	}
	r.clock.Advance(time.Second)
	waitUntil(t, "the late answer held in the record", func() bool { return rec.has("It ships on Friday.") })
	t.Run("control: a session that ignores HoldAudio", func(t *testing.T) {
		got := droppedOutsideTheExchange(t, newLiveRig(t, func(r *liveRig) { r.ignoreHold = true }))
		if !strings.Contains(got, "It ships on Friday.") {
			t.Fatalf("the check passed a session whose audio played after its exchange: %q", got)
		}
	})
}

// TestAnIdleSessionClosesAndItsConversationIsSaved fails if GPT-Live's
// session, muted for 2 minutes with nothing pending or playing, stays open,
// closes sooner, or loses its conversation.
func TestAnIdleSessionClosesAndItsConversationIsSaved(t *testing.T) {
	voice.RunParallel(t)
	r := newLiveRig(t, nil)
	c := r.wake("what is happening?")
	c.InputTranscript("SAVED-1 what is happening?")
	c.timedAnswer(t, "It is in review.", voice.OutcomeConfirmed)
	r.quiet()
	c.waitFor(t, "the input muted", gptlivetest.SessionMute, 1)
	r.clock.Advance(voice.LoopIdleClose - 2*time.Second)
	c.noneOf(t, "the muted session before 2 minutes", gptlivetest.SessionClose, 100*time.Millisecond)
	r.clock.Advance(3 * time.Second)
	c.waitFor(t, "the idle session to close", gptlivetest.SessionClose, 1)
	next := r.wake("and when does it ship?")
	if !next.inputHas("SAVED-1") || !next.inputHas("It is in review.") {
		t.Errorf("the next session's input %+v holds none of the saved conversation", next.start.Session.Input)
	}
}

// TestTheNextSessionStartsFromTheSavedConversation fails if a closed
// session's turns are not in the next session.input of the same recorder
// session, or if a turn or recent word of an ended recorder session reaches a
// later one.
func TestTheNextSessionStartsFromTheSavedConversation(t *testing.T) {
	voice.RunParallel(t)
	t.Run("the same recorder session", func(t *testing.T) {
		r := newLiveRig(t, nil)
		r.hear("RECENT-MARK the budget is due.")
		c := r.wake("what is happening?")
		c.InputTranscript("SAVED-MARK what is happening?")
		c.answer(t, "It is in review.")
		r.quiet()
		c.waitFor(t, "the input muted", gptlivetest.SessionMute, 1)
		c.SessionClosed()
		waitUntil(t, "the loop to handle the session's end", func() bool { return c.obs.count(voice.Closed) > 0 })
		next := r.wake("and when does it ship?")
		if !next.inputHas("SAVED-MARK") || !next.inputHas("RECENT-MARK") {
			t.Errorf("the next session.input %+v lacks the saved turn or the recent text", next.start.Session.Input)
		}
	})
	t.Run("across a recorder session's end", func(t *testing.T) {
		r := newLiveRig(t, nil)
		r.hear("RECENT-MARK the budget is due.")
		c := r.wake("what is happening?")
		c.InputTranscript("SAVED-MARK what is happening?")
		c.answer(t, "It is in review.")
		r.quiet()
		r.endSession()
		c.waitFor(t, "the ended recorder session's GPT-Live session to close", gptlivetest.SessionClose, 1)
		r.startSession("sess-2")
		next := r.wake("what is on the agenda?")
		if next.inputHas("SAVED-MARK") || next.inputHas("RECENT-MARK") {
			t.Errorf("the next recorder session's first session.input %+v holds words of the one that ended", next.start.Session.Input)
		}
	})
}

// TestAnExpiredSessionIsReopenedFromTheSave fails if a GPT-Live session that
// OpenAI ended (session.closed, or a lost connection) is not opened again at
// the next wake, seeded from its saved conversation.
func TestAnExpiredSessionIsReopenedFromTheSave(t *testing.T) {
	voice.RunParallel(t)
	for _, during := range []bool{false, true} {
		for _, end := range []struct {
			name string
			do   func(*liveConn)
		}{
			{"session.closed", func(c *liveConn) { c.SessionClosed() }},
			{"a lost connection", func(c *liveConn) { c.Drop() }},
		} {
			name := end.name + " between exchanges"
			if during {
				name = end.name + " during an exchange"
			}
			t.Run(name, func(t *testing.T) {
				r := newLiveRig(t, nil)
				c := r.wake("what is happening?")
				c.timedAnswer(t, "SAVED-EXPIRED It is in review.", voice.OutcomeConfirmed)
				if !during {
					r.quiet()
					c.waitFor(t, "the input muted", gptlivetest.SessionMute, 1)
				}
				end.do(c)
				waitUntil(t, "the loop to handle the session's end", func() bool { return c.obs.count(voice.Closed) > 0 })
				next := r.wake("and when does it ship?")
				if !next.inputHas("SAVED-EXPIRED") {
					t.Errorf("the reopened session.input %+v holds none of the ended one's conversation", next.start.Session.Input)
				}
			})
		}
	}
}

// TestNoSessionClosesWhileWorkIsPending fails if GPT-Live's muted session
// closes past 2 minutes while a delegation is pending: its function's output
// was answered while GPT-Live's acknowledgement still played, and its answer
// has not come.
func TestNoSessionClosesWhileWorkIsPending(t *testing.T) {
	voice.RunParallel(t)
	r := newLiveRig(t, nil)
	c := r.wake("what is happening with INFRA-1027?")
	c.DelegationCreated("d1", "r1")
	c.speak(t, "Let me check.", time.Second)
	c.FunctionCall("d1", "c1", "dispatch_read", json.RawMessage(`{"ref":"dispatch://INFRA-1027"}`))
	r.tools.waitRun(t)
	c.waitFor(t, "the function's output while the acknowledgement plays", gptlivetest.ResponseItemCreate, 1)
	if r.voiceStarts() == 0 || c.obs.count(voice.SpeechEnded) > 0 {
		t.Fatal("control: the output was not answered while the acknowledgement played")
	}
	c.ResponseCompleted("d1")
	c.waitFor(t, "the response continued once the call had its output", gptlivetest.ResponseCreate, 1)
	waitUntil(t, "the end of the acknowledgement", func() bool { return c.obs.count(voice.SpeechEnded) > 0 })
	r.quietPastWork()
	c.waitFor(t, "the input muted", gptlivetest.SessionMute, 1)
	r.clock.Advance(voice.LoopIdleClose + 30*time.Second)
	c.noneOf(t, "the muted session with a delegation pending", gptlivetest.SessionClose, 100*time.Millisecond)
	c.ResponseCreated("d1", "r2")
	c.OutputTranscript("It ships on Friday.")
	c.QueueAudio(tone(100 * time.Millisecond))
	c.WaitSent(t)
	c.ResponseCompleted("d1")
	waitUntil(t, "the delegation to end", func() bool { return c.obs.Pending() == 0 })
	r.clock.Advance(voice.LoopCheckEvery)
	c.waitFor(t, "the session to close once nothing is pending", gptlivetest.SessionClose, 1)
}

// --- c-tap ---

// TestExchangeClosesOnEveryConsentEvent fails if a gate closing, a Jabra
// press or shutdown leaves the voice's session open, its speech playing, its
// running call's context alive, or a call answered after it, or writes no
// stop line, or if any of the voice's audio begins on the speaker after it:
// on GPT-Live here (liveClosesOnConsent), where the session must close within
// 500 ms on a testing/synctest bubble's clock, and on the Deepgram voice in
// deepgramClosesOnConsent, which compares no time. Each voice's control lets
// one delta of its audio play once the session's Close returned: the check
// must name it.
func TestExchangeClosesOnEveryConsentEvent(t *testing.T) {
	voice.RunParallel(t)
	for _, ev := range deepgramConsentEvents {
		t.Run("Deepgram/"+ev.name, func(t *testing.T) {
			if got := deepgramClosesOnConsent(t, ev.do, nil); got != "" {
				t.Error(got)
			}
		})
	}
	t.Run("Deepgram/control: a delta played after the consent event", func(t *testing.T) {
		got := deepgramClosesOnConsent(t, func(r *dgRig) { r.l.Close() }, func(r *dgRig) func(*observed) voice.Conversation {
			return func(o *observed) voice.Conversation { return playsAfterClose{observed: o, out: r.out} }
		})
		if !strings.Contains(got, "after the consent event") {
			t.Fatalf("the check passed a session that played a delta after the consent event: %q", got)
		}
	})
	for _, ev := range []struct {
		name string
		do   func(*liveRig)
	}{
		{"gate closing", func(r *liveRig) { r.closeGate() }},
		{"Jabra press", func(r *liveRig) { r.l.Stop("Jabra button") }},
		{"shutdown", func(r *liveRig) { r.l.Close() }},
	} {
		t.Run("GPT-Live/"+ev.name, func(t *testing.T) {
			if got := liveClosesOnConsent(t, ev.do, nil); got != "" {
				t.Error(got)
			}
		})
	}
	t.Run("GPT-Live/control: a delta played after the consent event", func(t *testing.T) {
		got := liveClosesOnConsent(t, func(r *liveRig) { r.l.Close() }, func(r *liveRig) func(*observed) voice.Conversation {
			return func(o *observed) voice.Conversation { return playsAfterClose{observed: o, out: r.out} }
		})
		if !strings.Contains(got, "after the consent event") {
			t.Fatalf("the check passed a session that played a delta after the consent event: %q", got)
		}
	})
}

// liveClosesOnConsent is c-tap's GPT-Live row of
// TestExchangeClosesOnEveryConsentEvent, the rig's conversations wrapped by
// wrap when it is set: it fails the test where the consent event do leaves
// the session open past 500 ms, its speech playing, its running call alive,
// a call answered or no stop line, and says which of GPT-Live's audio began
// on the speaker after do, or "" when none did. It runs in a testing/synctest
// bubble (liveRig.bubble), so the 500 ms count every wait on a timer and no
// time the host ran the loop or the session late. The speaker takes no frame
// after the first of GPT-Live's speech until the session's Close has returned
// (heldSpeaker), so that the speech can end only by the cut: on a speaker
// that plays on, a stream later than the Output's speech-end hold ends the
// speech uncancelled, and a consent event after that finds nothing to cut.
func liveClosesOnConsent(t *testing.T, do func(*liveRig), wrap func(*liveRig) func(*observed) voice.Conversation) string {
	t.Helper()
	var said string
	synctest.Test(t, func(t *testing.T) {
		speaker := &heldSpeaker{release: make(chan struct{})}
		r := newLiveRig(t, func(r *liveRig) {
			r.bubble = true
			r.tools.hold = true
			r.device = speaker
			if wrap != nil {
				r.wrap = wrap(r)
			}
		})
		t.Cleanup(speaker.let)
		arm := speaker.armAfterWake(t, r.out)
		c := r.wake("what is happening?")
		c.DelegationCreated("d1", "r1")
		c.FunctionCall("d1", "c1", "dispatch_read", json.RawMessage(`{"ref":"dispatch://INFRA-1027"}`))
		r.tools.waitRun(t)
		arm()
		c.speak(t, "Here is a long answer.", 3*time.Second)
		waitUntil(t, "GPT-Live speaking on the speaker", func() bool { return r.voiceStarts() > 0 })
		at := time.Now()
		do(r)
		c.waitFor(t, "the session to close", gptlivetest.SessionClose, 1)
		if d := c.firstAt(gptlivetest.SessionClose).Sub(at); d > 500*time.Millisecond {
			t.Errorf("session.close came %v after the consent event, more than 500 ms", d)
		}
		select {
		case <-c.obs.closeDone:
		case <-time.After(liveWait):
			t.Fatal("the loop's Close of the session did not return")
		}
		speaker.let()
		waitUntil(t, "the speaker to cut GPT-Live's speech", r.cancelledSpeech)
		waitUntil(t, "the running call's context to end", func() bool { return r.tools.ctxOf("c1").Err() != nil })
		select {
		case <-c.Done():
		case <-time.After(liveWait):
			t.Fatal("the session's socket stayed open after its close")
		}
		if got := c.got(gptlivetest.ResponseItemCreate); len(got) > 0 {
			t.Errorf("a call was answered after the consent event: %s", got[0].Raw)
		}
		if !slices.Contains(r.timing(), "stop") {
			t.Errorf("timing lines %v, want a stop line", r.timing())
		}
		playMarker(t, r.out)
		if n := r.voiceStarts(); n > 1 {
			said = fmt.Sprintf("%d speeches of GPT-Live's audio began on the speaker after the consent event", n-1)
		}
	})
	return said
}

// heldSpeaker plays at a 48 kHz device's pace until it is armed. From then
// it takes the first frame with sound, the voice's first, and no frame after
// it until let: the Output counts a speech started once the device took its
// first frame, and ends it only on a frame the device takes, so the speech
// can end only by the cut. The test arms it once the wake chime has ended
// and before the voice speaks. It decides at the frame it is given: how late
// the Output delivers its speech events to listeners changes nothing.
type heldSpeaker struct {
	voice.PacedDevice
	armed   atomic.Bool
	sounded bool // the Output's writer, its one caller, took a frame with sound once armed
	release chan struct{}
	once    sync.Once
}

func (d *heldSpeaker) Write(frame []int16) error {
	if d.sounded {
		<-d.release
	} else if d.armed.Load() && slices.ContainsFunc(frame, func(v int16) bool { return v != 0 }) {
		d.sounded = true
	}
	return d.PacedDevice.Write(frame)
}

// armAfterWake returns a func that waits for the end of the next sound out
// plays on its chime input, the wake chime, and then arms the speaker. Call
// it before the wake.
func (d *heldSpeaker) armAfterWake(t *testing.T, out *audio.Output) func() {
	t.Helper()
	ended := make(chan struct{})
	once := sync.OnceFunc(func() { close(ended) })
	remove := out.OnSpeech(func(e audio.SpeechEvent) {
		if e.Input == audio.InputChime && !e.Started {
			once()
		}
	})
	return func() {
		t.Helper()
		defer remove()
		select {
		case <-ended:
		case <-time.After(liveWait):
			t.Fatal("the wake chime never ended on the speaker")
		}
		d.armed.Store(true)
	}
}

// let has the speaker play on.
func (d *heldSpeaker) let() { d.once.Do(func() { close(d.release) }) }

// playMarker plays a 10 ms marker on an input of its own and waits for its
// end: by then the speaker has begun whatever any input held before it, as
// the Output mixes each input's audio into every frame it writes.
func playMarker(t *testing.T, out *audio.Output) {
	t.Helper()
	ended := make(chan struct{})
	once := sync.OnceFunc(func() { close(ended) })
	defer out.OnSpeech(func(e audio.SpeechEvent) {
		if e.Input == markerInput && !e.Started {
			once()
		}
	})()
	marker := make([]byte, 480*2)
	for i := 0; i < len(marker); i += 2 {
		marker[i] = 1
	}
	if err := out.Begin(markerInput, nil).WriteAll(t.Context(), marker, audio.AudioFormat{SampleRate: 48000, Channels: 1, Encoding: audio.EncodingPCM16}); err != nil {
		t.Fatalf("play the marker: %v", err)
	}
	select {
	case <-ended:
	case <-time.After(liveWait):
		t.Fatal("the marker never ended on the speaker")
	}
}

// markerInput is the Output input of playMarker's marker.
const markerInput = "marker"

// playsAfterClose is a session that lets one 100 ms delta of its voice's
// audio play once its Close has returned, as a session would whose reader
// wrote a delta that came after a consent event.
type playsAfterClose struct {
	*observed
	out *audio.Output
}

func (c playsAfterClose) Close() error {
	err := c.observed.Close()
	_ = c.out.Begin(audio.InputVoice, nil).WriteAll(context.Background(), pcm16(tone(100*time.Millisecond)), audio.AudioFormat{SampleRate: gptlive.SampleRate, Channels: 1, Encoding: audio.EncodingPCM16})
	return err
}

// TestGPTLiveBackendErrorPlaysExactlyOneChime fails if a backend error in an
// exchange plays other than one sound on the speaker's chime input, a second
// error one more, or a sound joined to another's speech goes uncounted. Its
// control is a session that plays a sound of its own as it reports the error,
// which the loop's sound joins: the check must count both.
func TestGPTLiveBackendErrorPlaysExactlyOneChime(t *testing.T) {
	voice.RunParallel(t)
	if got := backendErrorChimes(t, false, false); got != "" {
		t.Fatal(got)
	}
	t.Run("control: a session that plays its own sound on the error", func(t *testing.T) {
		if got := backendErrorChimes(t, false, true); !strings.Contains(got, "played 2 sounds") {
			t.Fatalf("the check passed a session that played its own sound with the loop's: %q", got)
		}
	})
}

func TestGPTLiveTerminalErrorBetweenExchangesStaysSilent(t *testing.T) {
	voice.RunParallel(t)
	if got := backendErrorChimes(t, true, false); got != "" {
		t.Fatal(got)
	}
}

func TestGPTLiveCloseBetweenExchangesStaysSilent(t *testing.T) {
	voice.RunParallel(t)
	for _, tc := range []struct {
		name string
		end  func(*liveConn)
	}{
		{"session closed", func(c *liveConn) { c.SessionClosed() }},
		{"socket lost", func(c *liveConn) { c.Drop() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLiveRig(t, nil)
			wakeEnded := make(chan struct{}, 1)
			remove := r.out.OnSpeech(func(e audio.SpeechEvent) {
				if e.Input == audio.InputChime && !e.Started {
					select {
					case wakeEnded <- struct{}{}:
					default:
					}
				}
			})
			c := r.wake("what is happening?")
			select {
			case <-wakeEnded:
			case <-time.After(liveWait):
				t.Fatal("control: the wake chime never ended")
			}
			remove()
			r.quiet()
			waitUntil(t, "the exchange to mute", c.obs.held)
			chimes := make(chan struct{}, 8)
			t.Cleanup(r.out.OnSpeech(func(e audio.SpeechEvent) {
				if e.Input == audio.InputChime && e.Started {
					chimes <- struct{}{}
				}
			}))
			tc.end(c)
			waitUntil(t, "the loop to handle the close", func() bool { return c.obs.count(voice.Closed) > 0 })
			select {
			case <-chimes:
				t.Fatal("closing GPT-Live between exchanges played an error sound")
			case <-time.After(700 * time.Millisecond):
			}
			if slices.Contains(r.timing(), "error_sound") {
				t.Fatal("closing GPT-Live between exchanges logged an error sound")
			}
		})
	}
}

// backendErrorChimes has GPT-Live report a backend error, in an exchange or,
// with afterExchange, once it ended, and then a second one: it says how many
// sounds played on the speaker's chime input when that is not one in an
// exchange and none after it, or "" when it is. With sessionSound, a sound
// of the session's own starts playing as it reports the first error. It
// counts each sound by its own Output event: the start of the speech it
// began, or its join to another's (Output.OnJoin), which comes after that
// speech's end.
func backendErrorChimes(t *testing.T, afterExchange, sessionSound bool) string {
	t.Helper()
	r := newLiveRig(t, nil)
	wakeEnded := make(chan struct{}, 1)
	remove := r.out.OnSpeech(func(e audio.SpeechEvent) {
		if e.Input == audio.InputChime && !e.Started {
			select {
			case wakeEnded <- struct{}{}:
			default:
			}
		}
	})
	c := r.wake("what is happening?")
	select {
	case <-wakeEnded:
	case <-time.After(liveWait):
		t.Fatal("control: the wake chime never ended")
	}
	remove()
	if afterExchange {
		r.quiet()
		waitUntil(t, "the exchange to mute", c.obs.held)
	}

	var mu sync.Mutex
	starts, ends, joins := 0, 0, 0
	t.Cleanup(r.out.OnSpeech(func(e audio.SpeechEvent) {
		if e.Input != audio.InputChime {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if e.Started {
			starts++
		} else {
			ends++
		}
	}))
	t.Cleanup(r.out.OnJoin(func(e audio.JoinEvent) {
		if e.Input == audio.InputChime {
			mu.Lock()
			joins++
			mu.Unlock()
		}
	}))
	count := func() (sounds int, ended bool) {
		mu.Lock()
		defer mu.Unlock()
		return starts + joins, ends == starts
	}
	if sessionSound {
		go func() {
			_ = r.out.Begin(audio.InputChime, new(byte)).WriteAll(context.Background(), pcm16(tone(2*time.Second)), audio.AudioFormat{SampleRate: gptlive.SampleRate, Channels: 1, Encoding: audio.EncodingPCM16})
		}()
		waitUntil(t, "the session's sound on the speaker", func() bool { n, _ := count(); return n > 0 })
	}
	c.Error("backend_failed")
	waitUntil(t, "the loop to handle the backend error", func() bool { return c.obs.count(voice.Err) == 1 })
	if !afterExchange {
		// The loop times its sound once it queued the first frame, before the
		// speaker plays it: wait for a sound to begin and every speech to end.
		waitUntil(t, "the loop's error timing", func() bool { return slices.Contains(r.timing(), "error_sound") })
		waitUntil(t, "the error sound to begin and end on the speaker", func() bool { n, ended := count(); return n > 0 && ended })
	}
	// A sound begun later than the reads below, by an owner that should play
	// none, has no event to wait for: the check reads 1 s on, and 200 ms after
	// the second error, windows that can let a late one pass but cannot fail
	// a loop that plays the one sound it should.
	time.Sleep(time.Second)
	c.Error("another_backend_failure")
	waitUntil(t, "the loop to handle the second error", func() bool { return c.obs.count(voice.Err) == 2 })
	time.Sleep(200 * time.Millisecond)
	// Every speech ended, and a marker played after that has ended: by then
	// each join, which comes after its speech's end, has come.
	waitUntil(t, "every sound on the chime input to end", func() bool { _, ended := count(); return ended })
	playMarker(t, r.out)
	got, _ := count()
	want := 1
	if afterExchange {
		want = 0
	}
	if got != want {
		return fmt.Sprintf("backend error played %d sounds on the chime input, want %d", got, want)
	}
	if afterExchange && slices.Contains(r.timing(), "error_sound") {
		return "a terminal error between exchanges logged an error sound"
	}
	return ""
}

// pcm16 is samples as little-endian 16-bit PCM.
func pcm16(samples []int16) []byte {
	pcm := make([]byte, 2*len(samples))
	for i, v := range samples {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(v))
	}
	return pcm
}
