package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/concierge"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/providers"
	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
	voicetts "github.com/sjawhar/ghost-wispr/internal/voice/tts"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// voiceControl is the voice as the rest of the unit drives it. The exchange
// loop (voice.Loop) and the voice.Supervisor are each one, and the
// engineSwitch over both is the one the unit runs.
type voiceControl interface {
	SessionStarted(sessionID string, seq uint64)
	SessionEnded(sessionID string)
	EnabledChanged()
	SessionsDeleted(sessionIDs []string)
	SegmentsDeleted(sessionID string)
	GateClosed(closings int)
	Stop(reason string)
	Started()
	RedCheckFailed()
	OnTranscript(t *voice.Transcript)
	OnUtteranceEnd(closings int, gateOpen bool, lastWordEnd time.Time, at monoclock.Stamp)
	WithFloor(ctx context.Context, start func()) error
	Close()
}

// voiceLink is where the capture gate, the Jabra button, the transcript
// reader, the speech queue and shutdown reach the voice. They are wired to it
// at start-up, before the voice exists (the voice needs the speaker output,
// which is built after the microphone starts); until set, and with the voice
// off, it does nothing.
type voiceLink struct {
	mu sync.RWMutex
	v  voiceControl
}

func (l *voiceLink) set(v voiceControl) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.v = v
}

func (l *voiceLink) get() voiceControl {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.v
}

// GateClosed stops the voice on every capture gate closing: a pause or a
// light hold.
func (l *voiceLink) GateClosed(closings int) {
	if v := l.get(); v != nil {
		v.GateClosed(closings)
	}
}

// Stop stops the voice, as a Jabra press does.
func (l *voiceLink) Stop(reason string) {
	if v := l.get(); v != nil {
		v.Stop(reason)
	}
}

// EnabledChanged tells the voice a settings change of voice.enabled; turned
// off, it stops at once.
func (l *voiceLink) EnabledChanged() {
	if v := l.get(); v != nil {
		v.EnabledChanged()
	}
}

// Deliver passes an Envoy message to the exchange loop. A voice that has not
// started cannot acknowledge the message; Envoy will deliver it again.
func (l *voiceLink) Deliver(ctx context.Context, message *envoy.Message) error {
	if v, ok := l.get().(interface {
		Deliver(context.Context, *envoy.Message) error
	}); ok {
		return v.Deliver(ctx, message)
	}
	return errors.New("voice: the exchange loop is not ready")
}

// MidAnswerGaps is the voice's count of GPT-Live's mid-answer gaps since it
// started, GET /api/status's voice.mid_answer_gaps; 0 before it starts.
func (l *voiceLink) MidAnswerGaps() int64 {
	if v, ok := l.get().(interface{ MidAnswerGaps() int64 }); ok {
		return v.MidAnswerGaps()
	}
	return 0
}

// The Concierge may first wait for an in-flight send, then send cancellation
// notices, each with its 10 s send deadline. Reserve 5 s of the unit's 30 s
// shutdown budget for Envoy's close.
const voiceOffNoticeWait = min(2*10*time.Second, shutdownWait-5*time.Second)

// followVoiceEnabled stops the voice immediately and gives the legacy
// Concierge a bounded opportunity to send cancellation notices before Envoy
// closes. A blocked store cannot keep Envoy registered indefinitely.
func followVoiceEnabled(link *voiceLink, conc *lazyConcierge, session *envoyLifetime) func(*config.Config) {
	return followVoiceEnabledWithTimer(link, conc, session, time.After)
}

func followVoiceEnabledWithTimer(link *voiceLink, conc *lazyConcierge, session *envoyLifetime, after func(time.Duration) <-chan time.Time) func(*config.Config) {
	return func(cfg *config.Config) {
		link.EnabledChanged()
		if cfg.Voice.Enabled {
			if session != nil {
				session.followEnabled(true)
			}
			conc.followEnabled(true)
		} else {
			if session == nil {
				conc.followEnabled(false)
				return
			}
			done := conc.turnOffAsync()
			select {
			case <-done:
			case <-after(voiceOffNoticeWait):
			}
			session.followEnabled(false)
		}
	}
}

func (l *voiceLink) OnTranscript(t *voice.Transcript) {
	if v := l.get(); v != nil {
		v.OnTranscript(t)
	}
}

