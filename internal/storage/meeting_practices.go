package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ItemTextKey is what two items' texts share when they are one item, as
// RecordItem matches them: the text in lower case, its spaces each one
// space, without the punctuation at its ends.
func ItemTextKey(text string) string { return normalizedItemText(text) }

func (s *SQLiteStore) MeetingsNamingIssues(ctx context.Context, keys []string, before time.Time) ([]Meeting, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	normalized := make([]string, len(keys))
	for i, key := range keys {
		var err error
		if normalized[i], err = issueKey(key); err != nil {
			return nil, fmt.Errorf("list the meetings of an issue: %w", err)
		}
	}
	placeholders, args := placeholderList(normalized)
	return s.meetingsWhere(ctx, "naming an issue", `start_at < ? AND id IN (SELECT meeting_id FROM meeting_issues WHERE key IN (`+placeholders+`))`,
		append([]any{formatMeetingTime(before)}, args...)...)
}

// MeetingOrigin returns the time meeting id's transcript lines are timed
// from (MeetingTranscript's Origin); sql.ErrNoRows for an unknown meeting.
func (s *SQLiteStore) MeetingOrigin(ctx context.Context, id string) (time.Time, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return time.Time{}, fmt.Errorf("begin reading the origin of meeting %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()
	m, err := readMeetingTx(ctx, tx, id)
	if err != nil {
		return time.Time{}, err
	}
	_, origin, err := meetingSessions(tx, &m)
	return origin, err
}

// UnmarkFiled records that the issue key filed for item itemID was taken
// back, so the item is not filed; sql.ErrNoRows when the item is not filed
// as key.
func (s *SQLiteStore) UnmarkFiled(ctx context.Context, itemID int64, key string) error {
	key, err := issueKey(key)
	if err != nil {
		return fmt.Errorf("take back the filing of item %d: %w", itemID, err)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE meeting_items SET filed_key = '' WHERE id = ? AND filed_key = ?`, itemID, key)
	if err != nil {
		return fmt.Errorf("take back the filing of item %d as %s: %w", itemID, key, err)
	}
	return oneRow(res, fmt.Sprintf("take back the filing of item %d as %s", itemID, key))
}

// UntimedDecisionError refuses decision Text, which no row is yet, with no
// time in the meeting: a decision is read at the time it was said.
type UntimedDecisionError struct{ Text string }

func (e *UntimedDecisionError) Error() string {
	return fmt.Sprintf("the new decision %q needs its time in the meeting", e.Text)
}

// RecordItemAtItsTime records item it of meeting meetingID as RecordItem
// does, in the transaction that matches it to its row: a decision that
// matches none and has no time is refused with UntimedDecisionError.
func (s *SQLiteStore) RecordItemAtItsTime(ctx context.Context, meetingID string, it *Item) (int64, error) {
	item := *it
	if err := checkItem(&item); err != nil {
		return 0, fmt.Errorf("record an item of meeting %s: %w", meetingID, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin recording an item of meeting %s: %w", meetingID, err)
	}
	defer func() { _ = tx.Rollback() }()
	if item.Kind == ItemDecision && item.ID == 0 && item.SaidAt == nil {
		match, err := matchItem(ctx, tx, meetingID, &item)
		if err != nil {
			return 0, err
		}
		if match == 0 {
			return 0, &UntimedDecisionError{Text: item.Text}
		}
	}
	id, err := recordItem(ctx, tx, meetingID, &item, false)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit an item of meeting %s: %w", meetingID, err)
	}
	return id, nil
}

// MeetingOfSession names the meeting that holds session sessionID, "" when
// none does; kept is false when the database is from before meetings, so it
// cannot say.
func (r ReadOnly) MeetingOfSession(sessionID string) (meetingID string, kept bool, err error) {
	var found int
	err = r.db.QueryRow(`SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'meeting_sessions'`).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read the meetings of the database: %w", err)
	}
	err = r.db.QueryRow(`SELECT meeting_id FROM meeting_sessions WHERE session_id = ?`, sessionID).Scan(&meetingID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", true, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read the meeting of session %s: %w", sessionID, err)
	}
	return meetingID, true, nil
}
