package storage

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// RefinedWord is one batch-transcribed occurrence. RecordingPath and
// RecordingSHA256 identify the exact recording revision that supplied it, and
// Model the batch model that timed it: a "Delete text" of the word records
// that model, so a refinement of the recording transcribes with it, since
// another model's times for the same words can fall outside the deletion.
// SpeakerName and SpeakerNameProposed are its speaker's name, as
// transcribe.Segment holds one.
type RefinedWord struct {
	RecordingPath       string
	RecordingSHA256     string
	RecordingOrdinal    int
	Ordinal             int
	Text                string
	Speaker             int
	SpeakerName         string
	SpeakerNameProposed bool
	Start, End          float64
	Model               string
}

// RefinedSegment groups consecutive RefinedWords from one recording. The word
// ordinals make its deletion span independent of the displayed text.
type RefinedSegment struct {
	RecordingPath       string
	RecordingSHA256     string
	RecordingOrdinal    int
	FirstWordOrdinal    int
	LastWordOrdinal     int
	Speaker             int
	SpeakerName         string
	SpeakerNameProposed bool
	Text                string
	Start, End          float64
	Timestamp           time.Time
}

func transcriptWithUntimedSegments(q querier, sessionID, refined string) (string, error) {
	rows, err := q.Query(`SELECT text FROM segments WHERE session_id = ? AND untimed = 1 ORDER BY timestamp, id`, sessionID)
	if err != nil {
		return "", fmt.Errorf("list untimed segments for session %s: %w", sessionID, err)
	}
	defer func() { _ = rows.Close() }()
	parts := make([]string, 0, 2)
	if refined = strings.TrimSpace(refined); refined != "" {
		parts = append(parts, refined)
	}
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return "", fmt.Errorf("scan untimed segment for session %s: %w", sessionID, err)
		}
		if text = strings.TrimSpace(text); text != "" {
			parts = append(parts, text)
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate untimed segments for session %s: %w", sessionID, err)
	}
	return strings.Join(parts, "\n\n"), nil
}

