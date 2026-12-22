package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
)

// preMigrationBackupPath is the backup createPreMigrationBackup keeps beside
// the database at dbPath.
func preMigrationBackupPath(dbPath string) string {
	return dbPath + ".pre-migrate.bak"
}

// backupDSN is the name the backup at backupPath is opened with:
// secure_delete zeroes the pages a scrub frees, and temporary data stays in
// memory, so a sort or the search index rebuild over the backup's transcripts
// leaves no text in the blocks a temporary file frees.
func backupDSN(backupPath string) string {
	return fmt.Sprintf("%s?_pragma=secure_delete(1)&_pragma=temp_store(2)&_pragma=busy_timeout(%d)", backupPath, busyTimeoutMillis)
}

// eraseFromBackup removes a committed deletion from the pre-migration backup
// (createPreMigrationBackup), which holds the database as this start found
// it, the deleted text included.
//
// The backup exists so the previous build can start again after a rollback.
// If no migration ran at this start, the backup and the database have the
// same schema, and the backup is taken again from the database through the
// same VACUUM INTO path: the text is not in it. If a migration ran, the
// backup is the only copy in the old schema, so it is kept and scrub takes the
// deletion out of it in place (scrubBackup for a segment, scrubBackupSessions
// for a session).
func (s *SQLiteStore) eraseFromBackup(scrub func(backup *sql.DB) error) error {
	if s.path == "" {
		return nil
	}
	backupPath := preMigrationBackupPath(s.path)
	if _, err := os.Stat(backupPath); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("stat backup: %w", err)
	}
	backup, err := sql.Open("sqlite", backupDSN(backupPath))
	if err != nil {
		return fmt.Errorf("open backup: %w", err)
	}
	backup.SetMaxOpenConns(1)
	same, err := sameSchema(s.db, backup)
	if err != nil {
		_ = backup.Close()
		return err
	}
	if same {
		if err := backup.Close(); err != nil {
			return fmt.Errorf("close backup: %w", err)
		}
		return s.createPreMigrationBackup()
	}
	scrubErr := scrub(backup)
	if err := backup.Close(); err != nil && scrubErr == nil {
		return fmt.Errorf("close backup: %w", err)
	}
	return scrubErr
}

// commitBackupScrub commits the scrub of the backup (tx). Tests replace it to
// look at the files beside the backup while the scrub is open.
var commitBackupScrub = func(tx *sql.Tx) error { return tx.Commit() }

// sameSchema reports whether databases a and b have the same schema: the same
// tables, indexes and triggers, defined alike, and the same data migrations
// recorded (runOnce), so that one written in the other's place loses nothing
// the previous build needs.
func sameSchema(a, b *sql.DB) (bool, error) {
	describe := func(db *sql.DB) (string, error) {
		rows, err := db.Query(`SELECT type || ' ' || name || ' ' || coalesce(sql, '') FROM sqlite_master
			WHERE name NOT LIKE 'sqlite_%' ORDER BY type, name`)
		if err != nil {
			return "", fmt.Errorf("read schema: %w", err)
		}
		defer func() { _ = rows.Close() }()
		var entries []string
		for rows.Next() {
			var entry string
			if err := rows.Scan(&entry); err != nil {
				return "", fmt.Errorf("scan schema: %w", err)
			}
			entries = append(entries, entry)
		}
		if err := rows.Err(); err != nil {
			return "", fmt.Errorf("iterate schema: %w", err)
		}
		if slices.ContainsFunc(entries, func(entry string) bool { return strings.HasPrefix(entry, "table migrations ") }) {
			migrations, err := db.Query(`SELECT name FROM migrations ORDER BY name`)
			if err != nil {
				return "", fmt.Errorf("read migrations: %w", err)
			}
			defer func() { _ = migrations.Close() }()
			for migrations.Next() {
				var name string
				if err := migrations.Scan(&name); err != nil {
					return "", fmt.Errorf("scan migration: %w", err)
				}
				entries = append(entries, "migration "+name)
			}
			if err := migrations.Err(); err != nil {
				return "", fmt.Errorf("iterate migrations: %w", err)
			}
		}
		return strings.Join(entries, "\n"), nil
	}
	current, err := describe(a)
	if err != nil {
		return false, err
	}
	backup, err := describe(b)
	if err != nil {
		return false, fmt.Errorf("backup: %w", err)
	}
	return current == backup, nil
}

