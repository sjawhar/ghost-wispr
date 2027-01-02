// Command inbox-voice is Ghost Wispr's voice on a phone, for one person's
// agents (INFRA-10431): a page served behind tailscale serve, a voice
// (Deepgram's Voice Agent or GPT-Live), the function set's Dispatch reads
// and the functions of internal/voice/phone, which act as that person. The
// page admits one Tailscale login: that person's, the person Dispatch says
// the voice's token acts for (voiceLogin).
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
//	ALLOWED_LOGINS        admits no one: the page admits the Dispatch token's person alone; a start where this names anyone else is refused
//	VOICE_PATH_TOKEN      the secret first path segment
//	VOICE_SOCKET          the Unix socket tailscale serve proxies to. Defaults to $XDG_RUNTIME_DIR/inbox-voice.sock
//	                      and is required when XDG_RUNTIME_DIR is unset. Only UID 0 (tailscaled) may connect. A start
//	                      is refused when root and the voice's user are not the only users who can change its
//	                      directory or a directory above it.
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
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, tailscaledUID)
	stop()
	if err != nil {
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

// voiceLogin is the one Tailscale login the voice admits: the person its
// Dispatch token acts for, asked of Dispatch once, at start, so that a short
// outage of Dispatch later ends no call. The voice acts as that person, so
// no other login may use it. allowed is ALLOWED_LOGINS, the hand-set list
// this replaced: it decides nothing, and a start where it still names anyone
// else is refused, so that whoever set it learns it no longer lets anyone in.
func voiceLogin(ctx context.Context, me func(context.Context) (string, error), allowed []string, logf func(string, ...any)) (string, error) {
	person, err := me(ctx)
	if err != nil {
		return "", fmt.Errorf("asking Dispatch whose token the voice holds: %w", err)
	}
	if len(allowed) > 0 {
		if slices.ContainsFunc(allowed, func(login string) bool { return login != person }) {
			return "", fmt.Errorf("ALLOWED_LOGINS names a login other than %s, the person of the voice's Dispatch token: "+
				"check that the token is the voice owner's, then unset ALLOWED_LOGINS", person)
		}
		logf("inbox-voice: ALLOWED_LOGINS names only %s, the person of the Dispatch token, and admits no one now: unset it", person)
	}
	logf("inbox-voice: the page admits %s alone, the person of the Dispatch token", person)
	return person, nil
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

// run starts the voice and serves it until ctx ends. peer is the one user
// whose connections the socket admits: tailscaledUID, or a test's own user.
func run(ctx context.Context, peer uint32) error {
	logf := log.Printf
	path := config.PathFromEnvironment()
	cfg, err := loadSetUp(path)
	if err != nil {
		return err
	}
	dispatchURL, token := cfg.Voice.DispatchURL, cfg.DispatchToken
	d := phone.NewDispatch(dispatchURL, token, nil)
	d.Assignee = cmp.Or(strings.TrimSpace(os.Getenv("INBOX_ASSIGNEE")), "me")
	meCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	login, err := voiceLogin(meCtx, d.Me, list("ALLOWED_LOGINS"), logf)
	cancel()
	if err != nil {
		if ctx.Err() == context.Canceled && errors.Is(err, context.Canceled) {
			logf("inbox-voice: stopped before Dispatch answered whose token the voice holds")
			return nil
		}
		return err
	}
	records, err := dispatch.NewClient(dispatchURL, token, nil)
	if err != nil {
		return err
	}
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
	defer functions.Close()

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

	server, err := phone.NewServer(phone.ServerConfig{
		PathToken: os.Getenv("VOICE_PATH_TOKEN"),
		Login:     login,
		Engine:    engine,
		Logf:      logf,
		NewCall: func(ctx context.Context, send func(bool, []byte) error, seed voice.Seed) (*phone.Call, error) {
			nctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			names := functions.Names(nctx)
			keys, err := records.Projects(nctx)
			cancel()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if err == nil {
				projectKeys.Store(keys)
			} else {
				logf("inbox-voice: could not refresh Dispatch project keys: %v", err)
			}
			v, err := engines.New(cfg, signIn, append(slices.Clone(cfg.Voice.Keyterms), names...))
			if err != nil {
				return nil, err
			}
			return phone.StartCall(ctx, &phone.CallConfig{Voice: v, Functions: functions, Audit: audit, Send: send, Seed: seed,
				SessionID: "phone-" + time.Now().UTC().Format("20060102T150405.000000Z"), Logf: logf})
		},
	})
	if err != nil {
		return err
	}

	socket, err := voiceSocket(logf)
	if err != nil {
		return err
	}
	ln, err := listenSocket(socket, peer, logf)
	if err != nil {
		return err
	}
	// Serve closes ln too, but only once its goroutine runs: a stop that
	// comes first must not leave the socket behind.
	defer func() {
		if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			logf("inbox-voice: closing unix:%s: %v", socket, err)
		}
	}()
	serveCtx, stopServing := context.WithCancel(ctx)
	srv := &http.Server{
		Handler:           server,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return serveCtx },
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	logf("inbox-voice: revision %s listening on unix:%s with %s", revision, socket, engine)
	var serveErr error
	select {
	case serveErr = <-errc:
	case <-ctx.Done():
	}
	stopServing()
	logf("inbox-voice: stopping: the writes being made finish")
	shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	shutdownErr := srv.Shutdown(shutdown)
	if shutdownErr != nil {
		_ = srv.Close()
		shutdownErr = fmt.Errorf("shutting down the voice HTTP server: %w", shutdownErr)
	}
	// HTTP shutdown does not wait for hijacked WebSockets. Close the call
	// before the deferred cleanup waits for its writes and closes the audit.
	server.Close()
	if serveErr == nil {
		serveErr = <-errc
	}
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	return errors.Join(serveErr, shutdownErr)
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