func (l *voiceLink) OnUtteranceEnd(closings int, gateOpen bool, lastWordEnd time.Time, at monoclock.Stamp) {
	if v := l.get(); v != nil {
		v.OnUtteranceEnd(closings, gateOpen, lastWordEnd, at)
	}
}

// WithFloor begins other speech (POST /api/tts/speak) only while no exchange
// holds the floor; with the voice off, at once.
func (l *voiceLink) WithFloor(ctx context.Context, start func()) error {
	if v := l.get(); v != nil {
		return v.WithFloor(ctx, start)
	}
	start()
	return nil
}

// Close stops the voice for good, at shutdown.
func (l *voiceLink) Close() {
	if v := l.get(); v != nil {
		v.Close()
	}
}

// SessionStarted writes the timing lines the voice held for a session as it
// starts; seq is the start's sequence number.
func (l *voiceLink) SessionStarted(sessionID string, seq uint64) {
	if v := l.get(); v != nil {
		v.SessionStarted(sessionID, seq)
	}
}

// SessionEnded drops the held answers of an ended session.
func (l *voiceLink) SessionEnded(sessionID string) {
	if v := l.get(); v != nil {
		v.SessionEnded(sessionID)
	}
}

// SessionsDeleted forgets deleted sessions.
func (l *voiceLink) SessionsDeleted(sessionIDs []string) {
	if v := l.get(); v != nil {
		v.SessionsDeleted(sessionIDs)
	}
}

// SegmentsDeleted forgets the recent transcript after a segment delete.
func (l *voiceLink) SegmentsDeleted(sessionID string) {
	if v := l.get(); v != nil {
		v.SegmentsDeleted(sessionID)
	}
}

// Started plays the start sound: capture moved into recording.
func (l *voiceLink) Started() {
	if v := l.get(); v != nil {
		v.Started()
	}
}

// RedCheckFailed plays the error sound of a failed red check.
func (l *voiceLink) RedCheckFailed() {
	if v := l.get(); v != nil {
		v.RedCheckFailed()
	}
}

// wireVoiceToCapture stops the voice on every capture gate closing, and plays
// the start sound at the first audio each opening into recording records, so
// it never holds the Jabra's light before the microphone opens, and the error
// sound on every failed red check (R10). It must run before anything can
// close the gate.
func wireVoiceToCapture(capture *captureGate, link *voiceLink, conc *conciergeHooks) {
	capture.onClosed = func(closings int) {
		link.GateClosed(closings)
		conc.GateClosed() // what the Concierge read before a session existed goes too
	}
	capture.onRecording = link.Started
	capture.onRedCheckFailed = link.RedCheckFailed
}

// voiceKeyterms are the keyterms the live Deepgram request carries while a
// voice can run, which is while the unit has a speaker: a person turns the
// voice on with no restart, and the live request is not redialled for it.
// They are the wake phrases, then Dispatch's project keys, so "infra" is
// not heard as "in for" (R4). Only Nova-3 takes keyterms.
func voiceKeyterms(cfg *config.Config, projects []string) []string {
	if !cfg.SpeakerEnabled || !strings.HasPrefix(liveTranscriptionModel(cfg), "nova-3") {
		return nil
	}
	return transcript.Keyterms(cfg.Voice.WakePhrases, projects)
}

