package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The tests here hold the voice control: the exchange loop takes the room's
// words for the engines it runs (gptlive), the Supervisor for the others,
// chosen at each wake, and both hear every consent and session event.

// sideCalls is one side of the voice control, the loop's or the
// Supervisor's, in a test: it records each call, and its floor is held while
// held is set.
type sideCalls struct {
	mu    sync.Mutex
	calls []string
	held  chan struct{}
}

func (s *sideCalls) note(call string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, call)
}

func (s *sideCalls) got() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

// hold holds the side's floor, as an open exchange does, until release.
func (s *sideCalls) hold() (release func()) {
	held := make(chan struct{})
	s.mu.Lock()
	s.held = held
	s.mu.Unlock()
	return sync.OnceFunc(func() {
		s.mu.Lock()
		s.held = nil
		s.mu.Unlock()
		close(held)
	})
}

func (s *sideCalls) SessionStarted(string, uint64) { s.note("SessionStarted") }
func (s *sideCalls) SessionEnded(string)           { s.note("SessionEnded") }
func (s *sideCalls) EnabledChanged()               { s.note("EnabledChanged") }
func (s *sideCalls) SessionsDeleted([]string)      { s.note("SessionsDeleted") }
func (s *sideCalls) SegmentsDeleted(string)        { s.note("SegmentsDeleted") }
func (s *sideCalls) GateClosed(int)                { s.note("GateClosed") }
func (s *sideCalls) Stop(string)                   { s.note("Stop") }
func (s *sideCalls) Started()                      { s.note("Started") }
func (s *sideCalls) RedCheckFailed()               { s.note("RedCheckFailed") }
func (s *sideCalls) OnTranscript(*voice.Transcript) {
	s.note("OnTranscript")
}

func (s *sideCalls) OnUtteranceEnd(int, bool, time.Time, monoclock.Stamp) {
	s.note("OnUtteranceEnd")
}
func (s *sideCalls) Close() { s.note("Close") }

func (s *sideCalls) WithFloor(ctx context.Context, start func()) error {
	s.mu.Lock()
	held := s.held
	s.mu.Unlock()
	if held != nil {
		select {
		case <-held:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	start()
	return nil
}

// settableEngine is voice.engine as a test sets it.
type settableEngine struct {
	mu     sync.Mutex
	engine string
}

func (e *settableEngine) set(engine string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.engine = engine
}

func (e *settableEngine) get() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.engine
}

// TestTheVoiceControlHandsConsentAndSessionEventsToBoth fails if a consent
// event (a gate closing, a Jabra press, the voice turned off, shutdown) or a
// session event (a start, an end, a delete) reaches only one of the loop and
// the Supervisor, or if the room's words, the start sound or the error sound
// reach the side voice.engine does not name.
func TestTheVoiceControlHandsConsentAndSessionEventsToBoth(t *testing.T) {
	loop, sup := &sideCalls{}, &sideCalls{}
	engine := &settableEngine{engine: config.VoiceEngineGPTLive}
	c := newEngineSwitch(loop, sup, engine.get)
	c.GateClosed(1)
	c.Stop("Jabra button")
	c.EnabledChanged()
	c.SessionStarted("s1", 1)
	c.SessionEnded("s1")
	c.SessionsDeleted([]string{"s1"})
	c.SegmentsDeleted("s1")
	both := []string{"GateClosed", "Stop", "EnabledChanged", "SessionStarted", "SessionEnded", "SessionsDeleted", "SegmentsDeleted"}
	for name, side := range map[string]*sideCalls{"the loop": loop, "the Supervisor": sup} {
		if got := side.got(); !slices.Equal(got, both) {
			t.Errorf("%s heard %v, want every consent and session event: %v", name, got, both)
		}
	}
	for _, tc := range []struct {
		engine     string
		want, none *sideCalls
		wantName   string
	}{
		{config.VoiceEngineGPTLive, loop, sup, "the loop"},
		{config.VoiceEngineTTS, sup, loop, "the Supervisor"},
		{config.VoiceEngineDGAgent, loop, sup, "the loop"},
	} {
		engine.set(tc.engine)
		before, noneBefore := len(tc.want.got()), len(tc.none.got())
		c.OnTranscript(&voice.Transcript{Text: "Wispr, hello", GateOpen: true})
		c.OnUtteranceEnd(0, true, time.Now(), monoclock.Now())
		c.Started()
		c.RedCheckFailed()
		if got := tc.want.got()[before:]; !slices.Equal(got, []string{"OnTranscript", "OnUtteranceEnd", "Started", "RedCheckFailed"}) {
			t.Errorf("voice.engine %s: %s heard %v, want the room's words and the sounds", tc.engine, tc.wantName, got)
		}
		if got := tc.none.got()[noneBefore:]; len(got) != 0 {
			t.Errorf("voice.engine %s: the side it does not name heard %v", tc.engine, got)
		}
	}
	c.Close()
	for name, side := range map[string]*sideCalls{"the loop": loop, "the Supervisor": sup} {
		if got := side.got(); got[len(got)-1] != "Close" {
			t.Errorf("%s was not closed at shutdown: %v", name, got)
		}
	}
}

// TestOtherSpeechWaitsForTheLoopAndTheSupervisor fails if other speech (POST
// /api/tts/speak) begins while an exchange holds the floor on either side,
// or does not begin once neither does.
func TestOtherSpeechWaitsForTheLoopAndTheSupervisor(t *testing.T) {
	runParallel(t)
	for _, held := range []string{"the loop", "the Supervisor"} {
		t.Run(held, func(t *testing.T) {
			loop, sup := &sideCalls{}, &sideCalls{}
			c := newEngineSwitch(loop, sup, func() string { return config.VoiceEngineGPTLive })
			side := loop
			if held == "the Supervisor" {
				side = sup
			}
			release := side.hold()
			started := make(chan struct{})
			go func() { _ = c.WithFloor(context.Background(), func() { close(started) }) }()
			select {
			case <-started:
				t.Fatalf("other speech began while %s held the floor", held)
			case <-time.After(100 * time.Millisecond):
			}
			release()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatalf("other speech did not begin once %s let the floor go", held)
			}
		})
	}
}

