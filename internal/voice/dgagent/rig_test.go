package dgagent

// The tests' Deepgram server is dgagenttest's, the one internal/voice's tests
// run the loop over; their speaker is a real audio.Output on a device that
// plays in real time.

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// testWait bounds a wait for something a test is owed: an event, a frame, a
// connection. Each such wait returns the moment the thing comes; the bound
// only says when to give up and fail, so it is long: a race build on two
// loaded CPUs runs many times slower than a plain one (Sol's rebase review of
// PR #270 saw 3 s waits time out there). A check that something does not
// happen names its own, short, duration.
const testWait = 60 * time.Second

// pacedDevice takes each frame as fast as a 48 kHz device plays it and holds
// none: its account (Delay) is 0, as #274's test devices give.
type pacedDevice struct{}

func (pacedDevice) Write(frame []int16) error {
	time.Sleep(time.Duration(len(frame)) * time.Second / 48000)
	return nil
}
func (pacedDevice) Drop() (int, error)            { return 0, nil }
func (pacedDevice) Close() error                  { return nil }
func (pacedDevice) Delay() (time.Duration, error) { return 0, nil }

// speaker is the Output the session speaks through, and every speech event
// of its voice input.
type speaker struct {
	out *audio.Output
	mu  sync.Mutex
	evs []audio.SpeechEvent
}

func newSpeaker(t *testing.T) *speaker {
	t.Helper()
	s := &speaker{out: audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return pacedDevice{}, 48000, nil
	}})}
	t.Cleanup(func() { _ = s.out.Close() })
	t.Cleanup(s.out.OnSpeech(func(e audio.SpeechEvent) {
		if e.Input != audio.InputVoice {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.evs = append(s.evs, e)
	}))
	return s
}

// events is every speech event of the voice input so far.
func (s *speaker) events() []audio.SpeechEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.evs)
}

// starts is the owners of the speeches the speaker began, in order.
func (s *speaker) starts() []any {
	var owners []any
	for _, e := range s.events() {
		if e.Started {
			owners = append(owners, e.Owner)
		}
	}
	return owners
}

// cancelled reports whether a Cancel cut a speech of owner.
func (s *speaker) cancelled(owner uint64) bool {
	return slices.ContainsFunc(s.events(), func(e audio.SpeechEvent) bool {
		return !e.Started && e.Cancelled && e.Owner == owner
	})
}

// opened is a conversation open against the test server, with its
// connection and the Settings it sent.
type opened struct {
	conv     voice.Conversation
	conn     *dgagenttest.Conn
	settings dgagenttest.SettingsMessage
	speaker  *speaker
	audio    chan audio.Frame
}

// openWith opens a conversation of an Agent made from cfg (its URL and key
// filled in) for start (its Out and Audio filled in when nil), plays the
// handshake, and releases its audio as the loop does in an exchange.
//
//nolint:gocritic // Each test passes its own Config literal.
func openWith(t *testing.T, cfg Config, start voice.Start) *opened {
	t.Helper()
	o := dial(t, cfg, start)
	o.conv.HoldAudio(false)
	return o
}

// dial is openWith with the conversation's audio neither released nor
// held: as Open returns it, before the loop installs it.
//
//nolint:gocritic // Each test passes its own Config literal.
func dial(t *testing.T, cfg Config, start voice.Start) *opened {
	t.Helper()
	server := dgagenttest.NewServer(t)
	cfg.URL = server.URL()
	if cfg.APIKey == "" {
		cfg.APIKey = testKey
	}
	if cfg.openBound == nil {
		// Open's handshake bound runs on a clock the rig never moves: the
		// rig waits for the handshake however long a loaded host takes to
		// carry it (INFRA-7852). TestOpenGivesUpAtItsHandshakeBound moves it.
		cfg.openBound = new(openClock).bound
	}
	agent, err := New(&cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	o := &opened{}
	if start.Out == nil {
		o.speaker = newSpeaker(t)
		start.Out = o.speaker.out
	}
	if start.Audio == nil {
		o.audio = make(chan audio.Frame, 16)
		start.Audio = o.audio
	}
	type result struct {
		conv voice.Conversation
		err  error
	}
	done := make(chan result, 1)
	go func() {
		conv, err := agent.Open(context.Background(), &start)
		done <- result{conv, err}
	}()
	o.conn = server.Connection(t)
	o.settings = o.conn.Start(t)
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("Open: %v", r.err)
		}
		o.conv = r.conv
	case <-time.After(testWait):
		t.Fatal("Open did not return after SettingsApplied")
	}
	t.Cleanup(func() { _ = o.conv.Close() })
	return o
}

// openClock is the clock Open's handshake bound runs on in a test
// (Config.openBound): a bound ends only once the test moves the clock past
// it (advance), never on the wall clock, which a loaded host can take past
// handshakeTimeout before it has carried the handshake.
type openClock struct {
	mu     sync.Mutex
	now    time.Duration
	bounds []openClockBound
}

