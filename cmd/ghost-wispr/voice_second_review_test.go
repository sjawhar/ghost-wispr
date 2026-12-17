package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

func TestEngineChangeKeepsRecentRoomWithoutProcessingWakeTwice(t *testing.T) {
	for _, engineName := range []string{config.VoiceEngineTTS, config.VoiceEngineDGAgent, config.VoiceEngineGPTLive} {
		t.Run(engineName, func(t *testing.T) {
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, context.Canceled }})
			t.Cleanup(func() { _ = out.Close() })
			opened := make(chan *voice.Start, 4)
			clock := &lateLoopClock{now: time.Now()}
			loop := voice.NewLoop(&voice.LoopConfig{
				Voice:  func() (voice.Voice, error) { return loopVoice{opened: opened}, nil },
				Output: out, Tap: voice.NewTap(), Detector: transcript.New([]string{"Wispr"}),
				Session: func() string { return "meeting" }, Clock: clock,
			})
			t.Cleanup(loop.Close)
			engine := &settableEngine{engine: engineName}
			sup := voice.NewSupervisor(&voice.SupervisorConfig{
				Voice: func() (voice.SupervisedVoice, error) {
					return openingVoice{opened: make(chan context.Context, 4)}, nil
				},
				Concierge: stubConcierge{answers: make(chan voice.PendingAnswer)},
				Speaker:   voice.SpeakerOf(out), Tap: voice.NewTap(), WakePhrases: []string{"Wispr"},
				Session: func() string { return "meeting" }, Red: func() bool { return true },
				RememberTranscript: loop.RememberTranscript,
			})
			t.Cleanup(sup.Close)
			switcher := newEngineSwitch(loop, sup, engine.get)
			switcher.OnTranscript(roomResult("This expired room context must not be seeded."))
			clock.Advance(3 * time.Minute)
			switcher.OnTranscript(roomResult("The release budget is fifty dollars."))
			switcher.OnTranscript(roomResult("Wispr, remember the deadline is Friday."))
			if onLoop(engineName) {
				select {
				case <-opened:
				case <-time.After(2 * time.Second):
					t.Fatal("control: loop wake did not open")
				}
				switcher.Stop("Jabra button")
			} else {
				if !floorFree(loop) {
					t.Fatal("remembering legacy words processed their wake")
				}
				select {
				case <-opened:
					t.Fatal("legacy wake also opened the loop")
				default:
				}
				switcher.Stop("Jabra button")
			}
			engine.set(config.VoiceEngineGPTLive)
			switcher.OnTranscript(roomResult("Wispr, what was the budget?"))
			select {
			case start := <-opened:
				counts := map[string]int{}
				for _, turn := range start.Seed.Recent {
					counts[turn.Text]++
				}
				for _, text := range []string{"The release budget is fifty dollars.", "Wispr, remember the deadline is Friday.", "Wispr, what was the budget?"} {
					if counts[text] != 1 {
						t.Errorf("seed %q count = %d, want 1", text, counts[text])
					}
				}
				if counts["This expired room context must not be seeded."] != 0 {
					t.Error("room seed exceeds two minutes")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("GPT-Live did not open after engine change")
			}
			select {
			case <-opened:
				t.Fatal("wake processed twice")
			default:
			}
		})
	}
}

