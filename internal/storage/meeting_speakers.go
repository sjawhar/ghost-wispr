package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// SpeakerProposal is a name a meeting's notes run proposes for one voice:
// speaker Speaker of the meeting's Part-th session (from 1, in the order
// MeetingTranscript numbers its parts; 1 in a meeting of one session); how
// the name was come by (HowNamed: NamedMentioned, NamedInferred or
// NamedAttendeeNotes); the AttendeeNote it comes from (Source, the note's
// Ref, for NamedAttendeeNotes); and why, in a few words (Evidence).
type SpeakerProposal struct {
	Part     int
	Speaker  int
	Name     string
	HowNamed string
	Source   string
	Evidence string
}

// SpeakerMapEntry is the name a session's speaker map
// (sessions.speaker_names) proposes for one speaker number. Confidence says
// how the name was come by (NamedMentioned, NamedInferred or
// NamedAttendeeNotes). A meeting's notes run also gives the note it comes
// from (Source) and why (Evidence); a session's own summary gives neither.
type SpeakerMapEntry struct {
	Name       string `json:"name"`
	Confidence string `json:"confidence"`
	Source     string `json:"source,omitempty"`
	Evidence   string `json:"evidence,omitempty"`
}

// AttendeeNote is a comment or a document that a person wrote on one of a
// meeting's issues, or that an agent wrote for its owner, as Dispatch holds
// it: Ref is its dispatch:// reference, Author the person's email, At when
// it was written. A notes run proposes names for the meeting's voices from
// it.
type AttendeeNote struct {
	Ref    string
	Author string
	At     time.Time
	Text   string
}

// migrateMeetingNames adds what the names of a meeting's voices need to the
// meeting store: meetings.names_generation (meetingNamesHeld), and a trigger
// that clears a member session's speaker map when a refinement numbers its
// voices anew, since the map is keyed by the old numbers. A deletion, which
// moves refined_revision with its own generation, clears the map itself.
func migrateMeetingNames(db *sql.DB) error {
	if _, err := db.Exec(`ALTER TABLE meetings ADD COLUMN names_generation INTEGER NOT NULL DEFAULT -1`); err != nil && !strings.Contains(err.Error(), "duplicate column") {
		return fmt.Errorf("add meetings.names_generation: %w", err)
	}
	for _, stmt := range []string{
		`DROP TRIGGER IF EXISTS meetings_member_renumbered`,
		`CREATE TRIGGER meetings_member_renumbered AFTER UPDATE OF refined_revision ON sessions
		WHEN new.refined_revision IS NOT old.refined_revision AND new.deletion_generation IS old.deletion_generation
			AND new.speaker_names != '{}' AND EXISTS (SELECT 1 FROM meeting_sessions WHERE session_id = new.id)
		BEGIN
			UPDATE sessions SET speaker_names = '{}' WHERE id = new.id;
		END;`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("create the meeting names trigger: %w", err)
		}
	}
	return nil
}

