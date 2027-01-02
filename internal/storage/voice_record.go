package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Voice delivery statuses distinguish provisional, unheard and held words.
const (
	VoiceDeliveryPending = "delivery_pending"
	VoiceDeliveryUnknown = "delivery_unknown"
	VoiceDeliveryHeld    = "delivery_held"
)

// VoiceItem is one row of the meeting voice record.
type VoiceItem struct {
	ID          int64
	SessionID   string
	Exchange    int
	At          time.Time
	HeardFrom   *time.Time
	HeardTo     *time.Time
	Kind        string
	Name        string
	Act         string
	Status      string
	Reason      string
	Target      string
	Link        string
	Text        string
	Arguments   *string
	EventID     string
	ReplyTo     *int64
	Held        bool
	AnnouncedAt *time.Time
	// Speech is the voice's speech a said row's words are of: one answer
	// can be in several rows (HeldResults). 0 when it is not known.
	Speech uint64
	// Dispatch is where Dispatch takes the answer to the delivery that
	// brought a reply; nil for one no Dispatch delivery brought. Only the
	// write that clears a held reply reads it (queueUnheardNotices), so the
	// record's reads leave it nil.
	Dispatch *DispatchAddress
}

// HeldResult reports whether item is a row of a result still held for its
// recording session (HeldResults).
func HeldResult(item *VoiceItem) bool {
	return item.Held && (item.Kind != "said" || item.Status == VoiceDeliveryHeld)
}

// HeldResultRows are the rows of one held result.
type HeldResultRows struct {
	At   time.Time // when its first row was held
	Text string    // its rows' texts joined as the voice sent them, then trimmed
	IDs  []int64
}

// HeldResults are the results still held among a session's rows items, in
// the order of each one's first row: a held row of another kind alone, and
// the held said rows of one speech of one exchange together. Those rows hold
// the words of an answer that the room did not hear, a row for each piece the
// voice decided on its own, as GPT-Live decides each transcript fragment. A
// said row keeps its spaces, since a piece can end or begin inside a word, so
// the rows join with nothing between them.
func HeldResults(items []VoiceItem) []HeldResultRows {
	type answer struct {
		exchange int
		speech   uint64
	}
	var results []HeldResultRows
	var texts [][]string
	answers := make(map[answer]int) // a held answer, as an index of results
	for i := range items {
		item := &items[i]
		if !HeldResult(item) {
			continue
		}
		key := answer{item.Exchange, item.Speech}
		n, found := answers[key]
		if item.Kind != "said" || !found {
			n = len(results)
			results = append(results, HeldResultRows{At: item.At})
			texts = append(texts, nil)
			if item.Kind == "said" {
				answers[key] = n
			}
		}
		result := &results[n]
		if item.At.Before(result.At) {
			result.At = item.At
		}
		texts[n] = append(texts[n], item.Text)
		result.IDs = append(result.IDs, item.ID)
	}
	for n := range results {
		results[n].Text = strings.TrimSpace(strings.Join(texts[n], ""))
	}
	return results
}

// HeldResultTexts are the texts of the results still held among items
// (HeldResults), in their order, without a result of no text.
func HeldResultTexts(items []VoiceItem) []string {
	results := HeldResults(items)
	texts := make([]string, 0, len(results))
	for _, result := range results {
		if result.Text != "" {
			texts = append(texts, result.Text)
		}
	}
	return texts
}

// VoiceItemUpdate changes only nonempty fields of a record row.
type VoiceItemUpdate struct {
	Status  string
	Link    string
	Reason  string
	Text    string
	Target  string
	EventID string
}

// voiceItemKinds are the kinds of row the record keeps: what the room said
// (heard), what the voice said (said), a function call (call), a write and a
// message the voice made or tried to make outside the unit, and an agent's
// reply.
var voiceItemKinds = []string{"heard", "said", "call", "write", "message", "reply"}

// spokenKind reports whether a row of kind holds words said in the room or
// by the voice, which a segment deletion erases (eraseQuestionsHeardIn).
func spokenKind(kind string) bool { return kind == "heard" || kind == "said" }

const voiceItemColumns = `id, session_id, exchange, at, heard_from, heard_to, kind, name, act, status, target, link, text, event_id, reply_to, held, announced_at, reason, arguments, speech`

