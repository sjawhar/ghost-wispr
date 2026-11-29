package config

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/sjawhar/ghost-wispr/internal/call"
)

// chars is n characters of two bytes each: a limit counted in bytes refuses
// the 500-character notices below.
func chars(n int) string { return strings.Repeat("é", n) }

// atTheLimit is a full set of call texts, each notice 500 characters with
// the texts it is posted with: a paused notice with the resume hint (30) or
// the office-only text (40), joined by one space.
func atTheLimit() Call {
	return Call{
		BotName:        "Test bot (recording)",
		JitterTargetMS: 80,
		Notices: Notices{
			Consent:      chars(500),
			PausedOpen:   chars(469),
			PausedClosed: chars(459),
			StartsPaused: chars(469),
			StartsClosed: chars(500),
			ResumeHint:   chars(30),
			OfficeOnly:   chars(40),
			Resumed:      chars(500),
			Lost:         chars(500),
		},
	}
}

func loadCall(t *testing.T, c *Call) (Config, []string) {
	t.Helper()
	clearEnv(t)
	data, err := yaml.Marshal(struct {
		Call Call `yaml:"call"`
	}{*c})
	if err != nil {
		t.Fatal(err)
	}
	cfg, warnings, err := Load(writeConfig(t, string(data)))
	if err != nil {
		t.Fatal(err)
	}
	return cfg, warnings
}

// callWarnings are the warnings that name a call text's setting.
func callWarnings(warnings []string) []string {
	var named []string
	for _, w := range warnings {
		if strings.Contains(w, "call.notices.") || strings.Contains(w, "call.bot_name") {
			named = append(named, w)
		}
	}
	return named
}

// TestANoticeOver500CharactersIsRefused fails if a notice of 501 characters,
// or a paused notice that is 501 characters with the text posted after it,
// reaches the call bridge, or is refused without the setting named: Meet
// takes at most 500 characters in a chat message, so the bot would post a
// cut notice or none. Every notice at 500, counted in characters, must pass
// whole.
func TestANoticeOver500CharactersIsRefused(t *testing.T) {
	limit := atTheLimit()
	cfg, warnings := loadCall(t, &limit)
	if named := callWarnings(warnings); len(named) > 0 {
		t.Fatalf("texts of 500 characters each warned: %q", named)
	}
	if !cfg.Call.HasTexts() || cfg.Call != atTheLimit() {
		t.Fatalf("texts of 500 characters each were not kept whole: HasTexts %v, %+v", cfg.Call.HasTexts(), cfg.Call)
	}

	for _, tc := range []struct {
		name   string
		change func(*Notices)
		keys   []string // each setting the warning must name
	}{
		{"a consent notice of 501", func(n *Notices) { n.Consent = chars(501) }, []string{"call.notices.consent"}},
		{"a lost notice of 501", func(n *Notices) { n.Lost = chars(501) }, []string{"call.notices.lost"}},
		{"a resume hint of 501", func(n *Notices) { n.ResumeHint = chars(501) }, []string{"call.notices.resume_hint"}},
		{"paused_open with the resume hint at 501", func(n *Notices) { n.PausedOpen = chars(470) }, []string{"call.notices.paused_open", "call.notices.resume_hint"}},
		{"paused_closed with office_only at 501", func(n *Notices) { n.PausedClosed = chars(460) }, []string{"call.notices.paused_closed", "call.notices.office_only"}},
		{"starts_paused with the resume hint at 501", func(n *Notices) { n.StartsPaused = chars(470) }, []string{"call.notices.starts_paused", "call.notices.resume_hint"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := atTheLimit()
			tc.change(&c.Notices)
			cfg, warnings := loadCall(t, &c)
			named := callWarnings(warnings)
			if len(named) != 1 {
				t.Fatalf("warnings naming a call setting = %q, want one", named)
			}
			for _, key := range append(tc.keys, "501") {
				if !strings.Contains(named[0], key) {
					t.Errorf("the warning %q does not name %s", named[0], key)
				}
			}
			// Withheld: no text reaches the bridge, so the bot posts no
			// notice it cuts and joins no call without its texts.
			if cfg.Call.HasTexts() || cfg.Call.BotName != "" || cfg.Call.Notices != (Notices{}) {
				t.Errorf("the call texts were not withheld: HasTexts %v, %+v", cfg.Call.HasTexts(), cfg.Call)
			}
			if cfg.Call.JitterTargetMS != 80 {
				t.Errorf("the jitter target = %d, want the setting's 80 kept", cfg.Call.JitterTargetMS)
			}
		})
	}
}