// scrubBackupInPlace runs scrub on the backup in one transaction, in the
// backup's own schema; columns reads the columns a table of the backup has
// (none when it has no such table). It works through a write-ahead log, not
// the rollback journal a backup made by VACUUM INTO has: a rollback journal
// holds each page as it was before the change, the deleted text included,
// and is unlinked at the commit, leaving it in blocks the file system frees;
// a write-ahead log holds only the pages as they are after it, with
// secure_delete's zeros. The backup is left in the journal mode it had, with
// no log beside it.
func scrubBackupInPlace(backup *sql.DB, scrub func(tx *sql.Tx, columns func(table string) (map[string]bool, error)) error) (err error) {
	var mode string
	if err := backup.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		return fmt.Errorf("read backup journal mode: %w", err)
	}
	if _, err := backup.Exec(`PRAGMA journal_mode = WAL`); err != nil {
		return fmt.Errorf("give the backup a write-ahead log: %w", err)
	}
	defer func() {
		// Back to its mode, the log checkpointed and removed.
		if _, restoreErr := backup.Exec(`PRAGMA journal_mode = ` + mode); restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("restore backup journal mode %s: %w", mode, restoreErr))
		}
	}()
	tx, err := backup.Begin()
	if err != nil {
		return fmt.Errorf("begin scrubbing backup: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	columns := func(table string) (map[string]bool, error) {
		rows, err := tx.Query(`SELECT name FROM pragma_table_info(?)`, table)
		if err != nil {
			return nil, fmt.Errorf("read backup table %s: %w", table, err)
		}
		defer func() { _ = rows.Close() }()
		found := map[string]bool{}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return nil, fmt.Errorf("scan backup table %s: %w", table, err)
			}
			found[name] = true
		}
		return found, rows.Err()
	}
	if err := scrub(tx, columns); err != nil {
		return err
	}
	if err := commitBackupScrub(tx); err != nil {
		return fmt.Errorf("commit backup scrub: %w", err)
	}
	return nil
}

// rebuildBackupSearch rebuilds the backup's search index from the rows the
// scrub left, when its schema has one.
func rebuildBackupSearch(tx *sql.Tx, columns func(table string) (map[string]bool, error)) error {
	if search, err := columns("sessions_fts"); err != nil {
		return err
	} else if len(search) != 0 {
		if _, err := tx.Exec(`INSERT INTO sessions_fts(sessions_fts) VALUES('rebuild')`); err != nil {
			return fmt.Errorf("rebuild backup search index: %w", err)
		}
	}
	return nil
}

// scrubBackup removes the deleted segment from the backup, in its own schema
// (scrubBackupInPlace): the segment's row, and the words in the rows, events
// and search index that hold them, in whatever of those tables and columns
// the schema has. segmentID names the deleted segment; sessionIDs are the
// sessions it was deleted from or merged into it that held it (see
// dropSupersededEvents).
func scrubBackup(backup *sql.DB, segmentID int64, sessionIDs []string) error {
	return scrubBackupInPlace(backup, func(tx *sql.Tx, columns func(table string) (map[string]bool, error)) error {
		return scrubBackupSegment(tx, columns, segmentID, sessionIDs)
	})
}

