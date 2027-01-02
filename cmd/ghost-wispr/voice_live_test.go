package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/logging"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
)

// soundsHeard is a voice that records the start and error sounds it is asked
// for.
type soundsHeard struct {
	closingsHeard
	mu      sync.Mutex
	started int
	failed  int
}

func (s *soundsHeard) Started() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started++
}

func (s *soundsHeard) RedCheckFailed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed++
}

func (s *soundsHeard) counts() (started, failed int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started, s.failed
}

// TestTheVoiceStartsWithASpeaker fails if the voice does not start with a
// speaker, whatever voice.enabled and voice.engine say (both are read live at
// each wake, R13), or starts without one.
func TestTheVoiceStartsWithASpeaker(t *testing.T) {
	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, context.Canceled }})
	t.Cleanup(func() { _ = output.Close() })
	noLiveVoice := func() (voice.Voice, error) { return nil, errors.New("no voice in this test") }
	cases := map[string]struct {
		noSpeaker bool
		starts    bool
	}{
		"speaker":    {starts: true},
		"no speaker": {noSpeaker: true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var link voiceLink
			deps := &voiceDeps{
				output: output, tap: voice.NewTap(), link: &link, live: noLiveVoice,
				enabled: func() bool { return false }, wakePhrases: []string{"Wispr"},
				red: func() bool { return true }, notify: func(string, string) {},
			}
			if c.noSpeaker {
				deps.output = nil
			}
			err := startVoice(deps, oneMeeting(""))
			if started := link.get() != nil; started != c.starts {
				t.Fatalf("started %v (error %v), want %v", started, err, c.starts)
			}
			if !c.starts && err == nil {
				t.Fatal("the voice did not start and said nothing about why")
			}
			link.Close()
		})
	}
}

// The office Pi's config names GPT-Live as its voice, never the removed voice
// A, and carries voice B's OpenAI workload identity, so turning the voice on
// from the settings page builds GPT-Live's session on the exchange loop with
// no other change.
func TestThePiConfigCanPickVoiceB(t *testing.T) {
	cfg, warnings, err := config.Load(filepath.Join("..", "..", "deploy", "pi", "files", "ghost-wispr.yaml"))
	if err != nil {
		t.Fatalf("load the Pi's config: %v", err)
	}
	if cfg.Voice.Engine != config.VoiceEngineGPTLive {
		t.Errorf("the Pi starts with voice.engine %q, want %q", cfg.Voice.Engine, config.VoiceEngineGPTLive)
	}
	for _, w := range warnings {
		if strings.Contains(w, "voice.engine") {
			t.Errorf("the Pi's config loads with the warning %q, want none about voice.engine", w)
		}
	}
	ids := cfg.Providers["openai"].Auth
	if ids.Kind != config.AuthOpenAIWIF || !strings.HasPrefix(ids.IdentityProviderID, "idp_") || !strings.HasPrefix(ids.ServiceAccountID, "user-") {
		t.Fatalf("the Pi's openai provider signs in with %+v, want OpenAI workload identity with its identity provider (idp_…) and service account (user-…)", ids)
	}
	var source voiceSource
	source.apply(t.Context(), &cfg)
	if v, err := source.Live(); err != nil {
		t.Fatalf("picking gptlive with the Pi's config: %v, %v", v, err)
	} else if _, ok := v.(*gptlive.Voice); !ok {
		t.Fatalf("picking gptlive with the Pi's config built %T, want GPT-Live's session", v)
	}
	if got := source.Engine(); got != config.VoiceEngineGPTLive {
		t.Fatalf("the voice takes the next wake on %q, want gptlive", got)
	}
}