// voiceDeps is what the voice needs from the rest of the unit.
type voiceDeps struct {
	output *audio.Output // the speaker output; nil without a speaker
	// speaker is the output as the Supervisor plays through it; nil is the
	// output itself (voice.SpeakerOf). ghost-wispr voice replay wraps it to
	// learn what of each text the device played.
	speaker     voice.Speaker
	tap         *voice.Tap
	concierge   voice.SupervisedConcierge
	link        *voiceLink
	voices      func() (voice.SupervisedVoice, error) // the Supervisor's voice for the next call
	live        func() (voice.Voice, error)           // the exchange loop's voice for the next wake
	engine      func() string                         // voice.engine, read at each wake: the loop runs it (onLoop), else the Supervisor does
	functions   voice.Tools                           // the functions the loop's voice can call (voiceFunctions); nil gives it none
	recorder    voice.Recorder                        // the session's voice record; nil keeps none
	enabled     func() bool                           // voice.enabled, live
	wakePhrases []string
	timing      func(event, sessionID string, at monoclock.Stamp, kv ...any)
	session     func() string                // the recording session now, once its start is done ("" before)
	mark        func() (string, uint64)      // the settled session and the count of settled starts, together (SessionMark)
	ofStart     func(uint64) string          // the id of the settled start with that sequence (SessionOfStart)
	meeting     func(string) context.Context // a session's meeting context, which the recorder ends with it
	red         func() bool                  // the light reads red and audio passes the gate
	notify      func(kind, sessionID string)
	notice      func(context.Context, string, string, string) error
	projects    func() []string                               // Dispatch's project keys, for spoken keys
	takeBack    func(finals string) (rest string, taken bool) // the Concierge's take-back rule (concierge.TakeBack)
	asks        func(turn string) bool                        // the Concierge's question gate (concierge.Asks)
	waiting     voice.WaitingLight                            // shows that something waits for a person; nil shows nothing
	// segment and handDone reach the joined agents' roster: the room's
	// final segments, and how each raised hand came down.
	segment  func(*voice.Segment)
	handDone func(*voice.Hand, voice.HandOutcome)
	// question is the question log: each turn the Concierge handled
	// (recordQuestion); nil keeps none.
	question func(*voice.Question)
}

// waitingLED is the voice's waiting light on the blink(1)'s LED 2, which
// flashes green while something waits for a person and the unit records.
type waitingLED struct{ hardware *hardwareControl }

func (l waitingLED) On()  { l.hardware.showWaiting(true) }
func (l waitingLED) Off() { l.hardware.showWaiting(false) }

// withConciergeHooks sets deps' hooks that come from the Concierge and the
// unit's logs, as the unit sets them and ghost-wispr voice replay must, so the
// replay never drifts from the unit: the projects whose spoken keys a turn
// writes as keys, the Concierge's take-back rule and question gate, the
// question log on store, and the timing lines on logger. It returns deps.
func withConciergeHooks(deps *voiceDeps, projects func() []string, store questionStore, logger *slog.Logger) *voiceDeps {
	deps.projects = projects
	deps.takeBack = concierge.TakeBack
	deps.asks = concierge.Asks
	deps.question = recordQuestion(store, logger)
	deps.timing = voiceTiming(logger)
	return deps
}

// speakerOf is the speaker the Supervisor plays through: deps.speaker, else
// the output itself.
func speakerOf(deps *voiceDeps) voice.Speaker {
	if deps.speaker != nil {
		return deps.speaker
	}
	return voice.SpeakerOf(deps.output)
}

// startVoice starts the exchange loop and the Supervisor over the speaker
// output, and sets the engineSwitch over both on deps.link. voice.enabled and
// voice.engine are read at each wake, so it starts whatever they say; it
// returns why it cannot start.
func startVoice(deps *voiceDeps) error {
	if deps.output == nil {
		return errors.New("the voice needs the speaker: set speaker_enabled")
	}
	if deps.concierge == nil {
		return errors.New("the voice has no Concierge")
	}
	var sup *voice.Supervisor
	loop := voice.NewLoop(&voice.LoopConfig{
		Voice:          deps.live,
		Enabled:        deps.enabled,
		Tools:          deps.functions,
		Recorder:       deps.recorder,
		Tap:            deps.tap,
		Output:         deps.output,
		Detector:       transcript.New(deps.wakePhrases),
		Session:        deps.session,
		SessionMark:    deps.mark,
		SessionOfStart: deps.ofStart,
		Projects:       deps.projects,
		Waiting:        deps.waiting,
		Red:            deps.red,
		Timing:         deps.timing,
		Notify:         deps.notify,
		Notice:         deps.notice,
		OwnTranscript:  func(t *voice.Transcript) bool { return sup.OwnTranscript(t) },
	})
	sup = voice.NewSupervisor(&voice.SupervisorConfig{
		Voice:              deps.voices,
		Concierge:          deps.concierge,
		Speaker:            speakerOf(deps),
		WakePhrases:        deps.wakePhrases,
		Session:            deps.session,
		SessionMark:        deps.mark,
		SessionOfStart:     deps.ofStart,
		Meeting:            deps.meeting,
		Red:                deps.red,
		Enabled:            deps.enabled,
		Notify:             deps.notify,
		ProjectKeys:        deps.projects,
		TakeBack:           deps.takeBack,
		Asks:               deps.asks,
		WaitingLight:       deps.waiting,
		Tap:                deps.tap,
		Segment:            deps.segment,
		HandDone:           deps.handDone,
		Question:           deps.question,
		Timing:             deps.timing,
		Logf:               log.Printf,
		RememberTranscript: loop.RememberTranscript,
	})
	deps.link.set(newEngineSwitch(loop, sup, deps.engine))
	log.Printf("voice: ready (wake phrases %q; voice.enabled and voice.engine are read at each wake)", deps.wakePhrases)
	return nil
}