// The Supervisor's text and playback events identify its echo; the inactive
// loop has neither. A change to GPT-Live must keep the room's words, not that echo.
func TestEngineChangeDoesNotSeedSupervisorsEchoAsRoomSpeech(t *testing.T) {
	for _, engineName := range []string{config.VoiceEngineTTS} {
		for _, phase := range []string{"before-switch", "after-switch", "after-switch-close"} {
			for _, speaking := range []bool{false, true} {
				name := engineName + "/room-repeats-answer"
				if speaking {
					name = engineName + "/answer-heard-back"
				}
				t.Run(phase+"/"+name, func(t *testing.T) {
					out := audio.NewOutput(audio.OutputConfig{Open: noSpeaker})
					t.Cleanup(func() { _ = out.Close() })
					speaker := &historySpeaker{Speaker: voice.SpeakerOf(out)}
					old := &historyVoice{opened: make(chan *historySession, 1)}
					opened := make(chan *voice.Start, 4)
					engine := &settableEngine{engine: engineName}
					var link voiceLink
					if err := startVoice(&voiceDeps{
						output: out, speaker: speaker, tap: voice.NewTap(), link: &link,
						concierge: stubConcierge{answers: make(chan voice.PendingAnswer)},
						voices:    func() (voice.SupervisedVoice, error) { return old, nil },
						live:      func() (voice.Voice, error) { return loopVoice{opened: opened}, nil },
						engine:    engine.get, wakePhrases: []string{"Wispr"},
						session: func() string { return "meeting" },
						red:     func() bool { return true },
					}); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(link.Close)
					const question = "Wispr, what is the release budget?"
					const answer = "The release budget is fifty dollars."
					const room = "The deadline is Friday."
					link.OnTranscript(roomResult(question))
					var session *historySession
					select {
					case session = <-old.opened:
					case <-time.After(2 * time.Second):
						t.Fatal("old engine did not open")
					}
					// The second event's receipt proves the first was processed.
					for _, event := range []voice.Event{{Kind: voice.EventAgentText, Text: answer}, {Kind: voice.EventSpeechStarted}} {
						select {
						case session.events <- event:
						case <-time.After(2 * time.Second):
							t.Fatal("Supervisor did not read the old engine's text")
						}
					}
					if phase != "before-switch" {
						engine.set(config.VoiceEngineGPTLive)
					}
					if phase == "after-switch-close" {
						link.Stop("Jabra button")
					}
					if speaking {
						// Leave the start queued until OnTranscript flushes it, just
						// as a delayed speaker callback can be when the echo arrives.
						speaker.queue(&audio.SpeechEvent{Input: audio.InputVoice, Started: true, At: time.Now()})
						if phase == "after-switch-close" {
							speaker.queue(&audio.SpeechEvent{Input: audio.InputVoice, At: time.Now()})
						}
					}
					link.OnTranscript(roomResult(answer))
					link.OnTranscript(roomResult(room))
					select {
					case <-opened:
						t.Fatal("old engine's wake also opened GPT-Live")
					default:
					}
					link.Stop("Jabra button")
					engine.set(config.VoiceEngineGPTLive)
					link.OnTranscript(roomResult("Wispr, what was the deadline?"))
					select {
					case start := <-opened:
						counts := map[string]int{}
						for _, turn := range start.Seed.Recent {
							counts[turn.Text]++
						}
						wantAnswer := 1
						if speaking {
							wantAnswer = 0
						}
						if counts[answer] != wantAnswer {
							t.Errorf("old answer in GPT-Live room seed = %d, want %d; seed = %+v", counts[answer], wantAnswer, start.Seed.Recent)
						}
						for _, text := range []string{question, room, "Wispr, what was the deadline?"} {
							if counts[text] != 1 {
								t.Errorf("room seed %q count = %d, want 1", text, counts[text])
							}
						}
					case <-time.After(2 * time.Second):
						t.Fatal("GPT-Live did not open after the engine change")
					}
					select {
					case <-opened:
						t.Fatal("GPT-Live wake processed twice")
					default:
					}
				})
			}
		}
	}
}

func TestEngineChangeDoesNotSeedClosingLoopsEchoAsRoomSpeech(t *testing.T) {
	for _, engines := range []struct{ source, other string }{
		{config.VoiceEngineGPTLive, config.VoiceEngineTTS},
		{config.VoiceEngineGPTLive, config.VoiceEngineDGAgent},
		{config.VoiceEngineDGAgent, config.VoiceEngineTTS},
		{config.VoiceEngineDGAgent, config.VoiceEngineGPTLive},
	} {
		for _, speaking := range []bool{false, true} {
			name := engines.source + "-to-" + engines.other + "/room-repeats-answer"
			if speaking {
				name = engines.source + "-to-" + engines.other + "/answer-heard-back"
			}
			t.Run(name, func(t *testing.T) {
				out := audio.NewOutput(audio.OutputConfig{Open: noSpeaker})
				t.Cleanup(func() { _ = out.Close() })
				gate := make(chan struct{})
				release := sync.OnceFunc(func() { close(gate) })
				defer release()
				live := &historyLoopVoice{opened: make(chan *historyLoopSession, 2), closeGate: gate}
				engine := &settableEngine{engine: engines.source}
				var link voiceLink
				if err := startVoice(&voiceDeps{
					output: out, tap: voice.NewTap(), link: &link,
					concierge: stubConcierge{answers: make(chan voice.PendingAnswer)},
					voices: func() (voice.SupervisedVoice, error) {
						return &historyVoice{opened: make(chan *historySession, 1)}, nil
					},
					live:   func() (voice.Voice, error) { return live, nil },
					engine: engine.get, wakePhrases: []string{"Wispr"},
					session: func() string { return "meeting" }, red: func() bool { return true },
				}); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(link.Close)
				const question = "Wispr, what is the release budget?"
				const answer = "The release budget is fifty dollars."
				link.OnTranscript(roomResult(question))
				session := live.waitOpen(t)
				if speaking {
					session.send(t, &voice.TalkEvent{Kind: voice.SpeechStarted, Speech: 1})
				}
				session.send(t, &voice.TalkEvent{Kind: voice.Said, Speech: 1, Fragment: "answer", Text: answer})
				session.send(t, &voice.TalkEvent{Kind: voice.Delivered, Speech: 1, Fragments: []string{"answer"}, Outcome: voice.OutcomeConfirmed})
				session.send(t, &voice.TalkEvent{}) // wait until the answer's text was read
				engine.set(engines.other)
				link.Stop("Jabra button")
				link.OnTranscript(roomResult(answer))
				const room = "The deadline is Friday."
				link.OnTranscript(roomResult(room))
				release()
				engine.set(engines.source)
				link.OnTranscript(roomResult("Wispr, what was the deadline?"))
				next := live.waitOpen(t)
				counts := map[string]int{}
				for _, turn := range next.start.Seed.Recent {
					counts[turn.Text]++
				}
				wantAnswer := 1
				if speaking {
					wantAnswer = 0
				}
				if counts[answer] != wantAnswer {
					t.Errorf("loop answer in room seed = %d, want %d; seed = %+v", counts[answer], wantAnswer, next.start.Seed.Recent)
				}
				for _, text := range []string{question, room, "Wispr, what was the deadline?"} {
					if counts[text] != 1 {
						t.Errorf("room seed %q count = %d, want 1", text, counts[text])
					}
				}
				select {
				case <-live.opened:
					t.Fatal("GPT-Live wake processed twice")
				default:
				}
			})
		}
	}
}

