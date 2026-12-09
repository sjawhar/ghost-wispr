package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	recordingname "github.com/sjawhar/ghost-wispr/internal/recording"
)

// questionHeardSlack widens a deleted segment's span on each side when it is
// matched against the record's heard spans. Both are on the capture clock
// (a recording begins at its session's started_at, session.Manager's
// recordingStart, and an exchange's words are timed as the live stream
// captured them), but each by its own reading of it; words heard at a
// segment's edge go with it.
const questionHeardSlack = time.Second

// eraseQuestionsHeardIn deletes, in tx, the voice record's heard and said
// rows (voice_record) of sessions whose heard span overlaps from to to,
// widened by questionHeardSlack: the room's and the voice's words that a
// segment deletion took off the unit. A zero from has no lower bound: every
// row heard up to to goes. It records the span, with no words, for each
// session (voice_question_erasures; "" for no lower bound), so a heard or
// said row whose write lands after the deletion is refused (AddVoiceItem):
// the voice writes apart from the deletion, and can come late. The record's
// other rows stay: a write's or a message's text is what was sent, or was to
// be sent, outside the unit, a call holds no words, and a reply is an agent's
// text.
func eraseQuestionsHeardIn(tx *sql.Tx, sessions []string, from, to time.Time) error {
	lower, upper := "", recordTime(to.Add(questionHeardSlack))
	if !from.IsZero() {
		lower = recordTime(from.Add(-questionHeardSlack))
	}
	for _, session := range sessions {
		if _, err := tx.Exec(`INSERT INTO voice_question_erasures(session_id, heard_from, heard_to) VALUES(?, ?, ?)`, session, lower, upper); err != nil {
			return fmt.Errorf("record the erased span of the deleted segment's words: %w", err)
		}
	}
	placeholders, args := placeholderList(sessions)
	args = append(args, upper, lower)
	if _, err := tx.Exec(`DELETE FROM voice_record WHERE session_id IN (`+placeholders+`) AND kind IN ('heard', 'said') AND heard_from <= ? AND heard_to >= ?`, args...); err != nil {
		return fmt.Errorf("erase the voice record's words heard in the deleted segment: %w", err)
	}
	return nil
}

// eraseQuestionsHeardInRecording erases, in tx, the record's words of
// sessions heard from start to end seconds into recording, a recording of
// session sessionID whose bytes hash to sha (eraseQuestionsHeardIn). The
// times are on the recording as it is now: each "Delete text and audio" cut
// before it moved the words after its span earlier (unsplice), and the record
// timed the words as they were said.
func eraseQuestionsHeardInRecording(tx *sql.Tx, sessionID, recording, sha string, start, end float64, sessions []string) error {
	began, err := recordingStart(tx, sessionID, recording)
	if err != nil {
		return err
	}
	original, err := unsplice(tx, recording, sha)
	if err != nil {
		return err
	}
	return eraseQuestionsHeardIn(tx, sessions, began.Add(seconds(original(start))), began.Add(seconds(original(end))))
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// unsplice maps a time on recording as its bytes are now (hash sha) to the
// time on the recording as it was captured: back through each completed cut
// that made those bytes, newest first, found by the hash each cut made, a
// time at or after a cut's start moves later by the cut's length.
func unsplice(tx *sql.Tx, recording, sha string) (func(float64) float64, error) {
	type cut struct{ start, end float64 }
	rows, err := tx.Query(`SELECT audio_path, start, end, sha256_before, sha256_after FROM deleted_segments WHERE splice_complete = 1`)
	if err != nil {
		return nil, fmt.Errorf("read the cuts of recording %s: %w", recording, err)
	}
	byAfter := map[string]struct {
		cut
		before string
	}{}
	name := filepath.Base(recording)
	for rows.Next() {
		var path, before, after string
		var c cut
		if err := rows.Scan(&path, &c.start, &c.end, &before, &after); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("read the cuts of recording %s: %w", recording, err)
		}
		if filepath.Base(path) == name {
			byAfter[after] = struct {
				cut
				before string
			}{c, before}
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("read the cuts of recording %s: %w", recording, err)
	}
	var cuts []cut // newest first
	for seen := map[string]bool{}; !seen[sha]; {
		seen[sha] = true
		made, ok := byAfter[sha]
		if !ok {
			break
		}
		cuts = append(cuts, made.cut)
		sha = made.before
	}
	return func(t float64) float64 {
		for _, c := range cuts {
			if t >= c.start {
				t += c.end - c.start
			}
		}
		return t
	}, nil
}

// recordingStart is when recording, a recording of session sessionID, began
// on the wall clock: the started_at of the session that recorded it, found
// down the merges through recording_sources (a session's recording begins at
// its started_at: session.Manager's recordingStart). A recording no row names
// is sessionID's own.
func recordingStart(tx *sql.Tx, sessionID, recording string) (time.Time, error) {
	owner, seen := sessionID, map[string]bool{}
	for !seen[owner] {
		seen[owner] = true
		next, err := recordingSource(tx, owner, recording)
		if err != nil {
			return time.Time{}, err
		}
		if next == "" {
			break
		}
		owner = next
	}
	session, err := getSession(tx, owner)
	if err != nil {
		return time.Time{}, fmt.Errorf("read the session that recorded %s: %w", recording, err)
	}
	return session.StartedAt, nil
}

// recordingSource is the session merged session merged took recording from,
// by its path or its name (recording.Key); "" when none.
func recordingSource(tx *sql.Tx, merged, recording string) (string, error) {
	rows, err := tx.Query(`SELECT recording_path, source_session_id FROM recording_sources WHERE merged_session_id = ?`, merged)
	if err != nil {
		return "", fmt.Errorf("read the recordings merged into %s: %w", merged, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var path, source string
		if err := rows.Scan(&path, &source); err != nil {
			return "", fmt.Errorf("read the recordings merged into %s: %w", merged, err)
		}
		if path == recording || recordingname.Key(path) == recordingname.Key(recording) {
			return source, nil
		}
	}
	return "", rows.Err()
}
