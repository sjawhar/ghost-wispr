package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/providers"
	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// voiceControl is the voice as the rest of the unit drives it: the exchange
// loop (voice.Loop).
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
	Deliver(ctx context.Context, message *envoy.Message) error
	MidAnswerGaps() int64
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
	// roster is the roster of the agents that joined the meeting, once it
	// is built (setRoster); nil before, and on a unit with no voice.
	roster atomic.Pointer[voice.JoinedAgents]
}

// setRoster makes each session end and delete reach the roster of joined
// agents too, whether or not the exchange loop runs: the end and the delete
// are events that end joins and start their last pointers.
func (l *voiceLink) setRoster(roster *voice.JoinedAgents) {
	l.roster.Store(roster)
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
	if v := l.get(); v != nil {
		return v.Deliver(ctx, message)
	}
	return errors.New("voice: the exchange loop is not ready")
}

// MidAnswerGaps is the voice's count of GPT-Live's mid-answer gaps since it
// started, GET /api/status's voice.mid_answer_gaps; 0 before it starts.
func (l *voiceLink) MidAnswerGaps() int64 {
	if v := l.get(); v != nil {
		return v.MidAnswerGaps()
	}
	return 0
}

// followVoiceEnabled makes the voice, then the unit's Envoy session, follow
// voice.enabled on each settings change: turned off, the voice stops at once
// and the session closes after it; turned on, the session opens.
func followVoiceEnabled(link *voiceLink, session *envoyLifetime) func(*config.Config) {
	return func(cfg *config.Config) {
		link.EnabledChanged()
		if session != nil {
			session.followEnabled(cfg.Voice.Enabled)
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

// SessionEnded drops the held results of an ended session, and ends the
// joins of the agents that listened to it, each of which then gets its last
// pointer (voice.JoinedAgents.SessionEnded).
func (l *voiceLink) SessionEnded(sessionID string) {
	if v := l.get(); v != nil {
		v.SessionEnded(sessionID)
	}
	if roster := l.roster.Load(); roster != nil {
		roster.SessionEnded(sessionID)
	}
}

// SessionsDeleted forgets deleted sessions, and ends each join still open on
// one of them (voice.JoinedAgents.SessionsDeleted).
func (l *voiceLink) SessionsDeleted(sessionIDs []string) {
	if v := l.get(); v != nil {
		v.SessionsDeleted(sessionIDs)
	}
	if roster := l.roster.Load(); roster != nil {
		roster.SessionsDeleted(sessionIDs)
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
func wireVoiceToCapture(capture *captureGate, link *voiceLink) {
	capture.onClosed = link.GateClosed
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

// newLiveKeyterms gives the live stream's keyterms when the voice can run
// (the rule of voiceKeyterms: a speaker and a Nova-3 model), else nil: the
// wake phrases, then Dispatch's project keys as projects (nil for none) gives
// them at each call, so a key that arrives later reaches the next dial.
func newLiveKeyterms(cfg *config.Config, projects func() []string) func() []string {
	if voiceKeyterms(cfg, nil) == nil {
		return nil
	}
	phrases := slices.Clone(cfg.Voice.WakePhrases)
	return func() []string {
		var keys []string
		if projects != nil {
			keys = projects()
		}
		return transcript.Keyterms(phrases, keys)
	}
}

// voiceDeps is what the voice needs from the rest of the unit.
type voiceDeps struct {
	output      *audio.Output // the speaker output; nil without a speaker
	tap         *voice.Tap
	link        *voiceLink
	live        func() (voice.Voice, error) // the voice for the next wake (voiceSource.Live)
	functions   voice.Tools                 // the functions the voice can call (voiceFunctions); nil gives it none
	recorder    voice.Recorder              // the session's voice record; nil keeps none
	enabled     func() bool                 // voice.enabled, live
	wakePhrases []string
	timing      func(event, sessionID string, at monoclock.Stamp, kv ...any)
	red         func() bool // the light reads red and audio passes the gate
	notify      func(kind, sessionID string)
	notice      func(context.Context, string, string, string) error
	joined      *voice.JoinedAgents // the roster the voice's JOIN and LEAVE reach; nil takes neither
	waiting     voice.WaitingLight  // shows that something waits for a person; nil shows nothing
}

// recordingSessions is what the voice reads of the recorder's sessions: the
// session.Manager.
type recordingSessions interface {
	SettledSession() string
	SessionMark() (sessionID string, starts uint64)
	SessionOfStart(seq uint64) string
	StartSettledAt(seq uint64) time.Time
}

// waitingLED is the voice's waiting light on the blink(1)'s LED 2, which
// flashes green while something waits for a person and the unit records.
type waitingLED struct{ hardware *hardwareControl }

func (l waitingLED) On()  { l.hardware.showWaiting(true) }
func (l waitingLED) Off() { l.hardware.showWaiting(false) }

// startVoice starts the exchange loop over the speaker output and the
// recorder's sessions, and sets it on deps.link. voice.enabled and voice.engine
// are read at each wake, so it starts whatever they say; it returns why it
// cannot start.
func startVoice(deps *voiceDeps, recordings recordingSessions) error {
	if deps.output == nil {
		return errors.New("the voice needs the speaker: set speaker_enabled")
	}
	deps.link.set(voice.NewLoop(voiceLoopConfig(deps, recordings)))
	log.Printf("voice: ready (wake phrases %q; voice.enabled and voice.engine are read at each wake)", deps.wakePhrases)
	return nil
}

// voiceLoopConfig is the exchange loop's configuration from deps and recordings.
func voiceLoopConfig(deps *voiceDeps, recordings recordingSessions) *voice.LoopConfig {
	return &voice.LoopConfig{
		Voice:          deps.live,
		Enabled:        deps.enabled,
		Tools:          deps.functions,
		Recorder:       deps.recorder,
		Tap:            deps.tap,
		Output:         deps.output,
		Detector:       transcript.New(deps.wakePhrases),
		Session:        recordings.SettledSession,
		SessionMark:    recordings.SessionMark,
		SessionOfStart: recordings.SessionOfStart,
		StartSettledAt: recordings.StartSettledAt,
		Waiting:        deps.waiting,
		Red:            deps.red,
		Timing:         deps.timing,
		Notify:         deps.notify,
		Notice:         deps.notice,
		Joined:         deps.joined,
	}
}

// unitDispatch is the Dispatch client of voice.dispatch_url with the unit's
// own token (GHOST_WISPR_DISPATCH_TOKEN): nil without either, or when the URL
// does not parse, which it logs.
func unitDispatch(cfg *config.Config, logger *slog.Logger) *dispatch.Client {
	if cfg.DispatchToken == "" || cfg.Voice.DispatchURL == "" {
		return nil
	}
	client, err := dispatch.NewClient(cfg.Voice.DispatchURL, cfg.DispatchToken, newDispatchHTTP(logger))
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
// last. It builds off the voice's path: apply runs at start-up and after each
// settings change, and Live and Engine only read what apply built.
type voiceSource struct {
	mu     sync.Mutex
	key    string
	engine string      // voice.engine of the settings applied last
	live   voice.Voice // the voice voice.engine names; nil when it cannot be built
	err    error       // why the voice voice.engine names cannot be built
}

// apply builds the voice cfg names, unless the voice settings did not change.
func (v *voiceSource) apply(_ context.Context, cfg *config.Config) {
	engine := cfg.Voice.Engine
	var key string
	var build func() (voice.Voice, error)
	switch engine {
	case config.VoiceEngineGPTLive:
		key = strings.Join([]string{engine, cfg.Voice.GPTLive.Model, cfg.Voice.BackendModel, cfg.Voice.GPTLive.ReasoningEffort, cfg.Voice.GPTLive.ServiceTier, providersKey(cfg)}, "\x00")
		build = func() (voice.Voice, error) { return newVoiceB(cfg) }
	case config.VoiceEngineDGAgent:
		key = strings.Join(append([]string{engine, cfg.Voice.DGAgent.Provider, cfg.Voice.DGAgent.ThinkModel, providersKey(cfg)}, cfg.Voice.WakePhrases...), "\x00")
		build = func() (voice.Voice, error) { return newVoiceC(cfg) }
	default:
		v.set("", engine, nil, fmt.Errorf("voice.engine %q is not in this build; use %q or %q", engine, config.VoiceEngineGPTLive, config.VoiceEngineDGAgent))
		return
	}
	v.mu.Lock()
	same := v.key == key
	v.mu.Unlock()
	if same {
		return
	}
	live, err := build()
	v.set(key, engine, live, err)
}

func (v *voiceSource) set(key, engine string, live voice.Voice, err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.key, v.engine, v.live, v.err = key, engine, live, err
}

// Live returns the voice for the next wake, or why there is none.
func (v *voiceSource) Live() (voice.Voice, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.live, v.err
}

// Engine is voice.engine of the settings applied last.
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

// voiceTiming writes the voice's timing events to the journal, as the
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

// wireVoiceSessionHooks makes every session start and end reach the voice,
// and returns what a session delete (the API's and the GC's) calls to make it
// forget them.
func wireVoiceSessionHooks(manager interface {
	SetSessionStartedHook(func(string, uint64))
	SetSessionEndedHook(func(string))
}, link *voiceLink) func([]string) {
	manager.SetSessionStartedHook(link.SessionStarted)
	manager.SetSessionEndedHook(link.SessionEnded)
	return link.SessionsDeleted
}

// meetingPhaseOf is the recorder's phase as the roster names it. The roster
// declares its own MeetingPhase rather than importing session.Phase, since
// internal/session's own tests import internal/voice and the import back is
// a cycle; this switch is the one place the two meet. It names every
// session.Phase and has no default, so a phase added there is read by this
// wiring as no other (TestTheRostersPhasesNameEverySessionPhase), and it
// panics on a value that is no phase at all rather than naming one.
func meetingPhaseOf(phase session.Phase) voice.MeetingPhase {
	switch phase {
	case session.PhaseNone:
		return voice.PhaseNone
	case session.PhaseStarting:
		return voice.PhaseStarting
	case session.PhaseRecording:
		return voice.PhaseRecording
	case session.PhaseEnding:
		return voice.PhaseEnding
	case session.PhaseEndFailedRecording:
		return voice.PhaseEndFailedRecording
	case session.PhaseEndFailedSealed:
		return voice.PhaseEndFailedSealed
	}
	panic(fmt.Sprintf("ghost-wispr: the roster has no phase for %s", phase))
}

// joinedMeeting is the one read of the recorder's meeting the roster makes:
// the current session, its phase and, while an end runs, the time that end
// ends the session at, under one hold of the manager's lock. The roster asks
// that phase its own two questions (voice.joinTarget, voice.liveMeeting):
// which meeting a JOIN made now binds to, and which meeting's lines are
// stored now. Neither is the plain "a session is current": an end under way
// holds its session until it is cleared, and an end that failed after it
// stored the close time goes on recording. The end's time tells a waiting
// join made before the end from one made after it, which the store cannot
// for a moment after the claim (voice, bindWaitingThroughEndLocked).
func joinedMeeting(manager interface {
	MeetingPhase() (sessionID string, phase session.Phase, endsAt time.Time)
}) func() (string, voice.MeetingPhase, time.Time) {
	return func() (string, voice.MeetingPhase, time.Time) {
		id, phase, endsAt := manager.MeetingPhase()
		return id, meetingPhaseOf(phase), endsAt
	}
}

// joinedManager is the recorder's manager as the roster is wired to it.
type joinedManager interface {
	MeetingPhase() (sessionID string, phase session.Phase, endsAt time.Time)
	EarliestPendingAppend() time.Time
	SetSessionSealedHook(hook func(sessionID string) error)
	SetLinesStoredHook(hook func(sessionID string))
	Go(f func(ctx context.Context))
}

// joinedEnvoyLifetime holds the unit's Envoy session while the meeting voice
// is on: envoyLifetime is one. The roster sends only while it has one; what
// it could not send while it had none goes when it opens (whenOpened). The
// roster drops a JOIN that names the unit's own session (sessionID): the
// unit would join itself, and each of its pointers would come back to it
// as a held result.
type joinedEnvoyLifetime interface {
	current() envoySession
	whenOpened(hook func())
	sessionID() string
}

// startJoinedAgents builds the roster of the agents that joined the meeting,
// wires it to the events that start its sends, and starts it as work the
// unit's stop waits for. It builds and starts, so it is no constructor:
// nothing else starts the roster, and a unit that never calls this sends no
// pointer, ends no join and never reads which agents Envoy still has.
//
// No timer runs the roster's rounds at intervals. Events start each round:
// the manager's store of new lines (SetLinesStoredHook), the open of the
// unit's Envoy session (whenOpened), the end of the start's own sweep
// (Serve), and a meeting's end and delete, which reach it through the
// voice's link (voiceLink.setRoster). An agent's JOIN, the end of its LEAVE's
// hold and the end of its interval while it is owed a pointer are events of
// the roster's own; a page read asks Envoy about the agents it lists.
//
// A flush stamps a line before it stores it, so the store can gain a line
// older than one it already holds: the roster reads the manager's oldest
// stamped and unstored line (Appends) and caps each pointer below it, which
// is the only way a cursor it hands an agent cannot be overtaken. And each
// join's last range is fixed on the manager's own end path, before anything
// that replaces a meeting's lines can start: SessionSealed takes no context
// and writes only the store, since the unit's stop waits for that hook and
// a send in it would hold a meeting's end for as long as Envoy took.
//
// It must run before the lifetime first follows voice.enabled, which is
// when the lifetime's open hooks must all be added.
//
// clock is the roster's time and timer; the unit passes nil, which is the
// wall clock. A test passes a clock it moves itself, which is how an agent's
// interval can be read at all: the roster keeps it privately, and a test
// that waited a real interval for it would wait a minute.
//
// timing writes the roster's pointer_round lines to the voice timing log;
// the unit passes voiceTiming, the loop's own writer, so they reach the
// journal as every voice timing line does. The line is plain logging, which
// no acceptance step reads (spec v17, #pointer-budget): it shows where an
// agent's round spent its time. nil writes none.
func startJoinedAgents(manager joinedManager, store voice.JoinedStore, agents voice.JoinedEnvoy, cfg *config.Config, lifetime joinedEnvoyLifetime, clock voice.LoopTime, timing func(event, sessionID string, at monoclock.Stamp, kv ...any)) *voice.JoinedAgents {
	joined := voice.NewJoinedAgents(&voice.JoinedAgentsConfig{
		Store:     store,
		Envoy:     agents,
		Meeting:   joinedMeeting(manager),
		Appends:   manager,
		PublicURL: cfg.PublicURL,
		Interval:  cfg.ParsedJoinPointerInterval(),
		EnvoyOpen: func() bool { return lifetime.current() != nil },
		Self:      lifetime.sessionID,
		Clock:     clock,
		Timing:    timing,
	})
	manager.SetSessionSealedHook(joined.SessionSealed)
	manager.SetLinesStoredHook(joined.LinesStored)
	lifetime.whenOpened(joined.EnvoyOpened)
	manager.Go(joined.Serve)
	return joined
}

// joinedAgentsOf is the meeting page's list of the agents that listen or
// listened to it. Once the roster runs (voiceLink.setRoster), it reads the
// list through the roster, which first asks Envoy whether each agent still
// listening there is still there (voice.JoinedAgents.Listed); before, and
// on a unit with no voice, it reads the table, so a past meeting's page
// lists its agents whether or not the voice runs now.
//
// A read it could not make is an error, never an empty list: a page that
// shows "no agents" for a list the unit failed to read tells the reader the
// opposite of the truth.
func joinedAgentsOf(store interface {
	JoinedAgentsOf(sessionID string) ([]storage.JoinedAgent, error)
}, link *voiceLink) func(context.Context, string) ([]server.JoinedAgent, error) {
	return func(ctx context.Context, sessionID string) ([]server.JoinedAgent, error) {
		read := store.JoinedAgentsOf
		if link != nil {
			if roster := link.roster.Load(); roster != nil {
				read = func(sessionID string) ([]storage.JoinedAgent, error) { return roster.Listed(ctx, sessionID) }
			}
		}
		rows, err := read(sessionID)
		if err != nil {
			return nil, fmt.Errorf("the agents that joined the meeting %q: %w", sessionID, err)
		}
		agents := make([]server.JoinedAgent, 0, len(rows))
		for i := range rows {
			agent := server.JoinedAgent{Agent: rows[i].Agent, Title: rows[i].Title, JoinedAt: rows[i].JoinedAt}
			if !rows[i].LeftAt.IsZero() {
				left := rows[i].LeftAt
				agent.LeftAt, agent.LeaveReason = &left, rows[i].LeaveReason
			}
			agents = append(agents, agent)
		}
		return agents, nil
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
