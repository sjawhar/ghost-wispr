package config

import (
	"cmp"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sjawhar/ghost-wispr/internal/brokertoken"
	"github.com/sjawhar/ghost-wispr/internal/call"
	"github.com/sjawhar/ghost-wispr/internal/logging"

	"gopkg.in/yaml.v3"
)

// EnvPrefix is the namespace prefix for all Ghost Wispr environment variables.
const EnvPrefix = "GHOST_WISPR_"

const (
	IndicatorLightBlink1 = "blink1"
	// leftoverEnvoyWebhookSecretWarning names a webhook signing key an earlier
	// provisioner left in the environment or .env.
	leftoverEnvoyWebhookSecretWarning = EnvPrefix + "ENVOY_WEBHOOK_SECRET is no longer read: Ghost Wispr publishes to the Envoy hub (envoy_hub_url), which needs no key. Remove it from the environment and .env."
)

// Config holds all application configuration. Secrets (API keys) are loaded
// exclusively from environment variables and never appear in the config file.
type Preset struct {
	Description  string `yaml:"description" json:"description"`
	SystemPrompt string `yaml:"system_prompt" json:"system_prompt"`
	UserTemplate string `yaml:"user_template" json:"user_template"`
	Model        string `yaml:"model" json:"model"`
}

type Summarization struct {
	Model           string            `yaml:"model"` // provider/model
	Presets         map[string]Preset `yaml:"presets"`
	MinSummaryWords int               `yaml:"min_summary_words"`
	// BatchJobs summarizes a backlog of sessions as one batch job of
	// summarization.model's provider when it is the Gemini API (genai sends
	// Vertex AI no batch of inlined requests, so a Vertex AI provider
	// summarizes online whatever this says); false summarizes each online,
	// one call a session.
	BatchJobs bool `yaml:"batch_jobs"`
}

// Transcription is live transcription: the provider/model the microphone's
// stream goes to, and its turn settings.
type Transcription struct {
	Model          string `yaml:"model"` // provider/model
	Endpointing    string `yaml:"endpointing"`
	UtteranceEndMs string `yaml:"utterance_end_ms"`
}

// BatchTranscription is the provider/model a session's recording is
// transcribed again with after it ends.
type BatchTranscription struct {
	Model string `yaml:"model"` // provider/model; "" is transcription.model
}

// Embedding is the provider/model that indexes the transcripts for semantic
// search; "" turns embeddings off.
type Embedding struct {
	Model string `yaml:"model"`
}

// TTS is text-to-speech: the provider/model and voice that POST
// /api/tts/speak speaks with.
type TTS struct {
	Model     string `yaml:"model"`      // provider/model; "" turns text-to-speech off
	Voice     string `yaml:"voice"`      // "" is the model's default voice
	MaxLength int    `yaml:"max_length"` // the longest text POST /api/tts/speak takes
}

// The voices, voice.engine's values.
const (
	VoiceEngineGPTLive = "gptlive" // voice B: speech-to-speech, OpenAI GPT-Live
	VoiceEngineDGAgent = "dgagent" // voice C: Deepgram's Voice Agent
)

// Voice configures Wispr's meeting voice: a person says a wake phrase on the
// live transcript, and a voice answers through the speaker.
type Voice struct {
	Enabled     bool     `yaml:"enabled"`
	Engine      string   `yaml:"engine"`       // gptlive or dgagent
	WakePhrases []string `yaml:"wake_phrases"` // said at the start of a sentence
	// Instructions are what the voice is told: what it is, and how it works
	// and speaks. Blank, they are the meeting's (meeting.yaml).
	Instructions string `yaml:"instructions,omitempty"`
	// Tools are the functions the voice has, by name: by default the
	// meeting's (meeting.yaml). An empty list leaves it none.
	Tools []string `yaml:"tools,omitempty"`
	// Keyterms are words the phone voice's speech-to-text listens for, beside
	// the names of the agents that run.
	Keyterms []string `yaml:"keyterms,omitempty"`
	// PausedListener makes a pause from the power button or the page go to
	// listening, where a listener in the process holds the microphone for
	// "Wispr, start recording" alone, in a build that has it (-tags kws) and
	// while the Jabra's mute button is attached; off, every pause closes the
	// microphone. It needs Enabled: with the voice off, nothing hears the room
	// for a wake phrase.
	PausedListener bool `yaml:"paused_listener"`
	// PausedListenerThreads is the spotter's threads, 1 but for the control
	// of the acceptance run's CPU check (GHOST_WISPR_VOICE_PAUSED_LISTENER_THREADS,
	// 1 to 8); never in the file.
	PausedListenerThreads int `yaml:"-"`
	// BackendModel is the model GPT-Live hands each turn to through Responses
	// delegation, by OpenAI's model name, such as gpt-6-luna.
	BackendModel string `yaml:"backend_model"`
	// GPTLive is voice B's provider/model.
	GPTLive GPTLive `yaml:"gptlive"`
	// DGAgent is voice C's provider and the model that keeps its turns.
	DGAgent DGAgent `yaml:"dgagent"`
	// DispatchURL is Dispatch's API, which the voice's functions read and
	// write with the token that DispatchTokenEnv's variable holds.
	DispatchURL string `yaml:"dispatch_url"`
	// DispatchTokenEnv is that variable's name, and so whom the voice acts
	// as; "" is the unit's own, GHOST_WISPR_DISPATCH_TOKEN.
	DispatchTokenEnv string `yaml:"dispatch_token_env,omitempty"`
	// EnvoyURL is the Envoy listener the unit's Envoy session opens on.
	EnvoyURL string `yaml:"envoy_url"`
	// JoinPointerInterval limits each joined agent's pointer rounds for new
	// lines: an agent gets at most one such round in each interval. Events
	// start the rounds, and no timer runs them at intervals: a stored line
	// starts one, and a line stored inside the interval waits until it ends,
	// when one round names all such lines. At a minute an agent takes at most
	// 60 turns in an hour of talk, and what it answers reaches the room only
	// when someone asks for it, so a shorter interval costs turns and gains
	// little.
	JoinPointerInterval string `yaml:"join_pointer_interval"`
}

// GPTLive configures voice B (voice.engine gptlive).
type GPTLive struct {
	// Model is the provider/model of the Live session, on an OpenAI API
	// provider, such as openai/gpt-live-1.1.
	Model string `yaml:"model"`
	// ReasoningEffort is the reasoning effort of the backend model
	// (voice.backend_model) in GPT-Live's Responses delegation: one of
	// ReasoningEfforts.
	ReasoningEffort string `yaml:"reasoning_effort"`
	// ServiceTier is the OpenAI service tier of the backend model's
	// requests: one of ServiceTiers. priority is Fast mode, at twice the
	// price; auto follows the OpenAI project's setting.
	ServiceTier string `yaml:"service_tier"`
	// BackendInstructions are what the backend model is told; blank,
	// voice.instructions.
	BackendInstructions string `yaml:"backend_instructions,omitempty"`
}

// The values voice.gptlive.reasoning_effort and voice.gptlive.service_tier
// take, and the value each has when the config names none, or one not here.
var (
	ReasoningEfforts = []string{"none", "low", "medium", "high"}
	ServiceTiers     = []string{"auto", "default", "flex", "priority"}
)