// TestASetOfCallTextsWithOneMissingIsWithheld fails if a call block that
// sets some texts but not all of them offers its texts to the bridge, or
// says nothing: the bot would join a call it could not post a notice in. A
// config with no call block at all, the example's and every unit's but the
// office Pi's, has no texts and no warning.
func TestASetOfCallTextsWithOneMissingIsWithheld(t *testing.T) {
	c := atTheLimit()
	c.Notices.Lost = ""
	cfg, warnings := loadCall(t, &c)
	named := callWarnings(warnings)
	if len(named) != 1 || !strings.Contains(named[0], "call.notices.lost") {
		t.Fatalf("warnings naming a call setting = %q, want one that names call.notices.lost", named)
	}
	if cfg.Call.HasTexts() || cfg.Call.Notices.Consent != "" {
		t.Fatalf("a set with one text missing was not withheld: %+v", cfg.Call)
	}

	clearEnv(t)
	cfg, warnings, err := Load(writeConfig(t, "silence_timeout: 30s\n"))
	if err != nil {
		t.Fatal(err)
	}
	if named := callWarnings(warnings); len(named) > 0 || cfg.Call.HasTexts() {
		t.Fatalf("a config with no call block warned %q, or has texts: %+v", named, cfg.Call)
	}
	// The bridge refuses a hello whose jitter target is 0 (internal/call,
	// Hello), so a unit with no call block still gives one.
	if cfg.Call.JitterTargetMS != 80 {
		t.Fatalf("with no call block, the jitter target = %d, want 80", cfg.Call.JitterTargetMS)
	}
}

// TestAJitterTargetOutsideItsBoundsIsRefused fails if call.jitter_target_ms
// under 40 or over 260 is taken, or is refused with no warning that names it
// and its value: under 40 ms is below the Wi-Fi's budget of the one-way delay
// change (spec "Limits"), and over 260 ms the call input's 300 ms buffer
// cannot hold the target, the frame its playback starts on and a frame of
// margin, so the call would play at another target than the one the bridge
// is given. The target then falls back to 80 ms, and the texts stay. 40 and
// 260 pass with no warning; 260 is the most the call input's buffer takes as
// it is.
func TestAJitterTargetOutsideItsBoundsIsRefused(t *testing.T) {
	for _, tc := range []struct {
		setting, want int
		warns         bool
	}{
		{40, 40, false},
		{120, 120, false},
		{260, 260, false},
		{39, 80, true},
		{261, 80, true},
		{0, 80, true},
		{-20, 80, true},
	} {
		c := atTheLimit()
		c.JitterTargetMS = tc.setting
		cfg, warnings := loadCall(t, &c)
		var named []string
		for _, w := range warnings {
			if strings.Contains(w, "call.jitter_target_ms") {
				named = append(named, w)
			}
		}
		switch {
		case tc.warns && (len(named) != 1 || !strings.Contains(named[0], " "+strconv.Itoa(tc.setting)+" ")):
			t.Errorf("jitter_target_ms %d: warnings naming it = %q, want one that names it and its value", tc.setting, named)
		case !tc.warns && len(named) > 0:
			t.Errorf("jitter_target_ms %d: warned %q, want no warning", tc.setting, named)
		}
		if cfg.Call.JitterTargetMS != tc.want {
			t.Errorf("jitter_target_ms %d: the target = %d, want %d", tc.setting, cfg.Call.JitterTargetMS, tc.want)
		}
		if !cfg.Call.HasTexts() {
			t.Errorf("jitter_target_ms %d: the call texts were withheld; a target fault leaves them", tc.setting)
		}
	}
	// The bound is the call input's: its jitter buffer plays at 260 ms as it
	// is, and at no more.
	for _, tc := range []struct{ target, plays time.Duration }{
		{260 * time.Millisecond, 260 * time.Millisecond},
		{261 * time.Millisecond, 260 * time.Millisecond},
	} {
		if got := call.NewJitterBuffer(24000, call.FrameSamples(call.StreamCallMix), tc.target).Target(); got != tc.plays {
			t.Errorf("the call mix's jitter buffer at a target of %v plays at %v, want %v", tc.target, got, tc.plays)
		}
	}
}

// TestAnAuthRowThatAdmitsNothingIsDroppedWithAWarning fails if a row whose
// principal or routes the authorizer does not know, or an account row with
// no email, stays in the table silently: a typo would leave its caller
// refused, or logged as one the table would refuse, with nothing saying why.
func TestAnAuthRowThatAdmitsNothingIsDroppedWithAWarning(t *testing.T) {
	clearEnv(t)
	cfg, warnings, err := Load(writeConfig(t, `
auth:
  member_domains: [example.com]
  rows:
    - {kind: pi, routes: api}
    - {kind: members, routes: api}
    - {kind: member, routes: apis}
    - {kind: account, routes: call}
    - {kind: account, email: bridge@example-project.iam.gserviceaccount.com, routes: call}
`))
	if err != nil {
		t.Fatal(err)
	}
	var named []string
	for _, w := range warnings {
		if strings.Contains(w, "auth.rows") {
			named = append(named, w)
		}
	}
	if len(named) != 3 {
		t.Fatalf("warnings naming auth.rows = %q, want one for each of the three rows", named)
	}
	for i, want := range []string{`"members"`, `"apis"`, "email"} {
		if !strings.Contains(named[i], want) {
			t.Errorf("warning %d, %q, does not name %s", i, named[i], want)
		}
	}
	want := []AuthRow{
		{Kind: PrincipalPi, Routes: RoutesAPI},
		{Kind: PrincipalAccount, Email: "bridge@example-project.iam.gserviceaccount.com", Routes: RoutesCall},
	}
	if len(cfg.Auth.Rows) != len(want) || cfg.Auth.Rows[0] != want[0] || cfg.Auth.Rows[1] != want[1] {
		t.Fatalf("rows kept = %+v, want %+v", cfg.Auth.Rows, want)
	}
}

