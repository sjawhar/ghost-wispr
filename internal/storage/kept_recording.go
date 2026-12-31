package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// RecordKeptRecordingLegacy records audioPath, saved from the raw recording kept
// for session id, as the session's recording, and reports whether it did. It
// does so only while the session is ended with no recording: the app stopped
// inside it (RecoverStaleSessions ended it) or every save at its end failed.
// A session whose audio GC removed to free space is left as it is, so a raw
// recording left beside that audio does not bring it back. The session's
// refinement can then run (no_audio becomes pending), and a synced session
// goes back to pending sync, keeping its Drive folder, so Drive gets the
// recording. Any other sync state is left as it is: a REMOTE_DELETED session
// is uploaded to no folder the user deleted.
//
// With OwesRefinement, which the caller gives when this unit refines a
// recording (session.Manager.RefinesRecordings), the same write marks the
// refinement it makes pending as owed (refinement_resume seal_wait, as
// MarkRefinementSealWait does): the app starts that refinement after this
// write commits (cmd/ghost-wispr, keptRecordings.adopt and
// keptRecordings.save), and a mark written after it would leave a window in
// which a process exit or a stop finds the refinement pending, not running
// and not marked, which no start runs and the page offers no Retry for;
// no_audio, which this replaced, keeps its own. It marks nothing for a test
// session (nothing refines one), nothing where the refinement was not
// no_audio, and it never replaces the start's own automatic retry
// (attempted), which is under way. Without the option nothing refines the
// recording this keeps, so the refinement is owed nothing and reads
// pending, as every refinement does on a unit that refines none.
//
// place, when not nil, puts the recording at audioPath (a rename from the
// temporary name it was saved under). It runs inside the transaction, once
// the session is found to take the recording and before it is recorded, so a
// session deleted meanwhile never gets a file under audioPath: a delete waits
// for the transaction, and a refused session leaves the file where it was
// saved. If place fails, nothing is recorded. If the transaction fails after
// place, the file is at audioPath and named by no session.
func (s *SQLiteStore) RecordKeptRecordingLegacy(id, audioPath string, place func() error, opts ...EndOption) (bool, error) {
	owesRefinement := slices.Contains(opts, OwesRefinement)
	if strings.TrimSpace(audioPath) == "" {
		return false, errors.New("the kept recording's path is required")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, fmt.Errorf("begin recording the kept recording of session %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()
	var takes int
	switch err := tx.QueryRow(`SELECT 1 FROM sessions WHERE id = ? AND status = ? AND audio_path = '' AND audio_removed_at = ''`,
		id, SessionEnded).Scan(&takes); {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("read session %s to record its kept recording: %w", id, err)
	}
	if place != nil {
		if err := place(); err != nil {
			return false, fmt.Errorf("put the kept recording of session %s at %s: %w", id, audioPath, err)
		}
	}
	if _, err := tx.Exec(
		`UPDATE sessions SET audio_path = ?,
			refinement_status = CASE WHEN refinement_status = ? THEN ? ELSE refinement_status END,
			refinement_resume = CASE WHEN ? AND refinement_status = ? AND test_session = 0 AND refinement_resume != ? THEN ? ELSE refinement_resume END,
			sync_status = CASE WHEN sync_state = ? THEN ? ELSE sync_status END,
			sync_state = CASE WHEN sync_state = ? THEN ? ELSE sync_state END
		 WHERE id = ?`,
		audioPath,
		RefinementNoAudio, RefinementPending,
		owesRefinement, RefinementNoAudio, refinementResumeAttempted, refinementResumeSealWait,
		SyncStateSynced, SyncPending,
		SyncStateSynced, SyncStatePending,
		id,
	); err != nil {
		return false, fmt.Errorf("record the kept recording of session %s: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit the kept recording of session %s: %w", id, err)
	}
	return true, nil
}

// RecordKeptRecording records audioPath, saved from the raw recording kept
// for session id, as the session's recording, and reports whether it did,
// as RecordKeptRecordingLegacy does: only while the session is ended with no
// recording and none removed. A synced session goes back to pending sync,
// keeping its Drive folder, so Drive gets the recording.
//
// With OwesRefinement, which the caller gives when this unit refines a
// recording, on a session that is no test session and whose refinement was
// no_audio, the write is the start of the refinement it makes owed: it takes
// new refinement and summary attempts and marks the session held
// (seal_wait), as StartRefinement does, and returns the attempt's claim,
// which the caller's refinement runs as. Otherwise it returns no claim: the
// refinement it makes pending (no_audio becomes pending) is owed nothing,
// as every refinement on a unit that refines none reads.
//
// place, when not nil, puts the recording at audioPath inside the
// transaction, once the session is found to take the recording and before
// it is recorded, as RecordKeptRecordingLegacy describes.
func (s *SQLiteStore) RecordKeptRecording(id, audioPath string, place func() error, opts ...EndOption) (*RefinementClaim, bool, error) {
	if strings.TrimSpace(audioPath) == "" {
		return nil, false, errors.New("the kept recording's path is required")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, false, fmt.Errorf("begin recording the kept recording of session %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()
	var test bool
	var refinementStatus string
	switch err := tx.QueryRow(`SELECT test_session, refinement_status FROM sessions WHERE id = ? AND status = ? AND audio_path = '' AND audio_removed_at = ''`,
		id, SessionEnded).Scan(&test, &refinementStatus); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, false, nil
	case err != nil:
		return nil, false, fmt.Errorf("read session %s to record its kept recording: %w", id, err)
	}
	if place != nil {
		if err := place(); err != nil {
			return nil, false, fmt.Errorf("put the kept recording of session %s at %s: %w", id, audioPath, err)
		}
	}
	var claim *RefinementClaim
	if owesRefinement(opts) && !test && refinementStatus == RefinementNoAudio {
		started, err := scanRefinementStart(tx.QueryRow(`UPDATE sessions SET audio_path = ?, refinement_status = 'pending',
				refinement_resume = 'seal_wait', refinement_attempt = refinement_attempt + 1, summary_attempt = summary_attempt + 1,
				sync_status = CASE WHEN sync_state = ? THEN ? ELSE sync_status END,
				sync_state = CASE WHEN sync_state = ? THEN ? ELSE sync_state END
			WHERE id = ? AND status = 'ended' AND test_session = 0 AND refinement_status = 'no_audio'`+refinementStartReturning,
			audioPath,
			SyncStateSynced, SyncPending,
			SyncStateSynced, SyncStatePending,
			id), id)
		if err != nil {
			return nil, false, fmt.Errorf("record the kept recording of session %s: %w", id, err)
		}
		claim = &started
	} else if err := recordKeptRecordingUnowed(tx, id, audioPath); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("commit the kept recording of session %s: %w", id, err)
	}
	return claim, true, nil
}

// recordKeptRecordingUnowed is RecordKeptRecording's write where no
// refinement is owed: the session names the recording, a no_audio
// refinement becomes pending, and a synced session goes back to pending
// sync. It takes no attempt and writes no mark: the recording's
// availability, not an outcome.
func recordKeptRecordingUnowed(tx *sql.Tx, id, audioPath string) error {
	if _, err := tx.Exec(
		`UPDATE sessions SET audio_path = ?,
			refinement_status = CASE WHEN refinement_status = 'no_audio' THEN 'pending' ELSE refinement_status END,
			sync_status = CASE WHEN sync_state = ? THEN ? ELSE sync_status END,
			sync_state = CASE WHEN sync_state = ? THEN ? ELSE sync_state END
		 WHERE id = ?`,
		audioPath,
		SyncStateSynced, SyncPending,
		SyncStateSynced, SyncStatePending,
		id,
	); err != nil {
		return fmt.Errorf("record the kept recording of session %s: %w", id, err)
	}
	return nil
}
