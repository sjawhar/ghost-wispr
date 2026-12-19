package storage

import (
	"database/sql"
	"errors"
	"fmt"
)

const AppStateCapturePaused = "capture_paused"

// GetAppState returns the value stored for key. An unset key returns ok=false.
func (s *SQLiteStore) GetAppState(key string) (value string, ok bool, err error) {
	err = s.db.QueryRow(`SELECT value FROM app_state WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("get app state %q: %w", key, err)
	}
	return value, true, nil
}

// SetAppState creates or replaces the value stored for key.
func (s *SQLiteStore) SetAppState(key, value string) error {
	if _, err := s.db.Exec(`
		INSERT INTO app_state(key, value) VALUES(?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, key, value); err != nil {
		return fmt.Errorf("set app state %q: %w", key, err)
	}
	return nil
}

// SwapAppState stores value under key when the key is unset or holds old, and
// returns the value the key holds afterwards: one statement, so two callers
// that read the same unset or old value get the same value back.
func (s *SQLiteStore) SwapAppState(key, old, value string) (string, error) {
	var stored string
	if err := s.db.QueryRow(`
		INSERT INTO app_state(key, value) VALUES(?1, ?2)
		ON CONFLICT(key) DO UPDATE SET value = CASE WHEN app_state.value = ?3 THEN excluded.value ELSE app_state.value END
		RETURNING value
	`, key, value, old).Scan(&stored); err != nil {
		return "", fmt.Errorf("swap app state %q: %w", key, err)
	}
	return stored, nil
}
