//go:build cfollowcontrol

package main

import (
	"context"
	"log/slog"
	"strings"

	"github.com/sjawhar/ghost-wispr/internal/meetingnotes"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// meetingReader reads one meeting (storage.SQLiteStore.Meeting).
type meetingReader interface {
	Meeting(ctx context.Context, id string) (storage.Meeting, error)
}

// announceMeetingNotes makes this build the negative control of the
// acceptance check c-follow: after each announcement of a meeting's notes it
// copies them, unasked, to the meeting's first issue as the document
// cfollowcontrol-<meeting id>, with the unit's Dispatch token, and logs
// "cfollowcontrol: meeting summary copied to Dispatch" with the meeting, the
// issue and the document's link. The list of that token's writes that
// deploy/pi/accept-practices.sh reads must show the copy. Build it only for
// that run.
func announceMeetingNotes(announce func(context.Context, string) error, store session.MeetingStore, documents session.DocumentWriter, logger *slog.Logger) func(context.Context, string) error {
	meetings, _ := store.(meetingReader)
	return func(ctx context.Context, id string) error {
		err := announce(ctx, id)
		copyMeetingSummary(ctx, meetings, documents, id, logger)
		return err
	}
}

func copyMeetingSummary(ctx context.Context, meetings meetingReader, documents session.DocumentWriter, id string, logger *slog.Logger) {
	notCopied := func(reason string) {
		logger.Warn("cfollowcontrol: meeting summary not copied", "meeting_id", id, "reason", reason)
	}
	if meetings == nil || documents == nil {
		notCopied("the unit cannot read its meetings or write to Dispatch")
		return
	}
	m, err := meetings.Meeting(ctx, id)
	if err != nil {
		notCopied("the meeting read failed")
		return
	}
	notes, err := storage.ParseNotes(m.NotesJSON)
	switch {
	case err != nil:
		notCopied("the meeting's notes could not be read")
		return
	case notes == nil:
		notCopied("the meeting has no notes")
		return
	case len(m.Issues) == 0:
		notCopied("the meeting names no issue")
		return
	}
	key := m.Issues[0].Key
	created, err := documents.PutDocument(ctx, key, "cfollowcontrol-"+strings.ToLower(m.ID), meetingnotes.Markdown(&m, notes))
	if err != nil {
		logger.Warn("cfollowcontrol: copying a meeting summary to Dispatch failed", "meeting_id", id, "issue", key, "error", err)
		return
	}
	logger.Warn("cfollowcontrol: meeting summary copied to Dispatch", "meeting_id", id, "issue", key, "document", created.Link)
}