// TestEachSettingBuildsItsVoice checks that settings select the voice
// voice.engine names and rebuild it when its model, its backend's reasoning
// effort or service tier, or its credentials change.
func TestEachSettingBuildsItsVoice(t *testing.T) {
	key := strings.Repeat("k", 8) // any non-empty key; no request leaves the test
	cfg := deepgramKeyConfig(key)
	cfg.Providers["openai"] = config.Provider{API: config.APIOpenAI, Auth: config.ProviderAuth{Kind: config.AuthOpenAIWIF}}
	cfg.Voice.Engine, cfg.Voice.GPTLive.Model, cfg.Voice.BackendModel = config.VoiceEngineGPTLive, "openai/gpt-live-1.1", "gpt-example"
	var source voiceSource
	source.apply(t.Context(), &cfg)
	if v, err := source.Live(); v != nil || err == nil || !strings.Contains(err.Error(), "identity_provider_id") {
		t.Fatalf("voice B without its OpenAI ids: %v, %v", v, err)
	}
	cfg.Providers = maps.Clone(cfg.Providers)
	cfg.Providers["openai"] = config.Provider{API: config.APIOpenAI, Auth: config.ProviderAuth{Kind: config.AuthOpenAIWIF, IdentityProviderID: "idp_example", ServiceAccountID: "user-example"}}
	source.apply(t.Context(), &cfg)
	voiceB, err := source.Live()
	if _, ok := voiceB.(*gptlive.Voice); !ok || err != nil {
		t.Fatalf("voice B with its OpenAI ids: %v, %v", voiceB, err)
	}
	source.apply(t.Context(), &cfg)
	if again, _ := source.Live(); again != voiceB {
		t.Fatal("the same settings built a second GPT-Live voice")
	}
	cfg.Voice.BackendModel = "gpt-other"
	source.apply(t.Context(), &cfg)
	if changed, _ := source.Live(); changed == voiceB || changed == nil {
		t.Fatal("a new voice.backend_model kept the old GPT-Live voice")
	}
	for _, change := range []struct {
		setting string
		set     func()
	}{
		{"voice.gptlive.reasoning_effort", func() { cfg.Voice.GPTLive.ReasoningEffort = "none" }},
		{"voice.gptlive.service_tier", func() { cfg.Voice.GPTLive.ServiceTier = "priority" }},
	} {
		before, _ := source.Live()
		change.set()
		source.apply(t.Context(), &cfg)
		if changed, _ := source.Live(); changed == before || changed == nil {
			t.Fatalf("a new %s kept the old GPT-Live voice", change.setting)
		}
	}
	cfg.Voice.BackendModel = ""
	source.apply(t.Context(), &cfg)
	if v, err := source.Live(); v != nil || err == nil || !strings.Contains(err.Error(), "voice.backend_model") {
		t.Fatalf("voice B with no backend model: %v, %v; want an error naming voice.backend_model", v, err)
	}
	cfg.Voice.Engine = config.VoiceEngineDGAgent
	source.apply(t.Context(), &cfg)
	voiceC, err := source.Live()
	if _, isC := voiceC.(*dgagent.Agent); err != nil || !isC {
		t.Fatalf("voice C on dgagent: %T, %v", voiceC, err)
	}
	cfg.Voice.DGAgent.ThinkModel = "open_ai/gpt-4o-mini"
	source.apply(t.Context(), &cfg)
	if changed, _ := source.Live(); changed == voiceC || changed == nil {
		t.Fatal("a new voice.dgagent.think_model kept the old voice C")
	}
	cfg.ProviderKeys = nil
	source.apply(t.Context(), &cfg)
	if v, err := source.Live(); v != nil || err == nil {
		t.Fatalf("voice C with no key: %v, %v", v, err)
	}
	cfg.Voice.Engine = "tts"
	source.apply(t.Context(), &cfg)
	if v, err := source.Live(); v != nil || err == nil || !strings.Contains(err.Error(), config.VoiceEngineGPTLive) {
		t.Fatalf("an engine this build does not have: %v, %v; want no voice and an error naming the engines it has", v, err)
	}
}

// TestTheStartSoundPlaysAtTheFirstAudioRecorded fails if capture moving into
// recording asks the voice for the start sound before any audio reaches the
// recording, more than once for one opening, or not at all (R10: the note
// says "recording"). On the Jabra a sound that plays before the microphone
// opens holds the light (prepareLightForOpen), so the microphone opened only
// once the sound and the speaker's idle close had passed (ReviewPR89's round
// 4).
func TestTheStartSoundPlaysAtTheFirstAudioRecorded(t *testing.T) {
	var link voiceLink
	heard := &soundsHeard{}
	link.set(heard)
	capture := newCaptureGate(nil, nil, nil)
	wireVoiceToCapture(capture, &link)
	recording := capture.Writer(io.Discard)
	started := func() int { n, _ := heard.counts(); return n }

	capture.Pause()
	capture.Resume()
	waitOpen(t, capture)
	time.Sleep(50 * time.Millisecond)
	if n := started(); n != 0 {
		t.Fatalf("the start sound was asked %d times before any audio reached the recording, want none", n)
	}
	for range 2 {
		if _, err := recording.Write(make([]byte, 320)); err != nil {
			t.Fatalf("a write through the open gate: %v", err)
		}
	}
	if n := started(); n != 1 {
		t.Fatalf("the start sound was asked %d times for one opening's audio, want once", n)
	}

	// The next opening plays it again, at its own first audio.
	capture.Pause()
	capture.Resume()
	waitOpen(t, capture)
	if _, err := recording.Write(make([]byte, 320)); err != nil {
		t.Fatalf("a write through the reopened gate: %v", err)
	}
	if n := started(); n != 2 {
		t.Fatalf("the start sound was asked %d times over two openings, want twice", n)
	}
}

