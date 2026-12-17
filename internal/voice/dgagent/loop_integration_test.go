package dgagent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"
	"unicode/utf8"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// integrationWait bounds a wait for a state the integration rig is owed; the
// wait returns as soon as the state holds (testWait).
const integrationWait = 60 * time.Second

type integrationClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*integrationTimer
}
type integrationTimer struct {
	clock *integrationClock
	at    time.Time
	fn    func()
	done  bool
}

func (c *integrationClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *integrationClock) AfterFunc(d time.Duration, fn func()) interface{ Stop() bool } {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &integrationTimer{clock: c, at: c.now.Add(d), fn: fn}
	c.timers = append(c.timers, t)
	return t
}
func (t *integrationTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	active := !t.done
	t.done = true
	return active
}
func (c *integrationClock) advance(d time.Duration) {
	c.mu.Lock()
	target := c.now.Add(d)
	for {
		var next *integrationTimer
		for _, t := range c.timers {
			if !t.done && !t.at.After(target) && (next == nil || t.at.Before(next.at)) {
				next = t
			}
		}
		if next == nil {
			break
		}
		next.done = true
		if next.at.After(c.now) {
			c.now = next.at
		}
		c.mu.Unlock()
		next.fn()
		c.mu.Lock()
	}
	c.now = target
	c.timers = slices.DeleteFunc(c.timers, func(t *integrationTimer) bool { return t.done })
	c.mu.Unlock()
}

// integrationDevice takes each frame as fast as a 48 kHz device plays it and
// holds none: its account (Delay) is 0, which settles a frame once the stream
// has written the take-back history past it (#274's settlePlayed), as #274's
// own test devices do. Without an account nothing settles until the stream
// closes idle.
type integrationDevice struct{}

func (integrationDevice) Write(frame []int16) error {
	time.Sleep(time.Duration(len(frame)) * time.Second / 48000)
	return nil
}
func (integrationDevice) Drop() (int, error)            { return 0, nil }
func (integrationDevice) Close() error                  { return nil }
func (integrationDevice) Delay() (time.Duration, error) { return 0, nil }

type integrationTools struct {
	mu       sync.Mutex
	run      chan tools.Call
	releases map[string]chan tools.Result
	hooks    *tools.ActHooks // the loop's act runner hooks, once it set them
}

func newIntegrationTools() *integrationTools {
	return &integrationTools{run: make(chan tools.Call, 8), releases: make(map[string]chan tools.Result)}
}
func (*integrationTools) Functions() []tools.Function {
	return []tools.Function{{Name: "dispatch_read", Description: "Read an item", Parameters: json.RawMessage(`{"type":"object","properties":{}}`)}}
}
func (s *integrationTools) result(id string) chan tools.Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.releases[id] == nil {
		s.releases[id] = make(chan tools.Result, 1)
	}
	return s.releases[id]
}

//nolint:gocritic // tools.Interface requires Call by value.
func (s *integrationTools) Run(ctx context.Context, c tools.Call) tools.Result {
	ch := s.result(c.ID)
	s.run <- c
	select {
	case result := <-ch:
		return result
	case <-ctx.Done():
		return tools.Result{Status: tools.StatusCancelled}
	}
}
func (*integrationTools) Heard(string, time.Time) {}
func (*integrationTools) Busy() bool              { return false }
func (*integrationTools) Sending() bool           { return false }
func (s *integrationTools) SetActHooks(h tools.ActHooks) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hooks = &h
}

// actHooks is the hooks the loop gave the act runner for the exchange.
func (s *integrationTools) actHooks(t *testing.T) tools.ActHooks {
	t.Helper()
	var h *tools.ActHooks
	integrationEventually(t, "the loop to give the act runner its hooks", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		h = s.hooks
		return h != nil
	})
	return *h
}
func (*integrationTools) Cancel(string) {}

type integrationVoice struct {
	*dgagent.Agent
	opened chan *integrationConversation
	// start, when set, changes a session's start before it opens: a
	// check's control.
	start func(*voice.Start)
}

func (v *integrationVoice) Open(ctx context.Context, start *voice.Start) (voice.Conversation, error) {
	if v.start != nil {
		v.start(start)
	}
	c, err := v.Agent.Open(ctx, start)
	if err != nil {
		return nil, err
	}
	o := &integrationConversation{Conversation: c, events: make(chan voice.TalkEvent, 64)}
	go func() {
		defer close(o.events)
		for e := range c.Events() {
			o.mu.Lock()
			o.seen = append(o.seen, e.Kind)
			o.mu.Unlock()
			o.events <- e
		}
	}()
	v.opened <- o
	return o, nil
}

