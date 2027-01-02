package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/providers"
	"github.com/sjawhar/ghost-wispr/internal/voice/engines"
	"github.com/sjawhar/ghost-wispr/internal/voice/phone"
)

func inboxTestSetup(t *testing.T) string {
	t.Helper()
	t.Setenv("DEEPGRAM_ADMIN_KEY", "key")
	t.Setenv("SAMI_SPEC_APPROVER", "token")
	t.Setenv("GHOST_WISPR_VOICE_DISPATCH_URL", "http://dispatch.test")
	return filepath.Join("..", "..", "deploy", "inbox", "inbox.yaml")
}

func configureTestVoice(t *testing.T, dispatchURL, pathToken string) string {
	t.Helper()
	t.Setenv("GHOST_WISPR_CONFIG", inboxTestSetup(t))
	t.Setenv("GHOST_WISPR_VOICE_DISPATCH_URL", dispatchURL)
	t.Setenv("GHOST_WISPR_OPENAI_API_KEY", "review-key")
	t.Setenv("GITHUB_TOKEN", "github-token")
	t.Setenv("GITHUB_API_URL", "http://127.0.0.1:1")
	t.Setenv("ALLOWED_LOGINS", "")
	t.Setenv("PORT", "")
	t.Setenv("STATE_DIR", t.TempDir())
	t.Setenv("VOICE_PATH_TOKEN", pathToken)
	socket := filepath.Join(trustedSocketDir(t), "v.sock")
	t.Setenv("VOICE_SOCKET", socket)
	return socket
}

func TestTheVoiceRefusesStartupWithoutAMatchingDispatchIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, allowed, wantError string
		status                   int
	}{
		{"another login in ALLOWED_LOGINS", "other@example.com", "ALLOWED_LOGINS names a login other than owner@example.com", http.StatusOK},
		{"Dispatch rejected the token", "", "asking Dispatch whose token the voice holds", http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dispatch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v2/me" || r.Header.Get("Authorization") != "Bearer token" {
					http.Error(w, "unexpected request", http.StatusTeapot)
					return
				}
				w.WriteHeader(tc.status)
				if tc.status == http.StatusOK {
					_, _ = io.WriteString(w, `{"kind":"agent","person":"owner@example.com","session":"s-1"}`)
				} else {
					_, _ = io.WriteString(w, `{"error":"invalid token"}`)
				}
			}))
			defer dispatch.Close()
			socket := configureTestVoice(t, dispatch.URL, "startup-test-path-token")
			t.Setenv("ALLOWED_LOGINS", tc.allowed)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			err := run(ctx, tailscaledUID)
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("startup error = %v, want %q", err, tc.wantError)
			}
			if tc.status != http.StatusOK && phone.StatusOf(err) != tc.status {
				t.Errorf("startup HTTP error status = %d, want %d", phone.StatusOf(err), tc.status)
			}
			if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("refused startup left a socket path: %v", err)
			}
		})
	}
}

type logSink func([]byte) (int, error)

func (f logSink) Write(p []byte) (int, error) { return f(p) }

func TestStoppingDuringTheDispatchLookupIsACleanExit(t *testing.T) {
	requested := make(chan struct{})
	dispatch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/me" {
			http.NotFound(w, r)
			return
		}
		close(requested)
		<-r.Context().Done()
	}))
	defer dispatch.Close()
	socket := configureTestVoice(t, dispatch.URL, "startup-test-path-token")
	var stopped atomic.Bool
	originalLog := log.Writer()
	log.SetOutput(io.MultiWriter(originalLog, logSink(func(p []byte) (int, error) {
		if bytes.Contains(p, []byte("stopped before Dispatch answered")) {
			stopped.Store(true)
		}
		return len(p), nil
	})))
	defer log.SetOutput(originalLog)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, tailscaledUID) }()
	select {
	case <-requested:
	case err := <-done:
		t.Fatalf("the voice exited before the test could cancel its lookup: %v", err)
	case <-time.After(time.Second):
		t.Fatal("the voice did not ask Dispatch for its identity")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("stopping the voice during startup = %v, want a clean exit", err)
		}
	case <-time.After(time.Second):
		t.Fatal("the voice did not stop after cancellation")
	}
	if !stopped.Load() {
		t.Error("the voice did not log that it stopped before Dispatch answered")
	}
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stopping during the identity lookup left a socket path: %v", err)
	}
}