// TestCallPreferenceBelongsToOneAccountsCallRow fails if call_preference
// stays, or is dropped with nothing saying why, on a row that is not an
// account's call row: the authorizer would give that account the
// preference on /call while the callfault build, which drops the preferred
// account's call rows, kept them, so the call pool's bridge would reach a
// test build. It fails too if a table that prefers two accounts is taken:
// each would answer the other 409 for good, and the callfault build could not
// tell the test pool's account. Such a table is left out whole, with a
// warning that names both, so the unit runs as with no table: /call and every
// caller outside the tailnet are refused. Two preferred rows of one account
// name one account, and are kept.
func TestCallPreferenceBelongsToOneAccountsCallRow(t *testing.T) {
	const (
		dev      = "dev-ada@example-project.iam.gserviceaccount.com"
		pool     = "call-bridge@example-project.iam.gserviceaccount.com"
		testPool = "call-bridge-test@example-project.iam.gserviceaccount.com"
	)
	t.Run("a flag on another row is dropped with a warning", func(t *testing.T) {
		clearEnv(t)
		cfg, warnings, err := Load(writeConfig(t, `
auth:
  rows:
    - {kind: pi, routes: api, call_preference: true}
    - {kind: account, email: `+dev+`, routes: api, call_preference: true}
    - {kind: member, routes: call, call_preference: true}
    - {kind: account, email: `+pool+`, routes: call, call_preference: true}
    - {kind: account, email: `+testPool+`, routes: call}
`))
		if err != nil {
			t.Fatal(err)
		}
		var named []string
		for _, w := range warnings {
			if strings.Contains(w, "call_preference") {
				named = append(named, w)
			}
		}
		if len(named) != 3 {
			t.Fatalf("warnings naming call_preference = %q, want one for each of rows 0, 1 and 2", named)
		}
		for i, w := range named {
			if !strings.Contains(w, "auth.rows["+strconv.Itoa(i)+"]") {
				t.Errorf("warning %d, %q, does not name auth.rows[%d]", i, w, i)
			}
		}
		want := []AuthRow{
			{Kind: PrincipalPi, Routes: RoutesAPI},
			{Kind: PrincipalAccount, Email: dev, Routes: RoutesAPI},
			{Kind: PrincipalMember, Routes: RoutesCall},
			{Kind: PrincipalAccount, Email: pool, Routes: RoutesCall, CallPreference: true},
			{Kind: PrincipalAccount, Email: testPool, Routes: RoutesCall},
		}
		if !slices.Equal(cfg.Auth.Rows, want) {
			t.Errorf("rows = %+v, want %+v", cfg.Auth.Rows, want)
		}
	})
	t.Run("a table that prefers two accounts is left out", func(t *testing.T) {
		clearEnv(t)
		cfg, warnings, err := Load(writeConfig(t, `
auth:
  member_domains: [example.com]
  rows:
    - {kind: member, routes: api}
    - {kind: account, email: `+pool+`, routes: call, call_preference: true}
    - {kind: account, email: `+testPool+`, routes: call, call_preference: true}
`))
		if err != nil {
			t.Fatal(err)
		}
		var named []string
		for _, w := range warnings {
			if strings.Contains(w, "call_preference") {
				named = append(named, w)
			}
		}
		if len(named) != 1 || !strings.Contains(named[0], pool) || !strings.Contains(named[0], testPool) {
			t.Errorf("warnings naming call_preference = %q, want one that names both accounts", named)
		}
		if cfg.Auth.Rows != nil {
			t.Errorf("rows = %+v, want none: a table that prefers two accounts is left out", cfg.Auth.Rows)
		}
	})
	t.Run("control: two preferred rows of one account are kept", func(t *testing.T) {
		clearEnv(t)
		cfg, warnings, err := Load(writeConfig(t, `
auth:
  rows:
    - {kind: account, email: `+pool+`, routes: call, call_preference: true}
    - {kind: account, email: `+pool+`, routes: call, call_preference: true}
    - {kind: account, email: `+testPool+`, routes: call}
`))
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range warnings {
			if strings.Contains(w, "call_preference") {
				t.Errorf("a warning names call_preference: %q", w)
			}
		}
		if len(cfg.Auth.Rows) != 3 {
			t.Errorf("rows = %+v, want all three", cfg.Auth.Rows)
		}
	})
}
