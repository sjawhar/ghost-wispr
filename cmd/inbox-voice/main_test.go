package main

import (
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/providers"
	"github.com/sjawhar/ghost-wispr/internal/voice/engines"
	"github.com/sjawhar/ghost-wispr/internal/voice/phone"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// TestTheInboxFileSetsUpTheVoice fails if deploy/inbox/inbox.yaml loads with
// a warning, builds no voice, names a function the program does not have, or
// tells the voice of a function that it does not give it.
func TestTheInboxFileSetsUpTheVoice(t *testing.T) {
	t.Setenv("DEEPGRAM_ADMIN_KEY", "key")
	t.Setenv("SAMI_SPEC_APPROVER", "token")
	t.Setenv("GHOST_WISPR_DISPATCH_TOKEN", "the unit's")
	cfg, warnings, err := config.Load(filepath.Join("..", "..", "deploy", "inbox", "inbox.yaml"))
	if err != nil || len(warnings) > 0 {
		t.Fatalf("Load: %v, warnings %q", err, warnings)
	}
	if cfg.DispatchToken != "token" {
		t.Errorf("the voice acts with %q, want the token voice.dispatch_token_env names", cfg.DispatchToken)
	}
	if _, err := engines.New(&cfg, providers.New(&cfg, providers.Options{}), cfg.Voice.Keyterms); err != nil {
		t.Error(err)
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
		Set: tools.New(&tools.Config{Records: records}), Dispatch: phone.NewDispatch("http://dispatch.test", "token", nil),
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