type historyLoopVoice struct {
	opened    chan *historyLoopSession
	closeGate <-chan struct{}
}

func (*historyLoopVoice) Engine() string     { return config.VoiceEngineGPTLive }
func (*historyLoopVoice) KeepsSession() bool { return true }
func (v *historyLoopVoice) Open(_ context.Context, start *voice.Start) (voice.Conversation, error) {
	s := &historyLoopSession{start: start, events: make(chan voice.TalkEvent), closeGate: v.closeGate}
	v.opened <- s
	return s, nil
}

func (v *historyLoopVoice) waitOpen(t *testing.T) *historyLoopSession {
	t.Helper()
	select {
	case s := <-v.opened:
		return s
	case <-time.After(2 * time.Second):
		t.Fatal("GPT-Live did not open")
		return nil
	}
}

type historyLoopSession struct {
	start     *voice.Start
	events    chan voice.TalkEvent
	closeGate <-chan struct{}
	once      sync.Once
}

func (*historyLoopSession) Mute(bool) error                       { return nil }
func (*historyLoopSession) Context(context.Context, string) error { return nil }
func (*historyLoopSession) HoldAudio(bool)                        {}
func (s *historyLoopSession) Events() <-chan voice.TalkEvent      { return s.events }
func (*historyLoopSession) Pending() int                          { return 0 }
func (*historyLoopSession) Saved() []voice.SeedTurn               { return nil }
func (*historyLoopSession) Answer(context.Context, string, tools.Result) error {
	return context.Canceled
}
func (s *historyLoopSession) Close() error {
	<-s.closeGate
	s.once.Do(func() { close(s.events) })
	return nil
}

func (s *historyLoopSession) send(t *testing.T, event *voice.TalkEvent) {
	t.Helper()
	select {
	case s.events <- *event:
	case <-time.After(2 * time.Second):
		t.Fatal("loop did not read the conversation event")
	}
}

type historySpeaker struct {
	voice.Speaker
	mu     sync.Mutex
	notify func(audio.SpeechEvent)
	queued []audio.SpeechEvent
}

func (s *historySpeaker) OnSpeech(fn func(audio.SpeechEvent)) func() {
	s.notify = fn
	return func() {}
}

func (s *historySpeaker) queue(event *audio.SpeechEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queued = append(s.queued, *event)
}

func (s *historySpeaker) FlushSpeech() {
	s.mu.Lock()
	events := s.queued
	s.queued = nil
	s.mu.Unlock()
	for _, event := range events {
		s.notify(event)
	}
}

type historyVoice struct{ opened chan *historySession }

func (*historyVoice) DrivesTurn() bool { return true }

func (v *historyVoice) Open(context.Context, *voice.Exchange) (voice.SupervisedSession, error) {
	s := &historySession{events: make(chan voice.Event)}
	v.opened <- s
	return s, nil
}

type historySession struct {
	voice.SupervisedSession
	events chan voice.Event
	once   sync.Once
}

func (s *historySession) Events() <-chan voice.Event { return s.events }
func (s *historySession) Interrupt()                 {}
func (s *historySession) Close() error {
	s.once.Do(func() { close(s.events) })
	return nil
}
