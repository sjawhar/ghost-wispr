package storage

import (
	"context"
	"fmt"
)

// unresolvedVoiceFiling is true of a meeting_items row the voice sent an
// issue for whose answer the meeting record does not hold (a voice_filings
// row of a voice record row): Dispatch may have made the issue, so only the
// voice, recording that answer or sending the same request again under its
// idempotency key, may file the item.
const unresolvedVoiceFiling = `EXISTS (SELECT 1 FROM voice_filings vf JOIN voice_record vr ON vr.id = vf.voice_record_id
	WHERE vf.item_id = meeting_items.id)`

// VoiceFiling is the request a file_item act of the voice sends to Dispatch
// to file meeting item ItemID: recorded before it is sent, with the
// idempotency key it goes under, and kept until the meeting record holds
// Dispatch's answer, so a request whose answer was lost is sent again as it
// was.
// VoiceItem is the act's voice record row; VoiceFilings also gives that
// row's session, act and link, the answer when the row took it and the
// meeting record did not.
type VoiceFiling struct {
	VoiceItem      int64
	ItemID         int64
	IdempotencyKey string
	Project        string
	Title          string
	Parent         string
	Body           string
	SessionID, Act string
	Link           string
}

// migrateVoiceFilings adds the voice's filings beside the voice record and
// the meeting items, whose rows take theirs with them. A new generation of
// a meeting follows a deletion, which must leave none of the words it took,
// so it deletes the filings of the meeting's items in the same transaction,
// as the follow-up's stored requests go (meeting_follow_ups_erase_requests).
// A filing deleted so cannot be sent again as it was.
func (s *SQLiteStore) migrateVoiceFilings() error {
	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS voice_filings (
			voice_record_id INTEGER PRIMARY KEY REFERENCES voice_record(id) ON DELETE CASCADE,
			item_id INTEGER NOT NULL REFERENCES meeting_items(id) ON DELETE CASCADE,
			idempotency_key TEXT NOT NULL,
			project TEXT NOT NULL,
			title TEXT NOT NULL,
			parent TEXT NOT NULL DEFAULT '',
			body TEXT NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_voice_filings_item ON voice_filings(item_id);
		DROP TRIGGER IF EXISTS voice_filings_erase_on_new_generation;
		CREATE TRIGGER voice_filings_erase_on_new_generation AFTER UPDATE OF generation ON meetings
		WHEN new.generation IS NOT old.generation
		BEGIN
			DELETE FROM voice_filings WHERE item_id IN (SELECT id FROM meeting_items WHERE meeting_id = new.id);
		END;
	`); err != nil {
		return fmt.Errorf("create the voice filings table: %w", err)
	}
	return nil
}

// BeginVoiceFiling records filing f before its request is sent. A voice
// record row has one filing at most.
func (s *SQLiteStore) BeginVoiceFiling(ctx context.Context, f *VoiceFiling) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO voice_filings(voice_record_id, item_id, idempotency_key, project, title, parent, body) VALUES(?, ?, ?, ?, ?, ?, ?)`,
		f.VoiceItem, f.ItemID, f.IdempotencyKey, f.Project, f.Title, f.Parent, f.Body); err != nil {
		return fmt.Errorf("record the filing of item %d before it is sent: %w", f.ItemID, err)
	}
	return nil
}

// VoiceFilings lists the voice's filings not yet ended (EndVoiceFiling), in
// the order they were sent.
func (s *SQLiteStore) VoiceFilings(ctx context.Context) ([]VoiceFiling, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT vf.voice_record_id, vf.item_id, vf.idempotency_key, vf.project, vf.title, vf.parent, vf.body, vr.session_id, COALESCE(vr.act, ''), COALESCE(vr.link, '')
		FROM voice_filings vf JOIN voice_record vr ON vr.id = vf.voice_record_id ORDER BY vf.voice_record_id`)
	if err != nil {
		return nil, fmt.Errorf("list the voice's unanswered filings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	filings := []VoiceFiling{}
	for rows.Next() {
		var f VoiceFiling
		if err := rows.Scan(&f.VoiceItem, &f.ItemID, &f.IdempotencyKey, &f.Project, &f.Title, &f.Parent, &f.Body, &f.SessionID, &f.Act, &f.Link); err != nil {
			return nil, fmt.Errorf("list the voice's unanswered filings: %w", err)
		}
		filings = append(filings, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the voice's unanswered filings: %w", err)
	}
	return filings, nil
}

// EndVoiceFiling forgets the filing of voice record row voiceItem: its answer
// is recorded in the voice record and the meeting record, it made nothing,
// or an undo closed the issue it made.
func (s *SQLiteStore) EndVoiceFiling(ctx context.Context, voiceItem int64) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM voice_filings WHERE voice_record_id = ?`, voiceItem); err != nil {
		return fmt.Errorf("forget the answered filing of voice record row %d: %w", voiceItem, err)
	}
	return nil
}