const (
	DefaultReasoningEffort = "low"
	DefaultServiceTier     = "auto"
)

// DGAgent configures voice C (voice.engine dgagent).
type DGAgent struct {
	// Provider names the Deepgram API provider whose key opens the agent.
	Provider string `yaml:"provider"`
	// ThinkModel is the model Deepgram runs for the voice, which words its
	// answers and calls the unit's functions, by Deepgram's own
	// provider/model names, such as google/gemini-3.1-flash-lite, since
	// Deepgram's servers call it; "" is the voice's default,
	// open_ai/gpt-5.6-luna, with google/gemini-3.5-flash behind it.
	ThinkModel string `yaml:"think_model"`
}

// ParseThinkModel reads a voice.dgagent.think_model name, provider/model,
// split at the first slash: the model may hold slashes. The config check
// and voice C both read the name with it. It refuses a name that is not
// provider/model, one with a space in it, and deepgram/think-fast, which
// Deepgram refuses with INVALID_SETTINGS in a session opted out of its
// model training, as every voice C session is.
func ParseThinkModel(name string) (provider, model string, err error) {
	name = strings.TrimSpace(name)
	provider, model, _ = strings.Cut(name, "/")
	if provider == "" || model == "" || strings.ContainsFunc(name, unicode.IsSpace) {
		return "", "", fmt.Errorf("think model %q is not provider/model, such as google/gemini-3.1-flash-lite", name)
	}
	if strings.EqualFold(provider, "deepgram") && strings.EqualFold(model, "think-fast") {
		return "", "", fmt.Errorf("think model %q needs Deepgram's model training, which voice C opts out of; use deepgram/phonellm-mini-alpha-2-fp8", name)
	}
	return provider, model, nil
}

// removedVoiceEngineTTS is voice A's voice.engine, which is gone: a config or
// a settings save that still names it speaks with GPT-Live, and says so.
const removedVoiceEngineTTS = "tts"

// NormalizeVoiceEngine is voice.engine engine as the voice runs it, with the
// warning to give when engine named the removed voice A (tts), which runs as
// GPT-Live; "" otherwise.
func NormalizeVoiceEngine(engine string) (normalized, warning string) {
	if engine == removedVoiceEngineTTS {
		return VoiceEngineGPTLive, `voice.engine tts has been removed — the voice speaks with gptlive; set voice.engine to gptlive or dgagent (README, "Removed settings").`
	}
	return engine, ""
}

// The principals an authorization row (Auth) names, and the two sets of
// routes a row admits its principal to.
const (
	// PrincipalPi is the unit itself: a request on the loopback with no
	// X-Forwarded-For header, which Tailscale Serve sets on each request it
	// passes.
	PrincipalPi = "pi"
	// PrincipalMember is a Tailscale login in one of Auth.MemberDomains.
	PrincipalMember = "member"
	// PrincipalAccount is the Google account that a valid Google ID token
	// names, matched to the row's email exactly.
	PrincipalAccount = "account"
	// RoutesCall is /call alone, the call bridge's link.
	RoutesCall = "call"
	// RoutesAPI is every route but /call.
	RoutesAPI = "api"
)

// Auth is the API's authorization table (README "API"): which principal may
// use which routes. With no rows, or no public_url, the unit serves itself
// and tailnet addresses alone, and refuses /call.
type Auth struct {
	// Enforce refuses each request the table does not admit. While it is
	// false, such a request is served and logged as AUTH-WOULD-REFUSE,
	// except on /call and from the call pools' subnet, where the table
	// always applies.
	Enforce bool `yaml:"enforce"`
	// MemberDomains are the domains of the members' Tailscale logins: a
	// login is a member's when the part after its last @ is one of them,
	// exactly.
	MemberDomains []string  `yaml:"member_domains"`
	Rows          []AuthRow `yaml:"rows"`
	// Barred are accounts refused on every route from the start, whatever
	// Enforce says, and never admitted by a row. No setting holds it: the
	// callfault build bars the call pool's account, whose call rows its
	// table drops, so that account reaches a test build nowhere, as the
	// release keeps it off every route but /call.
	Barred map[string]bool `yaml:"-"`
}

// AuthRow admits one principal to one set of routes.
type AuthRow struct {
	Kind string `yaml:"kind"` // PrincipalPi, PrincipalMember or PrincipalAccount
	// Email is an account row's Google account, as its ID token's email
	// claim names it.
	Email  string `yaml:"email,omitempty"`
	Routes string `yaml:"routes"` // RoutesCall or RoutesAPI
	// CallPreference marks the account that takes /call from a holder
	// without it. It belongs on an account's call row alone (CallPreferred).
	CallPreference bool `yaml:"call_preference,omitempty"`
}

// CallPreferred are the accounts the table gives the call preference: each
// account with a call row that has call_preference. The flag on any other
// row gives nothing, and Load drops it from such a row with a warning. The
// release's authorizer and the callfault build's table both read this one
// rule, so the account a release prefers is the one the callfault build
// keeps off /call.
func (a *Auth) CallPreferred() map[string]bool {
	preferred := map[string]bool{}
	for i := range a.Rows {
		if row := &a.Rows[i]; row.holdsCallPreference() {
			preferred[row.Email] = true
		}
	}
	return preferred
}

// holdsCallPreference reports whether r gives its account the call
// preference: an account's call row with call_preference.
func (r *AuthRow) holdsCallPreference() bool {
	return r.CallPreference && r.Kind == PrincipalAccount && r.Email != "" && r.Routes == RoutesCall
}

// Call holds what the unit gives the call bridge in its first message: the
// bot's name, the notices the bot posts in the meeting's chat, and the
// jitter buffer's target, which both sides use. The texts may name the
// company, so they are settings, never the bridge's own.
type Call struct {
	BotName        string  `yaml:"bot_name"`
	JitterTargetMS int     `yaml:"jitter_target_ms"`
	Notices        Notices `yaml:"notices"`
}

// HasTexts reports whether c holds every call text: the bot's name and each
// notice. Load withholds them all, leaving each one empty, when one is
// missing or longer than a chat message takes, so the unit gives the bridge
// every text or none, and the bridge makes no bot without them.
func (c *Call) HasTexts() bool {
	for _, text := range c.texts() {
		if text.value == "" {
			return false
		}
	}
	return true
}

// The jitter target's bounds, in milliseconds (spec "Limits"). The least is
// 40 ms, the Wi-Fi's budget of the one-way delay change. The most is what
// the call input's jitter buffer (call.JitterLimit, 300 ms) holds with the
// 20 ms frame its playback starts on and one frame more of margin: 260 ms,
// the most call.NewJitterBuffer takes as it is.
const (
	MinJitterTargetMS = 40
	MaxJitterTargetMS = int((call.JitterLimit - 2*callFrame) / time.Millisecond)
)

// callFrame is one frame of the call link, 20 ms (C2).
const callFrame = 20 * time.Millisecond

// defaultJitterTargetMS is the target until check c-link measures the link.
const defaultJitterTargetMS = int(call.DefaultJitterTarget / time.Millisecond)

