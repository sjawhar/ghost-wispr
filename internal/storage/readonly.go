package storage

import (
	"database/sql"
	"fmt"
	"path/filepath"
)

// ReadOnly is the unit's database as a command beside the running unit reads
// it (ghost-wispr voice replay): over a read-only connection, with the
// store's own readers. Opening the database as a SQLiteStore would migrate,
// back up and erase; this writes nothing.
type ReadOnly struct{ db *sql.DB }

// NewReadOnly reads db, a read-only connection to the unit's database.
func NewReadOnly(db *sql.DB) ReadOnly { return ReadOnly{db: db} }

// GetSession is SQLiteStore.GetSession.
func (r ReadOnly) GetSession(id string) (Session, error) { return getSession(r.db, id) }

// StoredSegments is SQLiteStore.StoredSegments: session id's segments,
// oldest first, with where each lies (its recording, for a refined one; its
// merged source, for a live one); a session merged into another has none.
// A session db does not hold is sql.ErrNoRows.
func (r ReadOnly) StoredSegments(id string) ([]StoredSegment, error) {
	session, err := getSession(r.db, id)
	if err != nil {
		return nil, err
	}
	if session.Status == SessionMerged {
		return []StoredSegment{}, nil
	}
	return getSegments(r.db, id)
}

// SourceSessionIDs is SQLiteStore.SourceSessionIDs.
func (r ReadOnly) SourceSessionIDs(mergedID string) ([]string, error) {
	return mergedSourceIDs(r.db, mergedID)
}

// SessionSampleRate is SQLiteStore.SessionSampleRate.
func (r ReadOnly) SessionSampleRate(id string) (int, error) { return sessionSampleRate(r.db, id) }

// LatestRecordingSHA256 is SQLiteStore.LatestRecordingSHA256.
func (r ReadOnly) LatestRecordingSHA256(recording string) (string, bool, error) {
	return latestRecordingSHA256(r.db, recording)
}

// RefinementRecordingSources is SQLiteStore.RefinementRecordingSources.
func (r ReadOnly) RefinementRecordingSources(sessionID string) ([]RefinementRecordingSource, error) {
	return refinementRecordingSources(r.db, sessionID)
}

// PastMeetings is SQLiteStore.PastMeetings.
func (r ReadOnly) PastMeetings(query string, limit int) ([]PastMeeting, error) {
	return readPastMeetings(r.db, query, limit)
}

// RecordingCut is a span a segment deletion cut out of a recording: Start to
// End seconds of the recording as it was just before the cut. Complete says
// the recording on disk has been spliced; until then it may hold the span.
type RecordingCut struct {
	Start, End float64
	Complete   bool
}

// RecordingCuts are the cuts made in the recording of file name recording
// (deleted_segments), in the order they were made, whichever session they
// were made in: a merge keeps its sources' recordings.
func (r ReadOnly) RecordingCuts(recording string) ([]RecordingCut, error) {
	rows, err := r.db.Query(`SELECT audio_path, start, end, splice_complete FROM deleted_segments ORDER BY rowid`)
	if err != nil {
		return nil, fmt.Errorf("read the cuts of recording %s: %w", recording, err)
	}
	defer func() { _ = rows.Close() }()
	name := filepath.Base(recording)
	var cuts []RecordingCut
	for rows.Next() {
		var path string
		var cut RecordingCut
		if err := rows.Scan(&path, &cut.Start, &cut.End, &cut.Complete); err != nil {
			return nil, fmt.Errorf("scan a cut of recording %s: %w", recording, err)
		}
		if filepath.Base(path) == name {
			cuts = append(cuts, cut)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the cuts of recording %s: %w", recording, err)
	}
	return cuts, nil
}
