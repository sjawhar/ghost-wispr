// Command inbox-voice is Ghost Wispr's voice on a phone, for one person's
// agents (INFRA-10431): a page served behind tailscale serve, a voice
// (Deepgram's Voice Agent or GPT-Live), the function set's Dispatch reads
// and the functions of internal/voice/phone, which act as that person.
//
// Environment (every value is the deployment's; none is built in):
//
//	DISPATCH_URL          the Dispatch server
//	DISPATCH_TOKEN_ENV    the name of the variable that holds the person's Dispatch token
//	INBOX_ASSIGNEE        the Inbox to read (default "me": the token's person)
//	VOICE_ENGINE          dgagent (default) or gptlive
//	DEEPGRAM_API_KEY      dgagent's key (DEEPGRAM_ADMIN_KEY is read when it is unset)
//	DGAGENT_THINK_MODEL   dgagent's think model (default: defaultThinkModel)
//	GPTLIVE_URL           gptlive's socket, such as a gateway's /v1/live/sessions
//	GPTLIVE_TOKEN_CMD     a shell command that prints gptlive's bearer token
//	GPTLIVE_MODEL, GPTLIVE_BACKEND_MODEL  (defaults gpt-live-1.1 and gpt-6-luna)
//	GITHUB_TOKEN_FILE     a file with the token for GitHub reads, read for each request
//	GITHUB_TOKEN          that token itself (else `gh auth token`; none: no GitHub functions)
//	GITHUB_OWNERS         comma-separated owners GitHub reads may name (none: any)
//	GITHUB_API_URL        GitHub's API (default https://api.github.com)
//	ALLOWED_LOGINS        comma-separated logins tailscale serve may pass in
//	VOICE_PATH_TOKEN      the secret first path segment
//	PORT                  the port on 127.0.0.1 (default 8787)
//	STATE_DIR             where the audit log goes (default: the working directory)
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

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/phone"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// defaultThinkModel is the dgagent voice's think model. It works the
// functions by itself over several steps, so it is larger than the one the
// meeting voice runs on. In the live calls of 1 January 2027 it did the same
// tasks as anthropic/claude-sonnet-5-5 and began to speak sooner.
const defaultThinkModel = "open_ai/gpt-6.1-terra"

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
	d := phone.NewDispatch(dispatchURL, token, nil)
	d.Assignee = cmp.Or(strings.TrimSpace(os.Getenv("INBOX_ASSIGNEE")), "me")
	records, err := dispatch.NewClient(dispatchURL, token, nil)
	if err != nil {
		return err
	}
	set := tools.New(&tools.Config{Records: records})

	var gh *phone.GitHub
	if ghToken := githubToken(); ghToken != nil {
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
	functions := phone.NewFunctions(&phone.FunctionsConfig{Set: set, Dispatch: d, GitHub: gh, Audit: audit, Logf: logf})

	v, err := newVoice(nil)
	if err != nil {
		return err
	}
	engine := v.Engine()

	var mu sync.Mutex
	var current *phone.Call
	server, err := phone.NewServer(phone.ServerConfig{
		PathToken: os.Getenv("VOICE_PATH_TOKEN"),
		Logins:    list("ALLOWED_LOGINS"),
		Engine:    engine,
		Logf:      logf,
		NewCall: func(ctx context.Context, send func(bool, []byte) error, seed voice.Seed) (*phone.Call, error) {
			nctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			names := functions.Names(nctx)
			cancel()
			v, err := newVoice(names)
			if err != nil {
				return nil, err
			}
			c, err := phone.StartCall(ctx, &phone.CallConfig{Voice: v, Functions: functions, Audit: audit, Send: send, Seed: seed,
				SessionID: "phone-" + time.Now().UTC().Format("20060102T150405Z"), Logf: logf})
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
	logf("inbox-voice: revision %s listening on %s with %s", revision, addr, engine)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	logf("inbox-voice: stopping: the writes being made finish")
	shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
	// The call ends first, so that it starts no more function calls; then
	// Close waits for the ones running.
	mu.Lock()
	c := current
	mu.Unlock()
	if c != nil {
		c.Close()
	}
	functions.Close()
	return nil
}

// newVoice is the voice VOICE_ENGINE names. names are words its
// speech-to-text listens for; gptlive takes none.
func newVoice(names []string) (voice.Voice, error) {
	switch engine := cmp.Or(os.Getenv("VOICE_ENGINE"), "dgagent"); engine {
	case "dgagent":
		key := cmp.Or(os.Getenv("DEEPGRAM_API_KEY"), os.Getenv("DEEPGRAM_ADMIN_KEY"))
		if key == "" {
			return nil, errors.New("set DEEPGRAM_API_KEY for the dgagent voice")
		}
		return dgagent.New(&dgagent.Config{APIKey: key, ThinkModel: cmp.Or(os.Getenv("DGAGENT_THINK_MODEL"), defaultThinkModel),
			Instructions: phone.Instructions, Keyterms: append([]string{"Wispr", "Dispatch", "Inbox"}, names...)})
	case "gptlive":
		url, cmd := os.Getenv("GPTLIVE_URL"), os.Getenv("GPTLIVE_TOKEN_CMD")
		if url == "" || cmd == "" {
			return nil, errors.New("set GPTLIVE_URL and GPTLIVE_TOKEN_CMD for the gptlive voice")
		}
		return gptlive.New(&gptlive.Config{URL: url, Model: cmp.Or(os.Getenv("GPTLIVE_MODEL"), gptlive.DefaultModel),
			BackendModel: cmp.Or(os.Getenv("GPTLIVE_BACKEND_MODEL"), "gpt-6-luna"), Token: commandToken(cmd),
			Instructions: phone.Instructions, BackendInstructions: phone.Instructions})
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

// githubToken is what gives the GitHub token, nil with none. The file that
// GITHUB_TOKEN_FILE names is read for each request: an app's token ends after
// an hour, and who starts the program keeps the file fresh.
func githubToken() func() (string, error) {
	if path := strings.TrimSpace(os.Getenv("GITHUB_TOKEN_FILE")); path != "" {
		return func() (string, error) {
			data, err := os.ReadFile(path) //nolint:gosec // who starts the program names the file.
			return string(data), err
		}
	}
	fixed := func(t string) func() (string, error) { return func() (string, error) { return t, nil } }
	if t := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); t != "" {
		return fixed(t)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "gh", "auth", "token").Output()
	if err != nil || strings.TrimSpace(string(out)) == "" {
		return nil
	}
	return fixed(string(out))
}
