package main

import (
	"context"
	"log/slog"
	"time"
)

// meetingVoiceEraseEvery is how often the erase of meetings' per-voice data
// runs after its first pass, as the app starts.
const meetingVoiceEraseEvery = time.Hour

// meetingVoiceAge is how long after a meeting's end its per-voice data is
// kept (R6: "The per-voice data is deleted 7 days after the meeting").
const meetingVoiceAge = 7 * 24 * time.Hour

// meetingVoiceEraser erases the per-voice data of the meetings ended at or
// before a time (storage.SQLiteStore.EraseMeetingVoices).
type meetingVoiceEraser interface {
	EraseMeetingVoices(ctx context.Context, before time.Time) ([]string, error)
}

// eraseMeetingVoices erases the per-voice data of every meeting that ended
// meetingVoiceAge or more before now, at once and then every interval until
// ctx ends, each pass as work the stop cuts off and waits for (runPasses): a
// pass writes the store, the database log and the backup. A pass that fails
// is logged; the next pass erases what it left, and an erase from the log or
// the backup it left owed is finished at the next start or sync sweep
// (storage.SQLiteStore.RetryOwedErasure). It runs whether or not GC is on:
// GC's age policy deletes whole sessions, not their voices.
func eraseMeetingVoices(ctx context.Context, background backgroundWork, store meetingVoiceEraser, logger *slog.Logger, every time.Duration, now func() time.Time) {
	runPasses(ctx, background, every, func(ctx context.Context) {
		before := now().Add(-meetingVoiceAge)
		erased, err := store.EraseMeetingVoices(ctx, before)
		if err != nil {
			logger.Error("erasing the voices of past meetings failed", "operation", "meeting_voice_erase", "ended_by", before, "erased", erased, "error", err)
			return
		}
		if len(erased) > 0 {
			logger.Info("erased the voices of past meetings", "operation", "meeting_voice_erase", "ended_by", before, "sessions", erased)
		}
	})
}