type integrationConversation struct {
	voice.Conversation
	events chan voice.TalkEvent
	mu     sync.Mutex
	seen   []voice.TalkEventKind
	held   bool
}

func (c *integrationConversation) Events() <-chan voice.TalkEvent { return c.events }
func (c *integrationConversation) HoldAudio(held bool) {
	c.mu.Lock()
	c.held = held
	c.mu.Unlock()
	c.Conversation.HoldAudio(held)
}

// HoldAudioMode passes the loop's hold mode on, as the loop gives it to a
// session that has one (voice.AudioHoldMode).
func (c *integrationConversation) HoldAudioMode(held, discard bool) {
	c.mu.Lock()
	c.held = held
	c.mu.Unlock()
	if mode, ok := c.Conversation.(voice.AudioHoldMode); ok {
		mode.HoldAudioMode(held, discard)
	} else {
		c.Conversation.HoldAudio(held)
	}
}
func (c *integrationConversation) isHeld() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.held }
func (c *integrationConversation) count(kind voice.TalkEventKind) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, k := range c.seen {
		if k == kind {
			n++
		}
	}
	return n
}

type integrationConn struct {
	*dgagenttest.Conn
	settings dgagenttest.SettingsMessage
	observed *integrationConversation
	mu       sync.Mutex
	frames   []dgagenttest.Frame
}

func (c *integrationConn) collect() {
	for {
		select {
		case f := <-c.Frames():
			c.mu.Lock()
			c.frames = append(c.frames, f)
			c.mu.Unlock()
		case <-c.Done():
			return
		}
	}
}
func (c *integrationConn) has(kind, text string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, f := range c.frames {
		if f.Type == kind && strings.Contains(string(f.Raw), text) {
			return true
		}
	}
	return false
}