// JitterTarget is the call's jitter target, the one the call input plays at
// and the unit gives the bridge: call.jitter_target_ms, or the default
// target when the setting is outside its bounds, as Load leaves it with a
// warning (validateJitterTarget).
func (c *Call) JitterTarget() time.Duration {
	if c.JitterTargetMS < MinJitterTargetMS || c.JitterTargetMS > MaxJitterTargetMS {
		return call.DefaultJitterTarget
	}
	return time.Duration(c.JitterTargetMS) * time.Millisecond
}

// callText is one call text and its setting.
type callText struct{ key, value string }

// texts are c's texts, each with its setting, the bot's name first.
func (c *Call) texts() []callText {
	n := &c.Notices
	return []callText{
		{"call.bot_name", c.BotName},
		{"call.notices.consent", n.Consent},
		{"call.notices.paused_open", n.PausedOpen},
		{"call.notices.paused_closed", n.PausedClosed},
		{"call.notices.starts_paused", n.StartsPaused},
		{"call.notices.starts_closed", n.StartsClosed},
		{"call.notices.resume_hint", n.ResumeHint},
		{"call.notices.office_only", n.OfficeOnly},
		{"call.notices.resumed", n.Resumed},
		{"call.notices.lost", n.Lost},
	}
}

// Notices are the texts the bot posts in the meeting's chat. A paused notice
// (PausedOpen, PausedClosed, StartsPaused) is posted with ResumeHint after
// it when a chat pause made the pause, and PausedClosed with OfficeOnly
// after it otherwise, each joined by one space.
type Notices struct {
	Consent      string `yaml:"consent"`
	PausedOpen   string `yaml:"paused_open"`
	PausedClosed string `yaml:"paused_closed"`
	StartsPaused string `yaml:"starts_paused"`
	StartsClosed string `yaml:"starts_closed"`
	ResumeHint   string `yaml:"resume_hint"`
	OfficeOnly   string `yaml:"office_only"`
	Resumed      string `yaml:"resumed"`
	Lost         string `yaml:"lost"`
}

type Config struct {
	DBPath                string   `yaml:"db_path"`
	AudioDir              string   `yaml:"audio_dir"`
	LogLevel              string   `yaml:"log_level"`
	PublicURL             string   `yaml:"public_url"`      // the unit's own HTTPS address, its tailnet name
	RecordingRules        []string `yaml:"recording_rules"` // the rules the web UI shows under Recording rules, as written; with none, it shows no button
	SilenceTimeout        string   `yaml:"silence_timeout"`
	MinSessionSegments    int      `yaml:"min_session_segments"`
	MicSampleRate         int      `yaml:"mic_sample_rate"`
	MicSampleRates        []int    `yaml:"mic_sample_rates"`
	MicDevice             string   `yaml:"mic_device"` // the sound card the microphone opens, by its ALSA id or name; empty opens the default input
	GDriveFolderID        string   `yaml:"gdrive_folder_id"`
	GoogleCredentialsFile string   `yaml:"google_credentials_file"`
	// Providers names each model provider once: its endpoint, wire API and
	// sign-in. Each role's provider/model names one of them. A file that
	// names none gets defaultProviders.
	Providers                     map[string]Provider `yaml:"providers"`
	GDriveSyncEnabled             bool                `yaml:"gdrive_sync_enabled"`
	EnvoyEnabled                  bool                `yaml:"envoy_enabled"`
	EnvoyHubURL                   string              `yaml:"envoy_hub_url"`
	GCEnabled                     bool                `yaml:"gc_enabled"`
	GCMaxAgeDays                  int                 `yaml:"gc_max_age_days"`
	GCMaxAudioSizeMB              int                 `yaml:"gc_max_audio_size_mb"`
	Summarization                 Summarization       `yaml:"summarization"`
	Transcription                 Transcription       `yaml:"transcription"`
	BatchTranscription            BatchTranscription  `yaml:"batch_transcription"`
	Embedding                     Embedding           `yaml:"embedding"`
	DeepgramBufferSize            int                 `yaml:"deepgram_buffer_size,omitempty"` // bytes of live audio held while Deepgram reconnects; 0 holds 60 s at the rate the microphone opened at, and is not written back on a save. The recorder keeps as much audio again, plus 35 s, in memory while no session records, so a recording can start before words Deepgram hears late
	DeepgramReconnectInitialDelay string              `yaml:"deepgram_reconnect_initial_delay"`
	DeepgramReconnectMaxBackoff   string              `yaml:"deepgram_reconnect_max_backoff"`
	SpeakerEnabled                bool                `yaml:"speaker_enabled"`
	SpeakerDevice                 string              `yaml:"speaker_device"`
	SpeakerTraceDir               string              `yaml:"speaker_trace_dir,omitempty"` // a debug setting, off when empty: the speaker keeps the last seconds of the process's execution trace and saves them here on each underrun (audio.SpeakerTrace)
	IndicatorLight                string              `yaml:"indicator_light"`
	PowerButton                   bool                `yaml:"power_button"`
	JabraMuteButton               bool                `yaml:"jabra_mute_button"`
	TTS                           TTS                 `yaml:"tts"`
	Voice                         Voice               `yaml:"voice"`
	Auth                          Auth                `yaml:"auth"`
	Call                          Call                `yaml:"call"`

	// EnvoyBrokerURL is the secrets broker the unit trades its Google identity
	// at for the token each of its calls to the Envoy hub presents
	// (internal/brokertoken). It has no YAML key: only the unit's environment
	// sets it, GHOST_WISPR_ENVOY_BROKER_URL, which the office Pi's update.sh
	// writes into its .env (docs/pi-setup.md, "Give the recorder its broker").
	// Empty, those calls carry no credential.
	EnvoyBrokerURL string `yaml:"-"`

	// Secrets — env vars only, never serialized to YAML.
	// ProviderKeys are the keys of the api_key providers, by the variable
	// each one's auth.env names (APIKey reads one).
	ProviderKeys  map[string]string `yaml:"-"`
	DispatchToken string            `yaml:"-"` // the unit's own Dispatch credential, for the voice's Dispatch reads and writes
	// keysSet are the variables of the keys SetAPIKey set: the only keys a
	// store writes to .env. A key only the environment holds, such as a
	// credential broker's short-lived one, stays off the disk.
	keysSet map[string]bool
}

func defaults() Config {
	cfg := Config{
		DBPath:                "data/ghost-wispr.db",
		AudioDir:              "data/audio",
		LogLevel:              "info",
		SilenceTimeout:        "30s",
		MinSessionSegments:    0,
		MicSampleRate:         16000,
		MicSampleRates:        []int{48000, 44100, 32000, 24000},
		GoogleCredentialsFile: "",
		Providers:             defaultProviders(),
		GCMaxAgeDays:          30,
		GCMaxAudioSizeMB:      1024,
		Summarization: Summarization{
			Model:           "openai/gpt-4o-mini",
			MinSummaryWords: 20,
			BatchJobs:       true,
			Presets: map[string]Preset{
				"default": {
					Description:  "General-purpose summary adapted to content depth",
					SystemPrompt: "",
					UserTemplate: "{{transcript}}",
				},
			},
		},
		Transcription: Transcription{
			Model:          "deepgram/nova-3",
			Endpointing:    "400",
			UtteranceEndMs: "1000",
		},
		DeepgramBufferSize:            0,
		DeepgramReconnectInitialDelay: "500ms",
		DeepgramReconnectMaxBackoff:   "30s",
		TTS:                           TTS{MaxLength: 5000},
		Voice: Voice{
			Engine:                VoiceEngineGPTLive,
			WakePhrases:           []string{"Wispr", "Ghost Wispr"},
			GPTLive:               GPTLive{Model: "openai/gpt-live-1.1", ReasoningEffort: DefaultReasoningEffort, ServiceTier: DefaultServiceTier},
			BackendModel:          "gpt-6-luna",
			DGAgent:               DGAgent{Provider: "deepgram"},
			PausedListenerThreads: 1,
			JoinPointerInterval:   joinPointerIntervalText(),
		},
		// The bridge refuses a first message with no jitter target, and
		// 80 ms is the target before the link is measured.
		Call: Call{JitterTargetMS: defaultJitterTargetMS},
	}
	if err := yaml.Unmarshal(meetingSetUp, &cfg); err != nil {
		panic("meeting.yaml: " + err.Error())
	}
	return cfg
}

