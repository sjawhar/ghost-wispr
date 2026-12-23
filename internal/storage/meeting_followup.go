package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// The kinds of Ghost Wispr's follow-up writes (meeting_follow_ups.kind), each
// a write nobody asked for in the moment.
const (
	// FollowUpIssue is the issue filed for an action item its owner said
	// yes to; its target is the issue it was filed under.
	FollowUpIssue = "issue"
	// FollowUpItemComment is the comment about an action item on the issue
	// that already tracks it.
	FollowUpItemComment = "item_comment"
	// FollowUpOwnerAsk asks the item's taker, its owner or its Theorem
	// contact, whether it is theirs and by when.
	FollowUpOwnerAsk = "owner_ask"
	// FollowUpDateAsk is the one more ask for the date, after an answer that
	// gave none or was unclear.
	FollowUpDateAsk = "date_ask"
	// FollowUpOrganizerAsk is the organizer's one ask listing the items
	// nobody at Theorem took: a row for each item, one ask in Dispatch.
	FollowUpOrganizerAsk = "organizer_ask"
	// FollowUpDecisions is the comment holding a meeting's decisions about
	// one issue, on that issue; its item is 0.
	FollowUpDecisions = "decisions_comment"
	// FollowUpDoneAsk asks an item's owner on its due date whether it is done.
	FollowUpDoneAsk = "done_ask"
)

// What an ask's answer came to (meeting_follow_ups.answer).
const (
	AnswerPending  = ""
	AnswerYes      = "yes"
	AnswerNotMine  = "not_mine"
	AnswerUnclear  = "unclear"
	AnswerClosed   = "closed"   // resolved with no answer, or asked of someone no longer the item's taker
	AnswerAssigned = "assigned" // the organizer named someone else, who is asked next
)

// Who an ask asks to take an item (meeting_follow_ups.role).
const (
	RoleOwner     = "owner"
	RoleContact   = "contact"
	RoleOrganizer = "organizer"
)

// filingClaimHold is how long a claim to file an item holds when its holder
// neither files it nor lets it go: a stop between the claim and the write.
// A filing whose outcome Dispatch has not told keeps its claim past it
// (ClaimFiling).
const filingClaimHold = 10 * time.Minute

// currentItem is true of a meeting_items row of its meeting's current notes:
// of the meeting's generation, with notes made at it. A deletion or a merge
// moves the generation and empties the notes, so a row it took out is
// changed by no answer or filing.
const currentItem = `generation = (SELECT m.generation FROM meetings m WHERE m.id = meeting_items.meeting_id)
	AND (SELECT m.notes_json FROM meetings m WHERE m.id = meeting_items.meeting_id) != ''`

// unresolvedFollowUpFiling is true of a meeting_items row the follow-up sent
// an issue or a comment for that Dispatch has not answered: it may hold the
// write, so only the follow-up, sending it again under its idempotency key,
// may file the item.
const unresolvedFollowUpFiling = `EXISTS (SELECT 1 FROM meeting_follow_ups f WHERE f.item_id = meeting_items.id
	AND f.kind IN ('issue', 'item_comment') AND f.dispatch_id = '')`

// FollowUpItem is a meeting item with what the follow-up keeps of it:
// Contact is the Theorem person the meeting names as dealing with an owner
// outside Theorem; AskedAskID the ask now waiting for its answer; DueAskedAt
// when its due-date check ran; DueFromAnswer that its date came from its
// owner's answer to an ask after the meeting, and AssignedFromAnswer that
// its owner or contact came from the organizer's answer: later notes
// versions change neither.
type FollowUpItem struct {
	Item
	Contact            string
	AskedAskID         string
	DueAskedAt         *time.Time
	DueFromAnswer      bool
	AssignedFromAnswer bool
}

