package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// hasVoices is the condition, on a sessions row, that the session still has
// per-voice data: a speaker map that names someone, or a segment or refined
// word with a speaker number.
const hasVoices = `(sessions.speaker_names NOT IN ('', '{}')
	OR EXISTS (SELECT 1 FROM segments WHERE segments.session_id = sessions.id AND segments.speaker >= 0)
	OR EXISTS (SELECT 1 FROM refined_words WHERE refined_words.session_id = sessions.id AND refined_words.speaker >= 0))`

// EraseMeetingVoices erases the per-voice data of every meeting whose end is
// at or before before (R6 deletes it 7 days after the meeting): of each of
// its sessions, and of each session merged into one of them, that still has
// any (hasVoices). For each such session, in a transaction of its own, it
// copies onto every segment and refined word the name the session's speaker
// map gives its speaker number, as a proposed name (the summarizer proposes a
// name only from what was said); writes the canonical transcript under the
// lines' names (segmentTranscript) when its segments hold the session's text
// and one of them carries a name; sets every speaker number to -1 and the
// speaker map to {}; drops the session's stored live transcript events,
// which hold speaker numbers; and marks the session's voices erased
// (sessions.voices_erased), so a refinement or summary that lands later
// stores none. A segment that already has a name keeps it. The words and
// their times stay. A session with nothing left to erase that is not marked
// (an erase before the mark existed) is marked.
//
// Then it erases the sessions' old speaker numbers and maps from the
// write-ahead log and the pre-migration backup, as a deletion erases its
// words (scrubBackupVoices for a backup of an older schema). That erase is
// owed from each session's commit until it is done: a failure returns an
// error, and RetryOwedErasure finishes it at the next start or sync sweep.
// It returns the sessions it erased, in the order they started; a session
// with nothing left to erase is not erased again.
func (s *SQLiteStore) EraseMeetingVoices(ctx context.Context, before time.Time) ([]string, error) {
	ids, err := s.sessionsWithMeetingVoices(ctx, before)
	if err != nil {
		return nil, err
	}
	var erased []string
	var owed string
	earlierOwed := false
	var eraseErr error
	for _, id := range ids {
		number, earlier, done, err := s.eraseSessionVoices(ctx, id)
		if err != nil {
			eraseErr = err
			break
		}
		if !done {
			continue
		}
		if len(erased) == 0 {
			earlierOwed = earlier
		}
		owed = number
		erased = append(erased, id)
	}
	if len(erased) > 0 {
		if err := s.eraseVoicesAfterCommit(owed, earlierOwed, erased); err != nil {
			eraseErr = errors.Join(eraseErr, fmt.Errorf("erase the voices of sessions %v from the database log and backup: %w", erased, err))
		}
	}
	return erased, eraseErr
}

// sessionsWithMeetingVoices lists the sessions of the meetings that ended at
// or before before, and the sessions merged, directly or through another
// merge, into one of them, that have per-voice data (hasVoices) or are not
// marked erased, in the order they started.
func (s *SQLiteStore) sessionsWithMeetingVoices(ctx context.Context, before time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `WITH RECURSIVE held(id) AS (
			SELECT ms.session_id FROM meeting_sessions AS ms JOIN meetings AS m ON m.id = ms.meeting_id
			WHERE m.end_at != '' AND m.end_at <= ?
			UNION SELECT sessions.id FROM sessions JOIN held ON sessions.merged_into = held.id
		) SELECT sessions.id FROM sessions JOIN held ON held.id = sessions.id
		WHERE (sessions.voices_erased = 0 OR `+hasVoices+`)
		ORDER BY sessions.started_at, sessions.id`, formatMeetingTime(before))
	if err != nil {
		return nil, fmt.Errorf("list the sessions of meetings ended by %s that have voices: %w", formatMeetingTime(before), err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan a session of a meeting: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate the sessions of meetings: %w", err)
	}
	return ids, nil
}

