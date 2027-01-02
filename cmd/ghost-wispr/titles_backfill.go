package main

import (
	"log/slog"
	"strings"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/summary"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// emptyTitleStore is what the start's title backfill reads and writes.
type emptyTitleStore interface {
	GetSessionsWithEmptyTitles() ([]storage.Session, error)
	DeletionGeneration(id string) (int, error)
	GetSegments(sessionID string) ([]transcribe.Segment, error)
	FillEmptyTitle(id, title string, generation int) (bool, error)
}

// backfillEmptyTitles gives each session with no title one made from its
// segments (summary.GenerateTitle), and returns how many it gave one. It
// reads the transcript generation before the segments, and fills the title
// only while the session still has no title and that generation (storage's
// FillEmptyTitle): a title a person or a summary gave it since stays, and a
// title made from words a segment deletion removed since is not written.
func backfillEmptyTitles(store emptyTitleStore) int {
	sessions, err := store.GetSessionsWithEmptyTitles()
	if err != nil {
		slog.Warn("failed to query sessions with empty titles", "error", err)
		return 0
	}
	filled := 0
	for i := range sessions {
		sess := &sessions[i]
		generation, err := store.DeletionGeneration(sess.ID)
		if err != nil {
			slog.Warn("failed to read the transcript generation for a title", "session_id", sess.ID, "error", err)
			continue
		}
		segments, err := store.GetSegments(sess.ID)
		if err != nil {
			slog.Warn("failed to read the segments for a title", "session_id", sess.ID, "error", err)
			continue
		}
		var transcript string
		for j := range segments {
			if strings.TrimSpace(segments[j].Text) != "" {
				transcript += segments[j].Text + "\n"
			}
		}
		title := summary.GenerateTitle("", transcript, segments, sess.StartedAt)
		wrote, err := store.FillEmptyTitle(sess.ID, title, generation)
		switch {
		case err != nil:
			slog.Warn("failed to backfill title", "session_id", sess.ID, "error", err)
		case !wrote:
			slog.Info("left a session's title: it has one now, or its transcript changed since it was read", "session_id", sess.ID)
		default:
			filled++
		}
	}
	return filled
}