// voiceRecordTime is the text form of the record's times, and of the erased
// spans' (voice_question_erasures): fixed width, so text order is time order
// ("…00.500000000Z" before "…00.550000000Z").
const voiceRecordTime = "2006-01-02T15:04:05.000000000Z07:00"

// recordTime is t's text form, voiceRecordTime's, in UTC.
func recordTime(t time.Time) string {
	return t.UTC().Format(voiceRecordTime)
}

const voiceRecordSchema = `(
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	exchange INTEGER NOT NULL,
	at TEXT NOT NULL,
	heard_from TEXT,
	heard_to TEXT,
	kind TEXT NOT NULL,
	name TEXT,
	act TEXT,
	status TEXT,
	target TEXT,
	link TEXT,
	text TEXT,
	event_id TEXT,
	reply_to INTEGER,
	reason TEXT,
	arguments TEXT,
	held INTEGER NOT NULL DEFAULT 0,
	announced_at TEXT,
	speech INTEGER NOT NULL DEFAULT 0,
	dispatch_comment INTEGER,
	dispatch_id TEXT,
	dispatch_attempt INTEGER,
	dispatch_target TEXT
)`

// migrateVoiceRecordIDs keeps ids stable while rebuilding a reusable-rowid
// table. An erased id must never refer to a different speech on a late update.
func migrateVoiceRecordIDs(db *sql.DB) error {
	var schema string
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE name = 'voice_record'`).Scan(&schema); err != nil {
		return fmt.Errorf("read the voice record schema: %w", err)
	}
	if strings.Contains(strings.ToUpper(schema), "AUTOINCREMENT") {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin preserving erased voice record ids: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []string{
		`CREATE TABLE voice_record_next ` + voiceRecordSchema,
		`INSERT INTO voice_record_next (` + voiceItemColumns + `, ` + voiceDispatchColumns + `) SELECT ` + voiceItemColumns + `, ` + voiceDispatchColumns + ` FROM voice_record`,
		`DROP TABLE voice_record`,
		`ALTER TABLE voice_record_next RENAME TO voice_record`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("preserve erased voice record ids: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit preserving erased voice record ids: %w", err)
	}
	return nil
}

// ErrVoiceItemErased marks a row or reply event removed by a deletion.
var ErrVoiceItemErased = errors.New("the voice item was erased")

// AddVoiceItem stores an item and returns its id. Spoken rows erased by a
// segment deletion and reply events erased by a deletion are refused. A
// redelivered reply returns its original id without storing another row. A
// reply asked held that the write stores unheld, because its meeting is no
// longer recording, has its notice queued in the same transaction
// (queueNoMeetingNotice): no end's write will queue one for it.
//
//nolint:gocritic // hugeParam: voice.Recorder passes the item by value
func (s *SQLiteStore) AddVoiceItem(item VoiceItem) (int64, bool, error) {
	what := fmt.Sprintf("record a %s row of session %s", item.Kind, item.SessionID)
	if !slices.Contains(voiceItemKinds, item.Kind) {
		return 0, false, fmt.Errorf("%s: kind %q is none the record keeps", what, item.Kind)
	}
	spoken := spokenKind(item.Kind)
	if spoken && (item.HeardFrom == nil || item.HeardTo == nil) {
		return 0, false, fmt.Errorf("%s: it has no heard span, so no segment deletion could find it", what)
	}
	from, to := optionalTime(item.HeardFrom), optionalTime(item.HeardTo)
	var arguments any
	if item.Kind == "write" || item.Kind == "message" || item.Kind == "call" {
		arguments = item.Arguments
	}
	// One transaction: a deletion commits wholly before it or after it, and
	// a stored row and its notice commit together. SQLite keeps signed 64-bit
	// integers, and the Deepgram agent numbers its speeches from 1<<63, so a
	// speech is stored as its bits.
	tx, err := s.db.Begin()
	if err != nil {
		return 0, false, fmt.Errorf("%s: %w", what, err)
	}
	defer func() { _ = tx.Rollback() }()
	id, inserted, err := insertVoiceItemTx(tx, item, from, to, arguments, spoken)
	if err != nil {
		return 0, false, fmt.Errorf("%s: %w", what, err)
	}
	if inserted {
		if err := tx.Commit(); err != nil {
			return 0, false, fmt.Errorf("%s: %w", what, err)
		}
		return id, true, nil
	}
	// Nothing was written. The store has one connection, which the
	// transaction holds until it ends, so it ends before the reads below.
	if err := tx.Rollback(); err != nil {
		return 0, false, fmt.Errorf("%s: %w", what, err)
	}
	if spoken {
		return 0, false, fmt.Errorf("%s: %w", what, ErrVoiceItemErased)
	}
	reply, found, err := s.VoiceReplyByEvent(item.EventID)
	if err != nil {
		return 0, false, fmt.Errorf("%s: %w", what, err)
	}
	if !found {
		return 0, false, fmt.Errorf("%s: it was not stored and no reply exists for the event", what)
	}
	return reply.ID, false, nil
}

// insertVoiceItemTx stores item in tx and reports whether it stored a row.
// It writes nothing, with no error, for a row a deletion erased and for a
// reply event already stored; the caller decides what that means.
//
//nolint:gocritic // hugeParam: it takes the item AddVoiceItem took by value
func insertVoiceItemTx(tx *sql.Tx, item VoiceItem, from, to, arguments any, spoken bool) (int64, bool, error) {
	comment, dispatchID, attempt, mention := dispatchValues(item.Dispatch)
	result, err := tx.Exec(`INSERT INTO voice_record(session_id, exchange, at, heard_from, heard_to, kind, name, act, status, target, link, text, event_id, reply_to, held, reason, arguments, speech, `+voiceDispatchColumns+`)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?,
		       CASE WHEN ? AND EXISTS (SELECT 1 FROM sessions WHERE id = ? AND status = 'active') THEN 1 ELSE 0 END, ?, ?, ?, ?, ?, ?, ?
		WHERE (NOT ? OR NOT EXISTS (SELECT 1 FROM voice_question_erasures WHERE session_id = ? AND heard_from <= ? AND heard_to >= ?))
		  AND (? != 'reply' OR ? = '' OR NOT EXISTS (SELECT 1 FROM voice_reply_erasures WHERE event_id = ?))
		ON CONFLICT DO NOTHING`,
		item.SessionID, item.Exchange, recordTime(item.At), from, to, item.Kind,
		optionalText(item.Name), optionalText(item.Act), optionalText(item.Status), optionalText(item.Target), optionalText(item.Link),
		optionalText(item.Text), optionalText(item.EventID), item.ReplyTo, item.Held, item.SessionID, optionalText(item.Reason), arguments, int64(item.Speech),
		comment, dispatchID, attempt, mention,
		spoken, item.SessionID, to, from, item.Kind, item.EventID, item.EventID)
	if err != nil {
		return 0, false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, false, err
	}
	if n != 1 {
		return 0, false, nil
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, false, err
	}
	if item.Held && item.Kind == "reply" {
		if err := queueNoMeetingNotice(tx, id, item.EventID); err != nil {
			return 0, false, err
		}
	}
	return id, true, nil
}

// SaidRowChange is a change to a said row that already has a row: its new
// text, and, for a row still pending, the decision that moves it to the
// final speech's exchange, speech and heard span (Decide). Origin is where
// the row is now, which SplitSaidRow decides it unknown at instead when an
// erasure covers the span the decision would move it to.
type SaidRowChange struct {
	ID       int64
	Text     string
	Decide   bool
	Status   string
	Held     bool
	Exchange int
	Speech   uint64
	From, To time.Time
	Origin   SaidRowOrigin
}

// SaidRowOrigin is a pending said row's own exchange, speech and heard span.
type SaidRowOrigin struct {
	Exchange int
	Speech   uint64
	From, To time.Time
}

// VoiceItemInsert is what one insert of SplitSaidRow stored: the row's id,
// and whether this call stored it.
type VoiceItemInsert struct {
	ID       int64
	Inserted bool
}

// SplitSaidRowResult is what SplitSaidRow stored. Changed reports that the
// row took the change asked for. Undecided reports that an erasure covers
// the span the decision would move the row to, so the row was decided
// unknown at its origin instead (SaidRowChange.Origin), and Changed is
// false. Rest has one insert for each rest row, in order; a row an erasure
// covers is not stored.
type SplitSaidRowResult struct {
	Changed   bool
	Undecided bool
	Rest      []VoiceItemInsert
}

// SplitSaidRow shortens a said row and stores the rest of its words as rows
// of their own, in ONE transaction. A speech the voice splits late leaves
// its words in two rows, and a reader between the two writes would find the
// words in neither: a meeting's end, or a recovery (RecoverStaleSessions),
// that reads the record then counts no row for a message the voice said,
// and tells its agent nobody heard it. With one transaction every reader
// sees the rows before the split or after, never between. An erasure is met
// in the same transaction, never by a write of its own: a rest row whose
// span an erasure covers is not stored, and a decision whose span an erasure
// covers decides the row unknown at its origin instead, as the loop does
// after a refused decision (SplitSaidRowResult). A row an erasure removed
// takes no change. Any other failure refuses the whole change and leaves
// the record as it was.
//
//nolint:gocritic // hugeParam: voice.Recorder passes the change by value
func (s *SQLiteStore) SplitSaidRow(change SaidRowChange, rest []VoiceItem) (SplitSaidRowResult, error) {
	what := fmt.Sprintf("split said row %d into %d rows", change.ID, len(rest)+1)
	for i := range rest {
		if rest[i].Kind != "said" {
			return SplitSaidRowResult{}, fmt.Errorf("%s: a %s row is none a split stores", what, rest[i].Kind)
		}
		if rest[i].HeardFrom == nil || rest[i].HeardTo == nil {
			return SplitSaidRowResult{}, fmt.Errorf("%s: a row has no heard span, so no segment deletion could find it", what)
		}
	}
	if change.Decide {
		switch change.Status {
		case "", VoiceDeliveryUnknown, VoiceDeliveryHeld:
		default:
			return SplitSaidRowResult{}, fmt.Errorf("%s: invalid status %q", what, change.Status)
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return SplitSaidRowResult{}, fmt.Errorf("%s: %w", what, err)
	}
	defer func() { _ = tx.Rollback() }()
	var result SplitSaidRowResult
	if change.Decide {
		result.Changed, err = setVoiceDeliveryTx(tx, &change)
		if errors.Is(err, ErrVoiceItemErased) {
			// The span the decision moves the row to is erased: decide it
			// unknown where it is, in this transaction. A row whose own
			// span is erased too is gone, and takes no change.
			result.Changed, result.Undecided = false, true
			origin := SaidRowChange{ID: change.ID, Text: change.Text, Decide: true, Status: VoiceDeliveryUnknown,
				Exchange: change.Origin.Exchange, Speech: change.Origin.Speech, From: change.Origin.From, To: change.Origin.To}
			if _, err = setVoiceDeliveryTx(tx, &origin); errors.Is(err, ErrVoiceItemErased) {
				err = nil
			}
		}
		if err != nil {
			return SplitSaidRowResult{}, fmt.Errorf("%s: %w", what, err)
		}
	} else {
		res, execErr := tx.Exec(`UPDATE voice_record SET text = ? WHERE id = ? AND kind = 'said'`, optionalText(change.Text), change.ID)
		if execErr != nil {
			return SplitSaidRowResult{}, fmt.Errorf("%s: %w", what, execErr)
		}
		// Changed means the same in both arms: the row took the change. A
		// row a deletion erased takes none, and the caller must not
		// announce an answer whose row is gone.
		rows, rowsErr := res.RowsAffected()
		if rowsErr != nil {
			return SplitSaidRowResult{}, fmt.Errorf("%s: %w", what, rowsErr)
		}
		result.Changed = rows != 0
	}
	result.Rest = make([]VoiceItemInsert, 0, len(rest))
	for i := range rest {
		from, to := optionalTime(rest[i].HeardFrom), optionalTime(rest[i].HeardTo)
		// A said row is never a duplicate, so one not stored is a row an
		// erasure covers (insertVoiceItemTx).
		id, inserted, insertErr := insertVoiceItemTx(tx, rest[i], from, to, nil, true)
		if insertErr != nil {
			return SplitSaidRowResult{}, fmt.Errorf("%s: %w", what, insertErr)
		}
		result.Rest = append(result.Rest, VoiceItemInsert{ID: id, Inserted: inserted})
	}
	if err := tx.Commit(); err != nil {
		return SplitSaidRowResult{}, fmt.Errorf("%s: %w", what, err)
	}
	return result, nil
}

// SetVoiceItem updates nonempty fields; only writes and messages can change
// text or reason, and only messages can change their target or event ID.
func (s *SQLiteStore) SetVoiceItem(id int64, u *VoiceItemUpdate) error {
	if u == nil {
		return errors.New("set voice record: nil update")
	}
	result, err := s.db.Exec(`UPDATE voice_record SET status = COALESCE(?, status), link = COALESCE(?, link), reason = COALESCE(?, reason), text = COALESCE(?, text), target = COALESCE(?, target), event_id = COALESCE(?, event_id) WHERE id = ? AND ((? = '' AND ? = '') OR kind IN ('write', 'message')) AND ((? = '' AND ? = '') OR kind = 'message')`, optionalText(u.Status), optionalText(u.Link), optionalText(u.Reason), optionalText(u.Text), optionalText(u.Target), optionalText(u.EventID), id, u.Reason, u.Text, u.Target, u.EventID)
	if err != nil {
		return fmt.Errorf("set voice record row %d: %w", id, err)
	}
	return oneRow(result, fmt.Sprintf("set voice record row %d", id))
}

// oneRow is nil when result changed a row, and sql.ErrNoRows, under what,
// when it changed none.
func oneRow(result sql.Result, what string) error {
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if changed == 0 {
		return fmt.Errorf("%s: %w", what, sql.ErrNoRows)
	}
	return nil
}

// SetVoiceItemText replaces a said row's joined transcript. An erased row is
// left absent: late transcript fragments never recreate deleted words.
func (s *SQLiteStore) SetVoiceItemText(id int64, text string) error {
	_, err := s.db.Exec(`UPDATE voice_record SET text = ? WHERE id = ? AND kind = 'said'`, optionalText(text), id)
	if err != nil {
		return fmt.Errorf("set voice record row %d's text: %w", id, err)
	}
	return nil
}

// SetVoiceDelivery decides a pending said row once and moves it to the
// final speech's exchange, speech and heard span. An erased target span is
// refused.
func (s *SQLiteStore) SetVoiceDelivery(id int64, text, status string, held bool, exchange int, speech uint64, from, to time.Time) (bool, error) {
	switch status {
	case "", VoiceDeliveryUnknown, VoiceDeliveryHeld:
	default:
		return false, fmt.Errorf("set voice delivery: invalid status %q", status)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, fmt.Errorf("begin voice delivery update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	change := SaidRowChange{ID: id, Text: text, Decide: true, Status: status,
		Held: held, Exchange: exchange, Speech: speech, From: from, To: to}
	changed, err := setVoiceDeliveryTx(tx, &change)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit voice delivery for row %d: %w", id, err)
	}
	return changed, nil
}

// setVoiceDeliveryTx decides a pending said row in tx and reports whether it
// changed the row. A row an erasure removed gives ErrVoiceItemErased.
func setVoiceDeliveryTx(tx *sql.Tx, change *SaidRowChange) (bool, error) {
	fromText, toText := recordTime(change.From), recordTime(change.To)
	result, err := tx.Exec(`UPDATE voice_record SET text = ?, status = ?, exchange = ?, speech = ?, heard_from = ?, heard_to = ?,
		held = CASE WHEN ? AND EXISTS (SELECT 1 FROM sessions WHERE id = voice_record.session_id AND status = 'active') THEN 1 ELSE 0 END
		WHERE id = ? AND kind = 'said' AND status = ?
		  AND NOT EXISTS (SELECT 1 FROM voice_question_erasures WHERE session_id = voice_record.session_id AND heard_from <= ? AND heard_to >= ?)`,
		optionalText(change.Text), optionalText(change.Status), change.Exchange, int64(change.Speech), fromText, toText,
		change.Held, change.ID, VoiceDeliveryPending, toText, fromText)
	if err != nil {
		return false, fmt.Errorf("set voice delivery for row %d: %w", change.ID, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("set voice delivery for row %d: %w", change.ID, err)
	}
	if n == 0 {
		var erased bool
		err = tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM voice_record AS r
			WHERE r.id = ? AND r.kind = 'said' AND r.status = ?
			  AND EXISTS (SELECT 1 FROM voice_question_erasures AS e WHERE e.session_id = r.session_id AND e.heard_from <= ? AND e.heard_to >= ?))`,
			change.ID, VoiceDeliveryPending, toText, fromText).Scan(&erased)
		if err != nil {
			return false, fmt.Errorf("check erased delivery span for row %d: %w", change.ID, err)
		}
		if erased {
			return false, fmt.Errorf("set voice delivery for row %d: %w", change.ID, ErrVoiceItemErased)
		}
	}
	return n != 0, nil
}

