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
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// sideCalls is the voice in a test: it records each call, and its floor is
// held while held is set.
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

// hold holds the voice's floor, as an open exchange does, until release.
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
func (s *sideCalls) Deliver(context.Context, *envoy.Message) error {
	s.note("Deliver")
	return nil
}
func (s *sideCalls) MidAnswerGaps() int64 { return 0 }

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

// TestTheVoiceLinkHandsEveryEventToTheVoice fails if a consent event (a gate
// closing, a Jabra press, the voice turned off, shutdown), a session event (a
// start, an end, a delete), the room's words, a sound or an Envoy message the
// unit wires to the voice link does not reach the voice it holds, or if an
// Envoy message to the link before the voice is set is not refused, which
// makes Envoy deliver it again.
func TestTheVoiceLinkHandsEveryEventToTheVoice(t *testing.T) {
	side := &sideCalls{}
	var link voiceLink
	if err := link.Deliver(context.Background(), &envoy.Message{EventID: "e1"}); err == nil {
		t.Error("an Envoy message before the voice is set was taken; want it refused for a redelivery")
	}
	link.set(side)
	link.GateClosed(1)
	link.Stop("Jabra button")
	link.EnabledChanged()
	link.SessionStarted("s1", 1)
	link.SessionEnded("s1")
	link.SessionsDeleted([]string{"s1"})
	link.SegmentsDeleted("s1")
	link.OnTranscript(&voice.Transcript{Text: "Wispr, hello", GateOpen: true})
	link.OnUtteranceEnd(0, true, time.Now(), monoclock.Now())
	link.Started()
	link.RedCheckFailed()
	if err := link.Deliver(context.Background(), &envoy.Message{EventID: "e1"}); err != nil {
		t.Errorf("an Envoy message to the set voice: %v", err)
	}
	link.Close()
	want := []string{"GateClosed", "Stop", "EnabledChanged", "SessionStarted", "SessionEnded", "SessionsDeleted", "SegmentsDeleted", "OnTranscript", "OnUtteranceEnd", "Started", "RedCheckFailed", "Deliver", "Close"}
	if got := side.got(); !slices.Equal(got, want) {
		t.Errorf("the voice heard %v, want %v", got, want)
	}
}

// TestOtherSpeechWaitsForTheVoicesFloor fails if other speech (POST
// /api/tts/speak) begins while an exchange holds the floor, or does not
// begin once it lets it go.
func TestOtherSpeechWaitsForTheVoicesFloor(t *testing.T) {
	runParallel(t)
	side := &sideCalls{}
	var link voiceLink
	link.set(side)
	release := side.hold()
	started := make(chan struct{})
	go func() { _ = link.WithFloor(context.Background(), func() { close(started) }) }()
	select {
	case <-started:
		t.Fatal("other speech began while an exchange held the floor")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("other speech did not begin once the exchange let the floor go")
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

// oneMeeting is a recorder after its one start, which records the session with
// that ID, or, as "", no session any more.
type oneMeeting string

func (m oneMeeting) SettledSession() string        { return string(m) }
func (m oneMeeting) SessionMark() (string, uint64) { return string(m), 1 }
func (m oneMeeting) SessionOfStart(uint64) string  { return string(m) }
func (oneMeeting) StartSettledAt(uint64) time.Time { return time.Time{} }

// TestAWakeOpensTheVoiceStartVoiceBuilds fails if, with the voice as
// startVoice builds it, a wake does not open the voice voice.engine names
// with the meeting's session, the speaker output and the function set's
// functions, or a room result with no wake opens it.
func TestAWakeOpensTheVoiceStartVoiceBuilds(t *testing.T) {
	runParallel(t)
	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, context.Canceled }})
	t.Cleanup(func() { _ = output.Close() })
	opened := make(chan *voice.Start, 4)
	functions := tools.New(&tools.Config{Store: voiceStore(t)})
	var link voiceLink
	if err := startVoice(&voiceDeps{
		output: output, tap: voice.NewTap(), link: &link,
		live:      func() (voice.Voice, error) { return loopVoice{opened: opened}, nil },
		functions: functions,
		enabled:   func() bool { return true }, wakePhrases: []string{"Wispr"},
		red: func() bool { return true }, notify: func(string, string) {},
	}, oneMeeting("meeting")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(link.Close)

	link.OnTranscript(roomResult("We should check the release."))
	select {
	case <-opened:
		t.Fatal("control: a room result with no wake opened the voice")
	case <-time.After(200 * time.Millisecond):
	}
	link.OnTranscript(roomResult("Wispr, what is happening with INFRA-1027?"))
	var start *voice.Start
	select {
	case start = <-opened:
	case <-time.After(2 * time.Second):
		t.Fatal("the wake opened no session of the voice")
	}
	if start.SessionID != "meeting" || start.Out != output || len(start.Functions) != len(functions.Functions()) {
		t.Errorf("the voice's session started with %+v, want the meeting, the speaker and the function set's %d functions", start, len(functions.Functions()))
	}
}

