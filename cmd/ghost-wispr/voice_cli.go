package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/concierge"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/logging"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/tts"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	voicetts "github.com/sjawhar/ghost-wispr/internal/voice/tts"
)

const ttsFirstAudioUsage = "usage: ghost-wispr tts-first-audio [--model PROVIDER/MODEL] [--voice VOICE] [--clip]\n" +
	"  Reads sentences from stdin, one a line, and prints for each {\"ms_to_first_frame\":N,\"mip_opt_out\":true|false|null}.\n" +
	"  --model is a text-to-speech provider/model (default: tts.model) and --voice its voice (default: tts.voice, or\n" +
	"  the model's own default for another model). --clip times POST /api/tts/speak's whole clip."

// runTTSFirstAudioCommand is ghost-wispr tts-first-audio: for each non-empty
// line of stdin, the time from the start of a text-to-speech request to the
// first PCM frame it gives, printed as {"ms_to_first_frame":N,"mip_opt_out":...}.
// It speaks through voice A's engine for the model, in one Session, as the
// voice does; with --clip, through POST /api/tts/speak's provider, timed to
// its whole clip, which is its first audio. mip_opt_out says whether the
// Aura socket that carried the sentence asked with mip_opt_out=true, as Aura
// dialled it; a model on any provider but Deepgram's has none (null). The
// audio goes to a sink that drops it: no microphone, speaker or Jabra opens.
// vendors adds what a test needs to the engines; main passes nil. Wrong
// arguments exit 2, a failure 1 with its error on stderr.
func runTTSFirstAudioCommand(ctx context.Context, args []string, configPath string, vendors *voiceAOptions, stdin io.Reader, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("tts-first-audio", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	model := flags.String("model", "", "")
	voiceName := flags.String("voice", "", "")
	clip := flags.Bool("clip", false, "")
	usage := func(problem string) int {
		_, _ = fmt.Fprintf(stderr, "tts-first-audio: %s\n%s\n", problem, ttsFirstAudioUsage)
		return 2
	}
	if err := flags.Parse(args[1:]); err != nil {
		return usage(err.Error())
	}
	if flags.NArg() > 0 {
		return usage(fmt.Sprintf("unexpected arguments %q", flags.Args()))
	}
	cfgStore, _, err := loadRuntimeConfig(configPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "tts-first-audio: config: %v\n", err)
		return 1
	}
	cfg := cfgStore.Get()
	// The unit's voice belongs to its own model; another model speaks in its
	// own default unless --voice names one.
	if *model != "" && *model != cfg.TTS.Model {
		cfg.TTS.Model, cfg.TTS.Voice = *model, ""
	}
	if *voiceName != "" {
		cfg.TTS.Voice = *voiceName
	}
	if strings.TrimSpace(cfg.TTS.Model) == "" {
		return usage("no --model, and the config sets no tts.model")
	}
	fail := func(err error) int {
		_, _ = fmt.Fprintf(stderr, "tts-first-audio %s: %v\n", cfg.TTS.Model, err)
		return 1
	}
	resolved, err := cfg.ResolveModel(config.RoleTTS, cfg.TTS.Model)
	if err != nil {
		return fail(err)
	}
	opts := voiceAOptions{}
	if vendors != nil {
		opts = *vendors
	}
	dialed := &dialedSockets{aura: resolved.Config.API == config.APIDeepgram}
	if dialed.aura {
		wrapped := opts.auraDialed
		opts.auraDialed = func(u *url.URL) {
			dialed.set(u)
			if wrapped != nil {
				wrapped(u)
			}
		}
	}
	var timer firstAudioTimer
	if *clip {
		timer, err = newClipTimer(&cfg, &opts)
	} else {
		timer, err = newVoiceATimer(ctx, &cfg, &opts)
	}
	if err != nil {
		return fail(err)
	}
	defer timer.close()

	lines := bufio.NewScanner(stdin)
	lines.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for lines.Scan() {
		text := strings.TrimSpace(lines.Text())
		if text == "" {
			continue
		}
		took, err := timer.firstFrame(ctx, text)
		if err != nil {
			return fail(err)
		}
		optedOut, err := dialed.optedOut()
		if err != nil {
			return fail(err)
		}
		line, err := json.Marshal(firstAudioLine{
			MS:       float64(took.Microseconds()) / 1000,
			OptedOut: optedOut,
		})
		if err != nil {
			return fail(err)
		}
		if _, err := fmt.Fprintf(stdout, "%s\n", line); err != nil {
			return fail(err)
		}
	}
	if err := lines.Err(); err != nil {
		return fail(fmt.Errorf("read the sentences: %w", err))
	}
	return 0
}

// firstAudioLine is what tts-first-audio prints for one sentence.
type firstAudioLine struct {
	MS       float64 `json:"ms_to_first_frame"`
	OptedOut *bool   `json:"mip_opt_out"` // null for a model off Deepgram, which has no such parameter
}

