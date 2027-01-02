package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// The unit's own record of its Envoy session mail on the native path
// (internal/envoynative), which Envoy's Go library leaves to its host: what
// the host answered for each item it was given, durable before it answers
// Handled, and what the host stores of the session's mail between starts.
//
// envoy_native_answers holds one row for each item answered Handled or Never:
// kind is message, unreadable or gap; item names it (a message's id, a gap's
// session and id); given_at is a message's SessionMessage.GivenAt, 0 for any
// other; answered_at is Unix milliseconds. An item given again gets the
// answer its row holds. A Handled row goes once it is older than the time
// the library asks a host to keep it (PruneEnvoyNativeAnswers); a Never row
// stays for good, as the library asks.
//
// envoy_native_mail holds, for each Envoy session, what the host stored of
// its own mail (state, the host's encoding of it) and the newest time the
// session's list was confirmed (list_confirmed_at, Unix milliseconds), each
// written whole in one statement. Neither table names a recording session,
// so a session delete touches neither.
const envoyNativeTables = `
	CREATE TABLE IF NOT EXISTS envoy_native_answers (
		kind TEXT NOT NULL,
		item TEXT NOT NULL,
		given_at INTEGER NOT NULL DEFAULT 0,
		answer TEXT NOT NULL,
		answered_at INTEGER NOT NULL,
		PRIMARY KEY (kind, item, given_at)
	);
	CREATE INDEX IF NOT EXISTS idx_envoy_native_answers_answered_at ON envoy_native_answers(answered_at);
	CREATE TABLE IF NOT EXISTS envoy_native_mail (
		envoy_session TEXT NOT NULL,
		state TEXT NOT NULL,
		list_confirmed_at INTEGER NOT NULL,
		PRIMARY KEY (envoy_session)
	);
`

// createEnvoyNativeTables creates the native path's record (envoyNativeTables).
func createEnvoyNativeTables(db *sql.DB) error {
	if _, err := db.Exec(envoyNativeTables); err != nil {
		return fmt.Errorf("create the Envoy native path's tables: %w", err)
	}
	return nil
}

// The answers envoy_native_answers records.
const (
	EnvoyNativeHandled = "handled"
	EnvoyNativeNever   = "never"
)

// EnvoyNativeAnswer is the answer recorded for an item of the unit's Envoy
// session mail: ok is false when none is.
func (s *SQLiteStore) EnvoyNativeAnswer(kind, item string, givenAt uint64) (answer string, ok bool, err error) {
	err = s.db.QueryRow(`SELECT answer FROM envoy_native_answers WHERE kind = ? AND item = ? AND given_at = ?`, kind, item, int64(givenAt)).Scan(&answer)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read the Envoy native answer of %s %q: %w", kind, item, err)
	}
	return answer, true, nil
}

// RecordEnvoyNativeAnswer records answer for an item of session's mail at at,
// and keeps listConfirmedAt as the session's newest confirmed list when it is
// newer than the one stored, in one transaction: when it returns nil both
// are on disk. An item that has an answer keeps it: the first answer counts.
func (s *SQLiteStore) RecordEnvoyNativeAnswer(session, kind, item string, givenAt uint64, answer string, at, listConfirmedAt time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin the Envoy native answer: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`INSERT INTO envoy_native_answers(kind, item, given_at, answer, answered_at) VALUES(?, ?, ?, ?, ?)
		ON CONFLICT(kind, item, given_at) DO NOTHING`, kind, item, int64(givenAt), answer, at.UnixMilli()); err != nil {
		return fmt.Errorf("record the Envoy native answer of %s %q: %w", kind, item, err)
	}
	if !listConfirmedAt.IsZero() {
		if _, err := tx.Exec(`UPDATE envoy_native_mail SET list_confirmed_at = MAX(list_confirmed_at, ?) WHERE envoy_session = ?`,
			listConfirmedAt.UnixMilli(), session); err != nil {
			return fmt.Errorf("record the Envoy native list's confirmation: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit the Envoy native answer of %s %q: %w", kind, item, err)
	}
	return nil
}

// PruneEnvoyNativeAnswers deletes each EnvoyNativeHandled answer recorded
// before before, and answers how many it deleted. An EnvoyNativeNever answer
// stays.
func (s *SQLiteStore) PruneEnvoyNativeAnswers(before time.Time) (int64, error) {
	result, err := s.db.Exec(`DELETE FROM envoy_native_answers WHERE answer = ? AND answered_at < ?`, EnvoyNativeHandled, before.UnixMilli())
	if err != nil {
		return 0, fmt.Errorf("prune the Envoy native answers: %w", err)
	}
	return result.RowsAffected()
}

// EnvoyNativeMail is what the unit stored of session's own mail on the native
// path, and the newest time its list was confirmed: ok is false when nothing
// is stored.
func (s *SQLiteStore) EnvoyNativeMail(session string) (state string, listConfirmedAt time.Time, ok bool, err error) {
	var confirmed int64
	err = s.db.QueryRow(`SELECT state, list_confirmed_at FROM envoy_native_mail WHERE envoy_session = ?`, session).Scan(&state, &confirmed)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, false, nil
	}
	if err != nil {
		return "", time.Time{}, false, fmt.Errorf("read the Envoy native mail state: %w", err)
	}
	return state, time.UnixMilli(confirmed).UTC(), true, nil
}

// SaveEnvoyNativeMail stores state in place of what the unit stored of
// session's own mail, with listConfirmedAt as its newest confirmed list when
// that is newer than the one stored, in one statement: all of it or nothing.
func (s *SQLiteStore) SaveEnvoyNativeMail(session, state string, listConfirmedAt time.Time) error {
	if _, err := s.db.Exec(`INSERT INTO envoy_native_mail(envoy_session, state, list_confirmed_at) VALUES(?, ?, ?)
		ON CONFLICT(envoy_session) DO UPDATE SET state = excluded.state,
			list_confirmed_at = MAX(envoy_native_mail.list_confirmed_at, excluded.list_confirmed_at)`,
		session, state, listConfirmedAt.UnixMilli()); err != nil {
		return fmt.Errorf("save the Envoy native mail state: %w", err)
	}
	return nil
}