// PublishRefinementAtGeneration replaces live segments with a completed batch
// refinement in one transaction. The generation fence rejects a result that
// started before a deletion changed the session. model is the session's
// refinement model, and the model of each word that names none. A session
// whose voices are erased (EraseMeetingVoices) takes the words as the erase
// leaves them (withErasedVoices), and segments rebuilt from them.
//
// The refinement numbers the voices anew, so the session's speaker map, keyed
// by the old numbers, is cleared, and the session owes a summary of the
// refined text (owedSummary); its summary status shows it pending unless one
// runs now, whose result, read from the old text, is refused
// (ErrSummaryRevisionMoved). The summary's text stays until the next one.
func (s *SQLiteStore) PublishRefinementAtGeneration(sessionID, transcript, model string, words []RefinedWord, segments []RefinedSegment, generation int) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("begin publish refinement for session %s: %w", sessionID, err)
	}
	defer func() { _ = tx.Rollback() }()

	var deletionGeneration, refinementGeneration, revision int
	var status, startedAt string
	var voicesErased bool
	if err := tx.QueryRow(`SELECT deletion_generation, refinement_generation, refined_revision, status, started_at, voices_erased FROM sessions WHERE id = ?`, sessionID).Scan(&deletionGeneration, &refinementGeneration, &revision, &status, &startedAt, &voicesErased); err != nil {
		return 0, fmt.Errorf("read refinement generation for session %s: %w", sessionID, err)
	}
	if status == SessionMerged {
		return 0, sql.ErrNoRows
	}
	if deletionGeneration != generation || refinementGeneration != generation {
		return 0, sql.ErrNoRows
	}
	started, err := time.Parse(time.RFC3339Nano, startedAt)
	if err != nil {
		return 0, fmt.Errorf("parse session %s start: %w", sessionID, err)
	}
	nextRevision := revision + 1
	if voicesErased {
		if words, err = withErasedVoices(tx, sessionID, revision, words); err != nil {
			return 0, err
		}
		segments = BuildRefinedSegments(words)
	}

	if _, err := tx.Exec(`DELETE FROM refined_words WHERE session_id = ?`, sessionID); err != nil {
		return 0, fmt.Errorf("clear refined words for session %s: %w", sessionID, err)
	}
	if _, err := tx.Exec(`DELETE FROM segments WHERE session_id = ? AND untimed = 0`, sessionID); err != nil {
		return 0, fmt.Errorf("clear live segments for session %s: %w", sessionID, err)
	}
	for i := range words {
		word := &words[i]
		if strings.TrimSpace(word.RecordingPath) == "" || strings.TrimSpace(word.RecordingSHA256) == "" || word.Ordinal < 0 || word.End < word.Start {
			return 0, fmt.Errorf("publish refinement for session %s: invalid word provenance", sessionID)
		}
		wordModel := strings.TrimSpace(word.Model)
		if wordModel == "" {
			wordModel = model
		}
		if _, err := tx.Exec(`INSERT INTO refined_words(session_id, transcript_revision, recording_path, recording_sha256, recording_ordinal, ordinal, text, speaker, speaker_name, speaker_name_proposed, start_time, end_time, model)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			sessionID, nextRevision, word.RecordingPath, word.RecordingSHA256, word.RecordingOrdinal, word.Ordinal, strings.TrimSpace(word.Text), word.Speaker, word.SpeakerName, word.SpeakerNameProposed, word.Start, word.End, wordModel); err != nil {
			return 0, fmt.Errorf("store refined word for session %s: %w", sessionID, err)
		}
	}
	for i := range segments {
		segment := &segments[i]
		if strings.TrimSpace(segment.RecordingPath) == "" || strings.TrimSpace(segment.RecordingSHA256) == "" || segment.FirstWordOrdinal < 0 || segment.LastWordOrdinal < segment.FirstWordOrdinal || segment.End < segment.Start {
			return 0, fmt.Errorf("publish refinement for session %s: invalid segment provenance", sessionID)
		}
		timestamp := segment.Timestamp
		if timestamp.IsZero() {
			timestamp = started.Add(time.Duration(segment.Start * float64(time.Second)))
		}
		if err := insertRefinedSegment(tx, sessionID, nextRevision, timestamp, segment); err != nil {
			return 0, fmt.Errorf("store refined segment for session %s: %w", sessionID, err)
		}
	}

	refined, err := transcriptWithUntimedSegments(tx, sessionID, transcript)
	if err != nil {
		return 0, err
	}
	canonical, err := namedCanonical(tx, sessionID, refined)
	if err != nil {
		return 0, err
	}
	res, err := tx.Exec(`UPDATE sessions
		SET refined_transcript = ?, refinement_status = ?, refinement_model = ?,
			canonical_transcript = ?, transcript_source = ?, refined_revision = ?, speaker_names = '{}',
			summary_status = CASE WHEN summary_status = ? THEN summary_status ELSE ? END
		WHERE id = ? AND deletion_generation = ? AND refinement_generation = ? AND status != ?`,
		refined, RefinementCompleted, model, canonical, TranscriptSourceRefined, nextRevision, SummaryRunning, SummaryPending,
		sessionID, generation, generation, SessionMerged)
	if err != nil {
		return 0, fmt.Errorf("publish refinement for session %s: %w", sessionID, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("read refinement publication for session %s: %w", sessionID, err)
	}
	if rows == 0 {
		return 0, sql.ErrNoRows
	}
	if _, err := tx.Exec(`INSERT INTO sessions_fts(sessions_fts) VALUES('rebuild')`); err != nil {
		return 0, fmt.Errorf("rebuild search after refining session %s: %w", sessionID, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit refinement for session %s: %w", sessionID, err)
	}
	return nextRevision, nil
}

// insertRefinedSegment stores segment as a refined segment of session
// sessionID at transcript revision revision, at timestamp.
func insertRefinedSegment(tx *sql.Tx, sessionID string, revision int, timestamp time.Time, segment *RefinedSegment) error {
	_, err := tx.Exec(`INSERT INTO segments(session_id, speaker, speaker_name, speaker_name_proposed, text, start_time, end_time, timestamp, transcript_revision, recording_path, recording_sha256, recording_ordinal, first_word_ordinal, last_word_ordinal)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sessionID, segment.Speaker, segment.SpeakerName, segment.SpeakerNameProposed, strings.TrimSpace(segment.Text), segment.Start, segment.End, timestamp.UTC().Format(time.RFC3339Nano), revision,
		segment.RecordingPath, segment.RecordingSHA256, segment.RecordingOrdinal, segment.FirstWordOrdinal, segment.LastWordOrdinal)
	return err
}

// namedCanonical is the canonical transcript of session sessionID, read in
// tx, whose refined text is refined: its segments' lines under their
// speakers' labels once one of them carries a name (segmentTranscript), else
// refined.
func namedCanonical(tx *sql.Tx, sessionID, refined string) (string, error) {
	named, err := hasNamedSegments(tx, sessionID)
	if err != nil || !named {
		return refined, err
	}
	segments, err := getSegments(tx, sessionID)
	if err != nil {
		return "", err
	}
	return speakerTranscript(segments), nil
}