// dialedSockets keeps the URL of the Aura socket dialled last, for whether
// it asked with mip_opt_out=true.
type dialedSockets struct {
	aura bool

	mu   sync.Mutex
	last *url.URL
}

func (d *dialedSockets) set(u *url.URL) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.last = u
}

// optedOut is whether the socket that carried the last sentence asked with
// mip_opt_out=true; nil off Deepgram.
func (d *dialedSockets) optedOut() (*bool, error) {
	if !d.aura {
		return nil, nil
	}
	d.mu.Lock()
	last := d.last
	d.mu.Unlock()
	if last == nil {
		return nil, errors.New("aura spoke on no socket it reported dialling")
	}
	optedOut := slices.Equal(last.Query()["mip_opt_out"], []string{"true"})
	return &optedOut, nil
}

// firstAudioTimer times one way to a model's first frame.
type firstAudioTimer interface {
	// firstFrame speaks text and returns the time from the start of its
	// request to its first PCM frame.
	firstFrame(ctx context.Context, text string) (time.Duration, error)
	close()
}

// voiceATimer speaks through voice A in one Session, as an exchange does,
// into a sink that drops the audio.
type voiceATimer struct {
	session voice.Session
	sink    *firstFrameSink
}

// newVoiceATimer opens voice A on cfg's tts role, built as the unit builds it.
func newVoiceATimer(ctx context.Context, cfg *config.Config, opts *voiceAOptions) (*voiceATimer, error) {
	t := &voiceATimer{sink: &firstFrameSink{}}
	built, err := voiceAEngine(cfg, opts)
	if err != nil {
		return nil, err
	}
	t.session, err = voicetts.New(built).Open(ctx, &voice.Exchange{Out: t.sink})
	if err != nil {
		return nil, err
	}
	return t, nil
}

func (t *voiceATimer) firstFrame(ctx context.Context, text string) (time.Duration, error) {
	t.sink.arm()
	start := time.Now()
	if err := t.session.Say(ctx, text, voice.Fact); err != nil {
		return 0, err
	}
	// Voice A's Say returns once the text's first frame is queued, so the
	// sink holds it, unless the text had no audio.
	first := t.sink.firstAt()
	if first.IsZero() {
		return 0, errors.New("the engine gave no audio")
	}
	// The next sentence's request starts once this one has all played, so
	// the first frame the sink takes after it is that sentence's own.
	if err := t.waitSpoken(ctx); err != nil {
		return 0, err
	}
	return first.Sub(start), nil
}

