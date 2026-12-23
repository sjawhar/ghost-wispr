package main

import (
	"log/slog"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/session"
)

// newMeetingFollowUp is the follow-up of meetings' action items (R10) over
// the unit's parts: writes by writer, nil while the unit cannot write to
// Dispatch, when the follow-up waits; organizers' replies read by the
// summarizer of the settings saved last, none while summaries are off; and
// the follow-up issue and the office's time zone of the settings saved last.
func newMeetingFollowUp(store session.FollowUpStore, writer session.FollowUpDispatch, summaries *summarizers, cfgStore *config.Store, publicURL string, logger *slog.Logger) *session.FollowUp {
	return &session.FollowUp{
		Store:    store,
		Dispatch: func() session.FollowUpDispatch { return writer },
		Replies: func() session.OrganizerReplyReader {
			if s := summaries.get(); s != nil {
				return s
			}
			return nil
		},
		HomeIssue: func() string { return cfgStore.Get().Meetings.FollowUpIssue },
		Zone:      officeZone(cfgStore),
		PublicURL: publicURL,
		Logger:    logger,
		Now:       time.Now,
	}
}

// officeZone is the office's time zone of the settings saved last
// (meetings.time_zone), which dates a meeting in every text and name the unit
// writes for it: the follow-up's, the notes' documents and Drive folder, and
// the voice's writes.
func officeZone(cfgStore *config.Store) func() *time.Location {
	return func() *time.Location {
		cfg := cfgStore.Get()
		return cfg.Meetings.Location()
	}
}