// meetingSetUp is the voice's set-up for a meeting, the default of the voice
// section.
//
//go:embed meeting.yaml
var meetingSetUp []byte

// oldDefaultDeepgramBufferSize is deepgram_buffer_size's default before it
// followed the microphone's rate: 60 s at 16000 Hz, which a settings save
// wrote into the file. Load reads it as 0, 60 s at the microphone's rate.
const oldDefaultDeepgramBufferSize = 1920000

// PathFromEnvironment is the config file the recorder and the commands beside
// it load: GHOST_WISPR_CONFIG, else ghost-wispr.yaml in the working
// directory.
func PathFromEnvironment() string {
	if path := os.Getenv(EnvPrefix + "CONFIG"); path != "" {
		return path
	}
	return "ghost-wispr.yaml"
}

// Load reads configuration from a release YAML file (if it exists) and its
// local settings file (if it exists), applies environment variable overrides,
// loads secrets, and validates the result. It returns the config, any
// validation warnings, and an error if the release file exists but cannot be
// read or parsed. A local settings file that cannot be parsed gives a warning,
// and the release config stays in effect.
func Load(path string) (Config, []string, error) {
	l, err := loadConfig(path, nil)
	return l.cfg, l.warnings, err
}

// loaded is what loadConfig reads.
type loaded struct {
	cfg      Config
	warnings []string
	// releaseSettings is the release config alone, as the YAML map a config
	// file holds: the running config as it would be with no local settings
	// file and no environment. A save removes from the local settings file
	// each setting it sets back to the value here.
	releaseSettings map[string]any
	// localSettings are the settings the running config took from the local
	// settings file, nil when there is none or it was not applied.
	localSettings map[string]any
	// localSettingsErr is why the local settings file was not applied, or
	// nil when it was applied or there is none.
	localSettingsErr error
}

// loadConfig is Load that also returns the release config alone and why the
// local settings file was not applied. envFile is a .env file's entries,
// which give a provider its key when the environment does not. Both configs
// come from one read of the release file, so a file replaced after the read
// changes neither.
func loadConfig(path string, envFile map[string]string) (l loaded, err error) {
	var releaseData []byte
	var releaseFound bool
	if path != "" {
		if releaseData, releaseFound, err = readSettingsFile(path); err != nil {
			return loaded{cfg: defaults()}, fmt.Errorf("read config file: %w", err)
		}
	}
	// The file is decoded as written first, so that an error names its own
	// line, and again only when a moved setting changed it.
	release, err := releaseConfig(releaseData, releaseFound)
	if err != nil {
		return loaded{cfg: release}, err
	}
	var moved []string
	if releaseData, moved = moveFileSettings(releaseData, path); len(moved) > 0 {
		if release, err = releaseConfig(releaseData, releaseFound); err != nil {
			return loaded{cfg: release}, err
		}
	}
	// The effective release config: the release file over the defaults, as a
	// config file. The local settings file merges over it key by key. It
	// holds no provider default: a Vertex AI provider with no project must
	// take the project of the credential file the running config signs in
	// with, which an environment override can name.
	baseData, err := yaml.Marshal(&release)
	if err != nil {
		return loaded{cfg: release}, fmt.Errorf("read the release config: %w", err)
	}
	// The release config a save compares with gets the provider defaults
	// from the release file's own credential file alone, never from
	// GOOGLE_APPLICATION_CREDENTIALS: a Vertex AI project that the variable's
	// file gives is a value from the environment, which a save writes.
	applyProviderDefaults(&release, inspectGoogleCredentialFile(release.GoogleCredentialsFile).serviceAccountProject)
	validate(&release)
	if l.releaseSettings, err = configSettings(&release); err != nil {
		return loaded{cfg: release}, fmt.Errorf("read the release config: %w", err)
	}

	l.warnings = moved
	if os.Getenv(EnvPrefix+"ENVOY_WEBHOOK_SECRET") != "" {
		l.warnings = append(l.warnings, leftoverEnvoyWebhookSecretWarning)
	}
	// data is the config to decode. fileData is the config as its files
	// write it, for the warnings about a removed setting.
	data, fileData := baseData, releaseData
	if path != "" {
		localPath := LocalSettingsPath(path)
		if data, fileData, l.localSettings, moved, l.localSettingsErr = applyLocalSettings(localPath, baseData, releaseData); l.localSettingsErr != nil {
			l.warnings = append(l.warnings, localSettingsWarning(localPath, l.localSettingsErr))
		}
		l.warnings = append(l.warnings, moved...)
	}
	cfg, err := decodeEffectiveConfig(data)
	if err != nil {
		return loaded{cfg: cfg}, fmt.Errorf("parse config file: %w", err)
	}
	l.warnings = append(l.warnings, removedSettingWarnings(fileData)...)

	l.warnings = append(l.warnings, applyEnvOverrides(&cfg)...)
	normalizeFileSettings(&cfg)
	// An unknown light fails closed: dropping the setting would turn the light
	// check off and let the recorder capture with no light on.
	if cfg.IndicatorLight != "" && cfg.IndicatorLight != IndicatorLightBlink1 {
		return loaded{cfg: cfg, warnings: l.warnings}, fmt.Errorf("indicator_light %q is not a known light: set it to %q, or leave it unset for a recorder with no light", cfg.IndicatorLight, IndicatorLightBlink1)
	}
	credentialPath := cfg.GoogleCredentialsFile
	if credentialPath == "" {
		credentialPath = os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")
	}
	applyProviderDefaults(&cfg, inspectGoogleCredentialFile(credentialPath).serviceAccountProject)
	loadSecrets(&cfg, envFile)
	l.warnings = append(l.warnings, removedEnvironmentWarnings(&cfg, envFile)...)
	l.warnings = append(l.warnings, validate(&cfg)...)
	l.cfg = cfg
	return l, nil
}

// releaseConfig decodes the release config file over the defaults, with no
// environment override and no provider default.
func releaseConfig(data []byte, found bool) (Config, error) {
	cfg := defaults()
	if found {
		// A file that names its providers names its roles' models too: the
		// defaults that name the default providers do not apply, and its
		// providers replace the defaults rather than add to them, as yaml.v3
		// would decode them into the default map.
		if namesProviders(data) {
			cfg.Providers = nil
			clearQuickstartModels(&cfg)
		}
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return cfg, fmt.Errorf("parse config file: %w", err)
		}
	}
	normalizeFileSettings(&cfg)
	return cfg, nil
}