// FollowUpWrite is one write the follow-up makes in Dispatch for one item (0
// for a decisions comment): on issue Target, asked of AskedOf in Role (an
// ask's recipient, and as what), as DispatchID (the issue's key, the
// comment's or the ask's id; "" until Dispatch answered the write), sent
// under IdempotencyKey as Request. Dispatch answers the same request sent
// again under its key with its first answer, and refuses a changed one, so
// Request is stored before the first send and every send is of it; it holds
// the meeting's words, so it is kept only until Dispatch's answer is
// recorded or the meeting's words change generation. Ordinal is an item's
// number in the organizer's ask. ContentSHA256 is the hash of the text last
// written, so a version that changes the text is written over the same
// write; Due is the due date last written; Answer is what an ask's answer
// came to, and AnsweredAt when the answer it came from was given.
type FollowUpWrite struct {
	ID             int64
	MeetingID      string
	ItemID         int64
	Kind           string
	Target         string
	AskedOf        string
	Role           string
	Ordinal        int
	DispatchID     string
	IdempotencyKey string
	Request        string
	NotesVersion   int
	ContentSHA256  string
	Due            string
	Answer         string
	AnsweredAt     *time.Time
	WrittenAt      time.Time
	UpdatedAt      time.Time
}

// migrateMeetingFollowUp adds what the follow-up keeps beside the meeting
// tables (migrateMeetings), additively.
func (s *SQLiteStore) migrateMeetingFollowUp() error {
	for _, stmt := range []string{
		`ALTER TABLE meeting_items ADD COLUMN asked_ask_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE meeting_items ADD COLUMN due_asked_at TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE meeting_items ADD COLUMN due_from_answer INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE meeting_items ADD COLUMN contact TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE meeting_items ADD COLUMN assigned_from_answer INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE meeting_items ADD COLUMN filing_claim TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE meeting_items ADD COLUMN filing_claimed_at TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := s.db.Exec(stmt); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return fmt.Errorf("add a follow-up column to meeting_items: %w", err)
		}
	}
	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS meeting_follow_ups (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			meeting_id TEXT NOT NULL REFERENCES meetings(id) ON DELETE CASCADE,
			item_id INTEGER NOT NULL DEFAULT 0,
			kind TEXT NOT NULL CHECK (kind IN ('issue', 'item_comment', 'owner_ask', 'date_ask', 'organizer_ask', 'decisions_comment', 'done_ask')),
			target TEXT NOT NULL,
			asked_of TEXT NOT NULL DEFAULT '',
			role TEXT NOT NULL DEFAULT '' CHECK (role IN ('', 'owner', 'contact', 'organizer')),
			ordinal INTEGER NOT NULL DEFAULT 0,
			dispatch_id TEXT NOT NULL DEFAULT '',
			idempotency_key TEXT NOT NULL,
			notes_version INTEGER NOT NULL,
			content_sha256 TEXT NOT NULL DEFAULT '',
			due TEXT NOT NULL DEFAULT '',
			answer TEXT NOT NULL DEFAULT '' CHECK (answer IN ('', 'yes', 'not_mine', 'unclear', 'closed', 'assigned')),
			answered_at TEXT NOT NULL DEFAULT '',
			written_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			UNIQUE (meeting_id, item_id, kind, target, asked_of, role)
		);
		CREATE INDEX IF NOT EXISTS idx_meeting_follow_ups_asks ON meeting_follow_ups(kind, answer);
		CREATE TABLE IF NOT EXISTS meeting_follow_up_runs (
			meeting_id TEXT PRIMARY KEY REFERENCES meetings(id) ON DELETE CASCADE,
			followed_version INTEGER NOT NULL DEFAULT 0,
			followed_at TEXT NOT NULL,
			pending INTEGER NOT NULL DEFAULT 0,
			note TEXT NOT NULL DEFAULT ''
		);
	`); err != nil {
		return fmt.Errorf("create the follow-up tables: %w", err)
	}
	if _, err := s.db.Exec(`ALTER TABLE meeting_follow_ups ADD COLUMN request TEXT NOT NULL DEFAULT ''`); err != nil && !strings.Contains(err.Error(), "duplicate column") {
		return fmt.Errorf("add the request column to meeting_follow_ups: %w", err)
	}
	// A new generation follows a deletion, which must leave none of the words
	// it took, so it erases each stored request in the same transaction. A
	// write whose request it erased cannot be sent again as it was, and is
	// begun again under a new key.
	if _, err := s.db.Exec(`
		DROP TRIGGER IF EXISTS meeting_follow_ups_erase_requests;
		CREATE TRIGGER meeting_follow_ups_erase_requests AFTER UPDATE OF generation ON meetings
		WHEN new.generation IS NOT old.generation
		BEGIN
			UPDATE meeting_follow_ups SET request = '' WHERE meeting_id = new.id AND request != '';
		END;
	`); err != nil {
		return fmt.Errorf("create the trigger that erases the follow-up's requests: %w", err)
	}
	if err := s.migrateVoiceFilings(); err != nil {
		return err
	}
	// Notes made before the follow-up existed are not new versions: a unit
	// that gains it asks nobody about the items of its earlier meetings.
	return s.runOnce("follow-up-skips-earlier-notes", `
		INSERT OR IGNORE INTO meeting_follow_up_runs(meeting_id, followed_version, followed_at, note)
		SELECT id, notes_version, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), 'notes made before the follow-up existed' FROM meetings`)
}

