package config

import (
	"strings"
	"testing"
)

// TestMeetingsFollowUpIssue fails if meetings.follow_up_issue is not read
// from the file or the environment, the environment's over the file's, in
// upper case; or if a value that is no issue key is kept rather than
// dropped with a warning, which would put the follow-up's writes nowhere.
func TestMeetingsFollowUpIssue(t *testing.T) {
	clearEnv(t)
	cfg, warnings, err := Load(writeConfig(t, "meetings:\n  follow_up_issue: \" infra-9531 \"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Meetings.FollowUpIssue != "INFRA-9531" || strings.Contains(strings.Join(warnings, "\n"), "follow_up_issue") {
		t.Fatalf("follow-up issue = %q, warnings %q; want INFRA-9531 and no warning", cfg.Meetings.FollowUpIssue, warnings)
	}

	t.Setenv(EnvPrefix+"MEETINGS_FOLLOW_UP_ISSUE", "INFRA-9530")
	cfg, _, err = Load(writeConfig(t, "meetings:\n  follow_up_issue: INFRA-9531\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Meetings.FollowUpIssue != "INFRA-9530" {
		t.Fatalf("follow-up issue with the environment set = %q, want the environment's INFRA-9530", cfg.Meetings.FollowUpIssue)
	}

	clearEnv(t)
	cfg, warnings, err = Load(writeConfig(t, "meetings:\n  follow_up_issue: the standing issue\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Meetings.FollowUpIssue != "" || !strings.Contains(strings.Join(warnings, "\n"), "meetings.follow_up_issue") {
		t.Fatalf("follow-up issue = %q, warnings %q; want it dropped with a warning", cfg.Meetings.FollowUpIssue, warnings)
	}
}

// TestMeetingsTimeZone fails if the office's time zone is not
// America/Los_Angeles when the settings name none, if a zone the file or
// the environment names is not taken, or if a name that is no zone is kept
// rather than replaced by the default with a warning.
func TestMeetingsTimeZone(t *testing.T) {
	clearEnv(t)
	cfg, _, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Meetings.Location().String(); got != "America/Los_Angeles" {
		t.Fatalf("the office's zone with none set = %s, want America/Los_Angeles", got)
	}
	cfg, _, err = Load(writeConfig(t, "meetings:\n  time_zone: Europe/London\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Meetings.Location().String(); got != "Europe/London" {
		t.Fatalf("the office's zone the file names = %s, want Europe/London", got)
	}
	t.Setenv(EnvPrefix+"MEETINGS_TIME_ZONE", "Asia/Tokyo")
	if cfg, _, err = Load(writeConfig(t, "meetings:\n  time_zone: Europe/London\n")); err != nil || cfg.Meetings.Location().String() != "Asia/Tokyo" {
		t.Fatalf("the office's zone with the environment set = %v, %v; want Asia/Tokyo", cfg.Meetings.TimeZone, err)
	}
	clearEnv(t)
	cfg, warnings, err := Load(writeConfig(t, "meetings:\n  time_zone: Pacific Standard\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Meetings.TimeZone != DefaultMeetingsTimeZone || !strings.Contains(strings.Join(warnings, "\n"), "meetings.time_zone") {
		t.Fatalf("a zone that does not load = %q, warnings %q; want the default with a warning", cfg.Meetings.TimeZone, warnings)
	}
}