type openClockBound struct {
	at  time.Duration
	end context.CancelCauseFunc
}

// errOpenClockBound is the cause an openClock bound ends with: a deadline,
// and one only the test's clock gives, not the wall clock's.
var errOpenClockBound = fmt.Errorf("the handshake bound on the test's clock: %w", context.DeadlineExceeded)

// bound is Config.openBound on c: a context that ends, its cause
// errOpenClockBound, once c has moved d past where it stands now.
func (c *openClock) bound(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	opening, end := context.WithCancelCause(ctx)
	c.mu.Lock()
	c.bounds = append(c.bounds, openClockBound{at: c.now + d, end: end})
	c.mu.Unlock()
	return opening, func() { end(nil) }
}

// advance moves c by d and ends each bound it reaches.
func (c *openClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now += d
	var due []openClockBound
	c.bounds = slices.DeleteFunc(c.bounds, func(b openClockBound) bool {
		if b.at > c.now {
			return false
		}
		due = append(due, b)
		return true
	})
	c.mu.Unlock()
	for _, b := range due {
		b.end(errOpenClockBound)
	}
}

// open is openWith for a start with functions.
func open(t *testing.T, functions ...tools.Function) *opened {
	t.Helper()
	return openWith(t, Config{}, voice.Start{SessionID: "sess-1", Functions: functions})
}

const testKey = "fake"

// waitEvent returns the next event of kind, skipping others.
func waitEvent(t *testing.T, conv voice.Conversation, kind voice.TalkEventKind) voice.TalkEvent {
	t.Helper()
	deadline := time.After(testWait)
	for {
		select {
		case e, ok := <-conv.Events():
			if !ok {
				t.Fatalf("the events closed before an event of kind %d", kind)
			}
			if e.Kind == kind {
				return e
			}
		case <-deadline:
			t.Fatalf("no event of kind %d", kind)
			return voice.TalkEvent{}
		}
	}
}

// awaitAll reads conv's events until it has one of each kind, in any order,
// and returns the first of each.
func awaitAll(t *testing.T, conv voice.Conversation, kinds ...voice.TalkEventKind) map[voice.TalkEventKind]voice.TalkEvent {
	t.Helper()
	got := map[voice.TalkEventKind]voice.TalkEvent{}
	deadline := time.After(testWait)
	for len(got) < len(kinds) {
		select {
		case e, ok := <-conv.Events():
			if !ok {
				t.Fatalf("the events closed with %v of %v", got, kinds)
			}
			if _, seen := got[e.Kind]; !seen && slices.Contains(kinds, e.Kind) {
				got[e.Kind] = e
			}
		case <-deadline:
			t.Fatalf("got only %v of event kinds %v", got, kinds)
		}
	}
	return got
}

// drain reads conv's events until they close, and returns them.
func drain(t *testing.T, conv voice.Conversation) []voice.TalkEvent {
	t.Helper()
	var got []voice.TalkEvent
	deadline := time.After(testWait)
	for {
		select {
		case e, ok := <-conv.Events():
			if !ok {
				return got
			}
			got = append(got, e)
		case <-deadline:
			t.Fatal("the events did not close")
			return got
		}
	}
}

// eventually waits for cond.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// function is a read function named name.
func function(name string) tools.Function {
	return tools.Function{
		Name:        name,
		Description: "Test function " + name,
		Parameters:  json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
	}
}

// writes is a write or send function named name (tools.Function.Writes).
func writes(name string) tools.Function {
	f := function(name)
	f.Writes = true
	return f
}

// tone is d of the agent's 24 kHz speech, every sample v.
func tone(d time.Duration, v int16) []byte {
	n := int(d / time.Millisecond * OutputRate / 1000)
	pcm := make([]byte, 2*n)
	for i := range n {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(v))
	}
	return pcm
}

// pcm16 is samples as PCM16 little-endian.
func pcm16(samples ...int16) []byte {
	pcm := make([]byte, 2*len(samples))
	for i, v := range samples {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(v))
	}
	return pcm
}

// nextAudio returns the next binary frame the session sent.
func nextAudio(t *testing.T, c *dgagenttest.Conn) []byte {
	t.Helper()
	deadline := time.After(testWait)
	for {
		select {
		case f := <-c.Frames():
			if f.Binary {
				return f.Raw
			}
		case <-deadline:
			t.Fatal("no room audio reached Deepgram")
			return nil
		}
	}
}

// noAudio fails if the session sends room audio within d.
func noAudio(t *testing.T, c *dgagenttest.Conn, d time.Duration) {
	t.Helper()
	deadline := time.After(d)
	for {
		select {
		case f := <-c.Frames():
			if f.Binary {
				t.Fatalf("Deepgram got room audio %v, want none", f.Raw)
			}
		case <-deadline:
			return
		}
	}
}

// lockedBuf is a log sink safe for the session's goroutines.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (w *lockedBuf) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *lockedBuf) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}