func TestVoiceSocketWarnsOnlyForANonblankLegacyPort(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("VOICE_SOCKET", "")
	t.Setenv("XDG_RUNTIME_DIR", dir)
	want := filepath.Join(dir, "inbox-voice.sock")
	for _, port := range []string{"", " \t ", " 8787 "} {
		t.Setenv("PORT", port)
		var message string
		path, err := voiceSocket(func(format string, args ...any) { message = fmt.Sprintf(format, args...) })
		if err != nil || path != want {
			t.Fatalf("voiceSocket = %q, %v, want %q", path, err, want)
		}
		if strings.TrimSpace(port) == "" {
			if message != "" {
				t.Errorf("blank PORT logged %q", message)
			}
		} else if !strings.Contains(message, "PORT is no longer read") || !strings.Contains(message, "unix:"+want) {
			t.Errorf("nonblank PORT logged %q, want a warning that names unix:%s", message, want)
		}
	}
}

// TestTheInboxFileSetsUpTheVoice fails if deploy/inbox/inbox.yaml loads with
// a warning, builds no voice, names a function the program does not have, or
// tells the voice of a function that it does not give it.
func TestTheInboxFileSetsUpTheVoice(t *testing.T) {
	t.Setenv("GHOST_WISPR_OPENAI_API_KEY", "review-key")
	t.Setenv("GHOST_WISPR_DISPATCH_TOKEN", "the unit's")
	cfg, err := loadSetUp(inboxTestSetup(t))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DispatchToken != "token" {
		t.Errorf("the voice acts with %q, want the token voice.dispatch_token_env names", cfg.DispatchToken)
	}
	if _, err := engines.New(cfg, providers.New(cfg, providers.Options{}), cfg.Voice.Keyterms); err != nil {
		t.Error(err)
	}
	if _, _, err := providers.New(cfg, providers.Options{}).Model(cfg, config.RoleGPTLive, cfg.Voice.GPTLive.Model); err != nil || cfg.Voice.BackendModel == "" {
		t.Errorf("the configured file_issue reviewer needs a provider and backend model: %v", err)
	}
	audit, err := phone.OpenAudit("", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	records, err := dispatch.NewClient("http://dispatch.test", "token", nil)
	if err != nil {
		t.Fatal(err)
	}
	f := phone.NewFunctions(&phone.FunctionsConfig{
		Records: records, Signature: cfg.Voice.WriteSignature, Dispatch: phone.NewDispatch("http://dispatch.test", "token", nil),
		GitHub: phone.NewGitHub("", func(string) (string, error) { return "token", nil }, nil, nil), Audit: audit, Logf: t.Logf})
	defer f.Close()
	if missing := f.Only(cfg.Voice.Tools); len(cfg.Voice.Tools) == 0 || len(missing) > 0 {
		t.Errorf("voice.tools %q names %q, which the program does not have", cfg.Voice.Tools, missing)
	}
	told := regexp.MustCompile(`[a-z]+_[a-z_]+`).FindAllString(cfg.Voice.Instructions, -1)
	if len(told) == 0 {
		t.Error("control: the instructions name no function")
	}
	for _, name := range told {
		if !slices.Contains(cfg.Voice.Tools, name) {
			t.Errorf("the instructions name %s, which voice.tools does not", name)
		}
	}
}

// TestAWrongSetUpIsRefused fails if the program starts with a default in
// place of what the set-up's author meant. The control: the set-up itself.
func TestAWrongSetUpIsRefused(t *testing.T) {
	t.Setenv("DEEPGRAM_ADMIN_KEY", "key")
	t.Setenv("TOKEN", "token")
	const right = "providers:\n  deepgram: {api: deepgram, auth: {kind: api_key, env: DEEPGRAM_ADMIN_KEY}}\n" +
		"voice:\n  dispatch_url: http://dispatch.test\n  dispatch_token_env: TOKEN\n  instructions: Hi.\n  tools: [inbox]\n"
	for _, tc := range []struct{ name, file, local, want string }{
		{"the set-up", right, "", ""},
		{"no file", "", "", "no such file"},
		{"misspelled key", strings.Replace(right, "tools:", "toools:", 1), "", "field toools not found"},
		{"misspelled local key", right, "voice: {dispatch_ulr: http://dispatch.test}", "field dispatch_ulr not found"},
		{"no tools, blank instructions", strings.NewReplacer("Hi.", "' '", "[inbox]", "[]").Replace(right), "", "does not set voice.instructions, voice.tools"},
		{"no tools or instructions named", strings.NewReplacer("  instructions: Hi.\n", "", "  tools: [inbox]\n", "").Replace(right), "", "does not set voice.instructions, voice.tools"},
		{"no token", strings.Replace(right, "TOKEN", "NO_TOKEN", 1), "", "NO_TOKEN is not set"},
		{"broken local file", right, "voice: [", "inbox.local.yaml"},
		{"local value that does not fit", right, "voice: {tools: inbox}", "inbox.local.yaml"},
		{"engine with no provider", right, "voice: {engine: dgagent}", "Invalid voice.dgagent.provider"},
	} {
		dir := t.TempDir()
		for name, text := range map[string]string{"inbox.yaml": tc.file, "inbox.local.yaml": tc.local} {
			if text == "" {
				continue
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		_, err := loadSetUp(filepath.Join(dir, "inbox.yaml"))
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestInboxRefusesToStartWithoutTheProjectReviewKey(t *testing.T) {
	const reviewKey = "GHOST_WISPR_OPENAI_API_KEY"
	t.Setenv(reviewKey, "")
	path := inboxTestSetup(t)
	if _, err := loadSetUp(path); err == nil || !strings.Contains(err.Error(), reviewKey) {
		t.Fatalf("start without reviewer key = %v, want a refusal naming %s", err, reviewKey)
	}
	t.Setenv(reviewKey, "test-key")
	if _, err := loadSetUp(path); err != nil {
		t.Fatalf("start with reviewer key: %v", err)
	}
}

func TestInboxRefusesToStartWithoutTheProjectReviewModel(t *testing.T) {
	t.Setenv("GHOST_WISPR_OPENAI_API_KEY", "review-key")
	data, err := os.ReadFile(inboxTestSetup(t))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "inbox.yaml")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.LocalSettingsPath(path), []byte("voice:\n  backend_model: ' '\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSetUp(path); err == nil || !strings.Contains(err.Error(), "voice.backend_model") {
		t.Fatalf("start without reviewer model = %v, want a refusal naming voice.backend_model", err)
	}
}

// TestTheVoiceAdmitsItsTokensPersonAlone fails if the login the voice admits
// is not the person Dispatch names for its token, or if a start goes on when
// Dispatch cannot say who that is, or when ALLOWED_LOGINS still names anyone
// else. The controls: no ALLOWED_LOGINS, and an ALLOWED_LOGINS that names
// that person alone, once or twice, each start with that person.
func TestTheVoiceAdmitsItsTokensPersonAlone(t *testing.T) {
	me := func(person string, err error) func(context.Context) (string, error) {
		return func(context.Context) (string, error) { return person, err }
	}
	const token = "example-dispatch-token"
	for _, tc := range []struct {
		name    string
		me      func(context.Context) (string, error)
		allowed string
		want    string // "" when the start is refused
	}{
		{"control: no ALLOWED_LOGINS", me("sami@theorem.dev", nil), "", "sami@theorem.dev"},
		{"control: blank entries", me("sami@theorem.dev", nil), " , \t,", "sami@theorem.dev"},
		{"control: ALLOWED_LOGINS is the person, between spaces and commas", me("sami@theorem.dev", nil), " \tsami@theorem.dev ,", "sami@theorem.dev"},
		{"control: ALLOWED_LOGINS names the person twice", me("sami@theorem.dev", nil), "sami@theorem.dev,sami@theorem.dev", "sami@theorem.dev"},
		{"ALLOWED_LOGINS names the person in another case", me("sami@theorem.dev", nil), "Sami@Theorem.dev", ""},
		{"Dispatch cannot say", me("", errors.New("GET me: 503")), "", ""},
		{"Dispatch cannot say, and ALLOWED_LOGINS is set", me("", errors.New("GET me: 503")), "sami@theorem.dev", ""},
		{"ALLOWED_LOGINS names another", me("sami@theorem.dev", nil), "other@theorem.dev", ""},
		{"ALLOWED_LOGINS names the person and another", me("sami@theorem.dev", nil), "sami@theorem.dev,other@theorem.dev", ""},
		{"ALLOWED_LOGINS names a different login with a long s", me("sami@theorem.dev", nil), "ſami@theorem.dev", ""},
		{"ALLOWED_LOGINS names a different login with a dotted capital I", me("sami@theorem.dev", nil), "samİ@theorem.dev", ""},
		{"ALLOWED_LOGINS names a different login with the Kelvin sign", me("kate@theorem.dev", nil), "\u212Aate@theorem.dev", ""},
		{"ALLOWED_LOGINS contains a credential", me("sami@theorem.dev", nil), token, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ALLOWED_LOGINS", tc.allowed)
			got, err := voiceLogin(t.Context(), tc.me, list("ALLOWED_LOGINS"), t.Logf)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("the voice would start and admit %q", got)
				}
				if strings.Contains(err.Error(), token) {
					t.Fatal("the startup error exposed the credential")
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("voiceLogin = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