// waitSpoken waits for the speech of the sentence in flight to end: its
// synthesis ended and its audio is all written. A synthesis that fails after
// the first frame ends it with that failure.
func (t *voiceATimer) waitSpoken(ctx context.Context) error {
	for {
		select {
		case e, ok := <-t.session.Events():
			if !ok {
				return errors.New("voice A closed before the sentence ended")
			}
			switch e.Kind {
			case voice.EventErr:
				return e.Err
			case voice.EventSpeechEnded:
				return nil
			}
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

func (t *voiceATimer) close() { _ = t.session.Close() }

// firstFrameSink is the Output tts-first-audio speaks into: it plays nothing,
// and keeps the time of the first frame written since it was last armed.
type firstFrameSink struct {
	mu    sync.Mutex
	first time.Time
}

func (s *firstFrameSink) Begin() voice.Playback { return s }

func (s *firstFrameSink) Write(context.Context, []byte, audio.AudioFormat) error {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.first.IsZero() {
		s.first = now
	}
	return nil
}

func (*firstFrameSink) Drain(context.Context) error { return nil }

func (s *firstFrameSink) arm() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.first = time.Time{}
}

// firstAt is the time of the first frame since arm; zero when none came.
func (s *firstFrameSink) firstAt() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.first
}

// clipTimer times POST /api/tts/speak's provider: its first byte of audio
// comes with the whole clip.
type clipTimer struct{ provider tts.Provider }

// newClipTimer builds the speak API's provider as the unit builds it.
func newClipTimer(cfg *config.Config, opts *voiceAOptions) (clipTimer, error) {
	provider, err := newSpeechProvider(cfg, voicetts.WithDialed(opts.auraDialed))
	if err != nil {
		return clipTimer{}, err
	}
	return clipTimer{provider: provider}, nil
}

func (c clipTimer) firstFrame(ctx context.Context, text string) (time.Duration, error) {
	start := time.Now()
	speech, err := c.provider.Synthesize(ctx, tts.SpeechRequest{Text: text})
	took := time.Since(start)
	if err != nil {
		return 0, err
	}
	if len(speech.Audio) == 0 {
		return 0, errors.New("the engine gave no audio")
	}
	return took, nil
}

func (clipTimer) close() {}

const issueHolderUsage = "usage: ghost-wispr issue-holder KEY"

// runIssueHolderCommand is ghost-wispr issue-holder KEY: the Concierge's
// issue_agents tool for KEY, run as the voice runs it, with the unit's
// Dispatch token and Envoy's registry, for the acceptance driver. It prints
// the tool's answer and a newline. An answer that is an error, such as a
// token Dispatch refuses, exits 1 with it on stderr, after the Concierge's
// log of the cause; a wrong argument count exits 2.
//
// It runs beside the running unit and changes nothing of it. It opens no
// Envoy session, since the unit holds the unit's, and only reads the unit's
// database, for the unit's own session id. The Concierge's question ledger,
// which issue_agents does not write, is a scratch database of its own.
func runIssueHolderCommand(ctx context.Context, args []string, configPath string, stdout, stderr io.Writer) int {
	if len(args) != 2 {
		_, _ = fmt.Fprintln(stderr, issueHolderUsage)
		return 2
	}
	key := args[1]
	fail := func(err error) int {
		_, _ = fmt.Fprintf(stderr, "issue-holder %s: %v\n", key, err)
		return 1
	}
	cfgStore, _, err := loadRuntimeConfig(configPath)
	if err != nil {
		return fail(fmt.Errorf("config: %w", err))
	}
	cfg := cfgStore.Get()
	scratch, err := os.MkdirTemp("", "ghost-wispr-issue-holder-")
	if err != nil {
		return fail(err)
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	ledger, err := storage.NewSQLiteStore(filepath.Join(scratch, "ledger.db"))
	if err != nil {
		return fail(fmt.Errorf("open a scratch ledger: %w", err))
	}
	defer func() { _ = ledger.Close() }()
	logger := logging.New(stderr, slog.LevelWarn)
	c, err := newConcierge(ctx, &cfg, ledger, logger, nil, nil)
	if err != nil {
		return fail(err)
	}
	defer c.Stop()
	// Without an Envoy URL, the tool answers that it cannot reach the agents
	// for every holder whose liveness Dispatch does not give.
	if cfg.Concierge.EnvoyURL != "" {
		listener, err := envoy.NewListener(cfg.Concierge.EnvoyURL, nil)
		if err != nil {
			return fail(err)
		}
		dbPath, err := databasePath(cfg.DBPath)
		if err != nil {
			return fail(err)
		}
		own, err := unitEnvoySession(dbPath)
		if err != nil {
			return fail(fmt.Errorf("read the unit's Envoy session id: %w", err))
		}
		c.SetAgents(envoyRegistry{Listener: listener, id: own})
	}
	answer, err := c.IssueHolder(ctx, key)
	if err != nil {
		return fail(err)
	}
	var refused struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(answer, &refused) == nil && refused.Error != "" {
		return fail(errors.New(refused.Error))
	}
	if _, err := fmt.Fprintf(stdout, "%s\n", answer); err != nil {
		return fail(err)
	}
	return 0
}

// envoyRegistry is the unit's Envoy identity as issue-holder uses it: Envoy's
// registry, for whether a holder is live, and the unit's own session id, so
// the unit's own events name no holder. It is no session, and asks no agent.
type envoyRegistry struct {
	*envoy.Listener
	id string
}

func (r envoyRegistry) ID() string { return r.id }

func (envoyRegistry) Send(context.Context, *envoy.SendRequest) (envoy.SendResult, error) {
	return envoy.SendResult{}, errors.New("issue-holder asks no agent")
}

func (envoyRegistry) Publish(context.Context, *envoy.PublishRequest) (envoy.PublishResult, error) {
	return envoy.PublishResult{}, errors.New("issue-holder tells no role")
}

// unitEnvoySession reads the unit's own Envoy session id from its database
// without writing to it: the running unit owns the database, and opening it
// as the unit does backs it up and finishes the unit's erases. A unit with no
// database, or no session id yet, has none (""), and no event is its own.
func unitEnvoySession(dbPath string) (string, error) {
	if _, err := os.Stat(dbPath); errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	dsn := url.URL{Scheme: "file", Path: dbPath, RawQuery: "mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return "", err
	}
	defer func() { _ = db.Close() }()
	state, err := concierge.LoadEnvoyState(readOnlyAppState{db: db})
	if errors.Is(err, errReadOnlyAppState) {
		return "", nil // LoadEnvoyState would make the unit an id
	}
	if err != nil {
		return "", err
	}
	return state.SessionID, nil
}

var errReadOnlyAppState = errors.New("issue-holder writes nothing to the unit's database")

// readOnlyAppState is the unit's app_state, read through a read-only
// connection.
type readOnlyAppState struct{ db *sql.DB }

func (s readOnlyAppState) GetAppState(key string) (string, bool, error) {
	var value string
	err := s.db.QueryRow(`SELECT value FROM app_state WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

func (readOnlyAppState) SetAppState(string, string) error { return errReadOnlyAppState }