func scrubBackupSegment(tx *sql.Tx, columns func(table string) (map[string]bool, error), segmentID int64, sessionIDs []string) error {
	// The backup may predate a merge: the session that held the segment then
	// is the one its row still names there.
	affected := slices.Clone(sessionIDs)
	segments, err := columns("segments")
	if err != nil {
		return err
	}
	// An old backup predates refined segment ids. Its rows cannot identify the
	// selected occurrence, so erase every segment of each affected session
	// rather than guess from displayed text and risk keeping or over-deleting
	// words.
	rebuildable := false
	deleteAffectedSegments := func() error {
		query := `DELETE FROM segments`
		var args []any
		if segments["session_id"] {
			var placeholders string
			placeholders, args = placeholderList(affected)
			query += ` WHERE session_id IN (` + placeholders + `)`
		}
		if _, err := tx.Exec(query, args...); err != nil {
			return fmt.Errorf("delete affected segments from the older backup: %w", err)
		}
		rebuildable = true
		return nil
	}
	switch {
	case segments["id"]:
		var holder string
		err := tx.QueryRow(`SELECT session_id FROM segments WHERE id = ?`, segmentID).Scan(&holder)
		switch {
		case err == nil:
			affected = append(affected, holder)
			if _, err := tx.Exec(`DELETE FROM segments WHERE id = ?`, segmentID); err != nil {
				return fmt.Errorf("delete the segment from the backup: %w", err)
			}
			rebuildable = true
		case errors.Is(err, sql.ErrNoRows):
			if err := deleteAffectedSegments(); err != nil {
				return err
			}
		default:
			return fmt.Errorf("find the deleted segment in the backup: %w", err)
		}
	case segments["text"]:
		if err := deleteAffectedSegments(); err != nil {
			return err
		}
	}
	placeholders, args := placeholderList(affected)
	sessions, err := columns("sessions")
	if err != nil {
		return err
	}
	for _, column := range []struct{ name, empty string }{{"title", ""}, {"summary", ""}, {"speaker_names", "{}"}, {"refined_transcript", ""}} {
		if sessions[column.name] {
			if _, err := tx.Exec(`UPDATE sessions SET `+column.name+` = ? WHERE id IN (`+placeholders+`)`, append([]any{column.empty}, args...)...); err != nil {
				return fmt.Errorf("clear backup sessions %s: %w", column.name, err)
			}
		}
	}
	// Each affected session's canonical transcript is rebuilt from the
	// backup's own remaining segments, in its order, as this version writes
	// one; it is cleared when the schema has no segments to rebuild it from,
	// or when the deleted segment could not be found by its id (a rebuild could
	// write its words back). Nothing depends on how the build that made the
	// backup formatted it.
	if sessions["canonical_transcript"] {
		rebuildFrom := segments
		if !rebuildable {
			rebuildFrom = nil
		}
		if err := rebuildBackupCanonical(tx, rebuildFrom, affected); err != nil {
			return err
		}
	}
	if embeddings, err := columns("embeddings"); err != nil {
		return err
	} else if embeddings["session_id"] {
		if _, err := tx.Exec(`DELETE FROM embeddings WHERE session_id IN (`+placeholders+`)`, args...); err != nil {
			return fmt.Errorf("clear backup embeddings: %w", err)
		}
	}
	if refinedWords, err := columns("refined_words"); err != nil {
		return err
	} else if refinedWords["session_id"] {
		if _, err := tx.Exec(`DELETE FROM refined_words WHERE session_id IN (`+placeholders+`)`, args...); err != nil {
			return fmt.Errorf("clear backup refined words: %w", err)
		}
	}
	// The backup's questions of the affected sessions go whole: placing them
	// against the deleted segment would need its times in the backup's own
	// schema, and the backup only serves a rollback.
	if questions, err := columns("voice_questions"); err != nil {
		return err
	} else if questions["session_id"] {
		if _, err := tx.Exec(`DELETE FROM voice_questions WHERE session_id IN (`+placeholders+`)`, args...); err != nil {
			return fmt.Errorf("clear backup questions: %w", err)
		}
	}
	// So do the room's and the voice's words in the backup's voice record
	// (eraseQuestionsHeardIn's heard and said rows) of the affected sessions.
	if record, err := columns("voice_record"); err != nil {
		return err
	} else if record["session_id"] && record["kind"] {
		if _, err := tx.Exec(`DELETE FROM voice_record WHERE kind IN ('heard', 'said') AND session_id IN (`+placeholders+`)`, args...); err != nil {
			return fmt.Errorf("clear backup voice record words: %w", err)
		}
	}
	if events, err := columns("mcp_events"); err != nil {
		return err
	} else if events["payload"] {
		if err := dropSupersededEvents(tx, affected); err != nil {
			return fmt.Errorf("drop backup superseded events: %w", err)
		}
	}
	return rebuildBackupSearch(tx, columns)
}