// decodeEffectiveConfig decodes the effective release config, with the local
// settings file merged over it, into a zero Config, not over the defaults:
// the data holds the defaults already, and a key the local settings file
// deleted, such as the built-in default preset, must stay deleted.
func decodeEffectiveConfig(data []byte) (Config, error) {
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return Config{}, err
	}
	// A config file never holds the spotter's threads.
	cfg.Voice.PausedListenerThreads = defaults().Voice.PausedListenerThreads
	return cfg, nil
}

// normalizeFileSettings reads two settings as they are meant. A settings save
// under a build before the default followed the microphone's rate wrote its
// default, 60 s at 16000 Hz, into the file: it is the default it was meant to
// be. The indicator light's name is in any case.
func normalizeFileSettings(cfg *Config) {
	if cfg.DeepgramBufferSize == oldDefaultDeepgramBufferSize {
		cfg.DeepgramBufferSize = 0
	}
	cfg.IndicatorLight = strings.ToLower(strings.TrimSpace(cfg.IndicatorLight))
}

// ParsedSilenceTimeout returns SilenceTimeout as a time.Duration,
// falling back to 30s if the value is invalid.
func (c *Config) ParsedSilenceTimeout() time.Duration {
	d, err := time.ParseDuration(c.SilenceTimeout)
	if err != nil {
		return 30 * time.Second
	}
	return d
}

// DefaultJoinPointerInterval is the interval that limits a joined agent's
// rounds for new lines when the settings name no other span, and the one
// place the span is written: the defaults write it as text
// (joinPointerIntervalText), a value that is no duration or is not a
// positive span falls back to it, and the roster of joined agents takes it
// for its own fallback (voice.NewJoinedAgents).
const DefaultJoinPointerInterval = 60 * time.Second

// joinPointerIntervalText is DefaultJoinPointerInterval as the settings
// write it, in whole seconds: "60s", not time.Duration's "1m0s".
func joinPointerIntervalText() string {
	return strconv.FormatInt(int64(DefaultJoinPointerInterval/time.Second), 10) + "s"
}

// ParsedJoinPointerInterval is Voice.JoinPointerInterval as a duration, and
// the default where the value is none or is not a positive span, which
// validate warns of. Any positive span is taken as written: the plan sets no
// floor on the interval, and R3's bound is promised at the default only.
func (c *Config) ParsedJoinPointerInterval() time.Duration {
	d, err := time.ParseDuration(c.Voice.JoinPointerInterval)
	if err != nil || d <= 0 {
		return DefaultJoinPointerInterval
	}
	return d
}

func (c *Config) ParsedDeepgramReconnectInitialDelay() time.Duration {
	d, err := time.ParseDuration(c.DeepgramReconnectInitialDelay)
	if err != nil {
		return 500 * time.Millisecond
	}
	return d
}

func (c *Config) ParsedDeepgramReconnectMaxBackoff() time.Duration {
	d, err := time.ParseDuration(c.DeepgramReconnectMaxBackoff)
	if err != nil {
		return 30 * time.Second
	}
	return d
}

// SampleRateCandidates returns a deduplicated ordered list of sample rates
// to try: preferred rate first, then configured alternatives, then defaults.
func (c *Config) SampleRateCandidates() []int {
	hardcoded := []int{16000, 48000, 44100, 32000, 24000}

	combined := make([]int, 0, 1+len(c.MicSampleRates)+len(hardcoded))
	combined = append(combined, c.MicSampleRate)
	combined = append(combined, c.MicSampleRates...)
	combined = append(combined, hardcoded...)

	seen := make(map[int]struct{}, len(combined))
	result := make([]int, 0, len(combined))
	for _, rate := range combined {
		if rate <= 0 {
			continue
		}
		if _, ok := seen[rate]; ok {
			continue
		}
		seen[rate] = struct{}{}
		result = append(result, rate)
	}
	return result
}

