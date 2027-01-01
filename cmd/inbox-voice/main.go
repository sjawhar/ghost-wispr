// Command inbox-voice is Ghost Wispr's voice on a phone, for one person's
// Dispatch Inbox (INFRA-10431): a page served behind tailscale serve, a
// voice (Deepgram's Voice Agent or GPT-Live), the function set's Dispatch
// reads and the Inbox functions of internal/voice/phone.
//
// Environment (every value is the deployment's; none is built in):
//
//	DISPATCH_URL          the Dispatch server
//	DISPATCH_TOKEN_ENV    the name of the variable that holds the person's Dispatch token
//	INBOX_ASSIGNEE        the Inbox to read (default "me": the token's person)
//	VOICE_ENGINE          dgagent (default) or gptlive
//	DEEPGRAM_API_KEY      dgagent's key (DEEPGRAM_ADMIN_KEY is read when it is unset), and Aura's,
//	                      which makes the outcome lines at start with either engine: without
//	                      them writes are off
//	DGAGENT_THINK_MODEL   dgagent's think model (default: the engine's)
//	GPTLIVE_URL           gptlive's socket, such as a gateway's /v1/live/sessions
//	GPTLIVE_TOKEN_CMD     a shell command that prints gptlive's bearer token
//	GPTLIVE_MODEL, GPTLIVE_BACKEND_MODEL  (defaults gpt-live-1.1 and gpt-6-luna)
//	GITHUB_TOKEN          GitHub reads (else `gh auth token`; none: no GitHub functions)
//	GITHUB_OWNERS         comma-separated owners GitHub reads may name (none: any)
//	GITHUB_API_URL        GitHub's API (default https://api.github.com)
//	ALLOWED_LOGINS        comma-separated logins tailscale serve may pass in
//	VOICE_PATH_TOKEN      the secret first path segment
//	PORT                  the port on 127.0.0.1 (default 8787)
//	STATE_DIR             where the audit log and the write outcomes Sami has not heard yet go
//	                      (default: the working directory)
//	POST_MODE             how a write leaves: confirm (default), only on Sami's spoken yes after he
//	                      heard its proposal; or at-once, 8 s after he heard it unless he says undo
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/providers"
	"github.com/sjawhar/ghost-wispr/internal/tts"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/phone"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// revision is the commit the binary was built from (the build sets it).
var revision = "dev"

func main() {
	if err := run(); err != nil {
		log.Printf("inbox-voice: %v", err)
		os.Exit(1)
	}
}