// scrubBackupSessions removes deleted sessions (sessionIDs: a session and its
// merged sources) from the backup, in its own schema (scrubBackupInPlace):
// their rows in sessions and in every table with a session_id column, and
// every stored event that names a session the backup no longer has
// (dropEventsOfDeletedSessions), then rebuilds the search index.
func scrubBackupSessions(backup *sql.DB, sessionIDs []string) error {
	return scrubBackupInPlace(backup, func(tx *sql.Tx, columns func(table string) (map[string]bool, error)) error {
		rows, err := tx.Query(`SELECT name FROM sqlite_master
			WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND sql NOT LIKE 'CREATE VIRTUAL TABLE%'
			ORDER BY name`)
		if err != nil {
			return fmt.Errorf("list backup tables: %w", err)
		}
		var tables []string
		for rows.Next() {
			var table string
			if err := rows.Scan(&table); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan backup table: %w", err)
			}
			tables = append(tables, table)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("list backup tables: %w", err)
		}
		placeholders, args := placeholderList(sessionIDs)
		for _, table := range tables {
			found, err := columns(table)
			if err != nil {
				return err
			}
			// A row names a session in session_id, or, in recording_sources,
			// in merged_session_id and source_session_id.
			sessionColumns := []string{"session_id", "merged_session_id", "source_session_id"}
			if table == "sessions" {
				sessionColumns = []string{"id"}
			}
			var where []string
			var whereArgs []any
			for _, column := range sessionColumns {
				if found[column] {
					where = append(where, column+` IN (`+placeholders+`)`)
					whereArgs = append(whereArgs, args...)
				}
			}
			if len(where) == 0 {
				continue
			}
			quoted := `"` + strings.ReplaceAll(table, `"`, `""`) + `"`
			if _, err := tx.Exec(`DELETE FROM `+quoted+` WHERE `+strings.Join(where, " OR "), whereArgs...); err != nil {
				return fmt.Errorf("delete the deleted sessions from backup table %s: %w", table, err)
			}
		}
		events, err := columns("mcp_events")
		if err != nil {
			return err
		}
		sessions, err := columns("sessions")
		if err != nil {
			return err
		}
		if events["payload"] && sessions["id"] {
			if _, err := dropEventsOfDeletedSessions(tx); err != nil {
				return fmt.Errorf("backup: %w", err)
			}
		}
		return rebuildBackupSearch(tx, columns)
	})
}

// rebuildBackupCanonical sets the canonical transcript of each session in
// sessionIDs from the backup's remaining segments of that session, in the
// order getSegments reads them (by id), when its segments table has the
// session and text columns that needs (segmentColumns), and clears it when
// it does not. Segments that carry their speakers' names keep them, as
// segmentTranscript writes them, when the table has the name columns.
func rebuildBackupCanonical(tx *sql.Tx, segmentColumns map[string]bool, sessionIDs []string) error {
	named := segmentColumns["speaker"] && segmentColumns["speaker_name"] && segmentColumns["speaker_name_proposed"]
	for _, id := range sessionIDs {
		canonical := ""
		if segmentColumns["session_id"] && segmentColumns["text"] {
			order := "rowid"
			if segmentColumns["id"] {
				order = "id"
			}
			columns := "text, -1, '', 0"
			if named {
				columns = "text, speaker, speaker_name, speaker_name_proposed"
			}
			rows, err := tx.Query(`SELECT `+columns+` FROM segments WHERE session_id = ? ORDER BY `+order, id)
			if err != nil {
				return fmt.Errorf("read backup segments of session %s: %w", id, err)
			}
			var remaining []StoredSegment
			for rows.Next() {
				var segment StoredSegment
				if err := rows.Scan(&segment.Text, &segment.Speaker, &segment.SpeakerName, &segment.SpeakerNameProposed); err != nil {
					_ = rows.Close()
					return fmt.Errorf("scan backup segment of session %s: %w", id, err)
				}
				remaining = append(remaining, segment)
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return fmt.Errorf("iterate backup segments of session %s: %w", id, err)
			}
			_ = rows.Close()
			canonical = segmentTranscript(remaining)
		}
		if _, err := tx.Exec(`UPDATE sessions SET canonical_transcript = ? WHERE id = ?`, canonical, id); err != nil {
			return fmt.Errorf("rebuild backup canonical transcript of session %s: %w", id, err)
		}
	}
	return nil
}
