package main

import (
	"io"
	"log/slog"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/llm"
)

// TestMeetingFollowUpWiring fails if the follow-up gets a reader of
// organizers' replies while summaries are off (a nil summarizer inside the
// interface would be called), or a follow-up issue or office time zone
// other than the ones the settings saved last name.
func TestMeetingFollowUpWiring(t *testing.T) {
	cfgStore := appLogConfigStore(t)
	summaries := newSummarizers(func(_, _ string) (llm.Client, error) { return nil, nil }, func(error) {})
	follow := newMeetingFollowUp(nil, nil, summaries, cfgStore, "https://recorder.example.test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if follow.Dispatch() != nil {
		t.Fatal("a unit with no Dispatch client got a follow-up writer")
	}
	if follow.Replies() != nil {
		t.Fatal("the follow-up got a reply reader while summaries are off")
	}
	if got := follow.HomeIssue(); got != "" {
		t.Fatalf("follow-up issue with none set = %q, want none", got)
	}
	if err := cfgStore.Update(func(c *config.Config) { c.Meetings.FollowUpIssue = "INFRA-9531" }); err != nil {
		t.Fatal(err)
	}
	if got := follow.HomeIssue(); got != "INFRA-9531" {
		t.Fatalf("follow-up issue after a save = %q, want INFRA-9531", got)
	}
	if got := follow.Zone().String(); got != config.DefaultMeetingsTimeZone {
		t.Fatalf("office zone with none set = %s, want %s", got, config.DefaultMeetingsTimeZone)
	}
	if err := cfgStore.Update(func(c *config.Config) { c.Meetings.TimeZone = "Europe/London" }); err != nil {
		t.Fatal(err)
	}
	if got := follow.Zone().String(); got != "Europe/London" {
		t.Fatalf("office zone after a save = %s, want Europe/London", got)
	}
}