// applyEnvOverrides sets each setting its environment variable names, and
// returns a warning for an override it cannot read.
func applyEnvOverrides(cfg *Config) []string {
	var warnings []string
	if v := os.Getenv(EnvPrefix + "DB_PATH"); v != "" {
		cfg.DBPath = v
	}
	if v := os.Getenv(EnvPrefix + "AUDIO_DIR"); v != "" {
		cfg.AudioDir = v
	}
	if v := os.Getenv(EnvPrefix + "LOG_LEVEL"); v != "" {
		cfg.LogLevel = v
	}
	if v := os.Getenv(EnvPrefix + "SILENCE_TIMEOUT"); v != "" {
		cfg.SilenceTimeout = v
	}
	if v := os.Getenv(EnvPrefix + "MIC_SAMPLE_RATE"); v != "" {
		if rate, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && rate > 0 {
			cfg.MicSampleRate = rate
		}
	}
	if v := os.Getenv(EnvPrefix + "MIC_SAMPLE_RATES"); v != "" {
		cfg.MicSampleRates = parseSampleRates(v)
	}
	if v := os.Getenv(EnvPrefix + "SUMMARIZATION_MODEL"); v != "" {
		cfg.Summarization.Model = strings.TrimSpace(v)
	}
	if v := os.Getenv(EnvPrefix + "GDRIVE_FOLDER_ID"); v != "" {
		cfg.GDriveFolderID = v
	}
	if v := os.Getenv(EnvPrefix + "GOOGLE_CREDENTIALS_FILE"); v != "" {
		cfg.GoogleCredentialsFile = v
	}
	if v := os.Getenv(EnvPrefix + "TRANSCRIPTION_ENDPOINTING"); v != "" {
		cfg.Transcription.Endpointing = v
	}
	if v := os.Getenv(EnvPrefix + "TRANSCRIPTION_UTTERANCE_END_MS"); v != "" {
		cfg.Transcription.UtteranceEndMs = v
	}
	if v := os.Getenv(EnvPrefix + "TRANSCRIPTION_MODEL"); v != "" {
		cfg.Transcription.Model = strings.TrimSpace(v)
	}
	if v := os.Getenv(EnvPrefix + "BATCH_TRANSCRIPTION_MODEL"); v != "" {
		cfg.BatchTranscription.Model = strings.TrimSpace(v)
	}
	if v := os.Getenv(EnvPrefix + "EMBEDDING_MODEL"); v != "" {
		cfg.Embedding.Model = strings.TrimSpace(v)
	}
	if v := os.Getenv(EnvPrefix + "DEEPGRAM_BUFFER_SIZE"); v != "" {
		if size, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && size > 0 {
			cfg.DeepgramBufferSize = size
		}
	}
	if v := os.Getenv(EnvPrefix + "DEEPGRAM_RECONNECT_INITIAL_DELAY"); v != "" {
		cfg.DeepgramReconnectInitialDelay = v
	}
	if v := os.Getenv(EnvPrefix + "DEEPGRAM_RECONNECT_MAX_BACKOFF"); v != "" {
		cfg.DeepgramReconnectMaxBackoff = v
	}
	if v := os.Getenv(EnvPrefix + "GDRIVE_SYNC_ENABLED"); v != "" {
		cfg.GDriveSyncEnabled = strings.EqualFold(v, "true") || v == "1"
	}
	if v := os.Getenv(EnvPrefix + "ENVOY_ENABLED"); v != "" {
		cfg.EnvoyEnabled = strings.EqualFold(v, "true") || v == "1"
	}
	if v := os.Getenv(EnvPrefix + "ENVOY_HUB_URL"); v != "" {
		cfg.EnvoyHubURL = strings.TrimSpace(v)
	}
	cfg.EnvoyBrokerURL = strings.TrimSpace(os.Getenv(EnvPrefix + "ENVOY_BROKER_URL"))
	if v := os.Getenv(EnvPrefix + "PUBLIC_URL"); v != "" {
		cfg.PublicURL = strings.TrimSpace(v)
	}
	if v := os.Getenv(EnvPrefix + "RECORDING_RULES"); v != "" {
		var rules []string
		if err := json.Unmarshal([]byte(v), &rules); err != nil {
			warnings = append(warnings, "Invalid "+EnvPrefix+`RECORDING_RULES — it must be a JSON list of strings, such as ["First rule.", "Second rule."]; using recording_rules from the config file.`)
		} else {
			cfg.RecordingRules = rules
		}
	}
	if v := os.Getenv(EnvPrefix + "GC_ENABLED"); v != "" {
		cfg.GCEnabled = strings.EqualFold(v, "true") || v == "1"
	}
	if v := os.Getenv(EnvPrefix + "GC_MAX_AGE_DAYS"); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
			cfg.GCMaxAgeDays = n
		}
	}
	if v := os.Getenv(EnvPrefix + "GC_MAX_AUDIO_SIZE_MB"); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
			cfg.GCMaxAudioSizeMB = n
		}
	}
	if v := os.Getenv(EnvPrefix + "SPEAKER_ENABLED"); v != "" {
		cfg.SpeakerEnabled = strings.EqualFold(v, "true") || v == "1"
	}
	if v := os.Getenv(EnvPrefix + "SPEAKER_DEVICE"); v != "" {
		cfg.SpeakerDevice = v
	}
	if v := os.Getenv(EnvPrefix + "SPEAKER_TRACE_DIR"); v != "" {
		cfg.SpeakerTraceDir = strings.TrimSpace(v)
	}
	if v := os.Getenv(EnvPrefix + "MIC_DEVICE"); v != "" {
		cfg.MicDevice = strings.TrimSpace(v)
	}
	if v := os.Getenv(EnvPrefix + "INDICATOR_LIGHT"); v != "" {
		cfg.IndicatorLight = strings.ToLower(strings.TrimSpace(v))
	}
	if v := os.Getenv(EnvPrefix + "POWER_BUTTON"); v != "" {
		cfg.PowerButton = strings.EqualFold(v, "true") || v == "1"
	}
	if v := os.Getenv(EnvPrefix + "JABRA_MUTE_BUTTON"); v != "" {
		cfg.JabraMuteButton = strings.EqualFold(v, "true") || v == "1"
	}
	if v := os.Getenv(EnvPrefix + "TTS_MODEL"); v != "" {
		cfg.TTS.Model = strings.TrimSpace(v)
	}
	if v := os.Getenv(EnvPrefix + "TTS_VOICE"); v != "" {
		cfg.TTS.Voice = strings.TrimSpace(v)
	}
	if v := os.Getenv(EnvPrefix + "TTS_MAX_LENGTH"); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			cfg.TTS.MaxLength = n
		}
	}
	if v := os.Getenv(EnvPrefix + "VOICE_ENABLED"); v != "" {
		cfg.Voice.Enabled = strings.EqualFold(v, "true") || v == "1"
	}
	// An acceptance run turns the paused listener on, and its CPU check's
	// control runs the spotter on more threads (deploy/pi/accept-voice.sh).
	if v := os.Getenv(EnvPrefix + "VOICE_PAUSED_LISTENER"); v != "" {
		cfg.Voice.PausedListener = strings.EqualFold(v, "true") || v == "1"
	}
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(EnvPrefix + "VOICE_PAUSED_LISTENER_THREADS"))); err == nil && n >= 1 && n <= 8 {
		cfg.Voice.PausedListenerThreads = n
	}
	for key, field := range map[string]*string{
		"VOICE_ENGINE":                   &cfg.Voice.Engine,
		"VOICE_BACKEND_MODEL":            &cfg.Voice.BackendModel,
		"VOICE_GPTLIVE_REASONING_EFFORT": &cfg.Voice.GPTLive.ReasoningEffort,
		"VOICE_GPTLIVE_SERVICE_TIER":     &cfg.Voice.GPTLive.ServiceTier,
		"VOICE_DISPATCH_URL":             &cfg.Voice.DispatchURL,
		"VOICE_ENVOY_URL":                &cfg.Voice.EnvoyURL,
		"VOICE_JOIN_POINTER_INTERVAL":    &cfg.Voice.JoinPointerInterval,
	} {
		if v := strings.TrimSpace(os.Getenv(EnvPrefix + key)); v != "" {
			*field = v
		}
	}
	return warnings
}

// applyProviderDefaults gives a Vertex AI provider with no location the
// global one, and one with no project the project of a service-account
// credential file; an external-account file names no project to take.
func applyProviderDefaults(cfg *Config, serviceAccountProject string) {
	for name := range cfg.Providers {
		p := cfg.Providers[name]
		if p.API != APIVertex {
			continue
		}
		p.Project = strings.TrimSpace(p.Project)
		if p.Project == "" {
			p.Project = serviceAccountProject
		}
		p.Location = strings.TrimSpace(p.Location)
		if p.Location == "" {
			p.Location = DefaultVertexLocation
		}
		cfg.Providers[name] = p
	}
}

// loadSecrets reads each api_key provider's key from the variable its
// auth.env names, or from envFile when the environment has none, and the
// unit's Dispatch token.
func loadSecrets(cfg *Config, envFile map[string]string) {
	cfg.ProviderKeys = map[string]string{}
	for _, name := range cfg.keyEnvNames() {
		v := strings.TrimSpace(os.Getenv(name))
		if v == "" {
			v = strings.TrimSpace(envFile[name])
		}
		if v != "" {
			cfg.ProviderKeys[name] = v
		}
	}
	cfg.DispatchToken = os.Getenv(cmp.Or(strings.TrimSpace(cfg.Voice.DispatchTokenEnv), EnvPrefix+"DISPATCH_TOKEN"))
}

type googleCredentialInfo struct {
	serviceAccountProject string
}

func inspectGoogleCredentialFile(path string) googleCredentialInfo {
	type credentialFile struct {
		Type      string `json:"type"`
		ProjectID string `json:"project_id"`
	}

	path = strings.TrimSpace(path)
	if path == "" {
		return googleCredentialInfo{}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return googleCredentialInfo{}
	}
	var credential credentialFile
	if err := json.Unmarshal(data, &credential); err != nil {
		return googleCredentialInfo{}
	}
	switch credential.Type {
	case "service_account":
		return googleCredentialInfo{serviceAccountProject: strings.TrimSpace(credential.ProjectID)}
	default:
		return googleCredentialInfo{}
	}
}

