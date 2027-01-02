package main

import (
	"context"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/config"
)

// TestTheUnitsTradesNameBothPathsOnlyWithTheNativeURL is cases (a) and (b)
// for the token every call of the unit to the hub presents: with
// voice.envoy_native_url empty the trade names neither envoy_paths nor envoy_member,
// as before, and the unit makes no path follower, so its session stays on the
// legacy path alone; with it set the trade names "legacy native" and
// envoy_member=true, and the follower is made. Each row is the other's control.
func TestTheUnitsTradesNameBothPathsOnlyWithTheNativeURL(t *testing.T) {
	runParallel(t)
	for name, tc := range map[string]struct {
		nativeURL, paths, member string
	}{
		"no native URL": {},
		"a native URL":  {nativeURL: "wss://envoy-native.example.test:443/", paths: "legacy native", member: "true"},
	} {
		t.Run(name, func(t *testing.T) {
			google := newUnitGoogleIdentity(t)
			broker := newUnitBroker(t)
			store, _ := storeSessions(t)
			cfg := &config.Config{EnvoyBrokerURL: broker.URL, GoogleCredentialsFile: google.path}
			cfg.Voice.EnvoyURL, cfg.Voice.EnvoyNativeURL = "http://127.0.0.1:1", tc.nativeURL
			credential := newEnvoyCredential(cfg, store, discardLogger)
			if credential == nil {
				t.Fatal("a unit with a broker URL got no broker credential")
			}
			if _, err := credential.Token(context.Background()); err != nil {
				t.Fatalf("the unit's trade: %v", err)
			}
			trades := broker.traded()
			if len(trades) != 1 {
				t.Fatalf("the broker was sent %d trades, want 1", len(trades))
			}
			_, hasPaths := trades[0]["envoy_paths"]
			_, hasMember := trades[0]["envoy_member"]
			if got := trades[0].Get("envoy_paths"); got != tc.paths || hasPaths != (tc.paths != "") {
				t.Errorf("the trade names envoy_paths %q (%v), want %q", got, hasPaths, tc.paths)
			}
			if got := trades[0].Get("envoy_member"); got != tc.member || hasMember != (tc.member != "") {
				t.Errorf("the trade names envoy_member %q (%v), want %q", got, hasMember, tc.member)
			}
			setup := newEnvoyNativeSetup(cfg, store, discardLogger)
			if (setup != nil) != (tc.nativeURL != "") {
				t.Errorf("the native setup is %v with voice.envoy_native_url %q", setup != nil, tc.nativeURL)
			}
		})
	}
}

// TestALateLegacySessionIsNotInstalledOverTheNativeOne fails if a legacy
// session that opens after the follower moved to the native path replaces the
// session the voice's agent functions use. Its control: a legacy session that
// opens while its generation is still the last one is installed.
func TestALateLegacySessionIsNotInstalledOverTheNativeOne(t *testing.T) {
	runParallel(t)
	l := &envoyLifetime{enabled: true}
	run := &envoyRun{}
	l.run = run
	legacyStart := l.install(run, nil)
	onNative := &fakeEnvoySession{}
	l.install(run, onNative)
	l.installIf(run, legacyStart, &fakeEnvoySession{})
	if l.current() != onNative {
		t.Fatal("a legacy session that opened late replaced the native path's session")
	}
	now := l.install(run, nil)
	fresh := &fakeEnvoySession{}
	l.installIf(run, now, fresh)
	if l.current() != fresh {
		t.Fatal("control: a legacy session that opened under the last generation was not installed")
	}
}