// TestTheLoopReadsTheManagersRecordingSessions fails if the loop's
// configuration, as startVoice builds it from the session manager, lacks one of
// its reads of the recording sessions. The loop runs without one and says
// nothing: an answer said before a start is then lost (SessionOfStart), or a
// start after its limit can still take it (StartSettledAt).
func TestTheLoopReadsTheManagersRecordingSessions(t *testing.T) {
	runParallel(t)
	manager := session.NewManager(voiceStore(t), nil, nil, nil, session.NewDetector(time.Hour), 0)
	before := time.Now()
	id, err := manager.ManualStartSession(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	after := time.Now()
	cfg := voiceLoopConfig(&voiceDeps{wakePhrases: []string{"Wispr"}}, manager)
	if cfg.Session == nil {
		t.Error("the loop cannot read the session that records")
	} else if got := cfg.Session(); got != id {
		t.Errorf("Session() = %q, want %q", got, id)
	}
	if cfg.SessionMark == nil {
		t.Error("the loop cannot read the count of starts")
	} else if got, starts := cfg.SessionMark(); got != id || starts != 1 {
		t.Errorf("SessionMark() = (%q, %d), want (%q, 1)", got, starts, id)
	}
	if cfg.SessionOfStart == nil {
		t.Error("the loop cannot read the session of a start")
	} else if got := cfg.SessionOfStart(1); got != id {
		t.Errorf("SessionOfStart(1) = %q, want %q", got, id)
	}
	if cfg.StartSettledAt == nil {
		t.Error("the loop cannot read when a start settled")
	} else if at := cfg.StartSettledAt(1); at.Before(before) || at.After(after) {
		t.Errorf("StartSettledAt(1) = %v, want a time from %v to %v", at, before, after)
	}
}

// The declaration follows the two independent Dispatch and Envoy settings.
func TestTheUnitDeclaresEveryFunctionForEachVoice(t *testing.T) {
	runParallel(t)
	all := []string{"agents", "ask_agent", "ask_person", "comment", "dispatch_read", "dispatch_search", "file_issue", "past_meetings", "people", "put_notes", "tell_agent", "transcript", "undo", "wispr_state"}
	agentReads := []string{"agents", "ask_agent", "past_meetings", "tell_agent", "transcript", "undo", "wispr_state"}
	dispatchOnly := []string{"ask_person", "comment", "dispatch_read", "dispatch_search", "file_issue", "past_meetings", "people", "put_notes", "transcript", "undo", "wispr_state"}
	local := []string{"past_meetings", "transcript", "wispr_state"}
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
			cfg.Voice.Engine, cfg.DispatchToken, cfg.Voice.DispatchURL, cfg.Voice.EnvoyURL = tc.voice, tc.token, tc.url, tc.envoyURL
			store := voiceStore(t)
			state := unitState{
				capture: func() string { return captureCapturing },
				engine:  func() string { return tc.voice },
			}
			set := voiceFunctions(unitDispatch(&cfg, slog.New(slog.DiscardHandler)), store, nil, state, newUnitAgents(&cfg, &envoyLifetime{}, slog.New(slog.DiscardHandler)))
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

// TestFileIssueIsOfferedOnlyWithItsReview fails if, under either voice, the
// unit offers file_issue while the model that reviews each filing does not
// resolve or its provider has no key, takes another function with it, or does not log one line that names
// the setting to fix; or, with the review, takes file_issue or logs at all.
func TestFileIssueIsOfferedOnlyWithItsReview(t *testing.T) {
	runParallel(t)
	const keyEnv = "EXAMPLE_LIVE_KEY"
	all := []string{"agents", "ask_agent", "ask_person", "comment", "dispatch_read", "dispatch_search", "file_issue", "past_meetings", "people", "put_notes", "tell_agent", "transcript", "undo", "wispr_state"}
	noFiling := slices.DeleteFunc(slices.Clone(all), func(name string) bool { return name == "file_issue" })
	for _, engine := range []string{config.VoiceEngineGPTLive, config.VoiceEngineDGAgent} {
		for _, tc := range []struct {
			name    string
			change  func(*config.Config)
			setting string // what the one line names; "" logs none
		}{
			{"the review resolves", func(*config.Config) {}, ""},
			{"no backend model", func(c *config.Config) { c.Voice.BackendModel = " " }, "voice.backend_model"},
			{"GPT-Live's provider undefined", func(c *config.Config) { c.Voice.GPTLive.Model = "absent/gpt-live-example" }, "voice.gptlive.model"},
			{"no key for GPT-Live's provider", func(c *config.Config) { c.ProviderKeys = nil }, keyEnv},
		} {
			t.Run(engine+", "+tc.name, func(t *testing.T) {
				cfg := config.Config{
					Providers:     map[string]config.Provider{"office-live": {API: config.APIOpenAI, Auth: config.ProviderAuth{Kind: config.AuthAPIKey, Env: keyEnv}}},
					ProviderKeys:  map[string]string{keyEnv: "sk-1"},
					DispatchToken: "dispatch-token",
					Voice: config.Voice{Engine: engine, BackendModel: "gpt-backend-example", GPTLive: config.GPTLive{Model: "office-live/gpt-live-example"},
						DispatchURL: "https://dispatch.example.test", EnvoyURL: "https://envoy.example.test"},
				}
				tc.change(&cfg)
				held := fixedConfig(cfg)
				quiet := slog.New(slog.DiscardHandler)
				set := voiceFunctions(unitDispatch(&cfg, quiet), voiceStore(t), nil, unitState{engine: func() string { return engine }}, newUnitAgents(&cfg, &envoyLifetime{}, quiet),
					voiceFunctionOptions{namesProject: projectReview(&held), requestStands: requestStands(&held)})
				var logged strings.Builder
				offerFileIssue(set, &held, slog.New(slog.NewTextHandler(&logged, nil)))
				var got []string
				for _, f := range set.Functions() {
					got = append(got, f.Name)
				}
				want := all
				if tc.setting != "" {
					want = noFiling
				}
				if !slices.Equal(got, want) {
					t.Errorf("the unit declares %v, want %v", got, want)
				}
				lines := strings.Split(strings.TrimSpace(logged.String()), "\n")
				switch {
				case tc.setting == "" && logged.Len() != 0:
					t.Errorf("with the review the unit logs %q, want nothing", logged.String())
				case tc.setting != "" && (len(lines) != 1 || !strings.Contains(lines[0], tc.setting) || !strings.Contains(lines[0], "files no issues")):
					t.Errorf("the unit logs %q, want one line that names %s and says the voice files no issues", logged.String(), tc.setting)
				case strings.Contains(logged.String(), "sk-1") || strings.Contains(logged.String(), "dispatch-token"):
					t.Errorf("the unit logs a secret: %q", logged.String())
				}
			})
		}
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