// eraseSessionVoices erases session id's per-voice data in one transaction
// (EraseMeetingVoices), which records the erase from the write-ahead log and
// the backup owed (recordOwedErase): it returns the owed deletion number, and
// whether an earlier one was owed already. done is false, and nothing
// changes but the mark, when the session has no per-voice data left.
func (s *SQLiteStore) eraseSessionVoices(ctx context.Context, id string) (owed string, earlier, done bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, false, fmt.Errorf("begin erasing the voices of session %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET voices_erased = 1 WHERE id = ? AND voices_erased = 0`, id); err != nil {
		return "", false, false, fmt.Errorf("mark the voices of session %s erased: %w", id, err)
	}
	var voices bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sessions WHERE id = ? AND `+hasVoices+`)`, id).Scan(&voices); err != nil {
		return "", false, false, fmt.Errorf("read whether session %s has voices: %w", id, err)
	}
	if !voices {
		if err := tx.Commit(); err != nil {
			return "", false, false, fmt.Errorf("commit marking the voices of session %s erased: %w", id, err)
		}
		return "", false, false, nil
	}
	var refinedTranscript, refinementStatus string
	var refinedRevision int
	if err := tx.QueryRowContext(ctx, `SELECT refined_transcript, refinement_status, refined_revision FROM sessions WHERE id = ?`, id).Scan(&refinedTranscript, &refinementStatus, &refinedRevision); err != nil {
		return "", false, false, fmt.Errorf("read the transcript of session %s: %w", id, err)
	}
	if err := eraseVoicesIn(tx, id, allVoiceColumns); err != nil {
		return "", false, false, err
	}
	// The segments hold the session's text unless an older refinement, which
	// kept no words, replaced it (canonicalize).
	refined := refinementStatus == RefinementCompleted && strings.TrimSpace(refinedTranscript) != ""
	if !refined || refinedRevision > 0 {
		segments, err := getSegments(tx, id)
		if err != nil {
			return "", false, false, err
		}
		if namedLines(segments) {
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET canonical_transcript = ? WHERE id = ?`, speakerTranscript(segments), id); err != nil {
				return "", false, false, fmt.Errorf("write the named transcript of session %s: %w", id, err)
			}
		}
	}
	if err := dropLiveTranscriptEvents(tx, []string{id}); err != nil {
		return "", false, false, err
	}
	if owed, earlier, err = recordOwedErase(tx); err != nil {
		return "", false, false, err
	}
	if err := tx.Commit(); err != nil {
		return "", false, false, fmt.Errorf("commit erasing the voices of session %s: %w", id, err)
	}
	return owed, earlier, true, nil
}

// voiceColumns says which per-voice columns a database has: the store's
// has them all; an older pre-migration backup may lack some.
type voiceColumns struct {
	segmentSpeakers, segmentNames, wordSpeakers, wordNames, speakerMap bool
}

var allVoiceColumns = voiceColumns{segmentSpeakers: true, segmentNames: true, wordSpeakers: true, wordNames: true, speakerMap: true}

// eraseVoicesIn copies, in tx, the names session id's speaker map gives its
// speaker numbers onto its segments and refined words that have none, as
// proposed names, then sets their speaker numbers to -1 and its speaker map
// to {}, in the columns cols says tx's database has.
func eraseVoicesIn(tx *sql.Tx, id string, cols voiceColumns) error {
	if cols.speakerMap {
		var raw string
		err := tx.QueryRow(`SELECT speaker_names FROM sessions WHERE id = ?`, id).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read the speaker map of session %s: %w", id, err)
		}
		for speaker, name := range speakerMapNames(raw) {
			for _, table := range []struct {
				name string
				has  bool
			}{{"segments", cols.segmentSpeakers && cols.segmentNames}, {"refined_words", cols.wordSpeakers && cols.wordNames}} {
				if !table.has {
					continue
				}
				if _, err := tx.Exec(`UPDATE `+table.name+` SET speaker_name = ?, speaker_name_proposed = 1
					WHERE session_id = ? AND speaker = ? AND speaker_name = ''`, name, id, speaker); err != nil {
					return fmt.Errorf("name speaker %d of session %s in %s: %w", speaker, id, table.name, err)
				}
			}
		}
	}
	for _, table := range []struct {
		name string
		has  bool
	}{{"segments", cols.segmentSpeakers}, {"refined_words", cols.wordSpeakers}} {
		if !table.has {
			continue
		}
		if _, err := tx.Exec(`UPDATE `+table.name+` SET speaker = -1 WHERE session_id = ? AND speaker >= 0`, id); err != nil {
			return fmt.Errorf("erase the speaker numbers of session %s in %s: %w", id, table.name, err)
		}
	}
	if cols.speakerMap {
		if _, err := tx.Exec(`UPDATE sessions SET speaker_names = '{}' WHERE id = ? AND speaker_names != '{}'`, id); err != nil {
			return fmt.Errorf("erase the speaker map of session %s: %w", id, err)
		}
	}
	return nil
}