// TestAFailedRedCheckPlaysTheErrorSound fails if the light failing its red
// check, on a resume or while recording, does not ask the voice for the error
// sound, or asks again while the same fault holds.
func TestAFailedRedCheckPlaysTheErrorSound(t *testing.T) {
	t.Run("on a resume", func(t *testing.T) {
		var link voiceLink
		heard := &soundsHeard{}
		link.set(heard)
		capture := newCaptureGate(nil, nil, nil)
		capture.beforeGateOpen = func() error { return errors.New("the light reads off") }
		wireVoiceToCapture(capture, &link)
		capture.Pause()
		capture.Resume()
		eventuallyTrue(t, "the error sound", func() bool { _, failed := heard.counts(); return failed == 1 })
	})
	t.Run("while recording", func(t *testing.T) {
		var link voiceLink
		heard := &soundsHeard{}
		link.set(heard)
		capture := newCaptureGate(nil, nil, nil)
		wireVoiceToCapture(capture, &link)
		guard := newLightGuard(capture, newWarningsRegistry(), time.Hour)
		guard.apply(errors.New("the light reads blue"))
		guard.apply(errors.New("the light reads blue"))
		if _, failed := heard.counts(); failed != 1 {
			t.Fatalf("the error sound was asked %d times for one fault, want once", failed)
		}
	})
}

// TestVoiceTimingIsLogged fails if a timing event does not reach the journal
// as the acceptance driver reads it: through logging.New, the logger the
// service writes its journal with, as message "voice timing", with its time on
// the wall clock and, exactly, the CLOCK_MONOTONIC reading taken with it
// (at_mono_ns), which the driver compares with its own reads of that clock. A
// Stamp with no monotonic reading has no at_mono_ns, rather than one its wall
// clock would place.
func TestVoiceTimingIsLogged(t *testing.T) {
	now := monoclock.Now()
	for name, tc := range map[string]struct {
		at   monoclock.Stamp
		mono bool
	}{
		"monoclock.Now":    {now, true},
		"no clock reading": {monoclock.Stamp{Wall: time.Date(2026, 11, 19, 9, 0, 0, 5, time.UTC)}, false},
	} {
		var buf bytes.Buffer
		logger := logging.New(&buf, logging.ParseLevel("info"))
		voiceTiming(logger)("stop", "s1", tc.at, "reason", "Jabra button")
		var line map[string]any
		dec := json.NewDecoder(&buf)
		dec.UseNumber()
		if err := dec.Decode(&line); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if line["message"] != "voice timing" || line["event"] != "stop" || line["session_id"] != "s1" || line["reason"] != "Jabra button" || line["at_unix_ns"] != json.Number(strconv.FormatInt(tc.at.Wall.UnixNano(), 10)) {
			t.Fatalf("%s: logged %v", name, line)
		}
		mono, has := line["at_mono_ns"]
		if has != tc.mono {
			t.Fatalf("%s: at_mono_ns %v, want one: %v; logged %v", name, mono, tc.mono, line)
		}
		if has && mono != json.Number(strconv.FormatInt(tc.at.Mono, 10)) {
			t.Fatalf("%s: at_mono_ns %v, want the Stamp's own %d", name, mono, tc.at.Mono)
		}
	}
}

// stampsHeard is the voice as the transcript callback and the session
// manager's stream of meeting facts feed it, keeping what it was given.
type stampsHeard struct {
	closingsHeard
	mu           sync.Mutex
	transcripts  []*voice.Transcript
	ends         []monoclock.Stamp
	lastWordEnds []time.Time
}

