package storage

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	recordingname "github.com/sjawhar/ghost-wispr/internal/recording"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

var (
	// ErrSegmentNotFound means the session does not contain the requested segment.
	ErrSegmentNotFound = errors.New("segment not found")
	// ErrSegmentSessionActive means a recording session cannot be changed yet.
	ErrSegmentSessionActive = errors.New("session is still active")
	// ErrSegmentPostCommitMaintenance means the deletion committed but the
	// write-ahead log checkpoint did not complete.
	ErrSegmentPostCommitMaintenance = errors.New("segment deletion post-commit maintenance failed")
	// ErrSegmentSplicePending means an earlier deletion still needs recovery.
	ErrSegmentSplicePending = errors.New("segment splice is pending")
	// ErrStaleTranscriptRevision means a browser selected a segment before a
	// later refinement or deletion rebuilt the timed segment table.
	ErrStaleTranscriptRevision = errors.New("stale transcript revision")
	// ErrRefinedSegmentsUnavailable means a session needs batch refinement
	// before an occurrence-based deletion can be made.
	ErrRefinedSegmentsUnavailable = errors.New("refined segments are unavailable")
	// ErrMergeProvenanceUnavailable means a merged session holds a row that
	// no source or intermediate merge can be credited with, so rebuilding
	// their transcripts without the deleted segment could lose other words.
	// The deletion is refused, changing nothing.
	ErrMergeProvenanceUnavailable = errors.New("merged transcript provenance cannot be traced")
)

// DeletedSpan identifies the session recording span removed for a segment and
// the recording hashes on each side of the splice.
type DeletedSpan struct {
	SessionID                 string
	AudioPath                 string
	SessionAudioPath          string
	Start, End                float64
	SHA256Before, SHA256After string
}

// recordSplice records, in tx, what only "Delete text and audio" does beyond
// the text side: the session names all its recordings again (span's
// SessionAudioPath, the ones restored from Drive included, else audioPath),
// owes Google Drive a replacement of every folder in owners that has one,
// with no earlier replacement's progress, and the span cut from its recording
// is recorded (deleted_segments) until its splice completes.
func recordSplice(tx *sql.Tx, sessionID string, owners []string, span *DeletedSpan, audioPath string) error {
	fullAudioPath := span.SessionAudioPath
	if fullAudioPath == "" {
		fullAudioPath = audioPath
	}
	if _, err := tx.Exec(`
		UPDATE sessions
		SET drive_replace_pending = 1,
			drive_replace_since = CASE WHEN drive_replace_pending = 1 AND drive_replace_since != '' THEN drive_replace_since ELSE ? END,
			drive_replace_failures = 0,
			drive_replace_error = '',
			audio_path = ?,
			audio_removed_at = ''
		WHERE id = ?`,
		time.Now().UTC().Format(time.RFC3339Nano),
		fullAudioPath,
		sessionID,
	); err != nil {
		return fmt.Errorf("owe a Drive replacement for session %s: %w", sessionID, err)
	}
	if err := recordOwedDriveReplacementFolders(tx, sessionID, owners); err != nil {
		return err
	}
	if exists, err := tableExists(tx, "drive_replacements"); err != nil {
		return fmt.Errorf("check prior Drive replacements for session %s: %w", sessionID, err)
	} else if exists {
		for _, owner := range owners {
			if _, err := tx.Exec(`DELETE FROM drive_replacements WHERE session_id = ?`, owner); err != nil {
				return fmt.Errorf("clear prior Drive replacements for session %s: %w", owner, err)
			}
		}
	}
	if _, err := tx.Exec(`
		INSERT INTO deleted_segments(session_id, audio_path, start, end, sha256_before, sha256_after, deleted_at)
		VALUES(?, ?, ?, ?, ?, ?, ?)`,
		sessionID, span.AudioPath, span.Start, span.End, span.SHA256Before, span.SHA256After, time.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		return fmt.Errorf("record deleted span for session %s: %w", sessionID, err)
	}
	return nil
}

// eraseAfterDeletion erases a committed deletion from the write-ahead log and
// the pre-migration backup, and clears the owed erase its transaction
// recorded (owed, its deletion number) unless a later deletion has recorded
// one since. When an earlier deletion's erase was owed too (earlierOwed), a scrub
// of the backup would take out only this deletion's words, so it runs the
// erase a retry runs, which covers both. A failure leaves the erase owed: the
// deletion's error wraps ErrSegmentPostCommitMaintenance, and
// RetryOwedErasure finishes it at the next start or sweep.
func (s *SQLiteStore) eraseAfterDeletion(owed string, earlierOwed bool, segmentID int64, owners []string) error {
	s.eraseMu.Lock()
	defer s.eraseMu.Unlock()
	var err error
	if earlierOwed {
		err = s.eraseEveryOwed(false)
	} else {
		err = s.eraseDeletion(func(backup *sql.DB) error { return scrubBackup(backup, segmentID, owners) })
	}
	if err == nil {
		err = clearOwedErase(s.db, owed)
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrSegmentPostCommitMaintenance, err)
	}
	return nil
}

