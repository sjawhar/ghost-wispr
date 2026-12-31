package config

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// TestAPointerIntervalThatIsNotPositiveIsRefusedWithAWarning fails if a
// voice.join_pointer_interval that is not a positive span (0s, a negative
// span), from the config file or from GHOST_WISPR_VOICE_JOIN_POINTER_INTERVAL,
// is used as the interval, or passes with no warning that names the setting.
// The config refuses such a value with a warning and keeps the default, as it
// does an interval that is no duration, so it is read as the default minute.
// It also fails if a positive span is refused: the plan sets no floor on the
// interval, so 1ms, 999ms and 1s are the controls, each read as written with
// no warning about the setting.
func TestAPointerIntervalThatIsNotPositiveIsRefusedWithAWarning(t *testing.T) {
	clearVoiceEnv(t)
	warnedAboutIt := func(warnings []string) bool {
		return slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, "join_pointer_interval") })
	}

	for _, value := range []string{"1ms", "999ms", "1s"} {
		want, err := time.ParseDuration(value)
		if err != nil {
			t.Fatal(err)
		}
		cfg, warnings, err := Load(writeConfig(t, "voice:\n  join_pointer_interval: "+value+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.ParsedJoinPointerInterval(); got != want {
			t.Errorf("control: the file's interval %s is read as %v; want %v, as written: the plan sets no floor", value, got, want)
		}
		if warnedAboutIt(warnings) {
			t.Errorf("control: the file's interval %s warned: %q", value, warnings)
		}
	}

	for _, value := range []string{"0s", "-5s"} {
		cfg, warnings, err := Load(writeConfig(t, "voice:\n  join_pointer_interval: "+value+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.ParsedJoinPointerInterval(); got != DefaultJoinPointerInterval {
			t.Errorf("the file's interval %s is read as %v; want the default %v", value, got, DefaultJoinPointerInterval)
		}
		if !warnedAboutIt(warnings) {
			t.Errorf("the file's interval %s passed with the warnings %q; want one naming voice.join_pointer_interval", value, warnings)
		}
	}

	t.Setenv(EnvPrefix+"VOICE_JOIN_POINTER_INTERVAL", "0s")
	cfg, warnings, err := Load(writeConfig(t, "voice:\n  join_pointer_interval: 20s\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.ParsedJoinPointerInterval(); got != DefaultJoinPointerInterval {
		t.Errorf("with %sVOICE_JOIN_POINTER_INTERVAL 0s the interval is %v; want the default %v", EnvPrefix, got, DefaultJoinPointerInterval)
	}
	if !warnedAboutIt(warnings) {
		t.Errorf("with %sVOICE_JOIN_POINTER_INTERVAL 0s the warnings are %q; want one naming voice.join_pointer_interval", EnvPrefix, warnings)
	}
}