func validate(cfg *Config) []string {
	var warnings []string
	cfg.Voice.Engine = strings.ToLower(strings.TrimSpace(cfg.Voice.Engine))
	// Voice A (tts) is gone: a saved engine: tts, in the file, the local
	// settings or the environment, speaks with GPT-Live.
	var removedEngine string
	if cfg.Voice.Engine, removedEngine = NormalizeVoiceEngine(cfg.Voice.Engine); removedEngine != "" {
		warnings = append(warnings, removedEngine)
	}
	if strings.TrimSpace(cfg.Voice.Instructions) == "" {
		cfg.Voice.Instructions = defaults().Voice.Instructions
	}
	if strings.TrimSpace(cfg.BatchTranscription.Model) == "" {
		cfg.BatchTranscription.Model = cfg.Transcription.Model
	}
	if cfg.TTS.MaxLength <= 0 {
		cfg.TTS.MaxLength = 5000
	}

	if _, known := logging.LevelNamed(cfg.LogLevel); !known && strings.TrimSpace(cfg.LogLevel) != "" {
		where := "log_level"
		if os.Getenv(EnvPrefix+"LOG_LEVEL") != "" { // the override applyEnvOverrides took
			where = EnvPrefix + "LOG_LEVEL"
		}
		warnings = append(warnings, fmt.Sprintf("Invalid %s %q — logging at info. Set it to debug, info, warn or error.", where, cfg.LogLevel))
	}

	warnings = append(warnings, validateProviders(cfg.Providers)...)
	warnings = append(warnings, validateRoles(cfg)...)
	warnings = append(warnings, missingKeyWarnings(cfg)...)

	if _, ok := cfg.Summarization.Presets["default"]; !ok {
		warnings = append(warnings, "No default summarization preset configured — set summarization.presets.default.")
	}

	if _, err := time.ParseDuration(cfg.SilenceTimeout); err != nil {
		warnings = append(warnings, fmt.Sprintf("Invalid silence_timeout %q — using default 30s.", cfg.SilenceTimeout))
	}

	if d, err := time.ParseDuration(cfg.Voice.JoinPointerInterval); err != nil {
		warnings = append(warnings, fmt.Sprintf("Invalid voice.join_pointer_interval %q — using default %s.", cfg.Voice.JoinPointerInterval, joinPointerIntervalText()))
	} else if d <= 0 {
		warnings = append(warnings, fmt.Sprintf("Invalid voice.join_pointer_interval %q — it must be a positive span; using default %s.", cfg.Voice.JoinPointerInterval, joinPointerIntervalText()))
	}

	if v := cfg.Transcription.Endpointing; v != "" {
		if n, err := strconv.Atoi(v); err != nil || n < 0 {
			warnings = append(warnings, fmt.Sprintf("Invalid transcription.endpointing %q — must be a non-negative integer (ms). Using Deepgram default.", v))
		}
	}
	if v := cfg.Transcription.UtteranceEndMs; v != "" {
		if n, err := strconv.Atoi(v); err != nil || n < 0 {
			warnings = append(warnings, fmt.Sprintf("Invalid transcription.utterance_end_ms %q — must be a non-negative integer (ms). Using Deepgram default.", v))
		}
	}

	cfg.EnvoyHubURL = strings.TrimSpace(cfg.EnvoyHubURL)
	if cfg.EnvoyEnabled {
		parsedURL, err := url.Parse(cfg.EnvoyHubURL)
		switch {
		case cfg.EnvoyHubURL == "":
			warnings = append(warnings, "Envoy enabled but its hub is not configured — set envoy_hub_url ("+EnvPrefix+"ENVOY_HUB_URL) to the hub listener's URL, or disable Envoy publishing.")
		case err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "":
			warnings = append(warnings, fmt.Sprintf("Invalid envoy_hub_url %q — it must be the absolute URL of the hub's listener, http or https, such as http://hub.example.ts.net:9020; Envoy events are not sent.", cfg.EnvoyHubURL))
		}
	}
	if cfg.EnvoyBrokerURL != "" {
		// The URL stays set: a broker named and unusable fails every call to
		// the hub (cmd/ghost-wispr newEnvoyCredential) rather than sending it
		// with no credential.
		if _, err := brokertoken.CheckBrokerURL(cfg.EnvoyBrokerURL); err != nil {
			warnings = append(warnings, fmt.Sprintf("Invalid %sENVOY_BROKER_URL: %v. It must be the secrets broker's https URL; until it is, no call goes to the Envoy hub.", EnvPrefix, err))
		}
	}
	if publicURL := strings.TrimSpace(cfg.PublicURL); publicURL != "" {
		parsed, err := url.Parse(publicURL)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil ||
			(parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
			warnings = append(warnings, fmt.Sprintf("Invalid public_url %q — it must be the unit's HTTPS address with no path, such as https://ghost-wispr.example.ts.net; ignoring it.", cfg.PublicURL))
			cfg.PublicURL = ""
		} else {
			cfg.PublicURL = parsed.Scheme + "://" + parsed.Host
		}
	}
	// A blank rule would show as an empty line under Recording rules.
	cfg.RecordingRules = slices.DeleteFunc(cfg.RecordingRules, func(rule string) bool { return strings.TrimSpace(rule) == "" })

	// 0 is each GC limit's "no limit"; a negative limit is a mistake.
	if cfg.GCMaxAgeDays < 0 {
		warnings = append(warnings, "gc_max_age_days must be 0 (no age limit) or positive — using default 30.")
		cfg.GCMaxAgeDays = 30
	}
	if cfg.GCMaxAudioSizeMB < 0 {
		warnings = append(warnings, "gc_max_audio_size_mb must be 0 (no audio budget) or positive — using default 1024.")
		cfg.GCMaxAudioSizeMB = 1024
	}

	warnings = append(warnings, validateVoice(cfg)...)
	warnings = append(warnings, validateGPTLive(&cfg.Voice.GPTLive)...)
	warnings = append(warnings, validateAuth(&cfg.Auth)...)
	warnings = append(warnings, validateCall(&cfg.Call)...)
	warnings = append(warnings, validateJitterTarget(&cfg.Call)...)
	return warnings
}

// validateAuth leaves out, with a warning, each authorization row that
// admits nobody: one whose principal or routes the authorizer does not know,
// or an account row with no email. A typo would otherwise leave its caller
// refused with nothing saying why. It drops call_preference, with a warning,
// from a row that is not an account's call row, where it would give nothing
// (CallPreferred). And it leaves out the whole table, with a warning, when
// more than one account has the preference: each would answer the other 409
// for good, and the callfault build could not tell which account it must
// keep off /call. With no table the unit refuses /call and every caller
// outside the tailnet, and serves the rest, until one account keeps it.
func validateAuth(a *Auth) []string {
	var warnings []string
	var kept []AuthRow
	for i, row := range a.Rows {
		var fault string
		switch {
		case row.Kind != PrincipalPi && row.Kind != PrincipalMember && row.Kind != PrincipalAccount:
			fault = fmt.Sprintf("kind %q is none of pi, member and account", row.Kind)
		case row.Routes != RoutesCall && row.Routes != RoutesAPI:
			fault = fmt.Sprintf("routes %q is neither call nor api", row.Routes)
		case row.Kind == PrincipalAccount && row.Email == "":
			fault = "an account row needs the account's email"
		}
		if fault != "" {
			warnings = append(warnings, fmt.Sprintf("auth.rows[%d]: %s — the row admits nobody, and is left out.", i, fault))
			continue
		}
		if row.CallPreference && !row.holdsCallPreference() {
			warnings = append(warnings, fmt.Sprintf("auth.rows[%d]: call_preference belongs on an account's call row — it is dropped from this one.", i))
			row.CallPreference = false
		}
		kept = append(kept, row)
	}
	a.Rows = kept
	if preferred := slices.Sorted(maps.Keys(a.CallPreferred())); len(preferred) > 1 {
		warnings = append(warnings, fmt.Sprintf("auth: call_preference is on the call rows of %d accounts, %s — one account at most may take /call from another, so the table is left out: /call and every caller outside the tailnet are refused until one account keeps it.",
			len(preferred), strings.Join(preferred, ", ")))
		a.Rows = nil
	}
	return warnings
}

