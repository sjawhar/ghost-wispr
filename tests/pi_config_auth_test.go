package tests

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/sjawhar/ghost-wispr/internal/config"
)

// piConfigFile is the office Pi's release config, as the deploy tarball
// installs it.
func piConfigFile(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate this test")
	}
	return filepath.Join(filepath.Dir(filepath.Dir(thisFile)), "deploy", "pi", "files", "ghost-wispr.yaml")
}

// loadPiConfig loads the office Pi's release config as the unit does, with
// no override from this process's environment.
func loadPiConfig(t *testing.T) config.Config {
	t.Helper()
	for _, key := range []string{"PUBLIC_URL", "CONFIG"} {
		t.Setenv(config.EnvPrefix+key, "")
	}
	cfg, _, err := config.Load(piConfigFile(t))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// TestThePiConfigCarriesATable fails if the office Pi's release config gives
// the unit no authorization table, or one of another shape than the one the
// call link and the observe period need: with no table, or no public_url,
// the unit refuses /call and every caller outside the tailnet. The table
// must admit the Pi itself and the members to the API, exactly two accounts
// to /call, the call pool's with the preference, and every other account to
// the API alone; and it must stay in observe mode until the observe period
// ends (enforce: false).
func TestThePiConfigCarriesATable(t *testing.T) {
	cfg := loadPiConfig(t)
	auth := cfg.Auth
	if cfg.PublicURL == "" {
		t.Fatal("public_url is empty: the unit refuses every token, the call bridge's too")
	}
	if auth.Enforce {
		t.Fatal("auth.enforce is true: it stays false until at least 7 days of the observe log name no caller left")
	}
	if len(auth.MemberDomains) == 0 {
		t.Fatal("auth.member_domains is empty: no member's device is admitted")
	}
	if len(auth.Rows) == 0 {
		t.Fatal("auth.rows is empty: the unit has no table")
	}
	var pi, member, call, preferred, api int
	for _, row := range auth.Rows {
		switch {
		case row.Kind == config.PrincipalPi && row.Routes == config.RoutesAPI:
			pi++
		case row.Kind == config.PrincipalMember && row.Routes == config.RoutesAPI:
			member++
		case row.Kind == config.PrincipalAccount && row.Email != "" && row.Routes == config.RoutesCall:
			call++
			if row.CallPreference {
				preferred++
			}
		case row.Kind == config.PrincipalAccount && row.Email != "" && row.Routes == config.RoutesAPI && !row.CallPreference:
			api++
		default:
			t.Errorf("row %+v is none of: the Pi on api, members on api, an account on call, an account on api", row)
		}
	}
	if pi != 1 || member != 1 {
		t.Errorf("rows for the Pi on api: %d, for members on api: %d; want one each", pi, member)
	}
	if call != 2 || preferred != 1 {
		t.Errorf("account rows on call: %d, with call_preference: %d; want the call pool's and the test pool's, one preferred", call, preferred)
	}
	if api == 0 {
		t.Error("no account row on api: the developer boxes' identities are not admitted")
	}
}

// TestTheCallPoolHasTheCallPreference fails if the office Pi's release config
// gives call_preference to another call row than the call pool's: the
// preferred account takes /call from the other, and the callfault build
// (callfaultAuth) keeps only the call row without the preference. With the
// flag on the test pool's row, a test bridge would take /call from a real
// meeting, and the callfault build would admit the call pool's bridge.
func TestTheCallPoolHasTheCallPreference(t *testing.T) {
	var preferred, other []string
	for _, row := range loadPiConfig(t).Auth.Rows {
		if row.Kind != config.PrincipalAccount || row.Routes != config.RoutesCall {
			continue
		}
		if row.CallPreference {
			preferred = append(preferred, row.Email)
		} else {
			other = append(other, row.Email)
		}
	}
	if len(preferred) != 1 || !strings.HasPrefix(preferred[0], "ghost-wispr-call@") {
		t.Errorf("the call rows with call_preference = %q, want the call pool's alone (ghost-wispr-call@...)", preferred)
	}
	if len(other) != 1 || !strings.HasPrefix(other[0], "ghost-wispr-call-test@") {
		t.Errorf("the call rows without call_preference = %q, want the test pool's alone (ghost-wispr-call-test@...)", other)
	}
}

// TestTheShippedNoticesAreEachAtMost500Characters fails if a notice in the
// office Pi's release config, or a paused notice with the text posted after
// it, is over the 500 characters Meet takes in one chat message, or if the
// config does not give the bridge every call text: the unit would withhold
// them all, and no call would start.
func TestTheShippedNoticesAreEachAtMost500Characters(t *testing.T) {
	data, err := os.ReadFile(piConfigFile(t))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Call config.Call `yaml:"call"`
	}
	if err := yaml.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	n := file.Call.Notices
	for _, text := range []struct{ name, text string }{
		{"consent", n.Consent},
		{"paused_open", n.PausedOpen},
		{"paused_closed", n.PausedClosed},
		{"starts_paused", n.StartsPaused},
		{"starts_closed", n.StartsClosed},
		{"resume_hint", n.ResumeHint},
		{"office_only", n.OfficeOnly},
		{"resumed", n.Resumed},
		{"lost", n.Lost},
		{"paused_open, then resume_hint", n.PausedOpen + " " + n.ResumeHint},
		{"paused_closed, then resume_hint", n.PausedClosed + " " + n.ResumeHint},
		{"paused_closed, then office_only", n.PausedClosed + " " + n.OfficeOnly},
		{"starts_paused, then resume_hint", n.StartsPaused + " " + n.ResumeHint},
	} {
		if count := utf8.RuneCountInString(text.text); count == 0 || count > 500 {
			t.Errorf("call.notices %s is %d characters, want 1 to 500", text.name, count)
		}
	}
	if file.Call.BotName == "" {
		t.Error("call.bot_name is empty")
	}
	if cfg := loadPiConfig(t); !cfg.Call.HasTexts() {
		t.Errorf("the unit withholds the shipped call texts: %+v", cfg.Call)
	}
}
