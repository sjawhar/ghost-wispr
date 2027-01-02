package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/meeting"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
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

// Apply records the fact's type, and runs a barrier in its place, as the
// loop does.
func (s *sideCalls) Apply(f any) {
	s.note(fmt.Sprintf("Apply %T", f))
	if b, ok := f.(meeting.Barrier); ok {
		b.Run()
	}
}
func (s *sideCalls) EnabledChanged()          { s.note("EnabledChanged") }
func (s *sideCalls) SessionsDeleted([]string) { s.note("SessionsDeleted") }
func (s *sideCalls) SegmentsDeleted(id string, spans []storage.ErasedSpan) {
	s.note(fmt.Sprintf("SegmentsDeleted %s %v", id, spans))
}
func (s *sideCalls) GateClosed(int)          { s.note("GateClosed") }
func (s *sideCalls) Stop(string)             { s.note("Stop") }
func (s *sideCalls) Started()                { s.note("Started") }
func (s *sideCalls) RedCheckFailed()         { s.note("RedCheckFailed") }
func (s *sideCalls) Heard(*voice.Transcript) { s.note("Heard") }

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
// closing, a Jabra press, the voice turned off, shutdown), a fact of the
// session manager's stream (a start, an end), a delete (of a session, or of
// lines with the spans they erased), the room's words, a sound or an Envoy
// message the unit wires to the voice link does not reach the voice it holds,
// or if an Envoy message to the link before the voice is set is not refused,
// which makes Envoy deliver it again.
func TestTheVoiceLinkHandsEveryEventToTheVoice(t *testing.T) {
	side := &sideCalls{}
	var link voiceLink
	if err := link.Deliver(context.Background(), &envoy.Message{EventID: "e1"}); err == nil {
		t.Error("an Envoy message before the voice is set was taken; want it refused for a redelivery")
	}
	link.set(side)
	erased := time.Date(2031, 3, 4, 5, 6, 7, 0, time.UTC)
	link.GateClosed(1)
	link.Stop("Jabra button")
	link.EnabledChanged()
	link.Apply(meeting.Started{Session: "s1", Seq: 1})
	link.Apply(meeting.Ended{Session: "s1"})
	link.SessionsDeleted([]string{"s1"})
	link.SegmentsDeleted("s1", []storage.ErasedSpan{{From: erased, To: erased.Add(time.Second)}})
	link.Heard(&voice.Transcript{Text: "Wispr, hello", GateOpen: true})
	link.OnUtteranceEnd(0, true, time.Now(), monoclock.Now())
	link.Started()
	link.RedCheckFailed()
	if err := link.Deliver(context.Background(), &envoy.Message{EventID: "e1"}); err != nil {
		t.Errorf("an Envoy message to the set voice: %v", err)
	}
	link.Close()
	want := []string{"GateClosed", "Stop", "EnabledChanged", "Apply meeting.Started", "Apply meeting.Ended", "SessionsDeleted",
		fmt.Sprintf("SegmentsDeleted s1 %v", []storage.ErasedSpan{{From: erased, To: erased.Add(time.Second)}}),
		"Heard", "OnUtteranceEnd", "Started", "RedCheckFailed", "Deliver", "Close"}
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

// roomResult is a final Deepgram result of text, its words timed, said in
// the meeting of session "meeting" (oneMeeting).
func roomResult(text string) *voice.Transcript {
	owner := meeting.Owner{Kind: meeting.Decided, Session: "meeting"}
	tr := &voice.Transcript{
		Text: text, IsFinal: true, SpeechFinal: true, GateOpen: true, At: time.Now(),
		Placement: meeting.Placement{Meeting: owner, Before: owner, After: owner},
	}
	for i, w := range strings.Fields(text) {
		tr.Words = append(tr.Words, voice.Word{Text: w, Start: 0.2 * float64(i), End: 0.2*float64(i) + 0.15})
	}
	return tr
}

// oneMeeting is a recorder's stream of meeting facts in which the session
// with that ID records, or, as "", none does: a barrier in it runs at once,
// as in a stream whose every fact has reached the voice.
type oneMeeting string

func (oneMeeting) Barrier(run func()) { run() }

// tell tells v the meeting started, as the manager's stream does; "" tells
// nothing.
func (m oneMeeting) tell(v interface{ Apply(f any) }) {
	if m != "" {
		v.Apply(meeting.Started{Session: string(m), Seq: 1, SettledAt: time.Now()})
	}
}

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
	oneMeeting("meeting").tell(&link)

	link.Heard(roomResult("We should check the release."))
	select {
	case <-opened:
		t.Fatal("control: a room result with no wake opened the voice")
	case <-time.After(200 * time.Millisecond):
	}
	link.Heard(roomResult("Wispr, what is happening with INFRA-1027?"))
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

// TestTheLoopsBarrierWaitsInTheManagersStream fails if the loop's
// configuration, as startVoice builds it from the session manager, has no
// Barrier, or one that runs before every fact the manager appended before it
// reached the voice: here the start, with the session it settled on, its
// sequence number 1 and the time it settled on the manager's clock, which
// the loop reads for an answer said before a start (the session and the
// sequence number) and for a start after an answer's limit (the time). The
// loop runs without a Barrier and says nothing: the limit's timer then
// decides before the starts settled before it reached the loop.
func TestTheLoopsBarrierWaitsInTheManagersStream(t *testing.T) {
	runParallel(t)
	heard := &factsHeard{}
	manager := voiceThroughAManager(t, heard)
	before := time.Now()
	id, err := manager.ManualStartSession(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	after := time.Now()
	cfg := voiceLoopConfig(&voiceDeps{wakePhrases: []string{"Wispr"}}, manager)
	if cfg.Barrier == nil {
		t.Fatal("the loop cannot wait in the manager's stream of meeting facts")
	}
	ran := make(chan []any, 1)
	cfg.Barrier(func() { ran <- heard.applied() })
	var facts []any
	select {
	case facts = <-ran:
	case <-time.After(testWait):
		t.Fatal("the loop's barrier never ran")
	}
	if len(facts) != 1 {
		t.Fatalf("when the barrier ran the voice had been told %+v, want the start alone", facts)
	}
	started, ok := facts[0].(meeting.Started)
	if !ok || started.Session != id || started.Seq != 1 {
		t.Errorf("when the barrier ran the voice had been told %+v, want the start of %q, numbered 1", facts[0], id)
	}
	if started.SettledAt.Before(before) || started.SettledAt.After(after) {
		t.Errorf("the start settled at %v, want a time from %v to %v", started.SettledAt, before, after)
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