// contextHeld is the characters of the context the session's frames so far
// gave Deepgram: the Settings' prompt and History, and every UpdatePrompt's
// prompt.
func (c *integrationConn) contextHeld(t *testing.T) int {
	t.Helper()
	n := utf8.RuneCountInString(c.settings.Agent.Think[0].Prompt)
	for _, m := range c.settings.Agent.Context.Messages {
		n += utf8.RuneCountInString(m.Content)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, f := range c.frames {
		if f.Type == dgagenttest.UpdatePrompt {
			var m struct{ Prompt string }
			if err := json.Unmarshal(f.Raw, &m); err != nil {
				t.Fatalf("UpdatePrompt %s: %v", f.Raw, err)
			}
			n += utf8.RuneCountInString(m.Prompt)
		}
	}
	return n
}
func (c *integrationConn) call(id string) {
	c.FunctionCallRequest(dgagenttest.Call{ID: id, Name: "dispatch_read", Arguments: `{}`, ClientSide: true})
}

// answer has Deepgram send a reply the room hears whole, and waits until it
// is decided: its speech ended, and its words' Delivered came, once its
// samples settled.
func (c *integrationConn) answer(t *testing.T, text string) {
	t.Helper()
	n, d := c.observed.count(voice.SpeechEnded), c.observed.count(voice.Delivered)
	c.ConversationText("assistant", text)
	c.Audio(integrationTone())
	c.AgentAudioDone()
	integrationEventually(t, "speech ended", func() bool { return c.observed.count(voice.SpeechEnded) > n })
	integrationEventually(t, "the reply decided", func() bool { return c.observed.count(voice.Delivered) > d })
}
func integrationTone() []byte {
	b := make([]byte, 4800)
	for i := 0; i < len(b); i += 2 {
		b[i+1] = 0x40
	}
	return b
}
func integrationEventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(integrationWait)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type integrationRig struct {
	t          *testing.T
	clock      *integrationClock
	server     *dgagenttest.Server
	store      *storage.SQLiteStore
	out        *audio.Output
	loop       *voice.Loop
	tools      *integrationTools
	voice      *integrationVoice
	mu         sync.Mutex
	starts     int
	spoken     int
	wordOffset float64
}

func newIntegrationRig(t *testing.T, functions voice.Tools) *integrationRig {
	t.Helper()
	r := &integrationRig{t: t, clock: &integrationClock{now: time.Now()}, server: dgagenttest.NewServer(t), tools: newIntegrationTools()}
	if functions == nil {
		functions = r.tools
	}
	var err error
	r.store, err = storage.NewSQLiteStore(filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.store.CreateSession("sess-1", r.clock.Now()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.store.Close() })
	r.out = audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return integrationDevice{}, 48000, nil }})
	t.Cleanup(func() { _ = r.out.Close() })
	t.Cleanup(r.out.OnSpeech(func(e audio.SpeechEvent) {
		if e.Input == audio.InputVoice && e.Started {
			r.mu.Lock()
			r.starts++
			r.mu.Unlock()
		}
	}))
	agent, err := dgagent.New(&dgagent.Config{APIKey: "fake", URL: r.server.URL()})
	if err != nil {
		t.Fatal(err)
	}
	r.voice = &integrationVoice{Agent: agent, opened: make(chan *integrationConversation, 8)}
	r.loop = voice.NewLoop(&voice.LoopConfig{
		Voice: func() (voice.Voice, error) { return r.voice, nil }, Tools: functions, Recorder: r.store,
		Tap: voice.NewTap(), Output: r.out, Detector: transcript.New([]string{"Wispr"}), Clock: r.clock,
		Notify: func(kind, _ string) {
			if kind == voice.EventSpoken {
				r.mu.Lock()
				r.spoken++
				r.mu.Unlock()
			}
		},
		Session: func() string { return "sess-1" }, SessionMark: func() (string, uint64) { return "sess-1", 1 },
		SessionOfStart: func(uint64) string { return "sess-1" }, Red: func() bool { return true },
	})
	t.Cleanup(r.loop.Close)
	return r
}
func (r *integrationRig) spokenCount() int { r.mu.Lock(); defer r.mu.Unlock(); return r.spoken }
func (r *integrationRig) startsCount() int { r.mu.Lock(); defer r.mu.Unlock(); return r.starts }
func (r *integrationRig) hear(text string) {
	now := r.clock.Now()
	fields := strings.Fields(text)
	tr := &voice.Transcript{Text: text, IsFinal: true, SpeechFinal: true, GateOpen: true, At: now, Mono: monoclock.Now().Mono}
	for i, word := range fields {
		at := now.Add(-time.Duration(len(fields)-i) * 200 * time.Millisecond)
		start := r.wordOffset + float64(i)*0.2
		tr.Words = append(tr.Words, voice.Word{Text: word, Start: start, End: start + 0.15, At: at})
	}
	r.wordOffset += 5
	if len(tr.Words) > 0 {
		tr.From, tr.FromExact = tr.Words[0].At, true
	}
	r.loop.OnTranscript(tr)
}
func (r *integrationRig) wake(text string) *integrationConn {
	r.t.Helper()
	r.hear("Wispr, " + text)
	conn := r.server.Connection(r.t)
	c := &integrationConn{Conn: conn, settings: conn.Start(r.t)}
	select {
	case c.observed = <-r.voice.opened:
	case <-time.After(integrationWait):
		r.t.Fatal("voice did not open")
	}
	go c.collect()
	return c
}
func (r *integrationRig) call() tools.Call {
	r.t.Helper()
	select {
	case c := <-r.tools.run:
		return c
	case <-time.After(integrationWait):
		r.t.Fatal("function did not run")
		return tools.Call{}
	}
}
func (r *integrationRig) held(text string) bool {
	rows, err := r.store.VoiceItems("sess-1")
	if err != nil {
		return false
	}
	return slices.ContainsFunc(rows, func(row storage.VoiceItem) bool { return row.Held && strings.Contains(row.Text, text) })
}

func TestAReplyGoesInWithUpdatePrompt(t *testing.T) {
	r := newIntegrationRig(t, nil)
	c := r.wake("check the bridge")
	m := &envoy.Message{EventID: "reply-1", SourceSession: "agent-1", Text: "The bridge is ready."}
	if err := r.loop.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	integrationEventually(t, "reply in UpdatePrompt", func() bool { return c.has(dgagenttest.UpdatePrompt, m.Text) })
	if !r.held(m.Text) {
		t.Fatal("reply was not held in the voice record")
	}
}

// contextLimit is R16's bound on the context Deepgram holds: the prompt and
// the History messages, 25,000 characters in all.
const contextLimit = 25000

// fillSeed has the room say enough in the last two minutes to fill the
// seed's share of the context.
func (r *integrationRig) fillSeed() {
	for i := range 30 {
		r.hear(fmt.Sprintf("ROOM-%02d %s", i, strings.Repeat("talk ", 200)))
	}
}

// barrier has the agent call a function and the loop answer it: the frames
// the session sent before the response have all come once it has.
func (r *integrationRig) barrier(t *testing.T, c *integrationConn, id string) {
	t.Helper()
	c.call(id)
	r.call()
	r.tools.result(id) <- tools.Result{Output: `{}`, Status: tools.StatusOK}
	integrationEventually(t, "the barrier's response", func() bool { return c.has(dgagenttest.FunctionCallResponse, id) })
}