func (h *stampsHeard) Heard(t *voice.Transcript) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.transcripts = append(h.transcripts, t)
}

func (h *stampsHeard) OnUtteranceEnd(_ int, _ bool, lastWordEnd time.Time, at monoclock.Stamp) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ends = append(h.ends, at)
	h.lastWordEnds = append(h.lastWordEnds, lastWordEnd)
}

// TestTheVoicesUtteranceEndCarriesItsLastWordsEnd fails if Deepgram's
// UtteranceEnd reaches the voice without when its last word was captured to
// have ended (last_word_end, on the clock the words of a result are timed
// by), or with a time where that cannot be timed: the voice ends only a turn
// no word of which began after it, so a late UtteranceEnd cannot cut the next
// utterance (Sol's fourth review of #191).
func TestTheVoicesUtteranceEndCarriesItsLastWordsEnd(t *testing.T) {
	base := time.Date(2026, 11, 25, 7, 0, 0, 0, time.UTC)
	timed := func(at time.Duration) (time.Time, bool, bool) { return base.Add(at), true, at < time.Minute }
	for _, tc := range []struct {
		name        string
		heardAt     func(time.Duration) (time.Time, bool, bool)
		lastWordEnd float64
		want        time.Time
	}{
		{"timed", timed, 2.501, base.Add(2501 * time.Millisecond)},
		{"past what the stream can time", timed, 90, time.Time{}},
		{"no clock for the stream", nil, 2.5, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			heard := &stampsHeard{}
			c := transcriptCallback{voice: heard, heardAt: tc.heardAt}
			if err := c.UtteranceEnd(&api.UtteranceEndResponse{LastWordEnd: tc.lastWordEnd}); err != nil {
				t.Fatal(err)
			}
			if len(heard.lastWordEnds) != 1 || !heard.lastWordEnds[0].Equal(tc.want) {
				t.Fatalf("the voice's UtteranceEnd ended its words at %v, want %v", heard.lastWordEnds, tc.want)
			}
		})
	}
}

// TestVoiceTranscriptCarriesTheMonotonicClockReadWithAt fails if the voice's
// transcript of a Deepgram result, which reaches it through the session
// manager's stream of meeting facts, or its UtteranceEnd, does not carry
// CLOCK_MONOTONIC read with its wall time, when the callback began handling
// it: the voice logs them as wake_heard's and turn_signal's at_mono_ns, which
// the acceptance driver compares with its own reads of that clock.
func TestVoiceTranscriptCarriesTheMonotonicClockReadWithAt(t *testing.T) {
	var mr api.MessageResponse
	mr.IsFinal = true
	mr.Channel.Alternatives = []api.Alternative{{Transcript: "Wispr, hello"}}
	heard := &stampsHeard{}
	c := transcriptCallback{manager: voiceThroughAManager(t, heard), voice: heard}
	base := monoclock.Now()
	before := monoclock.Read()
	if err := c.Message(&mr); err != nil {
		t.Fatal(err)
	}
	if err := c.UtteranceEnd(&api.UtteranceEndResponse{}); err != nil {
		t.Fatal(err)
	}
	after := monoclock.Read()
	waitUntil(t, "the transcript at the voice", func() bool {
		heard.mu.Lock()
		defer heard.mu.Unlock()
		return len(heard.transcripts) > 0
	})
	heard.mu.Lock()
	defer heard.mu.Unlock()
	if len(heard.transcripts) != 1 || len(heard.ends) != 1 {
		t.Fatalf("the voice heard %d transcripts and %d UtteranceEnds, want 1 of each", len(heard.transcripts), len(heard.ends))
	}
	tr := heard.transcripts[0]
	for what, at := range map[string]monoclock.Stamp{"the transcript": {Wall: tr.At, Mono: tr.Mono}, "the UtteranceEnd": heard.ends[0]} {
		if at.Mono < before || at.Mono > after {
			t.Fatalf("%s: Mono %d, outside the reads %d and %d around the callbacks", what, at.Mono, before, after)
		}
		wall, mono := at.Wall.Sub(base.Wall), time.Duration(at.Mono-base.Mono)
		if d := wall - mono; d > time.Millisecond || d < -time.Millisecond {
			t.Fatalf("%s: %v after the test's reading on the wall clock, %v on CLOCK_MONOTONIC: not read together", what, wall, mono)
		}
	}
}

func eventuallyTrue(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
