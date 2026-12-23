package storage

import (
	"context"
	"database/sql"
	"fmt"
)

// MeetingsOwingSync lists the meetings whose current notes version is not
// on Drive: pending, or failed, by start.
func (s *SQLiteStore) MeetingsOwingSync(ctx context.Context) ([]Meeting, error) {
	return s.meetingsWhere(ctx, "owing a Drive sync", `notes_version > 0 AND sync_state IN (?, ?)`, SyncStatePending, SyncStateFailed)
}

// MarkMeetingSynced records that version of meeting id's notes is on Drive,
// in folder folderID, and reports false, changing nothing, when the meeting
// has a newer version since.
func (s *SQLiteStore) MarkMeetingSynced(ctx context.Context, id string, version int, folderID string) (bool, error) {
	return s.setMeetingSync(ctx, id, version, SyncStateSynced, folderID)
}

// MarkMeetingSyncFailed records that the sync of version of meeting id's
// notes to Drive failed; false when the meeting has a newer version since.
func (s *SQLiteStore) MarkMeetingSyncFailed(ctx context.Context, id string, version int) (bool, error) {
	return s.setMeetingSync(ctx, id, version, SyncStateFailed, "")
}

func (s *SQLiteStore) setMeetingSync(ctx context.Context, id string, version int, state, folderID string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE meetings SET sync_state = ?, gdrive_folder_id = CASE WHEN ? != '' THEN ? ELSE gdrive_folder_id END
		WHERE id = ? AND notes_version = ?`, state, folderID, folderID, id, version)
	if err != nil {
		return false, fmt.Errorf("record the Drive sync of version %d of meeting %s's notes: %w", version, id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("record the Drive sync of version %d of meeting %s's notes: %w", version, id, err)
	}
	return n == 1, nil
}

// RecordMeetingFolder records Drive folder folderID as meeting id's, before
// the first upload into it, so a sync that fails after making the folder
// uses it the next time rather than making another; a meeting that has a
// folder keeps it. sql.ErrNoRows for an unknown meeting.
func (s *SQLiteStore) RecordMeetingFolder(ctx context.Context, id, folderID string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE meetings SET gdrive_folder_id = ? WHERE id = ? AND gdrive_folder_id = ''`, folderID, id); err != nil {
		return fmt.Errorf("record the Drive folder of meeting %s: %w", id, err)
	}
	var known int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM meetings WHERE id = ?`, id).Scan(&known); err != nil {
		return fmt.Errorf("record the Drive folder of meeting %s: %w", id, err)
	}
	if known == 0 {
		return fmt.Errorf("record the Drive folder of meeting %s: %w", id, sql.ErrNoRows)
	}
	return nil
}

// RecordMeetingNotesFile records Drive file fileID as the notes.md the sync
// uploaded for version of meeting id's notes, before it verifies that file
// and deletes the older ones, so a sync cut off between the two resumes
// from the file it made rather than from one found by its content.
// sql.ErrNoRows for an unknown meeting.
func (s *SQLiteStore) RecordMeetingNotesFile(ctx context.Context, id string, version int, fileID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE meetings SET gdrive_notes_file_id = ?, gdrive_notes_version = ? WHERE id = ?`, fileID, version, id)
	if err != nil {
		return fmt.Errorf("record the Drive notes file of meeting %s: %w", id, err)
	}
	return oneRow(res, fmt.Sprintf("record the Drive notes file of meeting %s", id))
}