// VoiceItems lists session sessionID's rows by exchange, then as they came.
func (s *SQLiteStore) VoiceItems(sessionID string) ([]VoiceItem, error) {
	rows, err := s.db.Query(`SELECT id, session_id, exchange, at, heard_from, heard_to, kind, name, act, status, target, link, text,
		COALESCE(event_id, (SELECT event_id FROM voice_reply_duplicate_events WHERE voice_record_id = voice_record.id)),
		reply_to, held, announced_at, reason, arguments, speech FROM voice_record WHERE session_id = ? ORDER BY exchange, at, id`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list the voice record of session %s: %w", sessionID, err)
	}
	defer func() { _ = rows.Close() }()
	items := []VoiceItem{}
	for rows.Next() {
		item, err := scanVoiceItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the voice record of session %s: %w", sessionID, err)
	}
	return items, nil
}

// ClearHeld ends every held result of session sessionID: its recorder
// session ended, and no result of it is held any more.
func (s *SQLiteStore) ClearHeld(sessionID string) error {
	if _, err := s.db.Exec(`UPDATE voice_record SET held = 0 WHERE session_id = ? AND held != 0`, sessionID); err != nil {
		return fmt.Errorf("clear the held results of session %s: %w", sessionID, err)
	}
	return nil
}