// speakerMapNames reads a speaker map (sessions.speaker_names, the
// summarizer's speakers keyed by speaker number) as the name of each speaker
// number it names. A map that does not parse names nobody: it is erased all
// the same.
func speakerMapNames(raw string) map[int]string {
	var entries map[string]struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil
	}
	names := make(map[int]string, len(entries))
	for key, entry := range entries {
		speaker, err := strconv.Atoi(strings.TrimSpace(key))
		name := strings.TrimSpace(entry.Name)
		if err != nil || speaker < 0 || name == "" {
			continue
		}
		names[speaker] = name
	}
	return names
}

// erasedLine is the time span of a refined word or segment of a session
// whose voices are erased, in its recording, and the name it keeps.
type erasedLine struct {
	path, sha  string
	start, end float64
	name       string
	proposed   bool
}

func erasedLines(tx *sql.Tx, query string, args ...any) ([]erasedLine, error) {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var lines []erasedLine
	for rows.Next() {
		var l erasedLine
		if err := rows.Scan(&l.path, &l.sha, &l.start, &l.end, &l.name, &l.proposed); err != nil {
			return nil, err
		}
		lines = append(lines, l)
	}
	return lines, rows.Err()
}

// erasedLineAt returns the line of lines that match takes whose span holds
// time at.
func erasedLineAt(lines []erasedLine, match func(*erasedLine) bool, at float64) (*erasedLine, bool) {
	for i := range lines {
		if match(&lines[i]) && lines[i].start <= at && at <= lines[i].end {
			return &lines[i], true
		}
	}
	return nil, false
}

// withErasedVoices is words, a refinement of session sessionID whose voices
// are erased, as the erase leaves a session's words: with no speaker number,
// and each under the name of what the session held at its time before the
// refinement replaces it (read in tx): the refined word of revision of the
// same recording, else the line of that recording or the live line. A
// deletion's refinement reads the recording its splice made, which the
// remaining words were moved to (moveRefinedWordsAfterSplice). A word at a
// time nothing held is unnamed.
func withErasedVoices(tx *sql.Tx, sessionID string, revision int, words []RefinedWord) ([]RefinedWord, error) {
	held, err := erasedLines(tx, `SELECT recording_path, recording_sha256, start_time, end_time, speaker_name, speaker_name_proposed
		FROM refined_words WHERE session_id = ? AND transcript_revision = ?`, sessionID, revision)
	if err != nil {
		return nil, fmt.Errorf("read the erased words of session %s: %w", sessionID, err)
	}
	lines, err := erasedLines(tx, `SELECT recording_path, recording_sha256, start_time, end_time, speaker_name, speaker_name_proposed
		FROM segments WHERE session_id = ? AND untimed = 0`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("read the erased lines of session %s: %w", sessionID, err)
	}
	erased := make([]RefinedWord, len(words))
	for i := range words {
		w := words[i]
		w.Speaker, w.SpeakerName, w.SpeakerNameProposed = -1, "", false
		at := (w.Start + w.End) / 2
		sameRecording := func(l *erasedLine) bool { return l.path == w.RecordingPath && l.sha == w.RecordingSHA256 }
		l, ok := erasedLineAt(held, sameRecording, at)
		if !ok {
			l, ok = erasedLineAt(lines, func(l *erasedLine) bool { return sameRecording(l) || l.path == "" }, at)
		}
		if ok {
			w.SpeakerName, w.SpeakerNameProposed = l.name, l.proposed
		}
		erased[i] = w
	}
	return erased, nil
}

// dropLiveTranscriptEvents removes, in tx, the stored live transcript events
// of sessions ids: each holds its speaker's number.
func dropLiveTranscriptEvents(tx *sql.Tx, ids []string) error {
	placeholders, args := placeholderList(ids)
	if _, err := tx.Exec(`DELETE FROM mcp_events
		WHERE json_valid(payload)
		  AND (event_type IN ('live_transcript', 'live_transcript_interim')
			OR COALESCE(json_extract(payload, '$.type'), '') IN ('live_transcript', 'live_transcript_interim'))
		  AND COALESCE(json_extract(payload, '$.session_id'), '') IN (`+placeholders+`)`, args...); err != nil {
		return fmt.Errorf("drop the live transcript events of sessions %v: %w", ids, err)
	}
	return nil
}