// endExchange waits for c's calls to settle (their answers' words settle in
// real time), ends the exchange on the loop's clock, and waits for the
// session, with nothing pending, to close.
func (r *integrationRig) endExchange(t *testing.T, c *integrationConn) {
	t.Helper()
	integrationEventually(t, "the session's calls to settle", func() bool { return c.observed.Pending() == 0 })
	r.clock.advance(11 * time.Second)
	select {
	case <-c.Done():
	case <-time.After(integrationWait):
		t.Fatal("the session did not close once its exchange ended with nothing pending")
	}
}

// withoutNotes is a seed's saved turns without the notes a full session
// kept: the room's and the agent's turns alone.
func withoutNotes(turns []voice.SeedTurn) []voice.SeedTurn {
	return slices.DeleteFunc(turns, func(turn voice.SeedTurn) bool { return turn.Role != "user" && turn.Role != "assistant" })
}

// TestAHeldReplyThatDoesNotFitReachesTheNextSession fails if an agent's
// reply that comes while the session's context is full takes the context
// Deepgram holds past 25,000 characters, is taken as delivered (Deliver must
// return the voice's ErrContextFull, so Envoy delivers it again), is not
// held in the voice record, keeps Envoy delivering it once the full session
// closed, or does not reach the next session once, whole, in its seed's
// held results, and play on "go ahead". Its control strips the next
// session's held results and notes: the check must then find the reply
// missing.
func TestAHeldReplyThatDoesNotFitReachesTheNextSession(t *testing.T) {
	for _, control := range []bool{false, true} {
		name := "the reply reaches the next session"
		if control {
			name = "control: a next session without the held results or notes"
		}
		t.Run(name, func(t *testing.T) {
			r := newIntegrationRig(t, nil)
			r.fillSeed()
			c := r.wake("check the bridge")
			reply := "HELD-REPLY-START " + strings.Repeat("The bridge is ready. ", 300) + "HELD-REPLY-END"
			m := &envoy.Message{EventID: "reply-1", SourceSession: "agent-1", Text: reply}
			if err := r.loop.Deliver(context.Background(), m); !errors.Is(err, dgagent.ErrContextFull) {
				t.Fatalf("Deliver = %v, want the voice's ErrContextFull: the open session could not take the reply", err)
			}
			if !r.held("HELD-REPLY-END") {
				t.Fatal("the reply was not held in the voice record")
			}
			r.barrier(t, c, "barrier")
			c.answer(t, "Checked.")
			if c.has(dgagenttest.UpdatePrompt, "HELD-REPLY") {
				t.Fatal("the reply that did not fit went in with UpdatePrompt")
			}
			if n := c.contextHeld(t); n > contextLimit {
				t.Fatalf("the session's context holds %d characters, want at most %d", n, contextLimit)
			}
			r.endExchange(t, c)
			// Envoy delivers the reply again: no session is open to take it.
			if err := r.loop.Deliver(context.Background(), m); err != nil {
				t.Fatalf("Deliver again = %v, want it taken once the full session closed", err)
			}
			if control {
				r.voice.start = func(s *voice.Start) { s.Seed.Held, s.Seed.Turns = nil, withoutNotes(s.Seed.Turns) }
			}
			before := r.startsCount()
			next := r.wake("go ahead")
			whole := slices.ContainsFunc(next.settings.Agent.Context.Messages, func(m dgagenttest.History) bool { return m.Content == reply })
			if control {
				if whole || strings.Contains(string(next.settings.Raw), "HELD-REPLY") {
					t.Fatal("control: the reply reached a session seeded without the held results or notes, so the check cannot tell how it came")
				}
				return
			}
			if !whole {
				t.Fatal("the next session's History lacks the whole held reply")
			}
			if strings.Contains(next.settings.Agent.Think[0].Prompt, "HELD-REPLY") {
				t.Fatal("the next session's prompt holds the reply too: the seed carries it twice")
			}
			next.answer(t, "The bridge is ready.")
			integrationEventually(t, "the answer after go ahead", func() bool { return r.startsCount() > before })
		})
	}
}