// onLoop reports whether the exchange loop runs voice.engine engine.
func onLoop(engine string) bool {
	return engine == config.VoiceEngineGPTLive || engine == config.VoiceEngineDGAgent
}

// engineSwitch is the voice control the unit runs: the exchange loop for the
// engines it runs (onLoop), the Supervisor for the others. voice.engine is
// read at each wake: the room's words go to the side whose exchange is open,
// else to the side voice.engine names now, so a settings change moves the
// next exchange and never one already open. Every consent event, session
// event and shutdown reaches both, and other speech waits for both floors.
type engineSwitch struct {
	loop, supervisor voiceControl
	engine           func() string // voice.engine, live

	// mu is held while the room's words or other speech reach a side, so no
	// wake opens an exchange between the check of a floor and the speech it
	// lets begin (WithFloor).
	mu   sync.Mutex
	room voiceControl // the side the room's words went to last
}

func newEngineSwitch(loop, supervisor voiceControl, engine func() string) *engineSwitch {
	return &engineSwitch{loop: loop, supervisor: supervisor, engine: engine}
}

// Deliver routes ordinary Envoy messages to the exchange loop, not the
// Supervisor. Joined-agent messages are taken by the roster before this.
func (s *engineSwitch) Deliver(ctx context.Context, message *envoy.Message) error {
	if loop, ok := s.loop.(interface {
		Deliver(context.Context, *envoy.Message) error
	}); ok {
		return loop.Deliver(ctx, message)
	}
	return errors.New("voice: the exchange loop cannot yet receive Envoy messages")
}

// MidAnswerGaps is the exchange loop's count of GPT-Live's mid-answer gaps
// (voice.Loop.MidAnswerGaps); the Supervisor's engines report none.
func (s *engineSwitch) MidAnswerGaps() int64 {
	if loop, ok := s.loop.(interface{ MidAnswerGaps() int64 }); ok {
		return loop.MidAnswerGaps()
	}
	return 0
}

// named is the side voice.engine names now.
func (s *engineSwitch) named() voiceControl {
	if onLoop(s.engine()) {
		return s.loop
	}
	return s.supervisor
}

// roomLocked is the side the room's words go to: the one whose exchange is
// open, else the one voice.engine names.
func (s *engineSwitch) roomLocked() voiceControl {
	if s.room == nil || floorFree(s.room) {
		s.room = s.named()
	}
	return s.room
}

// ended is a context that has ended: WithFloor under it runs its start only
// when no exchange holds the floor at that moment, and never waits.
var ended = func() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}()

// floorFree reports whether no exchange of v holds the floor now.
func floorFree(v voiceControl) bool {
	free := false
	_ = v.WithFloor(ended, func() { free = true })
	return free
}

func (s *engineSwitch) OnTranscript(t *voice.Transcript) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.roomLocked().OnTranscript(t)
}

func (s *engineSwitch) OnUtteranceEnd(closings int, gateOpen bool, lastWordEnd time.Time, at monoclock.Stamp) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.roomLocked().OnUtteranceEnd(closings, gateOpen, lastWordEnd, at)
}

// WithFloor begins other speech once neither side's exchange holds the
// floor: start runs under both sides' locks, and under mu, so neither can
// open an exchange before the speech begins; one that opens afterwards cuts
// it.
func (s *engineSwitch) WithFloor(ctx context.Context, start func()) error {
	for {
		began := false
		s.mu.Lock()
		_ = s.supervisor.WithFloor(ended, func() {
			_ = s.loop.WithFloor(ended, func() {
				start()
				began = true
			})
		})
		s.mu.Unlock()
		if began {
			return nil
		}
		for _, side := range []voiceControl{s.supervisor, s.loop} {
			if err := side.WithFloor(ctx, func() {}); err != nil {
				return err
			}
		}
	}
}