// MeetingsOwingFollowUp lists the ended meetings whose notes version is
// newer than the one the follow-up handled (MarkFollowedUp), or that an
// answer changed since (MarkFollowUpPending), by start.
func (s *SQLiteStore) MeetingsOwingFollowUp(ctx context.Context) ([]Meeting, error) {
	return s.meetingsWhere(ctx, "owing a follow-up", `end_at != '' AND (
		notes_version > COALESCE((SELECT followed_version FROM meeting_follow_up_runs WHERE meeting_id = meetings.id), 0)
		OR COALESCE((SELECT pending FROM meeting_follow_up_runs WHERE meeting_id = meetings.id), 0) = 1)`)
}

// MarkFollowUpPending records that meeting meetingID owes a follow-up again,
// as when an answer settles one of its items: it stays owed until a follow-up
// of it completes (MarkFollowedUp).
func (s *SQLiteStore) MarkFollowUpPending(ctx context.Context, meetingID string, at time.Time) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO meeting_follow_up_runs(meeting_id, followed_version, followed_at, pending) VALUES(?, 0, ?, 1)
		ON CONFLICT(meeting_id) DO UPDATE SET pending = 1`, meetingID, formatMeetingTime(at)); err != nil {
		return fmt.Errorf("record that meeting %s owes a follow-up: %w", meetingID, err)
	}
	return nil
}

// MarkFollowedUp records that a follow-up of notes version of meeting
// meetingID completed at at, and why it wrote nothing it would otherwise
// have written (note, which holds no words of the meeting): the meeting owes
// none until a newer version or an answer. A lower version than one handled
// already leaves the version as it is.
func (s *SQLiteStore) MarkFollowedUp(ctx context.Context, meetingID string, version int, note string, at time.Time) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO meeting_follow_up_runs(meeting_id, followed_version, followed_at, note) VALUES(?, ?, ?, ?)
		ON CONFLICT(meeting_id) DO UPDATE SET followed_version = max(followed_version, excluded.followed_version), followed_at = excluded.followed_at,
			note = excluded.note, pending = 0`,
		meetingID, version, formatMeetingTime(at), note); err != nil {
		return fmt.Errorf("record the follow-up of meeting %s: %w", meetingID, err)
	}
	return nil
}

// FollowedUp returns the newest notes version of meeting meetingID the
// follow-up handled, when, and its note; version 0 when it handled none.
func (s *SQLiteStore) FollowedUp(ctx context.Context, meetingID string) (version int, at *time.Time, note string, err error) {
	var followedAt string
	err = s.db.QueryRowContext(ctx, `SELECT followed_version, followed_at, note FROM meeting_follow_up_runs WHERE meeting_id = ?`, meetingID).Scan(&version, &followedAt, &note)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, "", nil
	}
	if err != nil {
		return 0, nil, "", fmt.Errorf("read the follow-up of meeting %s: %w", meetingID, err)
	}
	at, err = optionalMeetingTime(followedAt)
	return version, at, note, err
}

const followUpItemColumns = `id, meeting_id, generation, kind, text, status, owner, due, said_at, settled_at, filed_key, contact, asked_ask_id, due_asked_at, due_from_answer, assigned_from_answer`