// TestAnActSentenceThatDoesNotFitReachesTheNextSession fails if a sentence
// the act runner tells the voice through the loop (its Tell hook) while the
// session's context is full reaches Deepgram, takes the context past 25,000
// characters, is taken as delivered (Tell must return the voice's
// ErrContextFull), or does not reach the next session's prompt once the full
// session closed. Its control strips the notes from the next session's seed:
// the check must then find the sentence missing.
func TestAnActSentenceThatDoesNotFitReachesTheNextSession(t *testing.T) {
	sentence := "Wispr said to the room: " + tools.ReadBack(&tools.Act{Kind: "comment", Target: "LINUX-1622"})
	for _, control := range []bool{false, true} {
		name := "the sentence reaches the next session"
		if control {
			name = "control: a next session without the notes"
		}
		t.Run(name, func(t *testing.T) {
			r := newIntegrationRig(t, nil)
			r.fillSeed()
			c := r.wake("write a comment on LINUX-1622")
			tell := r.tools.actHooks(t).Tell
			// A long sentence that leaves the context 40 characters, fewer
			// than the act's sentence takes.
			left := contextLimit - c.contextHeld(t) - 40
			filler := "FILLER " + strings.Repeat("f", left-2-len("FILLER "))
			if err := tell(t.Context(), filler); err != nil {
				t.Fatalf("Tell of a sentence that fits = %v", err)
			}
			if err := tell(t.Context(), sentence); !errors.Is(err, dgagent.ErrContextFull) {
				t.Fatalf("Tell = %v, want the voice's ErrContextFull: the open session could not take the sentence", err)
			}
			r.barrier(t, c, "barrier")
			c.answer(t, "Done.")
			if !c.has(dgagenttest.UpdatePrompt, "FILLER") || c.has(dgagenttest.UpdatePrompt, "I will comment") {
				t.Fatalf("the filler went in %v and the sentence %v, want the filler alone", c.has(dgagenttest.UpdatePrompt, "FILLER"), c.has(dgagenttest.UpdatePrompt, "I will comment"))
			}
			if n := c.contextHeld(t); n > contextLimit {
				t.Fatalf("the session's context holds %d characters, want at most %d", n, contextLimit)
			}
			r.endExchange(t, c)
			if control {
				r.voice.start = func(s *voice.Start) { s.Seed.Turns = withoutNotes(s.Seed.Turns) }
			}
			next := r.wake("did it work?")
			got := strings.Contains(next.settings.Agent.Think[0].Prompt, sentence)
			if control {
				if got || strings.Contains(string(next.settings.Raw), "I will comment") {
					t.Fatal("control: the sentence reached a session seeded without the notes, so the check cannot tell how it came")
				}
				return
			}
			if !got {
				t.Fatalf("the next session's prompt lacks the sentence:\n%s", next.settings.Agent.Think[0].Prompt)
			}
		})
	}
}

// saidRow is the said row of the voice record that holds text, or nil.
func (r *integrationRig) saidRow(text string) *storage.VoiceItem {
	rows, err := r.store.VoiceItems("sess-1")
	if err != nil {
		return nil
	}
	for i := range rows {
		if rows[i].Kind == "said" && strings.Contains(rows[i].Text, text) {
			return &rows[i]
		}
	}
	return nil
}

