package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/sjawhar/ghost-wispr/internal/logging"
)

// A session delete leaves two kinds of journal line, which a reader joins on
// session_id to account for every removed meeting (INFRA-1027). The store
// writes sessionDeletedMessage, which says what went, for each session row
// it removed, so no caller can remove a meeting without a line. The caller
// writes sessionDeletedByMessage (LogSessionDeletedBy), which says who asked:
// the store does not know. Neither holds a word of the meeting, only ids,
// counts and the caller.
const (
	sessionDeletedMessage   = "SESSION-DELETED"
	sessionDeletedByMessage = "SESSION-DELETED-BY"
)

// auditLog writes a line whatever the settings' log_level says: a unit set
// to warn or error must still account for every meeting it removed, as it
// still writes the authorization's AUTH- lines (internal/server).
func auditLog() *slog.Logger { return logging.Audit() }

// LogSessionDeletedBy writes, for each session of a committed delete, the
// line that says who asked for it: by is the kind of the caller's principal,
// or "gc" for the age delete, and principal its name, "-" where it has none.
func LogSessionDeletedBy(by, principal string, sessionIDs []string) {
	log := auditLog()
	for _, id := range sessionIDs {
		log.Info(sessionDeletedByMessage, "session_id", id, "by", by, "principal", principal)
	}
}

// deletedSession is one session row a delete removed, as its journal line
// says it went.
type deletedSession struct {
	id           string
	test         bool
	segments     int64
	voiceRecords int64
}

// deletedSessionsOf reads, in tx, what the journal lines of the delete of
// ids hold. Its caller passes the ids its own walk of the merge chain
// found, so the lines account for the set that walk deletes and cannot
// name a different one. It runs in the delete's own transaction, before
// the rows go, so the counts are of the rows that delete removes: the
// foreign keys take a session's segments and voice-record rows with it (ON
// DELETE CASCADE, with foreign_keys on, as the app's connection has them).
func deletedSessionsOf(tx *sql.Tx, ids []string) ([]deletedSession, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	list, args := placeholderList(ids)
	rows, err := tx.Query(`SELECT sessions.id, sessions.test_session,
			(SELECT COUNT(*) FROM segments WHERE segments.session_id = sessions.id),
			(SELECT COUNT(*) FROM voice_record WHERE voice_record.session_id = sessions.id)
		FROM sessions WHERE sessions.id IN (`+list+`)
		ORDER BY sessions.id`, args...)
	if err != nil {
		return nil, fmt.Errorf("read what the delete of sessions %s removes: %w", strings.Join(ids, ", "), err)
	}
	var deleted []deletedSession
	for rows.Next() {
		var row deletedSession
		if err := rows.Scan(&row.id, &row.test, &row.segments, &row.voiceRecords); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan what the delete of sessions %s removes: %w", strings.Join(ids, ", "), err)
		}
		deleted = append(deleted, row)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("read what the delete of sessions %s removes: %w", strings.Join(ids, ", "), err)
	}
	return deleted, nil
}

// logSessionsDeleted writes one line for each session row the delete
// removed, once it has committed.
func logSessionsDeleted(deleted []deletedSession) {
	log := auditLog()
	for _, row := range deleted {
		log.Info(sessionDeletedMessage,
			"session_id", row.id,
			"test_session", row.test,
			"segments_deleted", row.segments,
			"voice_records_deleted", row.voiceRecords)
	}
}
