// Command inbox-voice is Ghost Wispr's voice on a phone, for one person's
// agents: a page served behind tailscale serve, a voice (Deepgram's Voice
// Agent or GPT-Live), the function set's Dispatch reads and the functions of
// internal/voice/phone, which act as that person.
//
// What the voice is told and can do, its engine and its models are the voice
// section of its configuration (GHOST_WISPR_CONFIG, such as
// deploy/inbox/inbox.yaml), as the meeting voice's are. The environment holds
// what belongs to the box:
//
//	the variables the configuration names: voice.dispatch_token_env, and the
//	                      key of each provider (auth.env)
//	INBOX_ASSIGNEE        the Inbox to read (default "me": the token's person)
//	GITHUB_TOKEN_FILE     a JSON file of account to token for GitHub reads, read for each request
//	GITHUB_TOKEN          one token for every account (else `gh auth token`; none: no GitHub functions)
//	GITHUB_OWNERS         comma-separated owners GitHub reads may name (none: any)
//	GITHUB_API_URL        GitHub's API (default https://api.github.com)
//	ALLOWED_LOGINS        comma-separated logins tailscale serve may pass in
//	VOICE_PATH_TOKEN      the secret first path segment
//	PORT                  the port on 127.0.0.1 (default 8787)
//	STATE_DIR             where the audit log goes (default: the working directory)
package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/llm"
	"github.com/sjawhar/ghost-wispr/internal/providers"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/engines"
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

// loadSetUp is the configuration at path, with its local settings. One that
// would give another voice than its author meant is refused. The loader reads
// past a missing file and a key it does not know, and gives a voice that is
// told nothing the meeting's words and tools, so these are found here.
func loadSetUp(path string) (*config.Config, error) {
	var own config.Config
	for _, file := range []string{path, config.LocalSettingsPath(path)} {
		data, err := os.ReadFile(file)
		if errors.Is(err, fs.ErrNotExist) && file != path {
			continue
		}
		if err != nil {
			return nil, err
		}
		keys := yaml.NewDecoder(bytes.NewReader(data))
		keys.KnownFields(true)
		if err := keys.Decode(&own); err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
	}
	cfg, warnings, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	var unset []string
	for _, s := range []struct {
		key string
		set bool
	}{{"instructions", strings.TrimSpace(own.Voice.Instructions) != ""}, {"tools", len(own.Voice.Tools) > 0}, {"dispatch_url", cfg.Voice.DispatchURL != ""}} {
		if !s.set {
			unset = append(unset, "voice."+s.key)
		}
	}
	if len(unset) > 0 {
		return nil, fmt.Errorf("%s does not set %s", path, strings.Join(unset, ", "))
	}
	if len(warnings) > 0 {
		return nil, fmt.Errorf("%s: %s", path, strings.Join(warnings, " "))
	}
	if cfg.DispatchToken == "" {
		return nil, fmt.Errorf("%s is not set: %s names it for the Dispatch token", cmp.Or(cfg.Voice.DispatchTokenEnv, config.EnvPrefix+"DISPATCH_TOKEN"), path)
	}
	if slices.Contains(cfg.Voice.Tools, "file_issue") {
		if strings.TrimSpace(cfg.Voice.BackendModel) == "" {
			return nil, fmt.Errorf("%s: file_issue project review needs voice.backend_model", path)
		}
		signIn := providers.New(&cfg, providers.Options{})
		p, _, err := signIn.Model(&cfg, config.RoleGPTLive, cfg.Voice.GPTLive.Model)
		if err == nil {
			err = p.Ready()
		}
		if err != nil {
			return nil, fmt.Errorf("%s: file_issue project review: %w", path, err)
		}
	}
	return &cfg, nil
}

func run() error {
	logf := log.Printf
	path := config.PathFromEnvironment()
	cfg, err := loadSetUp(path)
	if err != nil {
		return err
	}
	dispatchURL, token := cfg.Voice.DispatchURL, cfg.DispatchToken
	d := phone.NewDispatch(dispatchURL, token, nil)
	d.Assignee = cmp.Or(strings.TrimSpace(os.Getenv("INBOX_ASSIGNEE")), "me")
	d.UserAgent = "inbox-voice/" + revision
	records, err := dispatch.NewClient(dispatchURL, token, nil)
	if err != nil {
		return err
	}
	records.UserAgent = d.UserAgent
	signIn := providers.New(cfg, providers.Options{})
	var projectKeys atomic.Value
	review := func(ctx context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
		p, _, err := signIn.Model(cfg, config.RoleGPTLive, cfg.Voice.GPTLive.Model)
		if err != nil {
			return "", err
		}
		client, err := llm.NewClient(p, cfg.Voice.BackendModel, llm.WithReasoningEffort("medium"))
		if err != nil {
			return "", err
		}
		return tools.ReviewProject(ctx, client, q)
	}

	var gh *phone.GitHub
	if ghToken := githubToken(); ghToken != nil {
		gh = phone.NewGitHub(os.Getenv("GITHUB_API_URL"), ghToken, list("GITHUB_OWNERS"), nil)
	} else {
		logf("inbox-voice: no GitHub token: the voice has no GitHub functions")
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
	functions := phone.NewFunctions(&phone.FunctionsConfig{Records: records, Dispatch: d, GitHub: gh, Audit: audit, Logf: logf,
		Signature: cfg.Voice.WriteSignature, NamesProject: review, ProjectKeys: func() []string {
			keys, _ := projectKeys.Load().([]string)
			return keys
		}})

	missing := functions.Only(cfg.Voice.Tools)
	if gh == nil {
		missing = slices.DeleteFunc(missing, func(name string) bool { return strings.HasPrefix(name, "github_") })
	}
	if len(missing) > 0 {
		return fmt.Errorf("%s: voice.tools names %s, which the program does not have", path, strings.Join(missing, ", "))
	}

	if _, err := engines.New(cfg, signIn, nil); err != nil {
		return err
	}
	engine := cfg.Voice.Engine

	var mu sync.Mutex
	var current *phone.Call
	server, err := phone.NewServer(phone.ServerConfig{
		PathToken: os.Getenv("VOICE_PATH_TOKEN"),
		Logins:    list("ALLOWED_LOGINS"),
		Engine:    engine,
		Logf:      logf,
		NewCall: func(ctx context.Context, send func(bool, []byte) error, seed voice.Seed) (*phone.Call, error) {
			nctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			var names []string
			var reads sync.WaitGroup
			reads.Go(func() { names = functions.Names(nctx) })
			keys, err := records.Projects(nctx)
			reads.Wait()
			cancel()
			if err == nil {
				projectKeys.Store(keys)
			} else {
				logf("inbox-voice: could not refresh Dispatch project keys: %v", err)
			}
			v, err := engines.New(cfg, signIn, append(slices.Clone(cfg.Voice.Keyterms), names...))
			if err != nil {
				return nil, err
			}
			c, err := phone.StartCall(ctx, &phone.CallConfig{Voice: v, Functions: functions, Audit: audit, Send: send, Seed: seed,
				SessionID: "phone-" + time.Now().UTC().Format("20060102T150405.000000Z"), Logf: logf})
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

// githubToken is what gives the GitHub token for an account, nil with none.
func githubToken() func(string) (string, error) {
	if path := strings.TrimSpace(os.Getenv("GITHUB_TOKEN_FILE")); path != "" {
		return phone.TokenFile(path)
	}
	fixed := func(t string) func(string) (string, error) { return func(string) (string, error) { return t, nil } }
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