// TestUnheardAnswerWordsAreHeld fails if the words of an answer the room did
// not hear, which come once its exchange ended, are recorded as heard. After
// a first reply that ended with its AgentAudioDone, the late answer is a
// held result, with or without a sentence after the call's response in the
// exchange, while the reply the room heard is recorded heard. A first reply
// that stops with no AgentAudioDone never confirms (decision 8), and the
// late words, which may be its own late words, are unknown: never heard and
// never held (Sol's re-review at 48bd222a: the late words joined that
// sentence's row, recorded heard).
func TestUnheardAnswerWordsAreHeld(t *testing.T) {
	for _, c := range []struct {
		name           string
		done, sentence bool
	}{
		{"no sentence after the response", true, false},
		{"a sentence after the response", true, true},
		{"the first reply has no AgentAudioDone", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newIntegrationRig(t, nil)
			conn := r.wake("check the bridge")
			conn.call("first")
			r.call()
			ended, delivered := conn.observed.count(voice.SpeechEnded), conn.observed.count(voice.Delivered)
			conn.ConversationText("assistant", "Let me check.")
			conn.Audio(integrationTone())
			if c.done {
				conn.AgentAudioDone()
			}
			integrationEventually(t, "the first reply to end at the speaker", func() bool { return conn.observed.count(voice.SpeechEnded) > ended })
			if c.done {
				// The room heard it: it is decided once its samples settle.
				integrationEventually(t, "the first reply decided", func() bool { return conn.observed.count(voice.Delivered) > delivered })
			}
			r.tools.result("first") <- tools.Result{Output: `{"status":"ready"}`, Status: tools.StatusOK}
			integrationEventually(t, "the function response", func() bool { return conn.has(dgagenttest.FunctionCallResponse, "first") })
			if c.sentence {
				n := conn.observed.count(voice.Said)
				conn.ConversationText("assistant", "One more check.")
				integrationEventually(t, "the sentence after the response", func() bool { return conn.observed.count(voice.Said) > n })
			}
			r.clock.advance(11 * time.Second)
			integrationEventually(t, "the exchange to hold the session's audio", conn.observed.isHeld)
			n := conn.observed.count(voice.Said)
			conn.ConversationText("assistant", "The bridge is ready.")
			conn.Audio(integrationTone())
			conn.AgentAudioDone()
			integrationEventually(t, "the late words", func() bool { return conn.observed.count(voice.Said) > n })
			if !c.done {
				// The late words wait on the first reply, which no
				// AgentAudioDone seals: the session's close decides them.
				r.endExchange(t, conn)
				integrationEventually(t, "the late words recorded unknown", func() bool {
					late := r.saidRow("The bridge is ready.")
					return late != nil && late.Status == storage.VoiceDeliveryUnknown
				})
				if late := r.saidRow("The bridge is ready."); late.Held {
					t.Fatalf("the late words are a held result: %+v", late)
				}
				if first := r.saidRow("Let me check."); first == nil || first.Status == "" {
					t.Fatalf("the reply with no AgentAudioDone is recorded %+v, want it not confirmed heard", first)
				}
				return
			}
			integrationEventually(t, "the loop to hold the late words", func() bool {
				return conn.has(dgagenttest.UpdatePrompt, "The room has not heard this answer")
			})
			r.clock.advance(time.Second)
			integrationEventually(t, "the late words recorded", func() bool { return r.saidRow("The bridge is ready.") != nil })
			if heard := r.saidRow("Let me check."); heard == nil || heard.Held || heard.Status != "" {
				t.Fatalf("the reply the room heard is recorded %+v, want it heard", heard)
			}
			if late := r.saidRow("The bridge is ready."); !late.Held || late.Status != storage.VoiceDeliveryHeld {
				t.Fatalf("the unheard answer is recorded %+v, want a held result", late)
			}
		})
	}
}

func TestALateAnswerIsHeldAndPlaysOnGoAhead(t *testing.T) {
	r := newIntegrationRig(t, nil)
	c := r.wake("check the bridge")
	c.call("first")
	r.call()
	c.answer(t, "Let me check.")
	integrationEventually(t, "the loop to record the first answer", func() bool { return r.spokenCount() > 0 })
	r.clock.advance(11 * time.Second)
	integrationEventually(t, "exchange hold", c.observed.isHeld)
	r.tools.result("first") <- tools.Result{Output: `{"status":"ready"}`, Status: tools.StatusOK}
	integrationEventually(t, "function response", func() bool { return c.has(dgagenttest.FunctionCallResponse, "first") })
	before := r.startsCount()
	n := c.observed.count(voice.Said)
	c.ConversationText("assistant", "The bridge is ready.")
	c.Audio(integrationTone())
	c.AgentAudioDone()
	integrationEventually(t, "late words", func() bool { return c.observed.count(voice.Said) > n })
	integrationEventually(t, "the loop to hold the late words", func() bool {
		return c.has(dgagenttest.UpdatePrompt, "The room has not heard this answer")
	})
	r.clock.advance(time.Second)
	integrationEventually(t, "late result held", func() bool { return r.held("The bridge is ready.") })
	time.Sleep(300 * time.Millisecond)
	if r.startsCount() != before {
		t.Fatal("late audio played outside its exchange")
	}
	next := r.wake("go ahead")
	if !strings.Contains(string(next.settings.Raw), "The bridge is ready.") {
		t.Fatal("held result missing from next session")
	}
	next.answer(t, "The bridge is ready.")
	integrationEventually(t, "answer after go ahead", func() bool { return r.startsCount() > before })
}

func TestAChainedLateCallKeepsItsExchange(t *testing.T) {
	r := newIntegrationRig(t, nil)
	first := r.wake("what is happening with INFRA-1027?")
	first.call("first")
	one := r.call()
	r.clock.advance(11 * time.Second)
	integrationEventually(t, "first exchange hold", first.observed.isHeld)
	second := r.wake("and what is the budget?")
	r.tools.result("first") <- tools.Result{Output: `{}`, Status: tools.StatusOK}
	integrationEventually(t, "first response", func() bool { return first.has(dgagenttest.FunctionCallResponse, "first") })
	first.call("chained")
	chained := r.call()
	if chained.Exchange != one.Exchange || chained.Heard != one.Heard || !chained.HeardFrom.Equal(one.HeardFrom) {
		t.Fatalf("chained call %+v, want first exchange %+v", chained, one)
	}
	second.call("second")
	two := r.call()
	if two.Exchange == one.Exchange || !strings.Contains(two.Heard, "budget") {
		t.Fatalf("second session call %+v", two)
	}
}