// eraseVoicesAfterCommit erases committed voice erases (sessionIDs) from
// the write-ahead log and the pre-migration backup (scrubBackupVoices when
// the backup has an older schema), as eraseAfterSessionDeletion does a
// session delete, and clears the owed erase the last of their transactions
// recorded (owed) unless a later deletion has recorded one since. When an
// erase was owed before the first of them (earlierOwed), it runs the erase a
// retry runs, which covers both.
func (s *SQLiteStore) eraseVoicesAfterCommit(owed string, earlierOwed bool, sessionIDs []string) error {
	s.eraseMu.Lock()
	defer s.eraseMu.Unlock()
	var err error
	if earlierOwed {
		err = s.eraseEveryOwed(false)
	} else {
		err = s.eraseDeletion(func(backup *sql.DB) error { return scrubBackupVoices(backup, sessionIDs) })
	}
	if err == nil {
		err = clearOwedErase(s.db, owed)
	}
	return err
}

// scrubBackupVoices erases the per-voice data of sessions sessionIDs from
// the backup, in its own schema (scrubBackupInPlace), as eraseVoicesIn does
// in the database: in the columns of it the backup has, and with their live
// transcript events. A canonical transcript that is the labelled lines of the
// backup's own segments (speakerTranscript), as a meeting's notes run writes
// it, names an unnamed line's speaker by number: it is written again from the
// erased segments, as the database's is. Any other transcript (words alone,
// or an older refinement's text beside kept live lines) stays as it is.
func scrubBackupVoices(backup *sql.DB, sessionIDs []string) error {
	return scrubBackupInPlace(backup, func(tx *sql.Tx, columns func(table string) (map[string]bool, error)) error {
		segments, err := columns("segments")
		if err != nil {
			return err
		}
		words, err := columns("refined_words")
		if err != nil {
			return err
		}
		sessions, err := columns("sessions")
		if err != nil {
			return err
		}
		cols := voiceColumns{
			segmentSpeakers: segments["session_id"] && segments["speaker"],
			segmentNames:    segments["speaker_name"] && segments["speaker_name_proposed"],
			wordSpeakers:    words["session_id"] && words["speaker"],
			wordNames:       words["speaker_name"] && words["speaker_name_proposed"],
			speakerMap:      sessions["id"] && sessions["speaker_names"],
		}
		var labelled []string
		if segments["session_id"] && segments["speaker"] && segments["speaker_name"] && segments["speaker_name_proposed"] && segments["text"] &&
			sessions["id"] && sessions["canonical_transcript"] {
			for _, id := range sessionIDs {
				var canonical string
				err := tx.QueryRow(`SELECT canonical_transcript FROM sessions WHERE id = ?`, id).Scan(&canonical)
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				if err != nil {
					return fmt.Errorf("backup: read the transcript of session %s: %w", id, err)
				}
				lines, err := backupSpeakerTranscript(tx, id)
				if err != nil {
					return err
				}
				if canonical != "" && canonical == lines {
					labelled = append(labelled, id)
				}
			}
		}
		for _, id := range sessionIDs {
			if err := eraseVoicesIn(tx, id, cols); err != nil {
				return fmt.Errorf("backup: %w", err)
			}
		}
		for _, id := range labelled {
			lines, err := backupSpeakerTranscript(tx, id)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE sessions SET canonical_transcript = ? WHERE id = ?`, lines, id); err != nil {
				return fmt.Errorf("backup: erase the speaker numbers of session %s's transcript: %w", id, err)
			}
		}
		if events, err := columns("mcp_events"); err != nil {
			return err
		} else if events["payload"] && events["event_type"] {
			if err := dropLiveTranscriptEvents(tx, sessionIDs); err != nil {
				return fmt.Errorf("backup: %w", err)
			}
		}
		return nil
	})
}

// backupSpeakerTranscript is speakerTranscript of session id's segments in a
// backup, read in tx from the columns every schema with segment names has.
func backupSpeakerTranscript(tx *sql.Tx, id string) (string, error) {
	rows, err := tx.Query(`SELECT speaker, speaker_name, speaker_name_proposed, text FROM segments WHERE session_id = ? ORDER BY id`, id)
	if err != nil {
		return "", fmt.Errorf("backup: read the lines of session %s: %w", id, err)
	}
	defer func() { _ = rows.Close() }()
	var segments []StoredSegment
	for rows.Next() {
		var segment StoredSegment
		if err := rows.Scan(&segment.Speaker, &segment.SpeakerName, &segment.SpeakerNameProposed, &segment.Text); err != nil {
			return "", fmt.Errorf("backup: read the lines of session %s: %w", id, err)
		}
		segments = append(segments, segment)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("backup: read the lines of session %s: %w", id, err)
	}
	return speakerTranscript(segments), nil
}
