package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// meetingWakeStore is what the wake hook reads and writes in the store.
type meetingWakeStore interface {
	OpenMeeting(ctx context.Context, at time.Time, eventID string) (storage.Meeting, error)
	AddWakeSession(ctx context.Context, meetingID, sessionID string, at time.Time) error
	TestSession(id string) (bool, error)
}

// openMeetingOnWake is notify, the voice's /ws events, which also opens an
// office meeting at each wake (voice.EventWakeHeard), at the time it was
// heard, unless one is open (storage.SQLiteStore.OpenMeeting): an office
// meeting starts at the first "Wispr" after the previous one ended (R8).
// The open runs on background, so the voice, which may notify under its own
// lock, never waits for the store; the session the wake was heard in then
// joins the meeting (storage.SQLiteStore.AddWakeSession), since a stop can
// end it before the open runs, and the open takes only the sessions
// recording then. A wake in a test session, or in a test span before its
// session starts (testSpan), opens nothing, since a test session's words
// never leave the unit and it joins no meeting.
func openMeetingOnWake(notify func(kind, sessionID string), background backgroundWork, store meetingWakeStore, testSpan func() bool, now func() time.Time, logger *slog.Logger) func(kind, sessionID string) {
	return func(kind, sessionID string) {
		if kind == voice.EventWakeHeard {
			at := now()
			background.Go(func(ctx context.Context) {
				if testSpan() {
					return
				}
				if sessionID != "" {
					if test, err := store.TestSession(sessionID); err == nil && test {
						return
					}
				}
				m, err := store.OpenMeeting(ctx, at, "")
				if err != nil {
					logger.Warn("opening a meeting at the wake failed", "operation", "meeting_wake", "session_id", sessionID, "error", err)
					return
				}
				if sessionID != "" {
					if err := store.AddWakeSession(ctx, m.ID, sessionID, at); err != nil {
						logger.Warn("putting the wake's session in its meeting failed", "operation", "meeting_wake", "meeting_id", m.ID, "session_id", sessionID, "error", err)
						return
					}
				}
				logger.Debug("the wake is in a meeting", "operation", "meeting_wake", "meeting_id", m.ID, "session_id", sessionID)
			})
		}
		if notify != nil {
			notify(kind, sessionID)
		}
	}
}