func scanFollowUpItem(rows *sql.Rows) (FollowUpItem, error) {
	var it FollowUpItem
	var saidAt, settledAt, dueAskedAt string
	if err := rows.Scan(&it.ID, &it.MeetingID, &it.Generation, &it.Kind, &it.Text, &it.Status, &it.Owner, &it.Due, &saidAt, &settledAt, &it.FiledKey,
		&it.Contact, &it.AskedAskID, &dueAskedAt, &it.DueFromAnswer, &it.AssignedFromAnswer); err != nil {
		return FollowUpItem{}, err
	}
	var err error
	if it.SaidAt, err = optionalMeetingTime(saidAt); err != nil {
		return FollowUpItem{}, fmt.Errorf("read item %d said_at: %w", it.ID, err)
	}
	if it.SettledAt, err = optionalMeetingTime(settledAt); err != nil {
		return FollowUpItem{}, fmt.Errorf("read item %d settled_at: %w", it.ID, err)
	}
	if it.DueAskedAt, err = optionalMeetingTime(dueAskedAt); err != nil {
		return FollowUpItem{}, fmt.Errorf("read item %d due_asked_at: %w", it.ID, err)
	}
	return it, nil
}

func (s *SQLiteStore) followUpItemsWhere(ctx context.Context, what, where string, args ...any) ([]FollowUpItem, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+followUpItemColumns+` FROM meeting_items WHERE `+where+` ORDER BY id`, args...)
	if err != nil {
		return nil, fmt.Errorf("list the items %s: %w", what, err)
	}
	defer func() { _ = rows.Close() }()
	items := []FollowUpItem{}
	for rows.Next() {
		it, err := scanFollowUpItem(rows)
		if err != nil {
			return nil, fmt.Errorf("list the items %s: %w", what, err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the items %s: %w", what, err)
	}
	return items, nil
}

func (s *SQLiteStore) FollowUpItems(ctx context.Context, meetingID string) ([]FollowUpItem, error) {
	return s.followUpItemsWhere(ctx, "of meeting "+meetingID, `meeting_id = ?`, meetingID)
}

// FiledItemsDue lists the filed action items, of every meeting, whose date
// is a day from from to to (YYYY-MM-DD, both included) and whose due-date
// check has not run (MarkDueAsked).
func (s *SQLiteStore) FiledItemsDue(ctx context.Context, from, to string) ([]FollowUpItem, error) {
	return s.followUpItemsWhere(ctx, "due from "+from+" to "+to,
		`kind = ? AND filed_key != '' AND due_asked_at = '' AND due GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]' AND due >= ? AND due <= ?`,
		ItemAction, from, to)
}

const followUpWriteColumns = `id, meeting_id, item_id, kind, target, asked_of, role, ordinal, dispatch_id, idempotency_key, request, notes_version, content_sha256, due, answer, answered_at, written_at, updated_at`

func scanFollowUpWrite(row interface{ Scan(...any) error }) (FollowUpWrite, error) {
	var w FollowUpWrite
	var answeredAt, writtenAt, updatedAt string
	if err := row.Scan(&w.ID, &w.MeetingID, &w.ItemID, &w.Kind, &w.Target, &w.AskedOf, &w.Role, &w.Ordinal, &w.DispatchID, &w.IdempotencyKey, &w.Request,
		&w.NotesVersion, &w.ContentSHA256, &w.Due, &w.Answer, &answeredAt, &writtenAt, &updatedAt); err != nil {
		return FollowUpWrite{}, err
	}
	var err error
	if w.AnsweredAt, err = optionalMeetingTime(answeredAt); err != nil {
		return FollowUpWrite{}, fmt.Errorf("read follow-up write %d answered_at: %w", w.ID, err)
	}
	if w.WrittenAt, err = time.Parse(time.RFC3339Nano, writtenAt); err != nil {
		return FollowUpWrite{}, fmt.Errorf("read follow-up write %d written_at: %w", w.ID, err)
	}
	if w.UpdatedAt, err = time.Parse(time.RFC3339Nano, updatedAt); err != nil {
		return FollowUpWrite{}, fmt.Errorf("read follow-up write %d updated_at: %w", w.ID, err)
	}
	return w, nil
}

func (s *SQLiteStore) followUpWritesWhere(ctx context.Context, what, where string, args ...any) ([]FollowUpWrite, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+followUpWriteColumns+` FROM meeting_follow_ups WHERE `+where+` ORDER BY id`, args...)
	if err != nil {
		return nil, fmt.Errorf("list the follow-up writes %s: %w", what, err)
	}
	defer func() { _ = rows.Close() }()
	writes := []FollowUpWrite{}
	for rows.Next() {
		w, err := scanFollowUpWrite(rows)
		if err != nil {
			return nil, fmt.Errorf("list the follow-up writes %s: %w", what, err)
		}
		writes = append(writes, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the follow-up writes %s: %w", what, err)
	}
	return writes, nil
}

// FollowUpWrites lists the follow-up's writes for meeting meetingID, in the
// order they were first begun, those Dispatch has not answered among them.
func (s *SQLiteStore) FollowUpWrites(ctx context.Context, meetingID string) ([]FollowUpWrite, error) {
	return s.followUpWritesWhere(ctx, "of meeting "+meetingID, `meeting_id = ?`, meetingID)
}

// FollowUpAsksToRead lists the follow-up's asks, of every meeting, whose
// answer can still change what it does: each not answered yet, and each
// about an item neither settled nor filed, whose asked person can replace
// their answer.
func (s *SQLiteStore) FollowUpAsksToRead(ctx context.Context) ([]FollowUpWrite, error) {
	return s.followUpWritesWhere(ctx, "whose answer can still change the follow-up", `dispatch_id != '' AND kind IN (?, ?, ?) AND (answer = ''
		OR EXISTS (SELECT 1 FROM meeting_items i WHERE i.id = meeting_follow_ups.item_id AND i.settled_at = '' AND i.filed_key = ''))`,
		FollowUpOwnerAsk, FollowUpDateAsk, FollowUpOrganizerAsk)
}

// BeginFollowUpWrite records write w, at at, before it is sent: its row,
// with the Dispatch id empty, the idempotency key it is sent under (the one
// w gives, else a new one) and its request. A write of the same meeting,
// item, kind, target, recipient and role already begun, or made, is returned
// as it is, with the request it was first begun with.
//
//nolint:gocritic // a FollowUpWrite is recorded by value, as RecordItem takes an Item.
func (s *SQLiteStore) BeginFollowUpWrite(ctx context.Context, w FollowUpWrite, at time.Time) (FollowUpWrite, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return FollowUpWrite{}, fmt.Errorf("begin a follow-up %s of meeting %s: %w", w.Kind, w.MeetingID, err)
	}
	defer func() { _ = tx.Rollback() }()
	begun, err := beginFollowUpWrite(ctx, tx, &w, at)
	if err != nil {
		return FollowUpWrite{}, err
	}
	if err := tx.Commit(); err != nil {
		return FollowUpWrite{}, fmt.Errorf("commit the follow-up %s of meeting %s: %w", w.Kind, w.MeetingID, err)
	}
	return begun, nil
}