func list(name string) []string {
	var out []string
	for _, v := range strings.Split(os.Getenv(name), ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func run() error {
	logf := log.Printf
	dispatchURL := strings.TrimSpace(os.Getenv("DISPATCH_URL"))
	tokenEnv := strings.TrimSpace(os.Getenv("DISPATCH_TOKEN_ENV"))
	if dispatchURL == "" || tokenEnv == "" || os.Getenv(tokenEnv) == "" {
		return errors.New("set DISPATCH_URL, and DISPATCH_TOKEN_ENV to the name of a set variable that holds the Dispatch token")
	}
	token := os.Getenv(tokenEnv)
	mode, err := phone.ParsePostMode(os.Getenv("POST_MODE"))
	if err != nil {
		return err
	}
	d := phone.NewDispatch(dispatchURL, token, nil)
	d.Assignee = cmp.Or(strings.TrimSpace(os.Getenv("INBOX_ASSIGNEE")), "me")
	records, err := dispatch.NewClient(dispatchURL, token, nil)
	if err != nil {
		return err
	}
	set := tools.New(&tools.Config{Records: records})

	var gh *phone.GitHub
	if ghToken := githubToken(); ghToken != "" {
		gh = phone.NewGitHub(os.Getenv("GITHUB_API_URL"), ghToken, list("GITHUB_OWNERS"), nil)
	} else {
		logf("inbox-voice: no GitHub token; the GitHub functions are not declared")
	}

	stateDir := cmp.Or(os.Getenv("STATE_DIR"), ".")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	audit, err := phone.OpenAudit(filepath.Join(stateDir, "inbox-voice-audit.jsonl"), logf)
	if err != nil {
		return err
	}
	defer func() { _ = audit.Close() }()
	// The outcome lines speak in the Deepgram agent's voice, with either
	// engine.
	deepgramKey := cmp.Or(os.Getenv("DEEPGRAM_API_KEY"), os.Getenv("DEEPGRAM_ADMIN_KEY"))
	speakModel := dgagent.DefaultSpeakModel
	outcomes := outcomeLines(deepgramKey, speakModel, logf)
	// The program says each proposal itself, in the same voice, and hears
	// Sami's answer on its own speech-to-text: neither is the engine's.
	// With no voice of its own the program says no proposal, so writes are
	// off.
	var speech func(context.Context) (phone.SpeechConn, error)
	var listen phone.Listener
	if deepgramKey != "" {
		if speech, err = proposalSpeech(deepgramKey, speakModel); err != nil {
			logf("inbox-voice: writes are off: the program's own Aura voice for its proposals: %v", err)
			outcomes = nil
		}
		listen = phone.DeepgramListener(deepgramKey, "")
	}
	functions := phone.NewFunctions(phone.FunctionsConfig{Set: set, Dispatch: d, GitHub: gh, Audit: audit, Mode: mode,
		Outcomes: outcomes, NotesPath: filepath.Join(stateDir, "inbox-voice-notes.json"), Logf: logf})

	v, err := newVoice(deepgramKey, speakModel)
	if err != nil {
		return err
	}
	if !phone.TakesWrites(v) {
		logf("inbox-voice: %s gives Sami's words in pieces with no end of his turn, so the voice only reads: it offers no write", v.Engine())
	}

	var mu sync.Mutex
	var current *phone.Call
	server, err := phone.NewServer(phone.ServerConfig{
		PathToken: os.Getenv("VOICE_PATH_TOKEN"),
		Logins:    list("ALLOWED_LOGINS"),
		Engine:    v.Engine(),
		Logf:      logf,
		NewCall: func(ctx context.Context, send func(bool, []byte) error, seed voice.Seed) (*phone.Call, error) {
			c, err := phone.StartCall(ctx, &phone.CallConfig{Voice: v, Functions: functions, Audit: audit, Send: send, Seed: seed,
				SessionID: "phone-" + time.Now().UTC().Format("20060102T150405Z"), Logf: logf, Speech: speech, Listen: listen})
			if err == nil {
				mu.Lock()
				current = c
				mu.Unlock()
			}
			return c, err
		},
	})
	if err != nil {
		return err
	}

	addr := net.JoinHostPort("127.0.0.1", cmp.Or(os.Getenv("PORT"), "8787"))
	srv := &http.Server{Addr: addr, Handler: server, ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	writes := fmt.Sprintf("writes post mode %s", functions.Mode())
	if why := outcomes.Off(); why != "" {
		writes = "writes are off: " + why
	}
	logf("inbox-voice: revision %s listening on %s with %s; %s", revision, addr, v.Engine(), writes)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	logf("inbox-voice: stopping: writes still in their undo time are cancelled, and each gets a note; writes already due or being sent finish; proposals still waiting are dropped")
	shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
	// The order matters: the call ends first, which cancels its function
	// calls and drops its proposal still waiting; functions.Close then
	// admits no new call worker or proposal (refused_shutdown), waits for
	// the workers running, and only then sends the queue and audits each
	// outcome.
	mu.Lock()
	c := current
	mu.Unlock()
	if c != nil {
		c.Close()
	}
	functions.Close()
	return nil
}

// outcomeLines makes the lines the program says of each write's outcome,
// once, with Deepgram Aura in voice speakModel, signed in with key. Writes
// run only with every line made: it logs why they are off when one is not,
// and how long making them took and how large they are when all are.
func outcomeLines(key, speakModel string, logf func(string, ...any)) *phone.Outcomes {
	if key == "" {
		logf("inbox-voice: writes are off: set DEEPGRAM_API_KEY, which makes the outcome lines")
		return nil
	}
	synth, err := aura(key, speakModel)
	if err != nil {
		logf("inbox-voice: writes are off: the outcome lines' Aura voice: %v", err)
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	outcomes := phone.MakeOutcomes(ctx, synth)
	if why := outcomes.Off(); why != "" {
		logf("inbox-voice: writes are off: %s", why)
		return outcomes
	}
	logf("inbox-voice: %s, in Aura's %s", outcomes, speakModel)
	return outcomes
}

// deepgram is the Deepgram provider, signed in with key.
func deepgram(key string) (*providers.Provider, error) {
	const name, env = "deepgram", "DEEPGRAM_API_KEY"
	cfg := &config.Config{
		Providers:    map[string]config.Provider{name: {API: config.APIDeepgram, Auth: config.ProviderAuth{Kind: config.AuthAPIKey, Env: env}}},
		ProviderKeys: map[string]string{env: key},
	}
	return providers.New(cfg, providers.Options{}).Get(name)
}

// proposalSpeech opens the socket the program says each proposal on
// (phone.CallConfig.Speech): Deepgram Aura speaking in model, signed in
// with key, one socket a call, kept warm between proposals.
func proposalSpeech(key, model string) (func(context.Context) (phone.SpeechConn, error), error) {
	p, err := deepgram(key)
	if err != nil {
		return nil, err
	}
	engine, err := tts.NewEngine(p, model, "")
	if err != nil {
		return nil, err
	}
	a, ok := engine.(*tts.Aura)
	if !ok {
		return nil, fmt.Errorf("the %s engine keeps no socket open", model)
	}
	return func(ctx context.Context) (phone.SpeechConn, error) {
		conn, err := a.Open(ctx)
		if err != nil {
			// A nil *tts.AuraConn would be a SpeechConn that is not nil.
			return nil, err
		}
		return conn, nil
	}, nil
}

// aura is Deepgram Aura speaking in model, one of its voices, signed in
// with key.
func aura(key, model string) (phone.Synthesize, error) {
	p, err := deepgram(key)
	if err != nil {
		return nil, err
	}
	engine, err := tts.NewEngineProvider(p, model, "", 0)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, text string) ([]byte, int, error) {
		speech, err := engine.Synthesize(ctx, tts.SpeechRequest{Text: text})
		if err != nil {
			return nil, 0, err
		}
		if speech.Format.Channels != 1 {
			return nil, 0, fmt.Errorf("aura spoke %d channels, not 1", speech.Format.Channels)
		}
		return speech.Audio, speech.Format.SampleRate, nil
	}, nil
}

// newVoice is the voice VOICE_ENGINE names; dgagent's signs in with key and
// speaks in speakModel.
func newVoice(key, speakModel string) (voice.Voice, error) {
	switch engine := cmp.Or(os.Getenv("VOICE_ENGINE"), "dgagent"); engine {
	case "dgagent":
		if key == "" {
			return nil, errors.New("set DEEPGRAM_API_KEY for the dgagent voice")
		}
		return dgagent.New(&dgagent.Config{APIKey: key, ThinkModel: os.Getenv("DGAGENT_THINK_MODEL"), SpeakModel: speakModel,
			Instructions: phone.AgentInstructions, Keyterms: []string{"Wispr", "Dispatch", "Inbox"}})
	case "gptlive":
		url, cmd := os.Getenv("GPTLIVE_URL"), os.Getenv("GPTLIVE_TOKEN_CMD")
		if url == "" || cmd == "" {
			return nil, errors.New("set GPTLIVE_URL and GPTLIVE_TOKEN_CMD for the gptlive voice")
		}
		return gptlive.New(&gptlive.Config{URL: url, Model: cmp.Or(os.Getenv("GPTLIVE_MODEL"), gptlive.DefaultModel),
			BackendModel: cmp.Or(os.Getenv("GPTLIVE_BACKEND_MODEL"), "gpt-6-luna"), Token: commandToken(cmd),
			Instructions: phone.LiveInstructions, BackendInstructions: phone.BackendInstructions})
	default:
		return nil, fmt.Errorf("VOICE_ENGINE %q is neither dgagent nor gptlive", engine)
	}
}

// commandToken runs cmd for a bearer token, at most every 10 minutes.
func commandToken(cmd string) func(context.Context) (string, error) {
	var mu sync.Mutex
	var token string
	var at time.Time
	return func(ctx context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if token != "" && time.Since(at) < 10*time.Minute {
			return token, nil
		}
		out, err := exec.CommandContext(ctx, "sh", "-c", cmd).Output()
		if err != nil {
			return "", fmt.Errorf("the token command failed: %w", err)
		}
		token, at = strings.TrimSpace(string(out)), time.Now()
		return token, nil
	}
}

func githubToken() string {
	if t := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); t != "" {
		return t
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "gh", "auth", "token").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