// Started plays the start sound on the side voice.engine names.
func (s *engineSwitch) Started() { s.named().Started() }

// RedCheckFailed plays the error sound on the side voice.engine names.
func (s *engineSwitch) RedCheckFailed() { s.named().RedCheckFailed() }

func (s *engineSwitch) GateClosed(closings int) {
	s.loop.GateClosed(closings)
	s.supervisor.GateClosed(closings)
}

func (s *engineSwitch) Stop(reason string) {
	s.loop.Stop(reason)
	s.supervisor.Stop(reason)
}

func (s *engineSwitch) EnabledChanged() {
	s.loop.EnabledChanged()
	s.supervisor.EnabledChanged()
}

func (s *engineSwitch) SessionStarted(sessionID string, seq uint64) {
	s.loop.SessionStarted(sessionID, seq)
	s.supervisor.SessionStarted(sessionID, seq)
}

func (s *engineSwitch) SessionEnded(sessionID string) {
	s.loop.SessionEnded(sessionID)
	s.supervisor.SessionEnded(sessionID)
}

func (s *engineSwitch) SessionsDeleted(sessionIDs []string) {
	s.loop.SessionsDeleted(sessionIDs)
	s.supervisor.SessionsDeleted(sessionIDs)
}

func (s *engineSwitch) SegmentsDeleted(sessionID string) {
	s.loop.SegmentsDeleted(sessionID)
	s.supervisor.SegmentsDeleted(sessionID)
}

// Close closes both sides at once, each within its own wait.
func (s *engineSwitch) Close() {
	var wg sync.WaitGroup
	wg.Go(s.loop.Close)
	wg.Go(s.supervisor.Close)
	wg.Wait()
}

// RaiseHand raises a joined agent's hand on the Supervisor, which alone
// holds hands, while voice.engine names it: on the loop's engine no "go
// ahead" reaches the Supervisor, so the hand is refused as with the voice off.
func (s *engineSwitch) RaiseHand(h *voice.Hand) error {
	raiser, ok := s.supervisor.(handRaiser)
	if !ok || onLoop(s.engine()) {
		return voice.ErrHandVoiceOff
	}
	return raiser.RaiseHand(h)
}

// LowerHands lowers the hands of a joined agent's membership on the
// Supervisor as it ends.
func (s *engineSwitch) LowerHands(membership string) {
	if raiser, ok := s.supervisor.(handRaiser); ok {
		raiser.LowerHands(membership)
	}
}

// unitDispatch is the Dispatch client of concierge.dispatch_url with the
// unit's own token (GHOST_WISPR_DISPATCH_TOKEN): nil without either, or when
// the URL does not parse, which it logs.
func unitDispatch(cfg *config.Config, logger *slog.Logger) *dispatch.Client {
	if cfg.DispatchToken == "" || cfg.Concierge.DispatchURL == "" {
		return nil
	}
	client, err := dispatch.NewClient(cfg.Concierge.DispatchURL, cfg.DispatchToken, newDispatchHTTP(logger))
	if err != nil {
		logger.Warn("the unit's Dispatch client", "error", err)
		return nil
	}
	return client
}

type voiceFunctionOptions struct {
	projectKeys func() []string
}

// voiceFunctions builds the loop's functions over the unit's dependencies.
// Without a Dispatch client it declares no Dispatch reads or writes.
func voiceFunctions(records *dispatch.Client, store tools.Store, summarize func(ctx context.Context, sessionID, transcript string) (string, error), state tools.StateReader, agents *unitAgents, options ...voiceFunctionOptions) *tools.Set {
	c := &tools.Config{Store: store, State: state, Summarize: summarize}
	if len(options) != 0 {
		c.ProjectKeys = options[0].projectKeys
	}
	if agents != nil {
		c.Agents = agents
	}
	if records != nil {
		c.Records = records
		records.SetActorSource(agents.ID)
		c.Writer = records
	}
	return tools.New(c)
}

// summarizeWith is the function set's notes writer over the summarizer of
// the settings saved last; it fails while summaries are off.
func summarizeWith(s *summarizers) func(ctx context.Context, sessionID, transcript string) (string, error) {
	return func(ctx context.Context, sessionID, transcript string) (string, error) {
		current := s.get()
		if current == nil {
			return "", errSummariesOff
		}
		_, notes, _, _, err := current.Summarize(ctx, sessionID, transcript)
		return notes, err
	}
}