// RefinedWords returns the current persisted occurrences for a transcript
// revision in recording and ordinal order.
func (s *SQLiteStore) RefinedWords(sessionID string, revision int) ([]RefinedWord, error) {
	return refinedWords(s.db, sessionID, revision)
}

func refinedWords(q querier, sessionID string, revision int) ([]RefinedWord, error) {
	rows, err := q.Query(`SELECT recording_path, recording_sha256, recording_ordinal, ordinal, text, speaker, speaker_name, speaker_name_proposed, start_time, end_time, model
		FROM refined_words WHERE session_id = ? AND transcript_revision = ?
		ORDER BY recording_ordinal, ordinal`, sessionID, revision)
	if err != nil {
		return nil, fmt.Errorf("list refined words for session %s: %w", sessionID, err)
	}
	defer func() { _ = rows.Close() }()
	var words []RefinedWord
	for rows.Next() {
		var word RefinedWord
		if err := rows.Scan(&word.RecordingPath, &word.RecordingSHA256, &word.RecordingOrdinal, &word.Ordinal, &word.Text, &word.Speaker, &word.SpeakerName, &word.SpeakerNameProposed, &word.Start, &word.End, &word.Model); err != nil {
			return nil, fmt.Errorf("scan refined word for session %s: %w", sessionID, err)
		}
		words = append(words, word)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate refined words for session %s: %w", sessionID, err)
	}
	return words, nil
}

// RefinedTranscript rebuilds transcript paragraphs from the retained batch
// words, retaining every recording's local order.
func RefinedTranscript(words []RefinedWord) string {
	var paragraphs []string
	recordingOrdinal := -1
	var text []string
	flush := func() {
		if len(text) > 0 {
			paragraphs = append(paragraphs, strings.Join(text, " "))
		}
		text = nil
	}
	for i := range words {
		word := &words[i]
		if recordingOrdinal != -1 && word.RecordingOrdinal != recordingOrdinal {
			flush()
		}
		recordingOrdinal = word.RecordingOrdinal
		if wordText := strings.TrimSpace(word.Text); wordText != "" {
			text = append(text, wordText)
		}
	}
	flush()
	return strings.Join(paragraphs, "\n\n")
}

// BuildRefinedSegments splits persisted word occurrences without rediscovering
// any text in the recording. A speaker change (its number, or its name once
// the numbers are erased), sentence end or pause starts a new segment.
func BuildRefinedSegments(words []RefinedWord) []RefinedSegment {
	const pause = 800 * time.Millisecond
	const pauseTolerance = time.Millisecond
	segments := make([]RefinedSegment, 0)
	current := RefinedSegment{FirstWordOrdinal: -1}
	for i := range words {
		word := &words[i]
		start := current.FirstWordOrdinal < 0
		if !start {
			gap := time.Duration((word.Start - current.End) * float64(time.Second))
			start = word.RecordingOrdinal != current.RecordingOrdinal ||
				word.RecordingPath != current.RecordingPath ||
				word.RecordingSHA256 != current.RecordingSHA256 ||
				word.Speaker != current.Speaker ||
				word.SpeakerName != current.SpeakerName ||
				word.SpeakerNameProposed != current.SpeakerNameProposed ||
				gap >= pause-pauseTolerance
		}
		if start {
			if current.FirstWordOrdinal >= 0 {
				segments = append(segments, current)
			}
			current = RefinedSegment{
				RecordingPath: word.RecordingPath, RecordingSHA256: word.RecordingSHA256, RecordingOrdinal: word.RecordingOrdinal,
				FirstWordOrdinal: word.Ordinal, LastWordOrdinal: word.Ordinal, Speaker: word.Speaker,
				SpeakerName: word.SpeakerName, SpeakerNameProposed: word.SpeakerNameProposed,
				Text: word.Text, Start: word.Start, End: word.End,
			}
			if refinedSentenceEnd(word.Text) {
				segments = append(segments, current)
				current.FirstWordOrdinal = -1
			}
			continue
		}
		current.Text = strings.TrimSpace(current.Text + " " + word.Text)
		current.LastWordOrdinal = word.Ordinal
		current.End = word.End
		if refinedSentenceEnd(word.Text) {
			segments = append(segments, current)
			current.FirstWordOrdinal = -1
		}
	}
	if current.FirstWordOrdinal >= 0 {
		segments = append(segments, current)
	}
	return segments
}

func refinedSentenceEnd(text string) bool {
	text = strings.TrimSpace(text)
	return strings.HasSuffix(text, ".") || strings.HasSuffix(text, "!") || strings.HasSuffix(text, "?")
}