// BeginOrganizerAsk records the rows of one ask to a meeting's organizer, at
// at, before it is sent (BeginFollowUpWrite): every row or none, all under
// one idempotency key, so the ask is never sent for part of its items.
func (s *SQLiteStore) BeginOrganizerAsk(ctx context.Context, rows []FollowUpWrite, at time.Time) ([]FollowUpWrite, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin the organizer's ask of meeting %s: %w", rows[0].MeetingID, err)
	}
	defer func() { _ = tx.Rollback() }()
	begun := make([]FollowUpWrite, 0, len(rows))
	for i := range rows {
		w := rows[i]
		w.Kind, w.Role, w.IdempotencyKey = FollowUpOrganizerAsk, RoleOrganizer, rows[0].IdempotencyKey
		b, err := beginFollowUpWrite(ctx, tx, &w, at)
		if err != nil {
			return nil, err
		}
		begun = append(begun, b)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit the organizer's ask of meeting %s: %w", rows[0].MeetingID, err)
	}
	return begun, nil
}

func beginFollowUpWrite(ctx context.Context, tx *sql.Tx, w *FollowUpWrite, at time.Time) (FollowUpWrite, error) {
	switch w.Kind {
	case FollowUpIssue, FollowUpItemComment, FollowUpOwnerAsk, FollowUpDateAsk, FollowUpOrganizerAsk, FollowUpDecisions, FollowUpDoneAsk:
	default:
		return FollowUpWrite{}, fmt.Errorf("%q is not a kind of follow-up write", w.Kind)
	}
	if w.Target == "" {
		return FollowUpWrite{}, fmt.Errorf("a follow-up write of meeting %s needs its issue", w.MeetingID)
	}
	if w.IdempotencyKey == "" {
		w.IdempotencyKey = uuid.NewString()
	}
	when := formatMeetingTime(at)
	askedOf := strings.ToLower(w.AskedOf)
	if _, err := tx.ExecContext(ctx, `INSERT INTO meeting_follow_ups(meeting_id, item_id, kind, target, asked_of, role, ordinal, idempotency_key, request, notes_version, content_sha256, due, written_at, updated_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(meeting_id, item_id, kind, target, asked_of, role) DO NOTHING`,
		w.MeetingID, w.ItemID, w.Kind, w.Target, askedOf, w.Role, w.Ordinal, w.IdempotencyKey, w.Request, w.NotesVersion, w.ContentSHA256, w.Due, when, when); err != nil {
		return FollowUpWrite{}, fmt.Errorf("begin a follow-up %s of meeting %s: %w", w.Kind, w.MeetingID, err)
	}
	begun, err := scanFollowUpWrite(tx.QueryRowContext(ctx, `SELECT `+followUpWriteColumns+` FROM meeting_follow_ups
		WHERE meeting_id = ? AND item_id = ? AND kind = ? AND target = ? AND asked_of = ? AND role = ?`, w.MeetingID, w.ItemID, w.Kind, w.Target, askedOf, w.Role))
	if err != nil {
		return FollowUpWrite{}, fmt.Errorf("read the follow-up %s of meeting %s: %w", w.Kind, w.MeetingID, err)
	}
	return begun, nil
}

