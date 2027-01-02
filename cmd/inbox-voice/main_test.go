package main

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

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
