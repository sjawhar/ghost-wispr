package main

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestTheMeetingRunnerWaitsWhileSummariesAndEnvoyAreOff fails if, with
// summaries off, the runner gets a notes maker (a nil summarizer in an
// interface, which would panic at the first owed notes) or, with no
// Dispatch client, a document writer or a reader of the attendees' notes;
// or if with Envoy or Drive sync off an announcement or a sync fails, which
// would hold every new notes version.
func TestTheMeetingRunnerWaitsWhileSummariesAndEnvoyAreOff(t *testing.T) {
	runParallel(t)
	r := newMeetingRunner(nil, newSummarizers(nil, nil), nil, &envoyPublishing{}, &driveSync{}, slog.Default())
	if maker := r.Notes(); maker != nil {
		t.Fatalf("with summaries off the notes maker is %#v, want none", maker)
	}
	if docs := r.Documents(); docs != nil {
		t.Fatalf("with no Dispatch client the document writer is %#v, want none", docs)
	}
	if reader := r.AttendeeNotes(); reader != nil {
		t.Fatalf("with no Dispatch client the attendees' notes reader is %#v, want none", reader)
	}
	if err := r.Announce(t.Context(), "meeting-1"); err != nil {
		t.Fatalf("an announcement with Envoy off: %v", err)
	}
	if err := r.Sync(t.Context()); err != nil {
		t.Fatalf("a sync with Drive sync off: %v", err)
	}
}

// TestRunMeetingsRecoversInterruptedNotesFirst fails if notes a stop left
// running are not put back to pending before the runner's first pass,
// where they would stay running and never be made.
func TestRunMeetingsRecoversInterruptedNotesFirst(t *testing.T) {
	runParallel(t)
	store := wakeStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m, err := store.OpenMeeting(ctx, wakeClock, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CloseMeeting(ctx, m.ID, wakeClock.Add(time.Minute), storage.MeetingEndWrapup); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StartMeetingNotes(ctx, m.ID); err != nil {
		t.Fatal(err)
	}
	runner := newMeetingRunner(store, newSummarizers(nil, nil), nil, &envoyPublishing{}, &driveSync{}, slog.Default())
	var sawStatus string
	runner.Now = func() time.Time {
		if got, err := store.Meeting(context.Background(), m.ID); err == nil {
			sawStatus = got.NotesStatus
		}
		cancel()
		return wakeClock
	}

	runMeetings(ctx, directBackground{}, store, runner, time.Hour, slog.Default())

	if sawStatus != storage.NotesPending {
		t.Fatalf("at the first pass the meeting's notes are %q, want them put back to %q", sawStatus, storage.NotesPending)
	}
}