// unitState reads capture and voice settings, and the physical recording
// light independently of the gate: a closed gate can still have a red light
// while the microphone closes, and no-audio can turn it off with the gate open.
type unitState struct {
	capture  func() string
	engine   func() string
	hardware *hardwareControl
}

func (s unitState) State() tools.WisprState {
	light := "unavailable"
	if s.hardware != nil && s.hardware.light != nil {
		r, g, b, err := s.hardware.light.ReadRGB()
		switch {
		case err != nil:
			light = "unknown"
		case r == 255 && g == 0 && b == 0:
			light = "red"
		case r == 0 && g == 0 && b == 0:
			light = "off"
		default:
			light = "other"
		}
	}
	return tools.WisprState{Capture: s.capture(), Light: light, Engine: s.engine()}
}

// voiceSource holds the voice each wake uses, built from the settings saved
// last: the exchange loop's for the engines it runs (Live), the Supervisor's
// for the others (Voice). It builds off the voice's path: apply runs at
// start-up and after each settings change, and Live, Voice and Engine only
// read what apply built.
type voiceSource struct {
	mu      sync.Mutex
	key     string
	engine  string                // voice.engine of the settings applied last
	built   voice.SupervisedVoice // the Supervisor's voice; nil on the loop's engines
	live    voice.Voice           // the loop's voice; nil on the Supervisor's engines
	err     error                 // why the voice voice.engine names cannot be built
	supErr  error                 // why the Supervisor has no voice
	liveErr error                 // why the loop has no voice
}

// apply builds the voice cfg names, unless the voice settings did not change.
func (v *voiceSource) apply(_ context.Context, cfg *config.Config) {
	engine := cfg.Voice.Engine
	var key string
	var build func() (voice.SupervisedVoice, voice.Voice, error)
	switch engine {
	case config.VoiceEngineTTS:
		key = strings.Join([]string{engine, cfg.TTS.Model, cfg.TTS.Voice, providersKey(cfg)}, "\x00")
		build = func() (voice.SupervisedVoice, voice.Voice, error) {
			built, err := newVoiceA(cfg)
			return built, nil, err
		}
	case config.VoiceEngineGPTLive:
		key = strings.Join([]string{engine, cfg.Voice.GPTLive.Model, cfg.Voice.BackendModel, cfg.Voice.GPTLive.ReasoningEffort, cfg.Voice.GPTLive.ServiceTier, providersKey(cfg)}, "\x00")
		build = func() (voice.SupervisedVoice, voice.Voice, error) {
			live, err := newVoiceB(cfg)
			return nil, live, err
		}
	case config.VoiceEngineDGAgent:
		key = strings.Join(append([]string{engine, cfg.Voice.DGAgent.Provider, cfg.Voice.DGAgent.ThinkModel, providersKey(cfg)}, cfg.Voice.WakePhrases...), "\x00")
		build = func() (voice.SupervisedVoice, voice.Voice, error) {
			live, err := newVoiceC(cfg)
			return nil, live, err
		}
	default:
		v.set("", engine, nil, nil, fmt.Errorf("voice.engine %q is not in this build; use %q, %q or %q", engine, config.VoiceEngineTTS, config.VoiceEngineGPTLive, config.VoiceEngineDGAgent))
		return
	}
	v.mu.Lock()
	same := v.key == key
	v.mu.Unlock()
	if same {
		return
	}
	built, live, err := build()
	v.set(key, engine, built, live, err)
}

func (v *voiceSource) set(key, engine string, built voice.SupervisedVoice, live voice.Voice, err error) {
	supErr, liveErr := err, err
	if err == nil && onLoop(engine) {
		supErr = fmt.Errorf("voice.engine %s runs on the exchange loop, not the Supervisor", engine)
	} else if err == nil {
		liveErr = fmt.Errorf("voice.engine %s runs on the Supervisor, not the exchange loop", engine)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.key, v.engine, v.built, v.live, v.err, v.supErr, v.liveErr = key, engine, built, live, err, supErr, liveErr
}

// Voice returns the Supervisor's voice for the next call, or why there is
// none.
func (v *voiceSource) Voice() (voice.SupervisedVoice, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.built, v.supErr
}

// Live returns the exchange loop's voice for the next wake, or why there is
// none.
func (v *voiceSource) Live() (voice.Voice, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.live, v.liveErr
}

// Engine is voice.engine of the settings applied last, which picks the side
// that takes the next wake (engineSwitch).
func (v *voiceSource) Engine() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.engine
}