// ClearHeldResult ends the held result whose rows are ids (HeldResults): the
// room has heard what it holds, so it waits for nobody any more. One
// statement ends every row or none, so a failure leaves the result whole.
func (s *SQLiteStore) ClearHeldResult(ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	placeholders, args := placeholderList(ids)
	if _, err := s.db.Exec(`UPDATE voice_record SET held = 0 WHERE held != 0 AND id IN (`+placeholders+`)`, args...); err != nil {
		return fmt.Errorf("clear held result %v: %w", ids, err)
	}
	return nil
}

// MarkVoiceReplyAnnounced claims an unannounced held reply only while its
// session is active and its event has not been erased.
func (s *SQLiteStore) MarkVoiceReplyAnnounced(id int64, at time.Time) (bool, error) {
	result, err := s.db.Exec(`UPDATE voice_record SET announced_at = ?
		WHERE id = ? AND kind = 'reply' AND held != 0 AND announced_at IS NULL
		  AND EXISTS (SELECT 1 FROM sessions WHERE id = voice_record.session_id AND status = 'active')
		  AND NOT EXISTS (SELECT 1 FROM voice_reply_erasures WHERE event_id = voice_record.event_id)`,
		recordTime(at), id)
	if err != nil {
		return false, fmt.Errorf("mark voice reply %d announced: %w", id, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("mark voice reply %d announced: %w", id, err)
	}
	return n == 1, nil
}

// VoiceItemByEvent finds the message row, of any session, that Envoy event
// eventID carried; false when none does.
func (s *SQLiteStore) VoiceItemByEvent(eventID string) (VoiceItem, bool, error) {
	if eventID == "" {
		return VoiceItem{}, false, nil
	}
	item, err := scanVoiceItem(s.db.QueryRow(`SELECT `+voiceItemColumns+` FROM voice_record WHERE kind = 'message' AND event_id = ? ORDER BY id LIMIT 1`, eventID))
	if errors.Is(err, sql.ErrNoRows) {
		return VoiceItem{}, false, nil
	}
	if err != nil {
		return VoiceItem{}, false, err
	}
	return item, true, nil
}

// VoiceAskByID finds the write row, of any session, of the ask_person act
// that opened Dispatch ask askID; false when none did. The act keeps the ask
// only in its link, dispatch://<key>/ask/<id> (internal/voice/tools,
// acts.go), so the id is matched whole, after "/ask/", and as text, never as
// a pattern.
func (s *SQLiteStore) VoiceAskByID(askID string) (VoiceItem, bool, error) {
	if askID == "" {
		return VoiceItem{}, false, nil
	}
	suffix := "/ask/" + askID
	item, err := scanVoiceItem(s.db.QueryRow(`SELECT `+voiceItemColumns+` FROM voice_record
		WHERE kind = 'write' AND name = 'ask_person' AND substr(link, 1, 11) = 'dispatch://' AND substr(link, -length(?)) = ?
		ORDER BY id LIMIT 1`, suffix, suffix))
	if errors.Is(err, sql.ErrNoRows) {
		return VoiceItem{}, false, nil
	}
	if err != nil {
		return VoiceItem{}, false, err
	}
	return item, true, nil
}

// VoiceReplyByEvent finds a reply across sessions, or reports an erased event.
func (s *SQLiteStore) VoiceReplyByEvent(eventID string) (VoiceItem, bool, error) {
	if eventID == "" {
		return VoiceItem{}, false, nil
	}
	var erased bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM voice_reply_erasures WHERE event_id = ?)`, eventID).Scan(&erased); err != nil {
		return VoiceItem{}, false, err
	}
	if erased {
		return VoiceItem{}, false, ErrVoiceItemErased
	}
	item, err := scanVoiceItem(s.db.QueryRow(`SELECT `+voiceItemColumns+` FROM voice_record WHERE kind = 'reply' AND event_id = ?`, eventID))
	if errors.Is(err, sql.ErrNoRows) {
		// A delete may have committed between the two reads.
		if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM voice_reply_erasures WHERE event_id = ?)`, eventID).Scan(&erased); err != nil {
			return VoiceItem{}, false, err
		}
		if erased {
			return VoiceItem{}, false, ErrVoiceItemErased
		}
		return VoiceItem{}, false, nil
	}
	if err != nil {
		return VoiceItem{}, false, err
	}
	return item, true, nil
}