// loopVoice is the exchange loop's voice in a test: each Open hands the test
// its Start and holds until its context ends.
type loopVoice struct{ opened chan *voice.Start }

func (loopVoice) Engine() string     { return config.VoiceEngineGPTLive }
func (loopVoice) KeepsSession() bool { return true }
func (v loopVoice) Open(ctx context.Context, s *voice.Start) (voice.Conversation, error) {
	v.opened <- s
	<-ctx.Done()
	return nil, ctx.Err()
}

// roomResult is a final Deepgram result of text, its words timed.
func roomResult(text string) *voice.Transcript {
	tr := &voice.Transcript{Text: text, IsFinal: true, SpeechFinal: true, GateOpen: true, At: time.Now()}
	for i, w := range strings.Fields(text) {
		tr.Words = append(tr.Words, voice.Word{Text: w, Start: 0.2 * float64(i), End: 0.2*float64(i) + 0.15})
	}
	return tr
}

// TestTheEngineSwitchCrossesLoopAndSupervisorAtTheNextWake fails if, with
// the voice as startVoice builds it, a wake does not open the voice of the
// side voice.engine names (GPT-Live's on the loop, voice A's on the
// Supervisor), or if a change of voice.engine moves an exchange already open
// rather than the next wake.
func TestTheEngineSwitchCrossesLoopAndSupervisorAtTheNextWake(t *testing.T) {
	runParallel(t)
	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, context.Canceled }})
	t.Cleanup(func() { _ = output.Close() })
	supOpened, loopOpened := make(chan context.Context, 4), make(chan *voice.Start, 4)
	engine := &settableEngine{engine: config.VoiceEngineTTS}
	functions := tools.New(&tools.Config{Store: conciergeStore(t)})
	var link voiceLink
	if err := startVoice(&voiceDeps{
		output: output, tap: voice.NewTap(), concierge: stubConcierge{answers: make(chan voice.PendingAnswer)}, link: &link,
		voices:    func() (voice.SupervisedVoice, error) { return openingVoice{opened: supOpened}, nil },
		live:      func() (voice.Voice, error) { return loopVoice{opened: loopOpened}, nil },
		engine:    engine.get,
		functions: functions,
		enabled:   func() bool { return true }, wakePhrases: []string{"Wispr"},
		session: func() string { return "meeting" }, meeting: func(string) context.Context { return context.Background() },
		red: func() bool { return true }, notify: func(string, string) {},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(link.Close)
	noOpen := func(what string, opened <-chan *voice.Start) {
		t.Helper()
		select {
		case <-opened:
			t.Fatal(what)
		case <-time.After(200 * time.Millisecond):
		}
	}
	noSupervisorOpen := func(what string) {
		t.Helper()
		select {
		case <-supOpened:
			t.Fatal(what)
		case <-time.After(200 * time.Millisecond):
		}
	}

	// voice.engine tts: the Supervisor's voice takes the wake.
	link.OnTranscript(roomResult("Wispr, what is the status of the release?"))
	var supExchange context.Context
	select {
	case supExchange = <-supOpened:
	case <-time.After(2 * time.Second):
		t.Fatal("with voice.engine tts, the wake opened no Supervisor exchange")
	}
	noOpen("with voice.engine tts, the wake opened the loop's voice too", loopOpened)

	// A switch to gptlive while the Supervisor's exchange is open: the
	// exchange keeps the room's words.
	engine.set(config.VoiceEngineGPTLive)
	link.OnTranscript(roomResult("Wispr, and what about the budget?"))
	noOpen("a switch to gptlive moved the Supervisor's open exchange to the loop", loopOpened)

	// Its exchange ended, the next wake is the loop's.
	link.Stop("Jabra button")
	select {
	case <-supExchange.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("control: the Jabra press did not end the Supervisor's exchange")
	}
	link.OnTranscript(roomResult("Wispr, what is happening with INFRA-1027?"))
	var start *voice.Start
	select {
	case start = <-loopOpened:
	case <-time.After(2 * time.Second):
		t.Fatal("after the switch to gptlive, the next wake opened no loop session")
	}
	if start.SessionID != "meeting" || start.Out != output || len(start.Functions) != len(functions.Functions()) {
		t.Errorf("the loop's session started with %+v, want the meeting, the speaker and the function set's %d functions", start, len(functions.Functions()))
	}
	noSupervisorOpen("with voice.engine gptlive, the wake opened the Supervisor's voice too")

	// A switch back to tts while the loop's exchange is open: the loop keeps
	// it, and the next wake after it is the Supervisor's.
	engine.set(config.VoiceEngineTTS)
	link.OnTranscript(roomResult("Wispr, and who reviews it?"))
	noSupervisorOpen("a switch to tts moved the loop's open exchange to the Supervisor")
	link.Stop("Jabra button")
	link.OnTranscript(roomResult("Wispr, what is on the agenda?"))
	select {
	case <-supOpened:
	case <-time.After(2 * time.Second):
		t.Fatal("after the switch back to tts, the next wake opened no Supervisor exchange")
	}
	noOpen("with voice.engine tts again, the wake opened the loop's voice", loopOpened)
}

// The declaration follows the two independent Dispatch and Envoy settings.
func TestTheUnitDeclaresEveryFunctionForEachVoice(t *testing.T) {
	runParallel(t)
	all := []string{"agents", "ask_agent", "ask_person", "comment", "dispatch_read", "dispatch_search", "end_meeting", "file_issue", "file_item", "meeting_issue", "meeting_transcript", "open_items", "past_meetings", "people", "put_notes", "record_items", "settle_item", "tell_agent", "transcript", "undo", "wispr_state"}
	agentReads := []string{"agents", "ask_agent", "end_meeting", "meeting_issue", "meeting_transcript", "open_items", "past_meetings", "record_items", "settle_item", "tell_agent", "transcript", "undo", "wispr_state"}
	dispatchOnly := []string{"ask_person", "comment", "dispatch_read", "dispatch_search", "end_meeting", "file_issue", "file_item", "meeting_issue", "meeting_transcript", "open_items", "past_meetings", "people", "put_notes", "record_items", "settle_item", "transcript", "undo", "wispr_state"}
	local := []string{"end_meeting", "meeting_issue", "meeting_transcript", "open_items", "past_meetings", "record_items", "settle_item", "transcript", "wispr_state"}
	for _, tc := range []struct {
		name, voice, token, url, envoyURL string
		want                              []string
	}{
		{"GPT-Live, Dispatch and Envoy", config.VoiceEngineGPTLive, "dispatch-token", "https://dispatch.example.test", "https://envoy.example.test", all},
		{"GPT-Live, no Dispatch token with Envoy", config.VoiceEngineGPTLive, "", "https://dispatch.example.test", "https://envoy.example.test", agentReads},
		{"GPT-Live, malformed Envoy URL", config.VoiceEngineGPTLive, "", "", "not-a-url", agentReads},
		{"GPT-Live, no Dispatch or Envoy", config.VoiceEngineGPTLive, "", "", "", local},
		{"GPT-Live, Dispatch without Envoy", config.VoiceEngineGPTLive, "dispatch-token", "https://dispatch.example.test", "", dispatchOnly},
		{"Deepgram, Dispatch and Envoy", config.VoiceEngineDGAgent, "dispatch-token", "https://dispatch.example.test", "https://envoy.example.test", all},
		{"Deepgram, no Dispatch token with Envoy", config.VoiceEngineDGAgent, "", "https://dispatch.example.test", "https://envoy.example.test", agentReads},
		{"Deepgram, no Dispatch or Envoy", config.VoiceEngineDGAgent, "", "", "", local},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := geminiKeyConfig("test")
			cfg.Voice.Engine, cfg.DispatchToken, cfg.Concierge.DispatchURL, cfg.Concierge.EnvoyURL = tc.voice, tc.token, tc.url, tc.envoyURL
			store := conciergeStore(t)
			state := unitState{
				capture: func() string { return captureCapturing },
				engine:  func() string { return tc.voice },
			}
			set := voiceFunctions(unitDispatch(&cfg, slog.New(slog.DiscardHandler)), store, store, state, newUnitAgents(&cfg, &envoyLifetime{}, slog.New(slog.DiscardHandler)))
			var got []string
			for _, f := range set.Functions() {
				got = append(got, f.Name)
				if f.Name == "agents" && tc.token == "" {
					var schema struct {
						Properties map[string]json.RawMessage `json:"properties"`
					}
					if err := json.Unmarshal(f.Parameters, &schema); err != nil {
						t.Fatal(err)
					}
					if schema.Properties["title"] == nil || schema.Properties["role"] == nil || schema.Properties["issue"] != nil {
						t.Errorf("agents without Dispatch has properties %v, want title and role, not issue", schema.Properties)
					}
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("the unit declares %v, want %v", got, tc.want)
			}
		})
	}
}

// TestWisprStateReadsTheCaptureTheLightAndTheEngine fails if wispr_state's
// view of the unit is not the capture state /api/status reports, the physical
// recording light and voice.engine.
func TestWisprStateReadsTheCaptureTheLightAndTheEngine(t *testing.T) {
	for _, tc := range []struct {
		capture string
		red     bool
		want    tools.WisprState
	}{
		{captureCapturing, true, tools.WisprState{Capture: captureCapturing, Light: "red", Engine: config.VoiceEngineGPTLive}},
		{capturePaused, false, tools.WisprState{Capture: capturePaused, Light: "off", Engine: config.VoiceEngineGPTLive}},
	} {
		state := unitState{
			capture:  func() string { return tc.capture },
			hardware: &hardwareControl{light: &reconnectingLight{light: &reconnectLightFake{colour: [3]uint8{0, 0, 0}}}},
			engine:   func() string { return config.VoiceEngineGPTLive },
		}
		if tc.red {
			if err := state.hardware.light.SetRGB(255, 0, 0); err != nil {
				t.Fatal(err)
			}
		}
		if got := state.State(); got != tc.want {
			t.Errorf("wispr_state read %+v, want %+v", got, tc.want)
		}
	}
}