// AbandonFollowUpWrite deletes follow-up write id, which Dispatch refused or
// whose request a new generation erased, so the write is begun again under a
// new idempotency key when it is owed again. A write Dispatch made stays.
func (s *SQLiteStore) AbandonFollowUpWrite(ctx context.Context, id int64) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM meeting_follow_ups WHERE id = ? AND dispatch_id = ''`, id); err != nil {
		return fmt.Errorf("abandon follow-up write %d: %w", id, err)
	}
	return nil
}

// FinishFollowUpWrite records that Dispatch made follow-up write id as
// dispatchID, at at, from notes version, with text hash sha256 and due date
// due, and forgets its request.
func (s *SQLiteStore) FinishFollowUpWrite(ctx context.Context, id int64, dispatchID string, version int, sha256, due string, at time.Time) error {
	if dispatchID == "" {
		return fmt.Errorf("finish follow-up write %d: no Dispatch id", id)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE meeting_follow_ups SET dispatch_id = ?, request = '', notes_version = ?, content_sha256 = ?, due = ?, updated_at = ? WHERE id = ?`,
		dispatchID, version, sha256, due, formatMeetingTime(at), id)
	if err != nil {
		return fmt.Errorf("finish follow-up write %d: %w", id, err)
	}
	return oneRow(res, fmt.Sprintf("finish follow-up write %d", id))
}

func (s *SQLiteStore) SetFollowUpAnswer(ctx context.Context, id int64, answer string, answeredAt, at time.Time) error {
	given := ""
	if !answeredAt.IsZero() {
		given = formatMeetingTime(answeredAt)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE meeting_follow_ups SET answer = ?, answered_at = ?, updated_at = ? WHERE id = ?`, answer, given, formatMeetingTime(at), id)
	if err != nil {
		return fmt.Errorf("record the answer of follow-up write %d: %w", id, err)
	}
	return oneRow(res, fmt.Sprintf("record the answer of follow-up write %d", id))
}

func (s *SQLiteStore) SetItemAsk(ctx context.Context, itemID int64, askID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE meeting_items SET asked_ask_id = ? WHERE id = ?`, askID, itemID)
	if err != nil {
		return fmt.Errorf("record the ask of item %d: %w", itemID, err)
	}
	return oneRow(res, fmt.Sprintf("record the ask of item %d", itemID))
}