// proposeSpeakers writes, in tx, the names proposals give the voices of
// meeting m's sessions: each session's speaker map becomes the proposals for
// it, in place of the map its own summary gave (the run read that map, and
// proposes again each name it holds to), and each segment and refined word of
// a proposed speaker carries the name as a proposal. A line's earlier
// proposal for a speaker no longer proposed is cleared while the line has its
// speaker number; a confirmed name is never changed. A proposal for a part or
// a speaker number the meeting does not have is dropped. The meeting records
// that its maps are the run's at its generation (meetingNamesHeld).
func proposeSpeakers(ctx context.Context, tx *sql.Tx, m *Meeting, proposals []SpeakerProposal) error {
	maps := make([]map[int]SpeakerMapEntry, len(m.SessionIDs))
	for i := range maps {
		maps[i] = map[int]SpeakerMapEntry{}
	}
	for _, p := range proposals {
		name := strings.TrimSpace(p.Name)
		if p.Part < 1 || p.Part > len(m.SessionIDs) || p.Speaker < 0 || name == "" {
			continue
		}
		maps[p.Part-1][p.Speaker] = SpeakerMapEntry{Name: name, Confidence: p.HowNamed, Source: p.Source, Evidence: p.Evidence}
	}
	for i, id := range m.SessionIDs {
		if err := nameSessionSpeakers(ctx, tx, id, maps[i]); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE meetings SET names_generation = generation WHERE id = ?`, m.ID); err != nil {
		return fmt.Errorf("record the names of meeting %s's voices: %w", m.ID, err)
	}
	return nil
}

// nameSessionSpeakers makes entries, of the speakers session id has, its
// speaker map and its lines' proposed names (proposeSpeakers). When a line's
// name changes, its canonical transcript is written again under the lines'
// names, which owes a synced session to Drive again
// (sessions_documents_changed).
func nameSessionSpeakers(ctx context.Context, tx *sql.Tx, id string, entries map[int]SpeakerMapEntry) error {
	rows, err := tx.QueryContext(ctx, `SELECT speaker FROM segments WHERE session_id = ? AND speaker >= 0
		UNION SELECT speaker FROM refined_words WHERE session_id = ? AND speaker >= 0`, id, id)
	if err != nil {
		return fmt.Errorf("list the speakers of session %s: %w", id, err)
	}
	var speakers []int
	for rows.Next() {
		var speaker int
		if err := rows.Scan(&speaker); err != nil {
			_ = rows.Close()
			return fmt.Errorf("list the speakers of session %s: %w", id, err)
		}
		speakers = append(speakers, speaker)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("list the speakers of session %s: %w", id, err)
	}
	speakerMap := map[string]SpeakerMapEntry{}
	named := make([]any, 0, len(entries))
	for speaker, entry := range entries {
		if slices.Contains(speakers, speaker) {
			speakerMap[strconv.Itoa(speaker)] = entry
			named = append(named, speaker)
		}
	}
	data, err := json.Marshal(speakerMap)
	if err != nil {
		return fmt.Errorf("write the speaker map of session %s: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET speaker_names = ? WHERE id = ?`, string(data), id); err != nil {
		return fmt.Errorf("write the speaker map of session %s: %w", id, err)
	}

	var changed int64
	for _, table := range []string{"segments", "refined_words"} {
		unnamed := `UPDATE ` + table + ` SET speaker_name = '', speaker_name_proposed = 0
			WHERE session_id = ? AND speaker >= 0 AND speaker_name_proposed = 1`
		if len(named) > 0 {
			unnamed += ` AND speaker NOT IN (?` + strings.Repeat(", ?", len(named)-1) + `)`
		}
		res, err := tx.ExecContext(ctx, unnamed, append([]any{id}, named...)...)
		if err != nil {
			return fmt.Errorf("clear the proposed names of session %s in %s: %w", id, table, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("clear the proposed names of session %s in %s: %w", id, table, err)
		}
		changed += n
		for speaker, entry := range entries {
			res, err := tx.ExecContext(ctx, `UPDATE `+table+` SET speaker_name = ?, speaker_name_proposed = 1
				WHERE session_id = ? AND speaker = ? AND (speaker_name = '' OR (speaker_name_proposed = 1 AND speaker_name != ?))`,
				entry.Name, id, speaker, entry.Name)
			if err != nil {
				return fmt.Errorf("name speaker %d of session %s in %s: %w", speaker, id, table, err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("name speaker %d of session %s in %s: %w", speaker, id, table, err)
			}
			changed += n
		}
	}
	if changed == 0 {
		return nil
	}
	return writeNamedCanonical(ctx, tx, id)
}

// writeNamedCanonical writes, in tx, session id's canonical transcript as
// its segments now name their speakers, as canonicalize writes it: the
// lines under their labels once a segment carries a name, else the refined
// text, or the live segments' words. A session whose segments do not hold
// its text (an older refinement that kept no words) keeps its transcript.
func writeNamedCanonical(ctx context.Context, tx *sql.Tx, id string) error {
	var refinedTranscript, refinementStatus, current string
	var refinedRevision int
	if err := tx.QueryRowContext(ctx, `SELECT refined_transcript, refinement_status, refined_revision, canonical_transcript FROM sessions WHERE id = ?`, id).
		Scan(&refinedTranscript, &refinementStatus, &refinedRevision, &current); err != nil {
		return fmt.Errorf("read the transcript of session %s: %w", id, err)
	}
	refined := refinementStatus == RefinementCompleted && strings.TrimSpace(refinedTranscript) != ""
	if refined && refinedRevision == 0 {
		return nil
	}
	segments, err := getSegments(tx, id)
	if err != nil {
		return err
	}
	canonical := segmentTranscript(segments)
	if refined && !namedLines(segments) {
		canonical = strings.TrimSpace(refinedTranscript)
	}
	if canonical == current {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET canonical_transcript = ? WHERE id = ?`, canonical, id); err != nil {
		return fmt.Errorf("write the named transcript of session %s: %w", id, err)
	}
	return nil
}

// meetingNamesHeld reports, in q, whether session id's speaker map is its
// meeting's notes run's: the run wrote it at the meeting's current
// generation (meetings.names_generation), even when it named nobody. A
// session's own summary then keeps the map, whose names the run proposed
// from more than the session's words. A new generation of the meeting ends
// that until the next run.
func meetingNamesHeld(q querier, id string) (bool, error) {
	var held bool
	if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM meeting_sessions JOIN meetings ON meetings.id = meeting_sessions.meeting_id
		WHERE meeting_sessions.session_id = ? AND meetings.names_generation = meetings.generation)`, id).Scan(&held); err != nil {
		return false, fmt.Errorf("read whether session %s's meeting proposed its names: %w", id, err)
	}
	return held, nil
}

// NotesDocuments lists, sorted, the slugs of the documents on issue key that
// hold a meeting's notes (meeting_note_targets), which Ghost Wispr writes:
// they are no attendee's notes.
func (s *SQLiteStore) NotesDocuments(ctx context.Context, key string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT artifact_slug FROM meeting_note_targets WHERE key = ? ORDER BY artifact_slug`,
		strings.ToUpper(strings.TrimSpace(key)))
	if err != nil {
		return nil, fmt.Errorf("list the notes documents on %s: %w", key, err)
	}
	defer func() { _ = rows.Close() }()
	slugs := []string{}
	for rows.Next() {
		var slug string
		if err := rows.Scan(&slug); err != nil {
			return nil, fmt.Errorf("list the notes documents on %s: %w", key, err)
		}
		slugs = append(slugs, slug)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the notes documents on %s: %w", key, err)
	}
	return slugs, nil
}