func scanVoiceItem(row interface{ Scan(...any) error }) (VoiceItem, error) {
	var item VoiceItem
	var at string
	var heardFrom, heardTo, announcedAt, name, act, status, target, link, text, eventID, reason, arguments sql.NullString
	var replyTo sql.NullInt64
	var speech int64
	if err := row.Scan(&item.ID, &item.SessionID, &item.Exchange, &at, &heardFrom, &heardTo, &item.Kind, &name, &act, &status, &target, &link, &text, &eventID, &replyTo, &item.Held, &announcedAt, &reason, &arguments, &speech); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return VoiceItem{}, err
		}
		return VoiceItem{}, fmt.Errorf("read a voice record row: %w", err)
	}
	var err error
	if item.At, err = time.Parse(time.RFC3339Nano, at); err != nil {
		return VoiceItem{}, fmt.Errorf("read voice record row %d at: %w", item.ID, err)
	}
	for _, span := range []struct {
		text sql.NullString
		to   **time.Time
	}{{heardFrom, &item.HeardFrom}, {heardTo, &item.HeardTo}, {announcedAt, &item.AnnouncedAt}} {
		if !span.text.Valid {
			continue
		}
		parsed, err := time.Parse(time.RFC3339Nano, span.text.String)
		if err != nil {
			return VoiceItem{}, fmt.Errorf("read voice record row %d time: %w", item.ID, err)
		}
		*span.to = &parsed
	}
	item.Name, item.Act, item.Status, item.Target = name.String, act.String, status.String, target.String
	item.Link, item.Text, item.EventID = link.String, text.String, eventID.String
	item.Reason, item.Speech = reason.String, uint64(speech)
	if arguments.Valid {
		item.Arguments = &arguments.String
	}
	if replyTo.Valid {
		item.ReplyTo = &replyTo.Int64
	}
	return item, nil
}

// optionalTime is t's text form (recordTime), or NULL for none.
func optionalTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return recordTime(*t)
}

// optionalText is text, or NULL when it is empty: a reply with no event id
// then never matches another's.
func optionalText(text string) any {
	if text == "" {
		return nil
	}
	return text
}

// SetVoiceRecordErased installs the notification sent after a segment deletion
// commits, before subsequent file erasure or summary work can fail.
func (s *SQLiteStore) SetVoiceRecordErased(notify func(string)) {
	s.voiceErasedMu.Lock()
	defer s.voiceErasedMu.Unlock()
	s.voiceErased = notify
}

func (s *SQLiteStore) notifyVoiceRecordErased(sessions []string) {
	s.voiceErasedMu.RLock()
	notify := s.voiceErased
	s.voiceErasedMu.RUnlock()
	if notify != nil {
		for _, id := range sessions {
			notify(id)
		}
	}
}
