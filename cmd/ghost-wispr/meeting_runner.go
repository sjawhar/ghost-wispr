package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
)

// meetingPassEvery is how often the meeting runner passes: a silent meeting
// ends, and owed notes start, within a minute of when they are due.
const meetingPassEvery = time.Minute

// meetingNotesRecoverer puts back the notes a stop left running
// (storage.SQLiteStore.RecoverInterruptedMeetingNotes).
type meetingNotesRecoverer interface {
	RecoverInterruptedMeetingNotes(ctx context.Context) error
}

// newMeetingRunner is the meeting runner over the unit's parts: notes by the
// summarizer of the settings saved last, none while summaries are off;
// documents by documents, nil while the unit cannot write to Dispatch;
// announcements by the Envoy publisher the settings choose (and, in the
// cfollowcontrol build alone, a copy of the notes: announceMeetingNotes); and
// the sync by the Drive syncer, while sync is on.
func newMeetingRunner(store session.MeetingStore, summaries *summarizers, documents session.DocumentWriter, envoyEvents *envoyPublishing, drive *driveSync, logger *slog.Logger) *session.MeetingRunner {
	return &session.MeetingRunner{
		Store: store,
		Notes: func() session.MeetingNotesMaker {
			if s := summaries.get(); s != nil {
				return s
			}
			return nil
		},
		Documents: func() session.DocumentWriter { return documents },
		Announce:  announceMeetingNotes(envoyEvents.announceMeeting, store, documents, logger),
		Sync: func(ctx context.Context) error {
			if syncer := drive.Get(); syncer != nil {
				return syncer.SyncMeetings(ctx)
			}
			return nil
		},
		Logger: logger,
		Now:    time.Now,
	}
}

// runMeetings puts back the notes a stop left running, then runs the
// runner's passes at once and every interval, each as work the stop cuts off
// and waits for (runPasses). A pass the stop cuts off while the model makes
// notes leaves them running, for the next start to put back.
func runMeetings(ctx context.Context, background backgroundWork, store meetingNotesRecoverer, runner *session.MeetingRunner, every time.Duration, logger *slog.Logger) {
	if err := background.Run(ctx, store.RecoverInterruptedMeetingNotes); err != nil {
		logger.Warn("recovering interrupted meeting notes failed", "operation", "meeting_notes", "error", err)
	}
	runPasses(ctx, background, every, runner.Pass)
}