// eraseDeletion erases one committed deletion from the write-ahead log and the
// pre-migration backup, which scrub takes it out of when the backup has an
// older schema (eraseFromBackup), and finishes any backup erase left part way.
func (s *SQLiteStore) eraseDeletion(scrub func(backup *sql.DB) error) error {
	if err := postDeleteMaintenance(s.db, s.path+"-wal"); err != nil {
		return err
	}
	if err := s.eraseFromBackup(scrub); err != nil {
		return fmt.Errorf("pre-migration backup: %w", err)
	}
	return s.eraseOrphans()
}

// postDeleteMaintenance moves a committed deletion out of the write-ahead log
// at walPath and empties the log, overwriting its older frames first: they
// still hold the deleted words, and truncating the log alone would leave them
// in blocks the file system frees. The database file itself needs nothing
// more. Every connection has secure_delete on (NewSQLiteStore), which zeroes
// the deleted content in the pages the deletion rewrites and every page it
// frees, the freelist included (SQLite's "fast" setting would leave the
// freelist; ON does not), so a VACUUM would only shrink the file: it rewrote
// the whole database through the log on every deletion.
var postDeleteMaintenance = func(db *sql.DB, walPath string) error {
	if err := overwriteWriteAheadLog(db, walPath); err != nil {
		return err
	}
	return truncateWriteAheadLog(db)
}

func scrubMergedSourcesByRecording(tx *sql.Tx, sessionID, deletedRecording, untimedHolder string, remaining []StoredSegment) (sources []string, err error) {
	sources, err = mergedSourceIDs(tx, sessionID)
	if err != nil {
		return nil, err
	}
	if len(sources) == 0 {
		return nil, nil
	}
	parents := make(map[string]string, len(sources))
	for _, source := range sources {
		session, err := getSession(tx, source)
		if err != nil {
			return nil, fmt.Errorf("get merged source %s: %w", source, err)
		}
		parents[source] = session.MergedInto
	}
	if untimedHolder != "" {
		sources = sources[:0]
	}
	if untimedHolder != "" {
		current := untimedHolder
		for current != "" && current != sessionID {
			sources = append(sources, current)
			current = parents[current]
		}
		if len(sources) == 0 {
			return nil, nil
		}
	}

	rows, err := tx.Query(`WITH RECURSIVE merged(id) AS (
			SELECT ? UNION SELECT sessions.id FROM sessions JOIN merged ON sessions.merged_into = merged.id
		) SELECT merged_session_id, recording_path, source_session_id
		FROM recording_sources WHERE merged_session_id IN (SELECT id FROM merged)`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("read merged recording sources: %w", err)
	}
	defer func() { _ = rows.Close() }()
	owners := make(map[string]map[string]string)
	for rows.Next() {
		var merged, recording, source string
		if err := rows.Scan(&merged, &recording, &source); err != nil {
			return nil, fmt.Errorf("scan merged recording source: %w", err)
		}
		if owners[merged] == nil {
			owners[merged] = make(map[string]string)
		}
		owners[merged][recording] = source
		owners[merged][recordingname.Key(recording)] = source
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate merged recording sources: %w", err)
	}

	recordingChain := func(recording string) []string {
		owner := owners[sessionID][recording]
		if owner == "" {
			owner = owners[sessionID][recordingname.Key(recording)]
		}
		seen := make(map[string]struct{})
		for owner != "" {
			if _, duplicate := seen[owner]; duplicate {
				return nil
			}
			seen[owner] = struct{}{}
			nestedOwner := owners[owner][recording]
			if nestedOwner == "" {
				nestedOwner = owners[owner][recordingname.Key(recording)]
			}
			// A session that names itself as its recording's owner is the
			// leaf: the chain ends there rather than looping.
			if nestedOwner != "" && nestedOwner != owner {
				owner = nestedOwner
				continue
			}
			break
		}
		var chain []string
		for owner != "" && owner != sessionID {
			chain = append(chain, owner)
			owner = parents[owner]
		}
		return chain
	}

	own := make(map[string][]StoredSegment, len(sources))
	for i := range remaining {
		source := remaining[i].SourceSessionID
		if source == "" {
			source = remaining[i].UntimedSourceID
		}
		if source != "" {
			// A row is credited to the source that recorded it and to every
			// intermediate merge that held it, never by matching its text.
			if _, known := parents[source]; !known {
				return nil, ErrMergeProvenanceUnavailable
			}
			for current := source; current != "" && current != sessionID; current = parents[current] {
				own[current] = append(own[current], remaining[i])
			}
			continue
		}
		chain := recordingChain(remaining[i].RecordingPath)
		if len(chain) == 0 {
			return nil, ErrMergeProvenanceUnavailable
		}
		for _, source := range chain {
			own[source] = append(own[source], remaining[i])
		}
	}
	var holders []string
	if untimedHolder != "" {
		holders = slices.Clone(sources)
	} else {
		holders = recordingChain(deletedRecording)
	}
	mappedRecording := len(holders) != 0
	for _, source := range sources {
		if mappedRecording && len(own[source]) == 0 && !slices.Contains(holders, source) {
			continue
		}
		canonical := canonicalTranscript(own[source])
		// summary_error goes with the summary it was about.
		if _, err := tx.Exec(`UPDATE sessions
			SET title = '', summary = '', summary_model = '', speaker_names = '{}', summary_error = '',
			    refined_transcript = '', refinement_model = '',
			    canonical_transcript = ?, transcript_source = ?, deletion_generation = deletion_generation + 1
			WHERE id = ?`, canonical, TranscriptSourceStreaming, source); err != nil {
			return nil, fmt.Errorf("scrub merged source %s by recording: %w", source, err)
		}
	}
	return sources, nil
}

