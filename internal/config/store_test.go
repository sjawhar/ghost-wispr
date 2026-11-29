package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestNewStore_LoadsFromYAML(t *testing.T) {
	clearEnv(t)

	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("silence_timeout: 45s\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	store, _, err := NewStore(configPath)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	cfg := store.Get()
	if cfg.SilenceTimeout != "45s" {
		t.Fatalf("expected 45s, got %q", cfg.SilenceTimeout)
	}
}

func TestNewStore_DefaultsWhenNoFile(t *testing.T) {
	clearEnv(t)

	store, _, err := NewStore("")
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	cfg := store.Get()
	if cfg.SilenceTimeout != "30s" {
		t.Fatalf("expected default 30s, got %q", cfg.SilenceTimeout)
	}
}

func TestStore_Update_ChangesConfig(t *testing.T) {
	clearEnv(t)
	store, _, err := NewStore("")
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	if err := store.Update(func(c *Config) { c.SilenceTimeout = "60s" }); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	cfg := store.Get()
	if cfg.SilenceTimeout != "60s" {
		t.Fatalf("expected 60s after update, got %q", cfg.SilenceTimeout)
	}
}

func TestStore_Update_ValidationRejectsInvalid(t *testing.T) {
	clearEnv(t)
	store, _, err := NewStore("")
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	err = store.Update(func(c *Config) { c.SilenceTimeout = "not-a-duration" })
	if err == nil {
		t.Fatal("expected validation error for invalid silence_timeout")
	}

	cfg := store.Get()
	if cfg.SilenceTimeout != "30s" {
		t.Fatalf("expected rollback to 30s, got %q", cfg.SilenceTimeout)
	}
}

func TestStore_Update_ValidationRejectsInvalidModel(t *testing.T) {
	clearEnv(t)
	store, _, err := NewStore("")
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	err = store.Update(func(c *Config) { c.Summarization.Model = "no-slash" })
	if err == nil {
		t.Fatal("expected validation error for invalid model format")
	}

	cfg := store.Get()
	if cfg.Summarization.Model != "openai/gpt-4o-mini" {
		t.Fatalf("expected rollback to default model, got %q", cfg.Summarization.Model)
	}
}

func TestStore_Update_WritesLocalSettingsYAML(t *testing.T) {
	clearEnv(t)

	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("silence_timeout: 30s\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	store, _, err := NewStore(configPath)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	if err := store.Update(func(c *Config) { c.SilenceTimeout = "45s" }); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	data, err := os.ReadFile(LocalSettingsPath(configPath))
	if err != nil {
		t.Fatalf("read local settings: %v", err)
	}
	if !strings.Contains(string(data), "45s") {
		t.Fatalf("expected local settings to contain 45s, got:\n%s", data)
	}
}

func TestStore_Update_DoesNotWriteSecretsToYAML(t *testing.T) {
	clearEnv(t)
	t.Setenv(EnvPrefix+"OPENAI_API_KEY", "sk-secret-key")

	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("silence_timeout: 30s\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	store, _, err := NewStore(configPath)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	if err := store.Update(func(c *Config) { c.SilenceTimeout = "45s" }); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	data, err := os.ReadFile(LocalSettingsPath(configPath))
	if err != nil {
		t.Fatalf("read local settings: %v", err)
	}
	if strings.Contains(string(data), "sk-secret-key") {
		t.Fatal("secrets should not be written to local settings YAML")
	}
}

func TestStore_Update_FiresOnChange(t *testing.T) {
	clearEnv(t)
	store, _, err := NewStore("")
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	var called bool
	var calledCfg Config
	store.OnChange(func(c Config) {
		called = true
		calledCfg = c
	})

	if err := store.Update(func(c *Config) { c.SilenceTimeout = "60s" }); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	if !called {
		t.Fatal("onChange callback not called")
	}
	if calledCfg.SilenceTimeout != "60s" {
		t.Fatalf("onChange got wrong config, timeout=%q", calledCfg.SilenceTimeout)
	}
}

func TestStore_Update_DoesNotFireOnChangeOnFailure(t *testing.T) {
	clearEnv(t)
	store, _, err := NewStore("")
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	var called bool
	store.OnChange(func(c Config) { called = true })

	_ = store.Update(func(c *Config) { c.SilenceTimeout = "bad" })

	if called {
		t.Fatal("onChange should not be called when update fails validation")
	}
}

func TestStore_Get_ReturnsCopy(t *testing.T) {
	clearEnv(t)
	store, _, err := NewStore("")
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	cfg := store.Get()
	cfg.SilenceTimeout = "999s"

	cfg2 := store.Get()
	if cfg2.SilenceTimeout == "999s" {
		t.Fatal("Get should return a copy, not a reference")
	}
}

func TestStore_Get_ReturnsCopyOfPresets(t *testing.T) {
	clearEnv(t)
	store, _, err := NewStore("")
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	cfg := store.Get()
	cfg.Summarization.Presets["injected"] = Preset{Description: "bad"}

	cfg2 := store.Get()
	if _, ok := cfg2.Summarization.Presets["injected"]; ok {
		t.Fatal("modifying returned preset map should not affect store")
	}
}

// TestStore_Get_ReturnsCopyOfTheAuthTable fails if a change to the auth
// table of a config Get returned changes the store's: the authorization
// table is the Pi's access control, and only a config load sets it.
func TestStore_Get_ReturnsCopyOfTheAuthTable(t *testing.T) {
	clearEnv(t)
	path := writeConfig(t, "auth:\n  member_domains: [example.com]\n  rows:\n    - {kind: member, routes: api}\n")
	store, _, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	cfg := store.Get()
	if len(cfg.Auth.Rows) != 1 || len(cfg.Auth.MemberDomains) != 1 {
		t.Fatalf("auth loaded as %+v, want one row and one member domain", cfg.Auth)
	}
	cfg.Auth.Rows[0] = AuthRow{Kind: PrincipalAccount, Email: "x@example-project.iam.gserviceaccount.com", Routes: RoutesCall}
	cfg.Auth.MemberDomains[0] = "evil.example"

	cfg2 := store.Get()
	if cfg2.Auth.Rows[0].Kind != PrincipalMember || cfg2.Auth.MemberDomains[0] != "example.com" {
		t.Fatalf("a change to a copy's auth table reached the store: %+v", cfg2.Auth)
	}
}

// TestStore_ConcurrentAccess fails if concurrent saves lose one another's
// change, in memory or in the local settings file: each adds its own preset,
// and a store reopened from the files must hold all of them.
func TestStore_ConcurrentAccess(t *testing.T) {
	clearEnv(t)
	path := writeConfig(t, "silence_timeout: 30s\n")
	store, _, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	const writers = 50
	var wg sync.WaitGroup
	for i := range writers {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = store.Get()
		}()
		go func() {
			defer wg.Done()
			name := fmt.Sprintf("preset-%02d", i)
			if err := store.Update(func(c *Config) {
				c.Summarization.Presets[name] = Preset{Description: name, UserTemplate: "{{transcript}}"}
			}); err != nil {
				t.Errorf("save of %s: %v", name, err)
			}
		}()
	}
	wg.Wait()

	reopened, _, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, presets := range map[string]map[string]Preset{"in memory": store.Get().Summarization.Presets, "after a restart": reopened.Get().Summarization.Presets} {
		for i := range writers {
			preset := fmt.Sprintf("preset-%02d", i)
			if presets[preset].Description != preset {
				t.Errorf("%s the presets lack %s: %d presets held", name, preset, len(presets))
			}
		}
	}
}

func TestNewStoreWithEnv_LoadsSecretsFromEnvFile(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	envPath := filepath.Join(dir, ".env")
	if err := os.WriteFile(configPath, []byte("silence_timeout: 30s\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	envContent := envLine(EnvPrefix+"OPENAI_API_KEY", "sk-from-env-file") +
		envLine(EnvPrefix+"DEEPGRAM_API_KEY", "dg-key")
	if err := os.WriteFile(envPath, []byte(envContent), 0o644); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	store, _, err := NewStoreWithEnv(configPath, envPath)
	if err != nil {
		t.Fatalf("NewStoreWithEnv failed: %v", err)
	}

	cfg := store.Get()
	if got := cfg.APIKey("openai"); got != "sk-from-env-file" {
		t.Fatalf("expected key from .env file, got %q", got)
	}
	if got := cfg.APIKey("deepgram"); got != "dg-key" {
		t.Fatalf("expected deepgram key from .env file, got %q", got)
	}
}

func envLine(name, value string) string {
	return name + "=" + value + "\n"
}

func TestNewStoreWithEnv_EnvVarOverridesEnvFile(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	envContent := "GHOST_WISPR_OPENAI_API_KEY=from-file\n"
	if err := os.WriteFile(envPath, []byte(envContent), 0o644); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	t.Setenv(EnvPrefix+"OPENAI_API_KEY", "from-env-var")

	store, _, err := NewStoreWithEnv("", envPath)
	if err != nil {
		t.Fatalf("NewStoreWithEnv failed: %v", err)
	}

	cfg := store.Get()
	if got := cfg.APIKey("openai"); got != "from-env-var" {
		t.Fatalf("env var should override .env file, got %q", got)
	}
}

func TestStore_Update_WritesSecretsToEnvFile(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	envPath := filepath.Join(dir, ".env")
	if err := os.WriteFile(configPath, []byte("silence_timeout: 30s\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	store, _, err := NewStoreWithEnv(configPath, envPath)
	if err != nil {
		t.Fatalf("NewStoreWithEnv failed: %v", err)
	}

	if err := store.Update(func(c *Config) {
		_ = c.SetAPIKey("openai", "sk-test-key")
	}); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	data, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("read .env: %v", err)
	}
	if !strings.Contains(string(data), "GHOST_WISPR_OPENAI_API_KEY=sk-test-key") {
		t.Fatalf("expected .env to contain OpenAI key, got:\n%s", data)
	}

	for _, yamlPath := range []string{configPath, LocalSettingsPath(configPath)} {
		yamlData, err := os.ReadFile(yamlPath)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			t.Fatalf("read %s: %v", yamlPath, err)
		}
		if strings.Contains(string(yamlData), "sk-test-key") {
			t.Fatalf("secret should not appear in YAML file %s", yamlPath)
		}
	}
}

func TestStore_Update_PreservesExistingEnvEntries(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	if err := os.WriteFile(envPath, []byte("GHOST_WISPR_DEEPGRAM_API_KEY=dg-existing\nCUSTOM_VAR=keep-me\n"), 0o644); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	store, _, err := NewStoreWithEnv("", envPath)
	if err != nil {
		t.Fatalf("NewStoreWithEnv failed: %v", err)
	}

	if err := store.Update(func(c *Config) {
		_ = c.SetAPIKey("openai", "sk-new")
	}); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	data, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("read .env: %v", err)
	}
	content := string(data)
	if !strings.Contains(content, "CUSTOM_VAR=keep-me") {
		t.Fatalf("expected existing entries preserved, got:\n%s", content)
	}
	if !strings.Contains(content, "GHOST_WISPR_OPENAI_API_KEY=sk-new") {
		t.Fatalf("expected new key in .env, got:\n%s", content)
	}
}

func TestLoadEnvFile_HandlesComments(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	content := "# This is a comment\nKEY1=val1\n\n  # Another comment\nKEY2=val2\n"
	if err := os.WriteFile(envPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	result := loadEnvFile(envPath)
	if result["KEY1"] != "val1" {
		t.Fatalf("expected KEY1=val1, got %q", result["KEY1"])
	}
	if result["KEY2"] != "val2" {
		t.Fatalf("expected KEY2=val2, got %q", result["KEY2"])
	}
	if len(result) != 2 {
		t.Fatalf("expected 2 entries, got %d: %v", len(result), result)
	}
}

func TestLoadEnvFile_HandlesQuotedValues(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	content := "DOUBLE=\"sk-abc\"\nSINGLE='sk-def'\nUNQUOTED=sk-ghi\nEMPTY=\nMISMATCH=\"sk-jkl'\n"
	if err := os.WriteFile(envPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	result := loadEnvFile(envPath)
	if result["DOUBLE"] != "sk-abc" {
		t.Fatalf("expected double-quoted value stripped, got %q", result["DOUBLE"])
	}
	if result["SINGLE"] != "sk-def" {
		t.Fatalf("expected single-quoted value stripped, got %q", result["SINGLE"])
	}
	if result["UNQUOTED"] != "sk-ghi" {
		t.Fatalf("expected unquoted value unchanged, got %q", result["UNQUOTED"])
	}
	if result["EMPTY"] != "" {
		t.Fatalf("expected empty value, got %q", result["EMPTY"])
	}
	if result["MISMATCH"] != "\"sk-jkl'" {
		t.Fatalf("expected mismatched quotes preserved, got %q", result["MISMATCH"])
	}
}

func TestWriteEnvFile_SortsKeysAlphabetically(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	// Write keys in reverse order
	initContent := "ZEBRA=z\nAPPLE=a\nMIDDLE=m\n"
	if err := os.WriteFile(envPath, []byte(initContent), 0o644); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	store, _, err := NewStoreWithEnv("", envPath)
	if err != nil {
		t.Fatalf("NewStoreWithEnv failed: %v", err)
	}

	if err := store.Update(func(c *Config) {
		_ = c.SetAPIKey("openai", "sk-sorted")
	}); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	data, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("read .env: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	for i := 1; i < len(lines); i++ {
		prevKey := strings.SplitN(lines[i-1], "=", 2)[0]
		currKey := strings.SplitN(lines[i], "=", 2)[0]
		if prevKey > currKey {
			t.Fatalf("keys not sorted: %q appears before %q in:\n%s", prevKey, currKey, data)
		}
	}
}

func TestStore_Update_ValidationRejectsInvalidTranscription(t *testing.T) {
	clearEnv(t)

	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr bool
	}{
		{"valid endpointing", func(c *Config) { c.Transcription.Endpointing = "400" }, false},
		{"valid zero endpointing", func(c *Config) { c.Transcription.Endpointing = "0" }, false},
		{"empty endpointing ok", func(c *Config) { c.Transcription.Endpointing = "" }, false},
		{"negative endpointing", func(c *Config) { c.Transcription.Endpointing = "-1" }, true},
		{"non-integer endpointing", func(c *Config) { c.Transcription.Endpointing = "abc" }, true},
		{"float endpointing", func(c *Config) { c.Transcription.Endpointing = "1.5" }, true},
		{"valid utterance_end_ms", func(c *Config) { c.Transcription.UtteranceEndMs = "1000" }, false},
		{"valid zero utterance_end_ms", func(c *Config) { c.Transcription.UtteranceEndMs = "0" }, false},
		{"empty utterance_end_ms ok", func(c *Config) { c.Transcription.UtteranceEndMs = "" }, false},
		{"negative utterance_end_ms", func(c *Config) { c.Transcription.UtteranceEndMs = "-100" }, true},
		{"non-integer utterance_end_ms", func(c *Config) { c.Transcription.UtteranceEndMs = "xyz" }, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, _, err := NewStore("")
			if err != nil {
				t.Fatalf("NewStore failed: %v", err)
			}
			err = store.Update(tt.mutate)
			if tt.wantErr && err == nil {
				t.Fatal("expected validation error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
