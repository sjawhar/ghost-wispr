package session

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/meetingnotes"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/summary"
)

// MeetingSilence is how long the open meeting runs with no new segment in
// its sessions before the runner ends it (R8: "after 10 minutes with no
// speech").
const MeetingSilence = 10 * time.Minute

// MeetingStore is what the meeting runner reads and writes in the store
// (storage.SQLiteStore).
type MeetingStore interface {
	CurrentMeeting(ctx context.Context) (storage.Meeting, error)
	MeetingLastSpeech(ctx context.Context, id string) (time.Time, error)
	CloseMeeting(ctx context.Context, meetingID string, at time.Time, reason string) error
	MeetingsOwingNotes(ctx context.Context, now time.Time) ([]string, error)
	StartMeetingNotes(ctx context.Context, id string) (int, error)
	MeetingTranscript(ctx context.Context, id string) (storage.MeetingText, error)
	StoreMeetingNotesMadeBy(ctx context.Context, id string, generation int, title, model string, n *storage.Notes) (int, error)
	FailMeetingNotes(ctx context.Context, id string, generation int) error
	CompleteMeetingWithoutNotes(ctx context.Context, id string, generation int) error
	MeetingsOwingNoteTargets(ctx context.Context) ([]storage.Meeting, error)
	NoteTargets(ctx context.Context, meetingID string) ([]storage.NoteTarget, error)
	MarkNoteWritten(ctx context.Context, meetingID, key, slug string, version int) error
	MarkNoteWithdrawalWritten(ctx context.Context, meetingID, key, slug string) error
	NotesDocuments(ctx context.Context, key string) ([]string, error)
}

// MeetingNotesMaker makes a meeting's notes from its text (summary.Summarizer).
type MeetingNotesMaker interface {
	MeetingNotes(ctx context.Context, text *storage.MeetingText) (summary.MeetingNotesResult, error)
}

// DocumentWriter writes a document on a Dispatch issue, or its next version
// (dispatch.Client).
type DocumentWriter interface {
	PutDocument(ctx context.Context, key, slug, body string) (dispatch.Created, error)
}

// MeetingRunner does what follows a meeting's speech, one Pass at a time:
// it ends the open meeting after MeetingSilence, makes the notes each ended
// meeting owes, announces and syncs each new version, and writes each
// version to the issues someone asked to hold the notes. It is the one
// writer of those documents.
type MeetingRunner struct {
	Store MeetingStore
	// Notes is the notes maker of the settings saved last; nil while
	// summaries cannot run, when owed notes wait.
	Notes func() MeetingNotesMaker
	// Documents writes the notes on issues; nil while the unit cannot write
	// to Dispatch, when owed documents wait.
	Documents func() DocumentWriter
	// AttendeeNotes reads what people wrote on a meeting's issues, from
	// which the notes propose names for its voices; nil while the unit
	// cannot read Dispatch, when the notes are made without them. Nil
	// itself reads nothing.
	AttendeeNotes func() meetingnotes.NotesReader
	// Announce announces each version of the meeting's notes Envoy has not
	// had, in order (envoy.Publisher.PublishMeetingNotes), and returns nil
	// with nothing to send or Envoy off. A version it cannot send stays
	// pending for the Envoy sweep; the next notes do not wait for it.
	Announce func(ctx context.Context, meetingID string) error
	// Sync puts each meeting's current notes version on Drive
	// (gdrive.Orchestrator.SyncMeetings), and returns nil with Drive off.
	Sync   func(ctx context.Context) error
	Logger *slog.Logger
	Now    func() time.Time
}

// Pass runs each part of the runner once. A part that fails is logged and
// tried again at the next pass; nothing it logs holds the meeting's words.
func (r *MeetingRunner) Pass(ctx context.Context) {
	r.closeSilentMeeting(ctx)
	if r.makeNotes(ctx) {
		if err := r.Sync(ctx); err != nil {
			r.logger().Warn("syncing meetings' notes to Drive failed; the Drive sweep tries again", "operation", "meeting_notes", "error", err)
		}
	}
	r.writeNoteTargets(ctx)
}

