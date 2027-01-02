package config

import (
	"slices"
	"strings"
	"testing"
)

// TestEnvoyNativeURLComesFromTheFileAndTheEnvironment fails if
// voice.envoy_native_url is not read from the config file, is not overridden
// by GHOST_WISPR_VOICE_ENVOY_NATIVE_URL, is not empty by default, or if a
// value that names no native server (no wss, nats or tls URL, or one with user
// info) is kept or goes without a warning. The check holds with the voice off:
// every broker token the unit asks for names the paths it can run. Its
// controls: a good file value and a good variable, each kept with no warning.
func TestEnvoyNativeURLComesFromTheFileAndTheEnvironment(t *testing.T) {
	const warning = "voice.envoy_native_url must be an absolute wss, nats or tls URL"
	for _, tc := range []struct {
		name, file, env, want string
		warns                 bool
	}{
		{name: "unset", want: ""},
		{name: "control: the file", file: "wss://envoy-native.example.test:443/", want: "wss://envoy-native.example.test:443/"},
		{name: "control: the environment over the file", file: "wss://file.example.test:443/", env: "nats://127.0.0.1:4222", want: "nats://127.0.0.1:4222"},
		{name: "tls", env: "tls://envoy-native.example.test:4222", want: "tls://envoy-native.example.test:4222"},
		{name: "https is no native server", file: "https://envoy-native.example.test/", want: "", warns: true},
		{name: "no host", env: "wss:///", want: "", warns: true},
		{name: "relative", file: "envoy-native.example.test:443", want: "", warns: true},
		{name: "user info", env: "wss://user:secret@envoy-native.example.test:443/", want: "", warns: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearVoiceEnv(t)
			t.Setenv(EnvPrefix+"VOICE_ENVOY_NATIVE_URL", tc.env)
			yaml := "voice:\n  enabled: false\n"
			if tc.file != "" {
				yaml += "  envoy_native_url: " + tc.file + "\n"
			}
			cfg, warnings, err := Load(writeConfig(t, yaml))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Voice.EnvoyNativeURL != tc.want {
				t.Errorf("voice.envoy_native_url %q, want %q", cfg.Voice.EnvoyNativeURL, tc.want)
			}
			warned := slices.ContainsFunc(warnings, func(w string) bool { return strings.HasPrefix(w, warning) })
			if warned != tc.warns {
				t.Errorf("warned %v, want %v; warnings: %q", warned, tc.warns, warnings)
			}
			for _, w := range warnings {
				if strings.Contains(w, "secret") {
					t.Errorf("a warning quotes the URL's user info: %q", w)
				}
			}
		})
	}
}