func canonicalTranscript(segments []StoredSegment) string {
	var builder strings.Builder
	for i := range segments {
		text := strings.TrimSpace(segments[i].Text)
		if text == "" {
			continue
		}
		builder.WriteString(text)
		builder.WriteByte('\n')
	}
	return builder.String()
}

// speakerTranscript is the transcript a summary reads: canonicalTranscript's
// lines, each after its segment's speaker label (SpeakerLine).
func speakerTranscript(segments []StoredSegment) string {
	var builder strings.Builder
	for i := range segments {
		if strings.TrimSpace(segments[i].Text) == "" {
			continue
		}
		builder.WriteString(segments[i].SpeakerLine())
		builder.WriteByte('\n')
	}
	return builder.String()
}

func tableExists(tx *sql.Tx, name string) (bool, error) {
	var found int
	err := tx.QueryRow(`SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// SourceSessionIDs returns the sessions merged, directly or through another
// merge, into mergedID, whose recordings (and any raw recording kept beside
// one) hold the merged session's audio, in session time order.
func (s *SQLiteStore) SourceSessionIDs(mergedID string) ([]string, error) {
	return mergedSourceIDs(s.db, mergedID)
}

// RecordingDirectories returns the directories, besides the audio directory,
// that recordings are kept or erased in: that of every path in a session's
// audio_path or a deleted span's audio_path, where the path points (a
// relative one from the working directory, where the recorder writes
// filepath.Join(audio_dir, name) and recording.Resolve reads it first), as an
// absolute path, and those a whole-file erase was started in
// (RecordEraseDirectory) until ForgetEraseDirectories forgets them.
func (s *SQLiteStore) RecordingDirectories() ([]string, error) {
	rows, err := s.db.Query(`SELECT audio_path FROM sessions WHERE audio_path != ''
		UNION SELECT audio_path FROM deleted_segments WHERE audio_path != ''`)
	if err != nil {
		return nil, fmt.Errorf("list recording paths: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var dirs []string
	for rows.Next() {
		var paths string
		if err := rows.Scan(&paths); err != nil {
			return nil, fmt.Errorf("scan recording paths: %w", err)
		}
		for _, path := range recordingname.Entries(paths) {
			dir, err := filepath.Abs(filepath.Dir(path))
			if err != nil {
				return nil, fmt.Errorf("find the directory of recording %s: %w", path, err)
			}
			if !slices.Contains(dirs, dir) {
				dirs = append(dirs, dir)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate recording paths: %w", err)
	}
	erased, err := s.db.Query(`SELECT path FROM erase_directories`)
	if err != nil {
		return nil, fmt.Errorf("list erase directories: %w", err)
	}
	defer func() { _ = erased.Close() }()
	for erased.Next() {
		var dir string
		if err := erased.Scan(&dir); err != nil {
			return nil, fmt.Errorf("scan erase directory: %w", err)
		}
		if !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	if err := erased.Err(); err != nil {
		return nil, fmt.Errorf("iterate erase directories: %w", err)
	}
	return dirs, nil
}

// RecordEraseDirectory records dir, as an absolute path, before a whole-file
// erase in it begins (erase_directories), with the file system it is on. An
// erase cut off by a stop leaves its .erasing-* file there, and the row that
// named the file may be gone: the startup cleanup still reaches dir. A
// directory that is not there holds nothing to erase and is not recorded.
func (s *SQLiteStore) RecordEraseDirectory(dir string) error {
	return recordEraseDirectory(s.db, dir)
}

// execer is what writing a row needs: the database, or a transaction.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// recordEraseDirectory is RecordEraseDirectory in q: DeleteSession records
// in the transaction that deletes the row.
func recordEraseDirectory(q execer, dir string) error {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("find the erase directory %s: %w", dir, err)
	}
	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat erase directory %s: %w", dir, err)
	}
	if _, err := q.Exec(`INSERT OR IGNORE INTO erase_directories(path, device) VALUES(?, ?)`, dir, fileSystemOf(info)); err != nil {
		return fmt.Errorf("record erase directory %s: %w", dir, err)
	}
	return nil
}

// ForgetEraseDirectories forgets the erase directories among dirs that the
// startup cleanup has finished every erase left in. One that is not there, or
// is on another file system than the erase was (a disk not mounted, its mount
// point showing the file system below), was not cleaned and is kept for a
// later start. Nothing else erases while the cleanup runs, so no erase
// recorded since is forgotten.
func (s *SQLiteStore) ForgetEraseDirectories(dirs []string) error {
	for _, dir := range dirs {
		dir, err := filepath.Abs(dir)
		if err != nil {
			return fmt.Errorf("find the erase directory %s: %w", dir, err)
		}
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		if _, err := s.db.Exec(`DELETE FROM erase_directories WHERE path = ? AND device = ?`, dir, fileSystemOf(info)); err != nil {
			return fmt.Errorf("forget erase directory %s: %w", dir, err)
		}
	}
	return nil
}

// mergedSourceIDs returns the sessions merged, directly or through another
// merge, into sessionID, in session time order.
func mergedSourceIDs(q querier, sessionID string) ([]string, error) {
	rows, err := q.Query(`WITH RECURSIVE source(id) AS (
			SELECT id FROM sessions WHERE merged_into = ?
			UNION SELECT sessions.id FROM sessions JOIN source ON sessions.merged_into = source.id
		) SELECT sessions.id FROM sessions JOIN source ON sessions.id = source.id ORDER BY sessions.started_at ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list merged sources of session %s: %w", sessionID, err)
	}
	defer func() { _ = rows.Close() }()
	var sources []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan merged source of session %s: %w", sessionID, err)
		}
		sources = append(sources, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate merged sources of session %s: %w", sessionID, err)
	}
	return sources, nil
}