// ItemAcceptance is a taker's yes to an item in answer to an ask after the
// meeting: the item's owner and contact as the follow-up read them when it
// chose the taker, the owner it takes ("" to keep its owner: the taker is
// its owner, or the Theorem contact of an owner outside Theorem), and the
// date the answer gave.
type ItemAcceptance struct {
	Generation     int
	Owner, Contact string
	NewOwner       string
	Due            string
	At             time.Time
}

// quotationMarks are the marks that set off a quote, as meetingnotes.Check
// knows them; an apostrophe is not one, since it is in words.
const quotationMarks = "\"“”„‟«»‹›「」『』"

// errQuotes refuses an owner, a contact or a date holding a quotation mark:
// the notes take them from the row after their quote check, and the notes
// quote nobody.
func errQuotes(what string, itemID int64, values ...string) error {
	for _, v := range values {
		if strings.ContainsAny(v, quotationMarks) {
			return fmt.Errorf("%s item %d: an owner, a contact or a date with a quotation mark would quote in the notes", what, itemID)
		}
	}
	return nil
}

// SettleItemByAnswer records the yes a of item itemID: the item is settled,
// with a's date, which holds against later notes versions, and a.NewOwner as
// its owner when set, its contact then cleared. Only an item of a.Generation,
// the meeting's current notes, not filed, whose owner and contact are still
// a's, is settled; any other is sql.ErrNoRows.
func (s *SQLiteStore) SettleItemByAnswer(ctx context.Context, itemID int64, a *ItemAcceptance) error {
	due, newOwner := strings.TrimSpace(a.Due), strings.TrimSpace(a.NewOwner)
	if due == "" {
		return fmt.Errorf("settle item %d: an item is settled only with a date", itemID)
	}
	if err := errQuotes("settle", itemID, due, newOwner); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE meeting_items
		SET owner = CASE WHEN ? != '' THEN ? ELSE owner END,
		    contact = CASE WHEN ? != '' THEN '' ELSE contact END,
		    due = ?, settled_at = ?, due_from_answer = 1
		WHERE id = ? AND generation = ? AND filed_key = '' AND owner = ? AND contact = ? AND (owner != '' OR ? != '') AND `+currentItem,
		newOwner, newOwner, newOwner, due, formatMeetingTime(a.At), itemID, a.Generation, a.Owner, a.Contact, newOwner)
	if err != nil {
		return fmt.Errorf("settle item %d: %w", itemID, err)
	}
	return oneRow(res, fmt.Sprintf("settle item %d", itemID))
}

// AssignItem gives item itemID the owner (owner) or the Theorem contact for
// its outside owner (contact) the meeting's organizer named in an answer;
// an empty argument changes nothing. The answer is newer than the meeting,
// so later notes versions keep what it gave. Only an item of generation,
// the meeting's current notes, not filed, and not settled unless it is an
// outside promise no Theorem person took yet (promise), is assigned; any
// other is sql.ErrNoRows.
func (s *SQLiteStore) AssignItem(ctx context.Context, itemID int64, generation int, owner, contact string, promise bool) error {
	owner, contact = strings.TrimSpace(owner), strings.TrimSpace(contact)
	if err := errQuotes("assign", itemID, owner, contact); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE meeting_items
		SET owner = CASE WHEN ? != '' THEN ? ELSE owner END,
		    contact = CASE WHEN ? != '' THEN ? ELSE contact END,
		    assigned_from_answer = 1
		WHERE id = ? AND generation = ? AND (settled_at = '' OR ?) AND filed_key = '' AND `+currentItem,
		owner, owner, contact, contact, itemID, generation, promise)
	if err != nil {
		return fmt.Errorf("assign item %d: %w", itemID, err)
	}
	return oneRow(res, fmt.Sprintf("assign item %d", itemID))
}

// ClaimFiling claims item itemID for filing by token, at at: the voice's
// filing on request and the follow-up's each claim an item before they
// create its issue, so only one of them does. It reports false when the
// item is filed, another holds a claim younger than filingClaimHold, or the
// follow-up or the voice sent its filing and Dispatch has not answered.
// MarkFiled and ReleaseFiling end the claim.
func (s *SQLiteStore) ClaimFiling(ctx context.Context, itemID int64, token string, at time.Time) (bool, error) {
	return s.claimFiling(ctx, itemID, token, at, `1`)
}