// warnBuild puts why the voice the settings name cannot be built on the
// status page while the voice is on, so the operator need not wait for a
// call's error sound to learn it; it clears the warning otherwise.
func (v *voiceSource) warnBuild(enabled bool, warnings *warningsRegistry) {
	v.mu.Lock()
	err := v.err
	v.mu.Unlock()
	if enabled && err != nil {
		warnings.Set("voice_engine", "The meeting voice cannot take a call: "+err.Error())
		return
	}
	warnings.Clear("voice_engine")
}

// voiceTiming writes the Supervisor's timing events to the journal, as the
// acceptance driver reads them: message "voice timing" (the key logging.New
// writes), with event, session_id, at_unix_ns, and at_mono_ns, CLOCK_MONOTONIC
// read where the event's time was taken, which the driver compares with its own
// reads of that clock (monoclock). A Stamp with no Mono has no at_mono_ns.
func voiceTiming(logger *slog.Logger) func(event, sessionID string, at monoclock.Stamp, kv ...any) {
	return func(event, sessionID string, at monoclock.Stamp, kv ...any) {
		attrs := []any{"event", event, "session_id", sessionID, "at_unix_ns", at.Wall.UnixNano()}
		if at.Mono > 0 {
			attrs = append(attrs, "at_mono_ns", at.Mono)
		}
		logger.Info("voice timing", append(attrs, kv...)...)
	}
}

// newVoiceB builds voice B: GPT-Live on the OpenAI provider
// voice.gptlive.model names, signed in as that provider signs in (by OpenAI
// workload identity on the office Pi), which hands each turn to
// voice.backend_model through Responses delegation.
func newVoiceB(cfg *config.Config) (voice.Voice, error) {
	conf, _, err := voiceBConfig(cfg)
	if err != nil {
		return nil, err
	}
	live, err := gptlive.New(&conf)
	if err != nil {
		return nil, fmt.Errorf("voice B: %w", err)
	}
	return live, nil
}

// voiceBConfig is voice B's GPT-Live configuration, and the provider it signs
// in to: what newVoiceB builds, and ghost-wispr measure gptlive-timeline too.
func voiceBConfig(cfg *config.Config) (gptlive.Config, *providers.Provider, error) {
	if strings.TrimSpace(cfg.Voice.BackendModel) == "" {
		return gptlive.Config{}, nil, errors.New("voice B: set voice.backend_model to the model GPT-Live hands its turns to")
	}
	p, model, err := unitProviders.of(cfg).Model(cfg, config.RoleGPTLive, cfg.Voice.GPTLive.Model)
	if err != nil {
		return gptlive.Config{}, nil, fmt.Errorf("voice B: %w", err)
	}
	if err := p.Ready(); err != nil {
		return gptlive.Config{}, nil, fmt.Errorf("voice B: %w", err)
	}
	return gptlive.Config{URL: socketURL(p, "/live/sessions"), Model: model, BackendModel: strings.TrimSpace(cfg.Voice.BackendModel),
		ReasoningEffort: cfg.Voice.GPTLive.ReasoningEffort, ServiceTier: cfg.Voice.GPTLive.ServiceTier, Token: p.Credential}, p, nil
}

// socketURL is the WebSocket URL of path on a provider that names a url
// (providers.Provider.SocketURL); "" when it names none, for the client's
// default.
func socketURL(p *providers.Provider, path string) string {
	if p.URL == "" {
		return ""
	}
	return p.SocketURL() + path
}

// newVoiceA builds voice A on the text-to-speech model tts.model names.
func newVoiceA(cfg *config.Config) (voice.SupervisedVoice, error) {
	engine, err := voiceAEngine(cfg, nil)
	if err != nil {
		return nil, err
	}
	return voicetts.New(engine), nil
}

// voiceAOptions is what ghost-wispr tts-first-audio adds to voice A's engine.
// The unit's voice adds nothing (nil).
type voiceAOptions struct {
	auraDialed func(*url.URL) // told the URL of each Aura socket
}