// HasPendingSplice reports whether a committed deletion for sessionID still
// requires its recording replacement to complete.
func (s *SQLiteStore) HasPendingSplice(sessionID string) (bool, error) {
	var count int
	if err := s.db.QueryRow(`SELECT count(*) FROM deleted_segments WHERE session_id = ? AND splice_complete = 0`, sessionID).Scan(&count); err != nil {
		return false, fmt.Errorf("query pending splice for %s: %w", sessionID, err)
	}
	return count > 0, nil
}

// OldestPendingSplice reports when the oldest committed deletion for sessionID
// started waiting for its recording splice.
func (s *SQLiteStore) OldestPendingSplice(sessionID string) (time.Time, bool, error) {
	var deletedAt string
	err := s.db.QueryRow(`SELECT deleted_at FROM deleted_segments
		WHERE session_id = ? AND splice_complete = 0
		ORDER BY rowid ASC LIMIT 1`, sessionID).Scan(&deletedAt)
	if err == sql.ErrNoRows {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("read oldest pending splice for %s: %w", sessionID, err)
	}
	at, err := time.Parse(time.RFC3339Nano, deletedAt)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("parse oldest pending splice for %s: %w", sessionID, err)
	}
	return at, true, nil
}

// deletionRecoveryOwns is the SQL condition of a session whose refinement
// and summary the start's deletion recovery makes (cmd's
// segmentDeleteRunner.recoverPendingSplices): one that a segment deletion or
// "Delete text" changed, not merged or active, with audio to refine, whose
// refinement is still pending, as the deletion set it, or whose summary is
// pending. A summary running now is not the recovery's: the pass that
// started it makes it (the start's backfill, online or as a batch job), and
// one the last run left running is pending again before either pass
// (RecoverInterruptedSummaries). The deletion runner refines and summarizes
// the session after its splice, or after "Delete text", so a stop between
// the two leaves such a session. The recovery finishes a splice still
// pending first (PendingSplices), then takes the rest (DeletionsToRefine).
// The start's summary backfill leaves these sessions to it
// (GetSessionsForStartBackfill), so each summary has one maker at the start.
// One with no audio to refine is the backfill's. One whose refinement a stop
// cut off, which the start's automatic retry owns (StartRetryOwns, as the
// start's recovery read it), is that retry's: the retry refines it, and its
// refinement's commit or its end makes the summary. This condition reads
// the row; the recovery's lists leave the retry's sessions out
// (DeletionRecoveryOwns, DeletionsToRefine), and the start's backfill
// leaves out both.
const deletionRecoveryOwns = `status NOT IN ('` + SessionActive + `', '` + SessionMerged + `')
	AND (EXISTS (SELECT 1 FROM deleted_segments WHERE deleted_segments.session_id = sessions.id)
	     OR EXISTS (SELECT 1 FROM deleted_text_spans WHERE deleted_text_spans.session_id = sessions.id))
	AND audio_path != '' AND refinement_status != '` + RefinementNoAudio + `'
	AND (refinement_status = '` + RefinementPending + `' OR summary_status = '` + SummaryPending + `')`