func (r *MeetingRunner) logger() *slog.Logger {
	if r.Logger == nil {
		return slog.Default()
	}
	return r.Logger
}

// closeSilentMeeting ends the open meeting at its last speech once
// MeetingSilence has passed since.
func (r *MeetingRunner) closeSilentMeeting(ctx context.Context) {
	m, err := r.Store.CurrentMeeting(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err != nil {
		r.logger().Warn("reading the open meeting failed", "operation", "meeting_silence", "error", err)
		return
	}
	last, err := r.Store.MeetingLastSpeech(ctx, m.ID)
	if err != nil {
		r.logger().Warn("reading when the open meeting last heard speech failed", "operation", "meeting_silence", "meeting_id", m.ID, "error", err)
		return
	}
	if r.Now().Sub(last) < MeetingSilence {
		return
	}
	switch err := r.Store.CloseMeeting(ctx, m.ID, last, storage.MeetingEndSilence); {
	case errors.Is(err, storage.ErrMeetingClosed):
	case err != nil:
		r.logger().Warn("ending a silent meeting failed", "operation", "meeting_silence", "meeting_id", m.ID, "error", err)
	default:
		r.logger().Info("ended a meeting after its silence", "operation", "meeting_silence", "meeting_id", m.ID, "last_speech", last)
	}
}

// makeNotes makes the notes of each meeting that owes them, announces each
// version it stores, and reports whether it stored one.
func (r *MeetingRunner) makeNotes(ctx context.Context) bool {
	ids, err := r.Store.MeetingsOwingNotes(ctx, r.Now())
	if err != nil {
		r.logger().Warn("listing the meetings that owe notes failed", "operation", "meeting_notes", "error", err)
		return false
	}
	stored := false
	for _, id := range ids {
		maker := r.Notes()
		if maker == nil {
			return stored
		}
		if r.makeMeetingNotes(ctx, maker, id) {
			stored = true
			if err := r.Announce(ctx, id); err != nil {
				r.logger().Warn("announcing a meeting's notes failed; the Envoy sweep tries again", "operation", "meeting_notes", "meeting_id", id, "error", err)
			}
		}
		if ctx.Err() != nil {
			return stored
		}
	}
	return stored
}

// makeMeetingNotes makes meeting id's notes and stores them as its next
// version, and reports whether it did. Notes a stop cuts off stay running,
// for the next start to recover (storage.RecoverInterruptedMeetingNotes).
func (r *MeetingRunner) makeMeetingNotes(ctx context.Context, maker MeetingNotesMaker, id string) bool {
	generation, err := r.Store.StartMeetingNotes(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	if err != nil {
		r.logger().Warn("starting a meeting's notes failed", "operation", "meeting_notes", "meeting_id", id, "error", err)
		return false
	}
	fail := func(what string, err error) {
		r.logger().Warn(what, "operation", "meeting_notes", "meeting_id", id, "generation", generation, "error", err)
		if err := r.Store.FailMeetingNotes(ctx, id, generation); err != nil {
			r.logger().Warn("recording a meeting's notes failed failed", "operation", "meeting_notes", "meeting_id", id, "error", err)
		}
	}
	text, err := r.Store.MeetingTranscript(ctx, id)
	if err != nil {
		fail("reading a meeting's transcript failed", err)
		return false
	}
	if len(text.Lines) == 0 {
		if err := r.Store.CompleteMeetingWithoutNotes(ctx, id, generation); err != nil && !errors.Is(err, storage.ErrMeetingNotesStale) {
			r.logger().Warn("completing a meeting with no words failed", "operation", "meeting_notes", "meeting_id", id, "error", err)
		}
		return false
	}
	if r.AttendeeNotes != nil {
		if reader := r.AttendeeNotes(); reader != nil {
			if err := meetingnotes.ReadAttendeeNotes(ctx, reader, r.Store, &text); err != nil {
				r.logger().Warn("reading the notes people wrote on a meeting's issues failed; its notes propose names from what was read", "operation", "meeting_notes", "meeting_id", id, "error", err)
			}
		}
	}
	result, err := maker.MeetingNotes(ctx, &text)
	if ctx.Err() != nil {
		return false
	}
	if err != nil {
		fail("making a meeting's notes failed; they are made again later", err)
		return false
	}
	version, err := r.Store.StoreMeetingNotesMadeBy(ctx, id, generation, result.Title, result.Model, &result.Notes)
	switch {
	case errors.Is(err, storage.ErrMeetingNotesStale):
		r.logger().Info("a meeting's text changed while its notes were made; they are made again", "operation", "meeting_notes", "meeting_id", id, "generation", generation)
		return false
	case err != nil:
		fail("storing a meeting's notes failed", err)
		return false
	}
	r.logger().Info("made a meeting's notes", "operation", "meeting_notes", "meeting_id", id, "notes_version", version, "model", result.Model)
	return true
}

// writeNoteTargets writes each meeting's notes to each issue that owes a
// version (storage.MeetingsOwingNoteTargets): its current notes
// (meetingnotes.Document), or, for an issue whose notes were withdrawn
// after it had a version, the one last version saying so
// (meetingnotes.Withdrawal). A write that fails is written at a later pass.
func (r *MeetingRunner) writeNoteTargets(ctx context.Context) {
	docs := r.Documents()
	if docs == nil {
		return
	}
	meetings, err := r.Store.MeetingsOwingNoteTargets(ctx)
	if err != nil {
		r.logger().Warn("listing the meetings that owe an issue their notes failed", "operation", "meeting_note_targets", "error", err)
		return
	}
	for i := range meetings {
		m := &meetings[i]
		notes, err := storage.ParseNotes(m.NotesJSON)
		if err != nil {
			r.logger().Warn("reading a meeting's notes failed", "operation", "meeting_note_targets", "meeting_id", m.ID, "error", err)
			continue
		}
		targets, err := r.Store.NoteTargets(ctx, m.ID)
		if err != nil {
			r.logger().Warn("listing a meeting's note targets failed", "operation", "meeting_note_targets", "meeting_id", m.ID, "error", err)
			continue
		}
		for j := range targets {
			r.writeNoteTarget(ctx, docs, m, notes, &targets[j])
		}
	}
}

func (r *MeetingRunner) writeNoteTarget(ctx context.Context, docs DocumentWriter, m *storage.Meeting, notes *storage.Notes, target *storage.NoteTarget) {
	var body string
	var mark func() error
	switch {
	case target.WithdrawnAt != nil:
		if target.WrittenVersion == 0 || target.WithdrawalWritten {
			return
		}
		body = meetingnotes.Withdrawal(m, target.WithdrawnBy)
		mark = func() error { return r.Store.MarkNoteWithdrawalWritten(ctx, m.ID, target.Key, target.ArtifactSlug) }
	case notes != nil && target.WrittenVersion < m.NotesVersion:
		body = meetingnotes.Document(m, notes, target.Requester)
		mark = func() error {
			return r.Store.MarkNoteWritten(ctx, m.ID, target.Key, target.ArtifactSlug, m.NotesVersion)
		}
	default:
		return
	}
	created, err := docs.PutDocument(ctx, target.Key, target.ArtifactSlug, body)
	if err != nil {
		r.logger().Warn("writing a meeting's notes on an issue failed; a later pass writes them", "operation", "meeting_note_targets", "meeting_id", m.ID, "issue", target.Key, "error", err)
		return
	}
	if err := mark(); err != nil {
		r.logger().Warn("recording a meeting's notes written on an issue failed; a later pass writes them again", "operation", "meeting_note_targets", "meeting_id", m.ID, "issue", target.Key, "error", err)
		return
	}
	r.logger().Info("wrote a meeting's notes on an issue", "operation", "meeting_note_targets", "meeting_id", m.ID, "notes_version", m.NotesVersion, "withdrawn", target.WithdrawnAt != nil, "document", created.Link)
}