type integrationWriter struct{ writes chan struct{} }

func (w *integrationWriter) CreateIssue(context.Context, dispatch.NewIssue) (dispatch.Created, error) {
	w.writes <- struct{}{}
	return dispatch.Created{Key: "LINUX-1622"}, nil
}
func (w *integrationWriter) Comment(context.Context, string, string) (dispatch.Created, error) {
	w.writes <- struct{}{}
	return dispatch.Created{Key: "LINUX-1622"}, nil
}
func (w *integrationWriter) OpenAsk(context.Context, string, dispatch.NewAsk) (dispatch.Created, error) {
	w.writes <- struct{}{}
	return dispatch.Created{Key: "LINUX-1622"}, nil
}
func (*integrationWriter) DeleteComment(context.Context, string) error      { return nil }
func (*integrationWriter) RetractAsk(context.Context, string) error         { return nil }
func (*integrationWriter) CloseIssue(context.Context, string, string) error { return nil }

type integrationSpeaker struct {
	out     **audio.Output
	played  chan string
	release chan struct{}
}

func (s *integrationSpeaker) Say(ctx context.Context, text string) (monoclock.Stamp, error) {
	out := *s.out
	owner := new(byte)
	ended := make(chan audio.SpeechEvent, 1)
	remove := out.OnSpeech(func(e audio.SpeechEvent) {
		if e.Input == audio.InputVoice && e.Owner == owner && !e.Started {
			ended <- e
		}
	})
	defer remove()
	playback := out.Begin(audio.InputVoice, owner)
	if err := playback.WriteAll(ctx, integrationTone(), audio.AudioFormat{SampleRate: 24000, Channels: 1, Encoding: audio.EncodingPCM16}); err != nil {
		return monoclock.Stamp{}, err
	}
	if err := playback.Drain(ctx); err != nil {
		return monoclock.Stamp{}, err
	}
	select {
	case e := <-ended:
		s.played <- text
		select {
		case <-s.release:
			return monoclock.Stamp{Wall: e.AudibleEnd, Mono: e.AudibleEndMono}, nil
		case <-ctx.Done():
			return monoclock.Stamp{}, ctx.Err()
		}
	case <-ctx.Done():
		return monoclock.Stamp{}, ctx.Err()
	}
}

// TestTheReadBackIsOurAudioAndTheAgentsIsDropped fails if the agent's audio
// plays during an act's read-back, a pause lets the write through, or the
// record says the room heard words of the agent's that the read-back's hold
// dropped.
func TestTheReadBackIsOurAudioAndTheAgentsIsDropped(t *testing.T) {
	writer := &integrationWriter{writes: make(chan struct{}, 1)}
	var output *audio.Output
	speaker := &integrationSpeaker{out: &output, played: make(chan string, 1), release: make(chan struct{})}
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "acts.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateSession("sess-1", time.Now()); err != nil {
		t.Fatal(err)
	}
	set := tools.New(&tools.Config{Store: store, Writer: writer, Speak: speaker})
	r := newIntegrationRig(t, set)
	output = r.out
	c := r.wake("write a comment on LINUX-1622")
	c.answer(t, "Let me write that.")
	c.FunctionCallRequest(dgagenttest.Call{ID: "write", Name: "comment", Arguments: `{"issue":"LINUX-1622","body":"details"}`, ClientSide: true})
	select {
	case <-speaker.played:
	case <-time.After(integrationWait):
		t.Fatal("our readback did not play")
	}
	before := r.startsCount()
	if before == 0 {
		t.Fatal("the readback did not start audio output")
	}
	c.ConversationText("assistant", "I will write that comment.")
	c.Audio(integrationTone())
	c.AgentAudioDone()
	// The session answers a function it was not given at once, after what
	// came before it: the agent's words during the read-back.
	c.FunctionCallRequest(dgagenttest.Call{ID: "barrier", Name: "not_declared", Arguments: `{}`, ClientSide: true})
	integrationEventually(t, "the barrier's response", func() bool { return c.has(dgagenttest.FunctionCallResponse, "barrier") })
	time.Sleep(300 * time.Millisecond)
	if r.startsCount() != before {
		t.Fatal("agent audio played during our readback")
	}
	r.loop.GateClosed(1)
	close(speaker.release)
	// The act's row takes its last status once the act has done all it
	// will: a write the pause let through has reached the writer by then.
	var act storage.VoiceItem
	integrationEventually(t, "the act's last status", func() bool {
		rows, err := store.VoiceItems("sess-1")
		i := slices.IndexFunc(rows, func(row storage.VoiceItem) bool { return row.Kind == "write" })
		if err != nil || i < 0 {
			return false
		}
		act = rows[i]
		return act.Status != string(tools.StatusHeld)
	})
	select {
	case <-writer.writes:
		t.Fatal("pause let the write through")
	default:
	}
	if act.Status != string(tools.StatusCancelled) || act.Reason != "paused" {
		t.Fatalf("the act ended %s (%s), want cancelled for the pause", act.Status, act.Reason)
	}
	// The reply the room heard before the act is recorded heard. The words
	// the agent said while the read-back held its audio never played, so no
	// row may say the room heard them (HoldAudioMode).
	integrationEventually(t, "the heard reply recorded", func() bool { return r.saidRow("Let me write that.") != nil })
	if heard := r.saidRow("Let me write that."); heard.Held || heard.Status != "" {
		t.Fatalf("the reply the room heard is recorded %+v, want it heard", heard)
	}
	if row := r.saidRow("I will write that comment."); row != nil && row.Status != storage.VoiceDeliveryUnknown {
		t.Fatalf("words the room never heard are recorded heard: %+v", row)
	}
}