// ClaimFollowUpFiling is ClaimFiling for the follow-up, of an item of
// generation, the meeting's current notes, only.
func (s *SQLiteStore) ClaimFollowUpFiling(ctx context.Context, itemID int64, generation int, token string, at time.Time) (bool, error) {
	return s.claimFiling(ctx, itemID, token, at, `generation = ? AND `+currentItem, generation)
}

func (s *SQLiteStore) claimFiling(ctx context.Context, itemID int64, token string, at time.Time, where string, args ...any) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE meeting_items SET filing_claim = ?, filing_claimed_at = ?
		WHERE id = ? AND filed_key = '' AND (filing_claim = ? OR ((filing_claim = '' OR filing_claimed_at < ?) AND NOT `+unresolvedFollowUpFiling+` AND NOT `+unresolvedVoiceFiling+`)) AND `+where,
		append([]any{token, formatMeetingTime(at), itemID, token, formatMeetingTime(at.Add(-filingClaimHold))}, args...)...)
	if err != nil {
		return false, fmt.Errorf("claim item %d for filing: %w", itemID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("claim item %d for filing: %w", itemID, err)
	}
	return n == 1, nil
}

// ReleaseFiling ends token's claim on item itemID, which filed nothing.
func (s *SQLiteStore) ReleaseFiling(ctx context.Context, itemID int64, token string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE meeting_items SET filing_claim = '', filing_claimed_at = '' WHERE id = ? AND filing_claim = ?`, itemID, token); err != nil {
		return fmt.Errorf("release the filing claim on item %d: %w", itemID, err)
	}
	return nil
}

func (s *SQLiteStore) MarkDueAsked(ctx context.Context, itemID int64, at time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE meeting_items SET due_asked_at = ? WHERE id = ?`, formatMeetingTime(at), itemID)
	if err != nil {
		return fmt.Errorf("record the due-date check of item %d: %w", itemID, err)
	}
	return oneRow(res, fmt.Sprintf("record the due-date check of item %d", itemID))
}

// wakeSegmentSlack is how long after the segment that held a wake its
// meeting may have opened: the wake is heard in the live words, which reach
// the unit before the segment that holds them ends.
const wakeSegmentSlack = 5 * time.Second

// MeetingOpener returns the name of the voice whose "Wispr" opened meeting
// meetingID: the speaker of the segment, in its sessions, that was being
// said when the meeting started, by the segment's own name, else by its
// session's speaker map. proposed says the name is a proposal. "" when no
// segment covers the start or its voice has no name. An unknown meeting is
// sql.ErrNoRows.
func (s *SQLiteStore) MeetingOpener(ctx context.Context, meetingID string) (name string, proposed bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, fmt.Errorf("begin reading who opened meeting %s: %w", meetingID, err)
	}
	defer func() { _ = tx.Rollback() }()
	m, err := readMeetingTx(ctx, tx, meetingID)
	if err != nil {
		return "", false, err
	}
	sessions, _, err := meetingSessions(tx, &m)
	if err != nil {
		return "", false, err
	}
	var best *StoredSegment
	var bestSession *Session
	for i := range sessions {
		segments, err := getSegments(tx, sessions[i].ID)
		if err != nil {
			return "", false, err
		}
		for j := range segments {
			seg := &segments[j]
			if seg.Timestamp.IsZero() || seg.Timestamp.After(m.StartAt) {
				continue
			}
			end := seg.Timestamp.Add(time.Duration((seg.EndTime-seg.StartTime)*float64(time.Second)) + wakeSegmentSlack)
			if end.Before(m.StartAt) {
				continue
			}
			if best == nil || seg.Timestamp.After(best.Timestamp) {
				best, bestSession = seg, &sessions[i]
			}
		}
	}
	if best == nil {
		return "", false, nil
	}
	if name := strings.TrimSpace(best.SpeakerName); name != "" {
		return name, best.SpeakerNameProposed, nil
	}
	if best.Speaker < 0 {
		return "", false, nil
	}
	return strings.TrimSpace(speakerMapNames(bestSession.SpeakerNames)[best.Speaker]), true, nil
}
