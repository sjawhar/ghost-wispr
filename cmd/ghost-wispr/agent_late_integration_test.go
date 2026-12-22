package main

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

type lateIntegrationVoice struct {
	keeps  bool
	opened chan *lateIntegrationConversation
}

func (*lateIntegrationVoice) Engine() string       { return "test" }
func (v *lateIntegrationVoice) KeepsSession() bool { return v.keeps }
func (v *lateIntegrationVoice) Open(context.Context, *voice.Start) (voice.Conversation, error) {
	c := &lateIntegrationConversation{events: make(chan voice.TalkEvent, 8), muted: make(chan struct{}, 1)}
	v.opened <- c
	return c, nil
}

type lateIntegrationConversation struct {
	events chan voice.TalkEvent
	once   sync.Once
	muted  chan struct{}
}

func (c *lateIntegrationConversation) Mute(muted bool) error {
	if muted {
		select {
		case c.muted <- struct{}{}:
		default:
		}
	}
	return nil
}

func (*lateIntegrationConversation) Context(context.Context, string) error              { return nil }
func (*lateIntegrationConversation) Answer(context.Context, string, tools.Result) error { return nil }
func (*lateIntegrationConversation) HoldAudio(bool)                                     {}
func (c *lateIntegrationConversation) Events() <-chan voice.TalkEvent                   { return c.events }
func (*lateIntegrationConversation) Pending() int                                       { return 1 }
func (*lateIntegrationConversation) Saved() []voice.SeedTurn                            { return nil }
func (c *lateIntegrationConversation) Close() error {
	c.once.Do(func() { close(c.events) })
	return nil
}

// lateLoopClock drives the loop's real quiet and pending-work callbacks.
type lateLoopClock struct {
	mu       sync.Mutex
	now      time.Time
	timers   []*lateLoopTimer
	requests []time.Duration
}

type lateLoopTimer struct {
	clock *lateLoopClock
	at    time.Time
	fire  func()
	done  bool
}

func (c *lateLoopClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *lateLoopClock) AfterFunc(d time.Duration, f func()) interface{ Stop() bool } {
	c.mu.Lock()
	defer c.mu.Unlock()
	timer := &lateLoopTimer{clock: c, at: c.now.Add(d), fire: f}
	c.timers = append(c.timers, timer)
	c.requests = append(c.requests, d)
	return timer
}

func (t *lateLoopTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	active := !t.done
	t.done = true
	return active
}

func (c *lateLoopClock) requestsFor(d time.Duration) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	count := 0
	for _, got := range c.requests {
		if got == d {
			count++
		}
	}
	return count
}

