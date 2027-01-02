package storage

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// unheardNoticeText is what an agent is told when the meeting ended before
// the room heard the message it held.
const unheardNoticeText = "Nobody in the room asked for this message before the meeting ended, so nobody heard it."

// NoMeetingNotice is what an agent is told when its message reached the unit
// with no meeting recording, or as the meeting it was for ended.
const NoMeetingNotice = "No meeting is recording on the office recorder, so nobody heard this message"

// unheardNoticeNamespace scopes the idempotency keys of those notices: each
// key is the name-based UUID of the message's Envoy event id in it, as a
// session event's key is named by its delivery id (internal/envoy,
// publisher.go). A send repeated after a restart carries the same key, which
// Envoy stores once.
var unheardNoticeNamespace = uuid.NewSHA1(uuid.NameSpaceURL, []byte("https://github.com/sjawhar/ghost-wispr#unheard-notice"))

// unheardNoticeKey names the notice of the message Envoy event eventID
// carried.
func unheardNoticeKey(eventID string) string {
	return uuid.NewSHA1(unheardNoticeNamespace, []byte(eventID)).String()
}

// UnheardNotice is one notice waiting for the unit's Envoy session: the
// agent's session, the message it replies to, its words, the key that names
// its send, and when the unit took it on.
type UnheardNotice struct {
	Key      string
	Target   string
	EventID  string
	Text     string
	QueuedAt time.Time
}

// noticeableReply is the voice_record row a notice can name: a reply with an
// agent to tell and a message to answer, in a session that is not a test
// session, which sends no other event either (queueLifecycleEvent): nothing
// of it leaves the unit. target and event_id are nullable
// (voiceRecordSchema), and optionalText writes NULL for "", so the filter
// also keeps a NULL from the scan of a query that reads them.
const noticeableReply = `COALESCE(target, '') != '' AND COALESCE(event_id, '') != ''
	AND EXISTS (SELECT 1 FROM sessions WHERE id = voice_record.session_id AND test_session = 0)`

// clearHeldResults ends the hold of session sessionID's held results in tx,
// the end's write (EndSession, endStaleSession), and first queues the
// notices those rows owe (queueUnheardNotices): the queue and the clear are
// one write, so an end that does not commit leaves both undone.
func clearHeldResults(tx *sql.Tx, sessionID string) error {
	if err := queueUnheardNotices(tx, sessionID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE voice_record SET held = 0 WHERE session_id = ? AND held != 0`, sessionID); err != nil {
		return fmt.Errorf("clear the held results of ending session %s: %w", sessionID, err)
	}
	return nil
}

// queueUnheardNotices queues, in tx, a notice for each held message of
// session sessionID that an agent sent and the voice never said: a reply
// still held whose said mark is not set. It runs in the end's write
// (clearHeldResults). The voice loop decides which messages it said, from its
// own words, and sets their marks before the end's write (SetHeldSaid). A
// message the room heard is held no more (ClearHeldResult).
//
// A test recorder session queues none (noticeableReply).
func queueUnheardNotices(tx *sql.Tx, sessionID string) error {
	what := fmt.Sprintf("queue the notices of the held messages of session %s", sessionID)
	rows, err := tx.Query(`SELECT target, event_id FROM voice_record
		WHERE session_id = ? AND held != 0 AND said = 0 AND kind = 'reply' AND `+noticeableReply, sessionID)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	defer func() { _ = rows.Close() }()
	type heldReply struct{ target, eventID string }
	var replies []heldReply
	for rows.Next() {
		var reply heldReply
		if err := rows.Scan(&reply.target, &reply.eventID); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		replies = append(replies, reply)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	// The transaction holds one connection, so its next statement runs only
	// once these rows are closed.
	if err := rows.Close(); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	queuedAt := recordTime(time.Now().UTC())
	for _, reply := range replies {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO unheard_notices(idempotency_key, target, event_id, text, queued_at) VALUES(?, ?, ?, ?, ?)`,
			unheardNoticeKey(reply.eventID), reply.target, reply.eventID, unheardNoticeText, queuedAt); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
	}
	return nil
}

// HeldReply is a held message an agent sent: its row, its words, when it was
// stored, and whether its said mark is set. At is the zero time when the
// stored time cannot be read, and AtErr says why.
type HeldReply struct {
	ID    int64
	Text  string
	At    time.Time
	AtErr error
	Said  bool
}