// voiceAEngine builds the text-to-speech engine of tts.model and tts.voice.
func voiceAEngine(cfg *config.Config, opts *voiceAOptions) (voicetts.Engine, error) {
	if opts == nil {
		opts = &voiceAOptions{}
	}
	if strings.TrimSpace(cfg.TTS.Model) == "" {
		return nil, errors.New("voice A: set tts.model to the provider/model it speaks with")
	}
	p, model, err := unitProviders.of(cfg).Model(cfg, config.RoleTTS, cfg.TTS.Model)
	if err == nil {
		err = p.Ready()
	}
	if err != nil {
		return nil, fmt.Errorf("voice A: %w", err)
	}
	engine, err := voicetts.NewEngine(p, model, cfg.TTS.Voice, voicetts.WithDialed(opts.auraDialed))
	if err != nil {
		return nil, fmt.Errorf("voice A on %s: %w", cfg.TTS.Model, err)
	}
	return engine, nil
}

// newVoiceC builds the Deepgram Voice Agent for the exchange loop.
func newVoiceC(cfg *config.Config) (voice.Voice, error) {
	c, err := voiceCConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("voice C: %w", err)
	}
	agent, err := dgagent.New(c)
	if err != nil {
		return nil, fmt.Errorf("voice C: %w", err)
	}
	return agent, nil
}

// voiceCConfig is voice C's configuration: the key of the Deepgram provider
// voice.dgagent.provider names (Deepgram has no workload identity), the wake
// phrases as keyterms, so Flux hears the name the room calls the voice by,
// and the model voice.dgagent.think_model names.
func voiceCConfig(cfg *config.Config) (*dgagent.Config, error) {
	m, err := cfg.ResolveProvider(config.RoleVoiceAgent, cfg.Voice.DGAgent.Provider)
	if err != nil {
		return nil, err
	}
	p, err := unitProviders.of(cfg).Get(m.Provider)
	if err != nil {
		return nil, err
	}
	key, err := p.Credential(context.Background())
	if err != nil {
		return nil, err
	}
	return &dgagent.Config{
		APIKey:     key,
		URL:        socketURL(p, "/v1/agent/converse"),
		Keyterms:   transcript.Keyterms(cfg.Voice.WakePhrases, nil),
		ThinkModel: cfg.Voice.DGAgent.ThinkModel,
	}, nil
}

// sessionHooks is what follows a session's end and delete.
type sessionHooks interface {
	SessionEnded(sessionID string)
	SessionsDeleted(sessionIDs []string)
}

// wireVoiceSessionHooks makes every session start reach the voice and every
// session end reach the Concierge, the voice and others, such as the joined
// agents' roster, and returns what a session delete (the API's and the GC's)
// calls to make them forget it.
func wireVoiceSessionHooks(manager interface {
	SetSessionStartedHook(func(string, uint64))
	SetSessionEndedHook(func(string))
}, concierge *conciergeHooks, link *voiceLink, others ...sessionHooks) func([]string) {
	manager.SetSessionStartedHook(link.SessionStarted)
	manager.SetSessionEndedHook(func(sessionID string) {
		concierge.SessionEnded(sessionID)
		link.SessionEnded(sessionID)
		for _, other := range others {
			other.SessionEnded(sessionID)
		}
	})
	return func(sessionIDs []string) {
		concierge.SessionsDeleted(sessionIDs)
		link.SessionsDeleted(sessionIDs)
		for _, other := range others {
			other.SessionsDeleted(sessionIDs)
		}
	}
}

// wireVoiceSegmentDeletion makes the voice forget its recent transcript after
// a segment delete or cut, which may have removed words it holds.
func wireVoiceSegmentDeletion(hooks *server.ControlHooks, link *voiceLink) {
	for _, hook := range []*func(context.Context, string, int64, int) error{&hooks.DeleteSegment, &hooks.DeleteSegmentText} {
		deleteSegment := *hook
		if deleteSegment == nil {
			continue
		}
		*hook = func(ctx context.Context, sessionID string, segmentID int64, revision int) error {
			err := deleteSegment(ctx, sessionID, segmentID, revision)
			link.SegmentsDeleted(sessionID)
			return err
		}
	}
}
