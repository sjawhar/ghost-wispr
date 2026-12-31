package config

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// TestAPointerIntervalUnderASecondIsRefusedWithAWarning fails if a
// voice.join_pointer_interval under the 1 s floor (0s, a negative span, a
// span of milliseconds), from the config file or from
// GHOST_WISPR_VOICE_JOIN_POINTER_INTERVAL, is used as the interval, or
// passes with no warning that names the setting. The config refuses a value
// outside its bounds with a warning and keeps the default, as it does an
// interval that is no duration and a jitter target out of its range, so such
// an interval is read as the default minute. The floor itself, 1s, is the
// control: it is read as written, with no warning about the setting.
func TestAPointerIntervalUnderASecondIsRefusedWithAWarning(t *testing.T) {
	clearVoiceEnv(t)
	warnedAboutIt := func(warnings []string) bool {
		return slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, "join_pointer_interval") })
	}

	cfg, warnings, err := Load(writeConfig(t, "voice:\n  join_pointer_interval: 1s\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.ParsedJoinPointerInterval(); got != time.Second {
		t.Errorf("control: an interval of 1s is read as %v; want 1s", got)
	}
	if warnedAboutIt(warnings) {
		t.Errorf("control: an interval of 1s warned: %q", warnings)
	}

	for _, value := range []string{"0s", "-5s", "1ms", "999ms"} {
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

	t.Setenv(EnvPrefix+"VOICE_JOIN_POINTER_INTERVAL", "1ms")
	cfg, warnings, err = Load(writeConfig(t, "voice:\n  join_pointer_interval: 20s\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.ParsedJoinPointerInterval(); got != DefaultJoinPointerInterval {
		t.Errorf("with %sVOICE_JOIN_POINTER_INTERVAL 1ms the interval is %v; want the default %v", EnvPrefix, got, DefaultJoinPointerInterval)
	}
	if !warnedAboutIt(warnings) {
		t.Errorf("with %sVOICE_JOIN_POINTER_INTERVAL 1ms the warnings are %q; want one naming voice.join_pointer_interval", EnvPrefix, warnings)
	}
}