// HeldReplies are the held messages of session sessionID that an end's write
// queues a notice for unless their said mark is set (SetHeldSaid), in the
// order they were stored. One whose stored time cannot be read is listed
// too, so one bad row hides no message.
func (s *SQLiteStore) HeldReplies(sessionID string) ([]HeldReply, error) {
	what := fmt.Sprintf("list the held messages of session %s", sessionID)
	rows, err := s.db.Query(`SELECT id, COALESCE(text, ''), at, said != 0 FROM voice_record
		WHERE session_id = ? AND held != 0 AND kind = 'reply' AND `+noticeableReply+` ORDER BY id`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	defer func() { _ = rows.Close() }()
	var replies []HeldReply
	for rows.Next() {
		var reply HeldReply
		var at string
		if err := rows.Scan(&reply.ID, &reply.Text, &at, &reply.Said); err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		if reply.At, reply.AtErr = time.Parse(time.RFC3339Nano, at); reply.AtErr != nil {
			reply.At = time.Time{}
		}
		replies = append(replies, reply)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return replies, nil
}

// SetHeldSaid sets the said mark of each held message of session sessionID
// to whether said names it, in one statement: the voice loop decides from its
// own words which of them the voice said in the room, and the end's write
// queues a notice for each still held and unmarked (queueUnheardNotices). An
// id that names no held message of the session changes nothing.
func (s *SQLiteStore) SetHeldSaid(sessionID string, said []int64) error {
	mark := "0"
	var args []any
	if len(said) > 0 {
		mark = "id IN (" + strings.TrimSuffix(strings.Repeat("?, ", len(said)), ", ") + ")"
		for _, id := range said {
			args = append(args, id)
		}
	}
	if _, err := s.db.Exec(`UPDATE voice_record SET said = `+mark+`
		WHERE session_id = ? AND held != 0 AND kind = 'reply'`, append(args, sessionID)...); err != nil {
		return fmt.Errorf("mark which held messages of session %s the voice said: %w", sessionID, err)
	}
	return nil
}

// queueNoMeetingNotice queues, in tx, the notice of reply row id, which its
// write asked held and stored unheld: the meeting it was for was no longer
// recording, so no end's write will queue a notice for it. It takes the end's
// filter (noticeableReply) and key (queueUnheardNotices), so the agent gets
// one notice whichever write queues it, and none for a test session.
func queueNoMeetingNotice(tx *sql.Tx, id int64, eventID string) error {
	if _, err := tx.Exec(`INSERT OR IGNORE INTO unheard_notices(idempotency_key, target, event_id, text, queued_at)
		SELECT ?, target, event_id, ?, ? FROM voice_record
		WHERE id = ? AND held = 0 AND `+noticeableReply,
		unheardNoticeKey(eventID), NoMeetingNotice, recordTime(time.Now().UTC()), id); err != nil {
		return fmt.Errorf("queue the notice of reply %d, stored as its meeting ended: %w", id, err)
	}
	return nil
}

// PendingUnheardNotices are the queued notices no send has placed with
// Envoy yet, oldest first.
func (s *SQLiteStore) PendingUnheardNotices() ([]UnheardNotice, error) {
	rows, err := s.db.Query(`SELECT idempotency_key, target, event_id, text, queued_at FROM unheard_notices ORDER BY rowid ASC`)
	if err != nil {
		return nil, fmt.Errorf("query the queued unheard notices: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var notices []UnheardNotice
	for rows.Next() {
		var notice UnheardNotice
		var queuedAt string
		if err := rows.Scan(&notice.Key, &notice.Target, &notice.EventID, &notice.Text, &queuedAt); err != nil {
			return nil, fmt.Errorf("scan a queued unheard notice: %w", err)
		}
		// A queued_at that cannot be read is the zero time, which the
		// notice's rule exempts from the age bound and retires after 72
		// hours of trying (internal/voice, NewUnheardNotices), so one bad
		// row stops no other notice.
		if notice.QueuedAt, err = time.Parse(voiceRecordTime, queuedAt); err != nil {
			notice.QueuedAt = time.Time{}
		}
		notices = append(notices, notice)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate the queued unheard notices: %w", err)
	}
	return notices, nil
}

// ForgetUnheardNotice drops the notice key names: the unit owes it no more,
// because Envoy has stored it or its age retired it.
func (s *SQLiteStore) ForgetUnheardNotice(key string) error {
	if _, err := s.db.Exec(`DELETE FROM unheard_notices WHERE idempotency_key = ?`, key); err != nil {
		return fmt.Errorf("forget the unheard notice %s: %w", key, err)
	}
	return nil
}
