package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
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
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// voiceControl is the voice as the rest of the unit drives it: the exchange
// loop (voice.Loop).
type voiceControl interface {
	SessionStarted(sessionID string, seq uint64)
	SessionEnded(sessionID string)
	BeforeSessionEnd(sessionID string)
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
	// endWaiting tells capture that a session's end waits for the voice
	// before its clearing write, and returns the call that ends that wait
	// (captureGate.endWaiting); nil without capture.
	endWaiting func() (done func())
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

// SessionEnded drops the held results of an ended session.
func (l *voiceLink) SessionEnded(sessionID string) {
	if v := l.get(); v != nil {
		v.SessionEnded(sessionID)
	}
}

// BeforeSessionEnd waits, a bounded time, for the voice's queued record
// writes, before the end's clearing write decides which held messages get a
// notice; with the voice off, it does nothing. Capture knows of the wait
// (endWaiting): a resume of the paused session's capture need not wait for
// it (captureGate.openAfter).
func (l *voiceLink) BeforeSessionEnd(sessionID string) {
	l.mu.RLock()
	v, endWaiting := l.v, l.endWaiting
	l.mu.RUnlock()
	if v == nil {
		return
	}
	if endWaiting != nil {
		defer endWaiting()()
	}
	v.BeforeSessionEnd(sessionID)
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
// sound on every failed red check (R10). It tells capture while a session's
// end waits for the voice (endWaiting). It must run before anything can close
// the gate.
func wireVoiceToCapture(capture *captureGate, link *voiceLink) {
	capture.onClosed = link.GateClosed
	capture.onRecording = link.Started
	capture.onRedCheckFailed = link.RedCheckFailed
	link.mu.Lock()
	link.endWaiting = capture.endWaiting
	link.mu.Unlock()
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
	session     func() string               // the recording session now, once its start is done ("" before)
	mark        func() (string, uint64)     // the settled session and the count of settled starts, together (SessionMark)
	ofStart     func(uint64) (string, bool) // the id of the settled start with that sequence, and whether the record has forgotten it (SessionOfStart)
	ofFiling    func(uint64) (string, bool) // the session that takes words filed for the next session, by the filing count then, and whether the record has forgotten it (SessionOfFiling)
	red         func() bool                 // the light reads red and audio passes the gate
	notify      func(kind, sessionID string)
	notice      func(context.Context, string, string, string) error
	notices     *voice.Outbox // sends the queued notices of the messages the room never heard
	answer      func(context.Context, *envoy.DispatchDelivery, string) error
	waiting     voice.WaitingLight // shows that something waits for a person; nil shows nothing
}

// waitingLED is the voice's waiting light on the blink(1)'s LED 2, which
// flashes green while something waits for a person and the unit records.
type waitingLED struct{ hardware *hardwareControl }

func (l waitingLED) On()  { l.hardware.showWaiting(true) }
func (l waitingLED) Off() { l.hardware.showWaiting(false) }

// startUnheardNotices is the unit's outbox of the notices store owes the
// senders of held messages nobody asked for: it sends an agent's through
// agents' Envoy session under the queue's own key, and answers a message
// Dispatch delivered, which names no Envoy session, through answer
// (dispatchAnswer), as that session. It sends what is queued each time
// that session opens, as work the stop waits for (work.Go), and holds the
// notices while the session is closed; those a start's recovery queued wait
// for the first open. Its hooks carry the run's generation, so a close that
// arrives after the next run opened changes nothing (internal/voice,
// Outbox); main calls it before the lifetime first follows voice.enabled,
// as envoyLifetime's hooks require. Its retries run as work too: the unit's
// work is the session manager's, so the stop waits for a retry in flight and
// starts none once it has stopped that work (backgroundWork). The exchange
// loop gets the same outbox, so a meeting's end sends what its write queued
// (startVoice, LoopConfig.Unheard). A nil clock is the wall clock, which the
// unit runs on; a test gives its own.
func startUnheardNotices(store voice.NoticeStore, agents *unitAgents, answer voice.DispatchAnswer, envoySession *envoyLifetime, work interface {
	Go(func(context.Context))
}, clock voice.LoopTime) *voice.Outbox {
	notices := voice.NewUnheardNotices(store, agents.noticeOnce, answer, clock, work.Go, nil)
	envoySession.whenOpened(func(generation uint64) {
		work.Go(func(ctx context.Context) { notices.EnvoyOpened(ctx, generation) })
	})
	envoySession.whenClosed(notices.EnvoyClosed)
	return notices
}

// startVoice starts the exchange loop over the speaker output, and sets it on
// deps.link. voice.enabled and voice.engine are read at each wake, so it
// starts whatever they say; it returns why it cannot start.
func startVoice(deps *voiceDeps) error {
	if deps.output == nil {
		return errors.New("the voice needs the speaker: set speaker_enabled")
	}
	deps.link.set(voice.NewLoop(&voice.LoopConfig{
		Voice:           deps.live,
		Enabled:         deps.enabled,
		Tools:           deps.functions,
		Recorder:        deps.recorder,
		Tap:             deps.tap,
		Output:          deps.output,
		Detector:        transcript.New(deps.wakePhrases),
		Session:         deps.session,
		SessionMark:     deps.mark,
		SessionOfStart:  deps.ofStart,
		SessionOfFiling: deps.ofFiling,
		Waiting:         deps.waiting,
		Red:             deps.red,
		Timing:          deps.timing,
		Notify:          deps.notify,
		Notice:          deps.notice,
		Unheard:         deps.notices,
		Answer:          deps.answer,
	}))
	log.Printf("voice: ready (wake phrases %q; voice.enabled and voice.engine are read at each wake)", deps.wakePhrases)
	return nil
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

// dispatchAnswer answers, through records, a message that Dispatch delivered
// to the unit: at once when nothing records (LoopConfig.Answer), and as the
// queued notice of one held and cleared unheard (startUnheardNotices). It
// alone decides which failures can pass. It returns only those (no answer
// from Dispatch, a 5xx or 429, a reply address Dispatch no longer serves, no
// open Envoy session to answer as), so that Envoy delivers the message again,
// or the outbox keeps the notice for a later round. It logs every other one,
// such as the refusal for a message its writer deleted, and ends the message
// or the notice: Dispatch would refuse each redelivery too, and each would
// hold the Envoy session's resume point back. Without a Dispatch client it
// logs that nobody is told.
func dispatchAnswer(records *dispatch.Client, logger *slog.Logger) voice.DispatchAnswer {
	return func(ctx context.Context, to *envoy.DispatchDelivery, text string) error {
		if records == nil {
			logger.Warn("the unit has no Dispatch client, so nobody is told that nobody heard their Dispatch message", "id", to.ID)
			return nil
		}
		err := records.Answer(ctx, to.ID, to.Target, to.Attempt, text)
		if err == nil || errors.Is(err, dispatch.ErrUnreachable) || errors.Is(err, dispatch.ErrNoActor) {
			return err
		}
		var refused *dispatch.Refusal
		if errors.As(err, &refused) && answerCanPass(refused) {
			return err
		}
		logger.Warn("Dispatch did not take the voice's answer to a message nobody heard, and will not", "id", to.ID, "error", err)
		return nil
	}
}

// answerCanPass says whether Dispatch may take an answer it refused now,
// later: it was busy (a 5xx or 429), or it refused the address, not the
// message (Refusal.RouteGone): the route, and the one Client.Answer tried in
// its place, had ended or was not served yet. The message is still there, and
// a unit that sends the answer to the route that replaced them can still
// answer it. Every other refusal is final, such as a reply that mentions
// somebody in a direct conversation (400 MENTION_INPUT), which Dispatch
// refuses each time.
func answerCanPass(refused *dispatch.Refusal) bool {
	return refused.Status >= http.StatusInternalServerError || refused.Status == http.StatusTooManyRequests || refused.RouteGone()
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
// with the end's wait for the voice's queued record writes before its
// clearing write, and returns what a session delete (the API's and the GC's)
// calls to make it forget them.
func wireVoiceSessionHooks(manager interface {
	SetSessionStartedHook(func(string, uint64))
	SetSessionEndedHook(func(string))
	SetBeforeSessionEndHook(func(string))
}, link *voiceLink) func([]string) {
	manager.SetSessionStartedHook(link.SessionStarted)
	manager.SetSessionEndedHook(link.SessionEnded)
	manager.SetBeforeSessionEndHook(link.BeforeSessionEnd)
	return link.SessionsDeleted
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