// noticeLimit is the most characters Meet takes in one chat message.
const noticeLimit = 500

// validateCall withholds every call text, with a warning that names each
// fault, when one is missing, or when a notice, alone or with the text
// posted after it, is over noticeLimit: the bot would post a cut notice, or
// none. The unit still starts and records; it offers no call until the
// texts are corrected. A config that sets no call text has none to check.
func validateCall(c *Call) []string {
	texts := c.texts()
	var missing []string
	for _, text := range texts {
		if text.value == "" {
			missing = append(missing, text.key+" is empty")
		}
	}
	if len(missing) == len(texts) {
		return nil
	}
	if len(missing) > 0 {
		c.BotName, c.Notices = "", Notices{}
		return []string{"The call texts are withheld, so no bot joins a call, until every one is set: " + strings.Join(missing, "; ") + "."}
	}
	n := &c.Notices
	posted := make([]callText, 0, len(texts)+4)
	posted = append(posted, texts[1:]...)
	posted = append(posted,
		callText{"call.notices.paused_open with call.notices.resume_hint after it", n.PausedOpen + " " + n.ResumeHint},
		callText{"call.notices.paused_closed with call.notices.resume_hint after it", n.PausedClosed + " " + n.ResumeHint},
		callText{"call.notices.paused_closed with call.notices.office_only after it", n.PausedClosed + " " + n.OfficeOnly},
		callText{"call.notices.starts_paused with call.notices.resume_hint after it", n.StartsPaused + " " + n.ResumeHint},
	)
	var over []string
	for _, text := range posted {
		if count := utf8.RuneCountInString(text.value); count > noticeLimit {
			over = append(over, fmt.Sprintf("%s is %d characters", text.key, count))
		}
	}
	if len(over) == 0 {
		return nil
	}
	c.BotName, c.Notices = "", Notices{}
	return []string{fmt.Sprintf("The call texts are withheld, so no bot joins a call, until each notice is at most %d characters, the most Meet takes in one chat message: %s.", noticeLimit, strings.Join(over, "; "))}
}

// validateJitterTarget refuses a jitter target outside its bounds with a
// warning, and keeps the default target: under the floor the Wi-Fi's share
// of the delay change would make more frames late than the target allows,
// and over the top the call input's buffer could not hold the target, so it
// would play at another one than the unit gives the bridge.
func validateJitterTarget(c *Call) []string {
	ms := c.JitterTargetMS
	if ms >= MinJitterTargetMS && ms <= MaxJitterTargetMS {
		return nil
	}
	c.JitterTargetMS = defaultJitterTargetMS
	return []string{fmt.Sprintf("Invalid call.jitter_target_ms %d — it must be %d to %d: at least the Wi-Fi's budget of the call's delay change, and at most what the call's %d ms jitter buffer holds with a frame of margin; using %d.",
		ms, MinJitterTargetMS, MaxJitterTargetMS, call.JitterLimit/time.Millisecond, defaultJitterTargetMS)}
}

// validateVoice warns about a voice that cannot speak as configured.
func validateVoice(cfg *Config) []string {
	v := &cfg.Voice
	var warnings []string
	if !v.Enabled {
		return warnings
	}
	if !cfg.SpeakerEnabled {
		warnings = append(warnings, "voice.enabled needs speaker_enabled: true — the voice is off.")
	}
	switch v.Engine {
	case VoiceEngineGPTLive, VoiceEngineDGAgent:
	default:
		warnings = append(warnings, fmt.Sprintf("Invalid voice.engine %q — supported engines are gptlive, dgagent.", v.Engine))
	}
	phrases := v.WakePhrases[:0]
	for _, p := range v.WakePhrases {
		if p = strings.TrimSpace(p); p != "" {
			phrases = append(phrases, p)
		}
	}
	v.WakePhrases = phrases
	if len(v.WakePhrases) == 0 {
		warnings = append(warnings, "voice.wake_phrases is empty — nothing can call the voice.")
	}
	v.DGAgent.ThinkModel = strings.TrimSpace(v.DGAgent.ThinkModel)
	if m := v.DGAgent.ThinkModel; m != "" {
		if _, _, err := ParseThinkModel(m); err != nil {
			warnings = append(warnings, fmt.Sprintf("voice.dgagent.think_model: %v — voice C cannot start.", err))
		}
	}
	for name, raw := range map[string]string{"voice.dispatch_url": v.DispatchURL, "voice.envoy_url": v.EnvoyURL} {
		if raw == "" {
			continue
		}
		if u, err := url.Parse(raw); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			warnings = append(warnings, name+" must be an absolute http or https URL — the voice cannot reach it.")
		}
	}
	return warnings
}

// validateGPTLive gives voice B's backend reasoning effort and service tier
// their defaults, with a warning, when the config or the environment names
// a value GPT-Live's delegation does not take here. It checks them with the
// voice off too: ghost-wispr measure gptlive-timeline and voice replay open
// voice B with them all the same.
func validateGPTLive(g *GPTLive) []string {
	var warnings []string
	for _, s := range []struct {
		key, env string
		value    *string
		allowed  []string
		fallback string
	}{
		{"voice.gptlive.reasoning_effort", "VOICE_GPTLIVE_REASONING_EFFORT", &g.ReasoningEffort, ReasoningEfforts, DefaultReasoningEffort},
		{"voice.gptlive.service_tier", "VOICE_GPTLIVE_SERVICE_TIER", &g.ServiceTier, ServiceTiers, DefaultServiceTier},
	} {
		raw := *s.value
		if *s.value = strings.ToLower(strings.TrimSpace(raw)); slices.Contains(s.allowed, *s.value) {
			continue
		}
		where := s.key
		if strings.TrimSpace(os.Getenv(EnvPrefix+s.env)) != "" { // the override applyEnvOverrides took
			where = EnvPrefix + s.env
		}
		last := len(s.allowed) - 1
		warnings = append(warnings, fmt.Sprintf("Invalid %s %q — it must be %s or %s; using %s.",
			where, raw, strings.Join(s.allowed[:last], ", "), s.allowed[last], s.fallback))
		*s.value = s.fallback
	}
	return warnings
}

func parseSampleRates(raw string) []int {
	parts := strings.Split(raw, ",")
	seen := make(map[int]struct{}, len(parts))
	result := make([]int, 0, len(parts))

	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		rate, err := strconv.Atoi(trimmed)
		if err != nil || rate <= 0 {
			continue
		}
		if _, ok := seen[rate]; ok {
			continue
		}
		seen[rate] = struct{}{}
		result = append(result, rate)
	}

	return result
}