// DeletionsToRefine returns the sessions the start's deletion recovery owns
// (deletionRecoveryOwns, but the start's automatic retry's: StartRetryOwns)
// whose recording has no splice pending: their refinement or summary has
// not run since the deletion. The Drive replacement waits for both, so the
// startup recovery runs them.
func (s *SQLiteStore) DeletionsToRefine() ([]string, error) {
	rows, err := s.db.Query(`SELECT id FROM sessions
		WHERE ` + deletionRecoveryOwns + `
		  AND NOT EXISTS (SELECT 1 FROM deleted_segments WHERE deleted_segments.session_id = sessions.id AND splice_complete = 0)
		ORDER BY started_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("list segment deletions to refine: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan segment deletion to refine: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate segment deletions to refine: %w", err)
	}
	return s.withoutStartRetries(ids), nil
}

// DeletionRecoveryOwns reports whether the start's deletion recovery owns
// session id (deletionRecoveryOwns, but the start's automatic retry's:
// StartRetryOwns): whether it, and not the start's summary backfill
// (GetSessionsForStartBackfill) or its retry, makes the session's summary.
// The recovery reads it before it makes the summary of a session whose cut
// it could not finish.
func (s *SQLiteStore) DeletionRecoveryOwns(id string) (bool, error) {
	if s.StartRetryOwns(id) {
		return false, nil
	}
	var owns bool
	if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM sessions WHERE id = ? AND `+deletionRecoveryOwns+`)`, id).Scan(&owns); err != nil {
		return false, fmt.Errorf("read whether the start's deletion recovery owns session %s: %w", id, err)
	}
	return owns, nil
}

// dropSupersededEvents removes, for each session in sessionIDs (the sessions
// that held a deleted segment), the stored events the deletion supersedes:
// its summary_ready events, whose summary is made again, and all its live
// transcript events. A live event names its session but no segment, and its
// times are the live stream's, so it cannot be tied to the deleted refined
// segment; the refined transcript replaces it. No event is edited by matching
// its text.
func dropSupersededEvents(tx *sql.Tx, sessionIDs []string) error {
	seen := make(map[string]struct{}, len(sessionIDs))
	for _, sessionID := range sessionIDs {
		if sessionID == "" {
			continue
		}
		if _, duplicate := seen[sessionID]; duplicate {
			continue
		}
		seen[sessionID] = struct{}{}
		if _, err := tx.Exec(`DELETE FROM mcp_events
			WHERE json_valid(payload)
			  AND (event_type IN ('live_transcript', 'live_transcript_interim', 'summary_ready')
				OR COALESCE(json_extract(payload, '$.type'), '') IN ('live_transcript', 'live_transcript_interim', 'summary_ready'))
			  AND COALESCE(json_extract(payload, '$.session_id'), '') = ?`, sessionID); err != nil {
			return fmt.Errorf("drop superseded events for session %s: %w", sessionID, err)
		}
	}
	return nil
}