func (c *lateLoopClock) Advance(d time.Duration) {
	c.mu.Lock()
	target := c.now.Add(d)
	for {
		var next *lateLoopTimer
		for _, timer := range c.timers {
			if !timer.done && !timer.at.After(target) && (next == nil || timer.at.Before(next.at)) {
				next = timer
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
		next.fire()
		c.mu.Lock()
	}
	c.now = target
	c.mu.Unlock()
}

func lateQuoteHasOwnExchange(body string, from, to time.Time) bool {
	return strings.Contains(body, "Wispr check the fictional bridge") &&
		!strings.Contains(body, "Wispr the") &&
		!strings.Contains(body, "unrelated") &&
		!strings.Contains(body, "budget") &&
		!strings.Contains(body, "purple") &&
		strings.Contains(body, from.Format(time.RFC3339Nano)) &&
		strings.Contains(body, to.Format(time.RFC3339Nano))
}

func TestALateCallNamesItsOwnExchangesSpan(t *testing.T) {
	runParallel(t)
	t.Run("quote-containing-exchange-2", func(t *testing.T) {
		from := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		to := from.Add(550 * time.Millisecond)
		first := "Wispr check the fictional bridge " + from.Format(time.RFC3339Nano) + " " + to.Format(time.RFC3339Nano)
		if !lateQuoteHasOwnExchange(first, from, to) {
			t.Fatal("the exchange 1 quote was rejected")
		}
		if lateQuoteHasOwnExchange(first+" Wispr the unrelated budget is purple", from, to) {
			t.Fatal("a quote containing exchange 2 passed")
		}
	})
	for _, keeps := range []bool{true, false} {
		name := "per-exchange"
		if keeps {
			name = "kept"
		}
		t.Run(name, func(t *testing.T) {
			store := conciergeStore(t)
			if err := store.CreateSession("meeting", time.Now()); err != nil {
				t.Fatal(err)
			}
			session := &adapterSession{id: "pi"}
			agents := &unitAgents{lifetime: &envoyLifetime{run: &envoyRun{session: session}}}
			set := voiceFunctions(nil, store, nil, nil, agents)
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, context.Canceled }})
			defer func() { _ = out.Close() }()
			v := &lateIntegrationVoice{keeps: keeps, opened: make(chan *lateIntegrationConversation, 2)}
			clock := &lateLoopClock{now: time.Now()}
			started := make(chan struct{}, 2)
			spoken := make(chan struct{}, 1)
			loop := voice.NewLoop(&voice.LoopConfig{
				Voice: func() (voice.Voice, error) { return v, nil }, Tools: set, Recorder: store,
				Session: func() string { return "meeting" }, Output: out, Tap: voice.NewTap(),
				Detector: transcript.New([]string{"Wispr"}), Clock: clock,
				Notify: func(kind, _ string) {
					switch kind {
					case voice.EventSpoken:
						spoken <- struct{}{}
					case voice.EventExchangeStarted:
						started <- struct{}{}
					}
				},
			})
			defer loop.Close()
			from := clock.Now().UTC().Add(-time.Second).Truncate(time.Millisecond)
			first := roomResult("Wispr check the fictional bridge")
			first.At = from.Add(time.Second)
			for i := range first.Words {
				first.Words[i].At = from.Add(time.Duration(i) * 100 * time.Millisecond)
			}
			loop.OnTranscript(first)
			var c *lateIntegrationConversation
			select {
			case c = <-v.opened:
			case <-time.After(3 * time.Second):
				t.Fatal("first conversation did not open")
			}
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("control: first exchange did not start")
			}
			handed := clock.Now()
			c.events <- voice.TalkEvent{Kind: voice.Said, Text: "Checking.", Fragment: "checking"}
			c.events <- voice.TalkEvent{Kind: voice.Delivered, Fragments: []string{"checking"}, Outcome: voice.OutcomeConfirmed}
			c.events <- voice.TalkEvent{Kind: voice.SpeechEnded}
			select {
			case <-spoken:
			case <-time.After(3 * time.Second):
				t.Fatal("control: first exchange did not process the voice's speech")
			}
			waitUntil(t, "10s quiet timer rearmed after speech", func() bool {
				return clock.requestsFor(10*time.Second) >= 2
			})
			// Let the real quiet callback end the exchange: its conversation
			// reports pending work, which holds the exchange open up to a
			// minute after its last speech, and keeps the per-exchange
			// conversation alive for its late call after that.
			clock.Advance(61 * time.Second)
			select {
			case <-c.muted:
			case <-time.After(3 * time.Second):
				t.Fatal("control: first exchange did not end")
			}
			second := roomResult("Wispr the unrelated budget is purple")
			loop.OnTranscript(second)
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("control: second exchange did not start")
			}
			if !keeps {
				select {
				case <-v.opened:
				case <-time.After(3 * time.Second):
					t.Fatal("second conversation did not open")
				}
			}
			args := json.RawMessage(`{"target":"worker","text":"Check the bridge"}`)
			if !keeps {
				handed = time.Time{}
			}
			c.events <- voice.TalkEvent{Kind: voice.Call, HandedAt: handed, Call: tools.Call{ID: "late", Name: "ask_agent", Args: args}}
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				rows, err := store.VoiceItems("meeting")
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range rows {
					if row.Kind == "message" && row.Status != string(tools.StatusHeld) {
						if row.Status != string(tools.StatusOK) {
							t.Fatalf("late call status = %q, want ok", row.Status)
						}
						sent := session.sends()
						if len(sent) != 1 {
							t.Fatalf("sends = %d", len(sent))
						}
						body := sent[0].Message
						to := from.Add(550 * time.Millisecond)
						if !lateQuoteHasOwnExchange(body, from, to) {
							t.Fatalf("late call used the wrong exchange: %q", body)
						}
						return
					}
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatal("late call did not store its message")
		})
	}
}