// TestRefusedWriteArgumentsReachTheRecordAsSent fails if a write's arguments,
// as the model sent them, do not reach the function set, which refuses the
// write and records it with them, in SQLite and in the voice record's API:
// malformed JSON and empty arguments, as GPT-Live's do
// (internal/voice/record_arguments_gptlive_test.go). The JSON object that
// lacks the comment's body is the control: its refusal reached the record at
// 2dc8d02b, so the check reads refused writes at all (Sol's review of PR
// #270, finding 5).
func TestRefusedWriteArgumentsReachTheRecordAsSent(t *testing.T) {
	for _, tc := range []struct{ name, arguments string }{
		{"control: JSON without the body", ` {"issue":"SMOKE-1"} `},
		{"malformed JSON", ` {"issue":"SMOKE-1","body":"fragment`},
		{"empty", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "arguments.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			if err := store.CreateSession("sess-1", time.Now()); err != nil {
				t.Fatal(err)
			}
			set := tools.New(&tools.Config{Store: store, Writer: &integrationWriter{writes: make(chan struct{}, 1)}})
			r := newIntegrationRig(t, set)
			c := r.wake("write a comment")
			c.FunctionCallRequest(dgagenttest.Call{ID: "fc_arguments", Name: "comment", Arguments: tc.arguments, ClientSide: true})
			integrationEventually(t, "the refusal", func() bool { return c.has(dgagenttest.FunctionCallResponse, "fc_arguments") })
			rows, err := store.VoiceItems("sess-1")
			if err != nil {
				t.Fatal(err)
			}
			writes := slices.DeleteFunc(rows, func(row storage.VoiceItem) bool { return row.Kind != "write" })
			if len(writes) != 1 || writes[0].Arguments == nil || *writes[0].Arguments != tc.arguments || writes[0].Status != string(tools.StatusRefused) {
				t.Fatalf("SQLite writes = %+v, want one refused with the arguments %q", writes, tc.arguments)
			}
			handler, err := server.Handler(fstest.MapFS{"index.html": {Data: []byte("test")}}, server.NewHub(), store, &server.ControlHooks{}, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(http.MethodGet, "/api/sessions/sess-1/voice-record", http.NoBody)
			request.RemoteAddr = "127.0.0.1:1234"
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			var page []struct {
				Writes []struct {
					Arguments *string `json:"arguments"`
					Status    string  `json:"status"`
				} `json:"writes"`
			}
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &page) != nil {
				t.Fatalf("API = %d %s", response.Code, response.Body.String())
			}
			n := 0
			for _, exchange := range page {
				for _, w := range exchange.Writes {
					n++
					if w.Arguments == nil || *w.Arguments != tc.arguments || w.Status != string(tools.StatusRefused) {
						t.Fatalf("API write = %+v, want refused with the arguments %q", w, tc.arguments)
					}
				}
			}
			if n != 1 {
				t.Fatalf("API writes = %d, want 1: %s", n, response.Body.String())
			}
		})
	}
}