// MissingCompletedSplices returns cut recordings that vanished locally while
// their session still owes Drive a replacement. Their persisted cut spans are
// complete, so normal pending-splice recovery does not list them.
func (s *SQLiteStore) MissingCompletedSplices(audioDir string) ([]DeletedSpan, error) {
	rows, err := s.db.Query(`SELECT deleted_segments.session_id, deleted_segments.audio_path, deleted_segments.start, deleted_segments.end, deleted_segments.sha256_before, deleted_segments.sha256_after
		FROM deleted_segments JOIN sessions ON sessions.id = deleted_segments.session_id
		WHERE deleted_segments.splice_complete = 1 AND sessions.drive_replace_pending = 1
		ORDER BY deleted_segments.rowid ASC`)
	if err != nil {
		return nil, fmt.Errorf("query missing completed deleted spans: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var spans []DeletedSpan
	for rows.Next() {
		var span DeletedSpan
		if err := rows.Scan(&span.SessionID, &span.AudioPath, &span.Start, &span.End, &span.SHA256Before, &span.SHA256After); err != nil {
			return nil, fmt.Errorf("scan missing completed deleted span: %w", err)
		}
		if _, err := os.Stat(recordingname.Resolve(span.AudioPath, audioDir)); errors.Is(err, os.ErrNotExist) {
			spans = append(spans, span)
		} else if err != nil {
			return nil, fmt.Errorf("stat completed deleted recording %s: %w", span.AudioPath, err)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate missing completed deleted spans: %w", err)
	}
	return spans, nil
}

// CompletedSplicesForRecording returns all completed cuts of one recording in
// the order they were made, so a pre-cut Drive copy can be replayed safely.
func (s *SQLiteStore) CompletedSplicesForRecording(sessionID, recordingPath string) ([]DeletedSpan, error) {
	rows, err := s.db.Query(`SELECT session_id, audio_path, start, end, sha256_before, sha256_after
		FROM deleted_segments WHERE session_id = ? AND splice_complete = 1
		ORDER BY rowid ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("query completed deleted spans for session %s: %w", sessionID, err)
	}
	defer func() { _ = rows.Close() }()
	var spans []DeletedSpan
	name := filepath.Base(recordingPath)
	for rows.Next() {
		var span DeletedSpan
		if err := rows.Scan(&span.SessionID, &span.AudioPath, &span.Start, &span.End, &span.SHA256Before, &span.SHA256After); err != nil {
			return nil, fmt.Errorf("scan completed deleted span for session %s: %w", sessionID, err)
		}
		if filepath.Base(span.AudioPath) == name {
			spans = append(spans, span)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate completed deleted spans for session %s: %w", sessionID, err)
	}
	return spans, nil
}

// PendingSplices returns deletions whose recording still has the pre-splice
// hash, plus rows whose recording is absent and must be restored first. It
// finds each recording where recording.Resolve finds it in audioDir. A row
// with the recorded post-splice hash is completed before this returns.
func (s *SQLiteStore) PendingSplices(audioDir string) ([]DeletedSpan, error) {
	rows, err := s.db.Query(`SELECT session_id, audio_path, start, end, sha256_before, sha256_after FROM deleted_segments WHERE splice_complete = 0 ORDER BY rowid ASC`)
	if err != nil {
		return nil, fmt.Errorf("query deleted spans: %w", err)
	}

	type completedSplice struct {
		span      DeletedSpan
		recording string
	}
	var pending []DeletedSpan
	var complete []completedSplice
	for rows.Next() {
		var span DeletedSpan
		if err := rows.Scan(&span.SessionID, &span.AudioPath, &span.Start, &span.End, &span.SHA256Before, &span.SHA256After); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan deleted span: %w", err)
		}
		path := recordingname.Resolve(span.AudioPath, audioDir)
		hash, err := recordingname.SHA256(path)
		switch {
		case errors.Is(err, os.ErrNotExist), hash == span.SHA256Before:
			pending = append(pending, span)
		case err != nil:
			_ = rows.Close()
			return nil, fmt.Errorf("hash deleted recording %s: %w", path, err)
		case hash == span.SHA256After:
			complete = append(complete, completedSplice{span: span, recording: path})
		default:
			pending = append(pending, span)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate deleted spans: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close deleted spans: %w", err)
	}
	for i := range complete {
		if err := flushRecordingDirectory(s, complete[i].recording); err != nil {
			return nil, err
		}
		if err := s.MarkSpliceComplete(&complete[i].span); err != nil {
			return nil, err
		}
	}
	return pending, nil
}

// flushRecordingDirectory flushes the directory holding recording, so the
// rename that put the spliced recording there is on disk before the splice is
// marked complete: after a power loss the mark must not stand beside the
// unspliced recording, which the Drive replacement would upload as the clean
// copy. It flushes nothing for a store that skips its flushes
// (openSQLiteStore).
var flushRecordingDirectory = func(s *SQLiteStore, recording string) error {
	if err := s.syncFile(filepath.Dir(recording)); err != nil {
		return fmt.Errorf("flush recording directory of %s: %w", recording, err)
	}
	return nil
}

// MarkSpliceComplete lets garbage collection proceed after the recording has
// been atomically replaced with the span's expected post-splice bytes. In the
// same transaction, the first time it marks the span, it moves the spans
// "Delete text" recorded in the recording's pre-splice bytes to where their
// words are in the spliced one (moveTextDeletionSpans), moves or drops the
// recording's refused cuts the same way (moveRefusedCutsAfterSplice), and it
// clears the session's pending Drive replacement when the deletion owes Drive
// nothing (settleUnownedDriveReplacement).
func (s *SQLiteStore) MarkSpliceComplete(span *DeletedSpan) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin marking deleted span complete: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	match := `session_id = ? AND audio_path = ? AND start = ? AND end = ? AND sha256_before = ? AND sha256_after = ?`
	args := []any{span.SessionID, span.AudioPath, span.Start, span.End, span.SHA256Before, span.SHA256After}
	result, err := tx.Exec(`UPDATE deleted_segments SET splice_complete = 1 WHERE splice_complete = 0 AND `+match, args...)
	if err != nil {
		return fmt.Errorf("mark deleted span complete: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count completed deleted span: %w", err)
	}
	if rows == 0 {
		var marked int
		if err := tx.QueryRow(`SELECT count(*) FROM deleted_segments WHERE `+match, args...).Scan(&marked); err != nil {
			return fmt.Errorf("read deleted span: %w", err)
		}
		if marked == 0 {
			return fmt.Errorf("mark deleted span complete: %w", sql.ErrNoRows)
		}
	} else {
		if err := moveTextDeletionSpans(tx, span); err != nil {
			return err
		}
		if err := moveRefusedCutsAfterSplice(tx, span); err != nil {
			return err
		}
		if err := moveRefinedWordsAfterSplice(tx, span); err != nil {
			return err
		}
	}
	if err := settleUnownedDriveReplacement(tx, span.SessionID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit marking deleted span complete: %w", err)
	}
	return nil
}

// StoredSegment is a segment as the segments table holds it: the transcript
// segment every reader sees, where its words are among the session's refined
// words, and which merged source recorded it. Only storage, and tools that
// measure deletions, read the rest.
type StoredSegment struct {
	transcribe.Segment
	RecordingOrdinal int
	FirstWordOrdinal int
	LastWordOrdinal  int
	// UntimedSourceID names the merged source an untimed segment came from.
	UntimedSourceID string
	// SourceSessionID names the merged source that recorded the segment.
	SourceSessionID string
}

func (s *SQLiteStore) GetSegments(sessionID string) ([]transcribe.Segment, error) {
	stored, err := s.StoredSegments(sessionID)
	if err != nil {
		return nil, err
	}
	return transcriptSegments(stored), nil
}

// SegmentsBetween reads a session's final segments whose wall-clock
// timestamps fall within the inclusive bounds, oldest first. Segment stream
// times restart whenever a transcription socket rotates, so this uses the
// timestamp column rather than StartTime and EndTime.
func (s *SQLiteStore) SegmentsBetween(sessionID string, from, to time.Time) ([]transcribe.Segment, error) {
	session, err := s.GetSession(sessionID)
	if errors.Is(err, sql.ErrNoRows) || session.Status == SessionMerged {
		return []transcribe.Segment{}, nil
	}
	if err != nil {
		return nil, err
	}

	where, args := []string{"session_id = ?"}, []any{sessionID}
	if !from.IsZero() {
		where = append(where, "julianday(timestamp) >= julianday(?)")
		args = append(args, from.UTC().Format(time.RFC3339Nano))
	}
	if !to.IsZero() {
		where = append(where, "julianday(timestamp) <= julianday(?)")
		args = append(args, to.UTC().Format(time.RFC3339Nano))
	}
	rows, err := s.db.Query(`SELECT `+segmentColumns+` FROM segments WHERE `+strings.Join(where, " AND ")+` ORDER BY julianday(timestamp), id`, args...)
	if err != nil {
		return nil, fmt.Errorf("query segments between times for session %s: %w", sessionID, err)
	}
	stored, err := scanSegments(rows, "between times for session "+sessionID)
	if err != nil {
		return nil, err
	}
	return transcriptSegments(stored), nil
}

// SegmentsInRange reads a session's final segments whose stored time, rounded
// down to the millisecond, is after sinceMs and not after untilMs (both Unix
// milliseconds), oldest first. It is SegmentsBetween's half-open twin: a
// reader's ranges meet at an untilMs, so the exclusive lower bound gives a
// line at that boundary to the earlier range alone. Both the bound and the
// order are decided in Go on the stored time, not in SQL: julianday carries a
// sub-millisecond error, and SQLite's parser rounds a time to the nearest
// millisecond, so a line at x.999 ms would fall out of the range that ends at
// x, and two lines inside one millisecond would order by the id, not the time.
func (s *SQLiteStore) SegmentsInRange(sessionID string, sinceMs, untilMs int64) ([]transcribe.Segment, error) {
	session, err := s.GetSession(sessionID)
	if errors.Is(err, sql.ErrNoRows) || session.Status == SessionMerged {
		return []transcribe.Segment{}, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT `+segmentColumns+` FROM segments WHERE session_id = ?`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("query segments in range for session %s: %w", sessionID, err)
	}
	stored, err := scanSegments(rows, "in range for session "+sessionID)
	if err != nil {
		return nil, err
	}
	segments := make([]transcribe.Segment, 0, len(stored))
	for i := range stored {
		ms := stored[i].Timestamp.UnixMilli()
		if ms > sinceMs && ms <= untilMs {
			segments = append(segments, stored[i].Segment)
		}
	}
	// Order by the stored time the filter uses, then the id: julianday in SQL
	// would tie two lines a fraction of a millisecond apart and fall back to
	// the id, which a restore's reinsertion can leave in the wrong order.
	slices.SortStableFunc(segments, func(a, b transcribe.Segment) int {
		if c := a.Timestamp.Compare(b.Timestamp); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return segments, nil
}

// StoredSegments returns the session's segments with their storage
// bookkeeping; a merged-away session has none.
func (s *SQLiteStore) StoredSegments(sessionID string) ([]StoredSegment, error) {
	session, err := s.GetSession(sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return []StoredSegment{}, nil
	}
	if err != nil {
		return nil, err
	}
	if session.Status == SessionMerged {
		return []StoredSegment{}, nil
	}
	return getSegments(s.db, sessionID)
}

// transcriptSegments drops the storage bookkeeping from stored segments.
func transcriptSegments(stored []StoredSegment) []transcribe.Segment {
	segments := make([]transcribe.Segment, len(stored))
	for i := range stored {
		segments[i] = stored[i].Segment
	}
	return segments
}

// segmentColumns are the segments columns scanSegments reads, in its order.
const segmentColumns = `id, speaker, text, start_time, end_time, timestamp,
		        transcript_revision, recording_path, recording_sha256, recording_ordinal,
		        first_word_ordinal, last_word_ordinal, untimed, untimed_source_id, source_session_id`

func getSegments(q querier, sessionID string) ([]StoredSegment, error) {
	rows, err := q.Query(`SELECT `+segmentColumns+` FROM segments WHERE session_id = ? ORDER BY id ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("query segments for session %s: %w", sessionID, err)
	}
	return scanSegments(rows, "for session "+sessionID)
}

// scanSegments reads segmentColumns rows and closes them; what names the
// rows in an error.
func scanSegments(rows *sql.Rows, what string) ([]StoredSegment, error) {
	defer func() { _ = rows.Close() }()
	segments := make([]StoredSegment, 0, 32)
	for rows.Next() {
		var seg StoredSegment
		var ts string
		if err := rows.Scan(&seg.ID, &seg.Speaker, &seg.Text, &seg.StartTime, &seg.EndTime, &ts,
			&seg.TranscriptRevision, &seg.RecordingPath, &seg.RecordingSHA256, &seg.RecordingOrdinal,
			&seg.FirstWordOrdinal, &seg.LastWordOrdinal, &seg.Untimed, &seg.UntimedSourceID, &seg.SourceSessionID); err != nil {
			return nil, fmt.Errorf("scan segment %s: %w", what, err)
		}
		parsedTS, err := time.Parse(time.RFC3339Nano, ts)
		if err != nil {
			return nil, fmt.Errorf("parse segment timestamp %s: %w", what, err)
		}
		seg.Timestamp = parsedTS
		segments = append(segments, seg)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate segment rows %s: %w", what, err)
	}
	return segments, nil
}

func (s *SQLiteStore) GetSegmentsInTimeRange(sessionID string, startTime, endTime float64) ([]transcribe.Segment, error) {
	session, err := s.GetSession(sessionID)
	if err != nil {
		return nil, err
	}
	if session.Status == SessionMerged {
		return []transcribe.Segment{}, nil
	}
	rows, err := s.db.Query(`SELECT `+segmentColumns+` FROM segments
		 WHERE session_id = ? AND start_time >= ? AND end_time <= ? AND untimed = 0
		 ORDER BY start_time`,
		sessionID, startTime, endTime,
	)
	if err != nil {
		return nil, fmt.Errorf("query segments in time range for session %s: %w", sessionID, err)
	}
	stored, err := scanSegments(rows, "in time range for session "+sessionID)
	if err != nil {
		return nil, err
	}
	return transcriptSegments(stored), nil
}
