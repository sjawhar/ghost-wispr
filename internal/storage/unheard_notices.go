package storage

import (
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
)

// unheardNoticeText is what the sender of a held message is told when the
// meeting ended before anyone in it asked for the message.
const unheardNoticeText = "Nobody in the room asked for this message before the meeting ended, so nobody heard it."

// NoMeetingNotice is what the sender of a message is told when it reached the
// unit with no meeting recording, or as the meeting it was for ended.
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

// DispatchAddress names one attempt of Dispatch's to deliver a message to
// the unit's session, or a comment that mentions it (Comment): the message's
// or comment's id, the attempt, and the target it was delivered for, a
// comment's mention or a message's own target (Target). Dispatch takes one
// answer to each attempt, on the comment's reply route, which a message
// shares under its own id and which takes the target every time
// (internal/dispatch, Client.Answer); an address stored before the target
// was kept names none. A message Dispatch delivered names no Envoy session,
// so this is the only way back to its sender.
type DispatchAddress struct {
	Comment bool
	ID      string
	Attempt int
	Target  string
}

// voiceDispatchColumns hold a DispatchAddress, in voice_record for the reply
// a delivery brought and in unheard_notices for the notice it is owed. A row
// with no address holds NULL in each.
const voiceDispatchColumns = `dispatch_comment, dispatch_id, dispatch_attempt, dispatch_target`

// dispatchValues are the values of voiceDispatchColumns for address a.
func dispatchValues(a *DispatchAddress) (comment, id, attempt, target any) {
	if a == nil {
		return nil, nil, nil, nil
	}
	return a.Comment, optionalText(a.ID), a.Attempt, optionalText(a.Target)
}

// UnheardNotice is one notice waiting for the unit's Envoy session: the
// agent's session, the message it replies to, its words, the key that names
// its send, and when the unit took it on. A notice of a message Dispatch
// delivered names no session (Target is "") and goes to the delivery's
// Dispatch address instead, as the unit's Envoy session.
type UnheardNotice struct {
	Key      string
	Target   string
	EventID  string
	Text     string
	QueuedAt time.Time
	Dispatch *DispatchAddress
}

// noticeableReply is the voice_record row a notice can name: a reply to
// answer, with a sender to tell, an agent's session or a Dispatch delivery,
// in a session that is not a test session, which sends no other event either
// (queueLifecycleEvent): nothing of it leaves the unit. A followed Dispatch
// event names neither (internal/voice, Loop.Deliver), so it is owed none.
// target, event_id and dispatch_id are nullable (voiceRecordSchema), and
// optionalText writes NULL for "", so the filter also keeps a NULL from the
// scan of a query that reads them.
const noticeableReply = `COALESCE(event_id, '') != '' AND (COALESCE(target, '') != '' OR COALESCE(dispatch_id, '') != '')
	AND EXISTS (SELECT 1 FROM sessions WHERE id = voice_record.session_id AND test_session = 0)`

// replyNamesNobody is the voice_record reply that names nobody to tell: no
// agent's session and no Dispatch delivery. An event of Dispatch's the unit
// only follows is one, such as a person's answer to an ask the voice opened
// (internal/voice, Loop.Deliver).
const replyNamesNobody = `COALESCE(target, '') = '' AND COALESCE(dispatch_id, '') = ''`

// namesNobodyJournalLine is the journal line of a held message that names
// nobody, which the end clears with no notice (logHeldRepliesNamingNobody).
const namesNobodyJournalLine = "the end clears a held message that names nobody to tell, so nobody is told that nobody heard it"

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

// logHeldRepliesNamingNobody writes a line, in the end's write, for each held
// message of session sessionID that names nobody to tell (replyNamesNobody).
// The end queues no notice for it (noticeableReply), so the journal is the
// only place that says nobody was told. The line names the session and the
// event, never the words.
func logHeldRepliesNamingNobody(tx *sql.Tx, sessionID string) error {
	what := fmt.Sprintf("read the held messages of session %s that name nobody", sessionID)
	rows, err := tx.Query(`SELECT COALESCE(event_id, '') FROM voice_record
		WHERE session_id = ? AND held != 0 AND kind = 'reply' AND `+replyNamesNobody+` ORDER BY id`, sessionID)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	defer func() { _ = rows.Close() }()
	var events []string
	for rows.Next() {
		var eventID string
		if err := rows.Scan(&eventID); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		events = append(events, eventID)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	for _, eventID := range events {
		slog.Info(namesNobodyJournalLine, "session_id", sessionID, "event_id", eventID)
	}
	return nil
}

// queueUnheardNotices queues a notice for each held message of session
// sessionID whose sender the row names, an agent's session or a Dispatch
// delivery, and the voice never said, in the end's write
// (clearHeldResults). A message the room heard is held no more
// (ClearHeldResult). A message still held counts as said, and gets no
// notice, when the words the voice said after it came in one exchange hold
// its content (HoldsContent), confirmed or not (saidStatus). The match is
// per exchange, as the loop's own clear (internal/voice, heardHeldLocked):
// the words of separate answers never add up to a message. GPT-Live confirms
// words only after 2 s with no sound, and an end that closes the voice first
// decides the words not yet confirmed unknown, as a start does after a crash
// (RecoverStaleSessions). So two messages nobody heard get no notice either,
// as the record does not tell their words from words that played: one whose
// words the voice wrote but whose sound the end cut before any of it played,
// and, with GPT-Live, one the voice said from audio held before a wake,
// whose text came after the wake under a new speech and is still pending as
// the end comes. A message whose stored time cannot be read is compared with
// every word the voice said in each exchange of the meeting, each exchange
// alone, so that no notice says nobody heard a message the voice said; the
// end logs it.
//
// A test recorder session queues none (noticeableReply). A held message that
// names nobody to tell gets a journal line instead of a notice
// (logHeldRepliesNamingNobody).
func queueUnheardNotices(tx *sql.Tx, sessionID string) error {
	what := fmt.Sprintf("queue the notices of the held messages of session %s", sessionID)
	if err := logHeldRepliesNamingNobody(tx, sessionID); err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT id, event_id, COALESCE(text, ''), at FROM voice_record
		WHERE session_id = ? AND held != 0 AND kind = 'reply' AND `+noticeableReply, sessionID)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	defer func() { _ = rows.Close() }()
	type heldReply struct {
		id            int64
		eventID, text string
		at            time.Time
		atErr         error // why at could not be read
	}
	var replies []heldReply
	for rows.Next() {
		var reply heldReply
		var at string
		if err := rows.Scan(&reply.id, &reply.eventID, &reply.text, &at); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		reply.at, reply.atErr = time.Parse(time.RFC3339Nano, at)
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
	if len(replies) == 0 {
		return nil
	}
	exchanges, err := voiceSaid(tx, sessionID)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	queuedAt := recordTime(time.Now().UTC())
	for _, reply := range replies {
		if reply.atErr != nil {
			slog.Warn("the end compares a held message whose stored time cannot be read with every word the voice said in each exchange of its meeting",
				"session_id", sessionID, "event_id", reply.eventID, "error", reply.atErr)
		}
		if exchanges.said(ContentWords(reply.text), reply.at, reply.atErr == nil) {
			continue
		}
		// The notice copies the row's sender, an agent's session or a
		// Dispatch delivery, so it needs no row once the write is done: a
		// delete of the meeting leaves it owed.
		if _, err := tx.Exec(`INSERT OR IGNORE INTO unheard_notices(idempotency_key, target, event_id, text, queued_at, `+voiceDispatchColumns+`)
			SELECT ?, COALESCE(target, ''), event_id, ?, ?, `+voiceDispatchColumns+` FROM voice_record WHERE id = ?`,
			unheardNoticeKey(reply.eventID), unheardNoticeText, queuedAt, reply.id); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
	}
	return nil
}

// saidStatus reports whether a said row of delivery status status holds
// words the voice said to the room: heard (""), not confirmed yet
// (pending), or never confirmed (unknown). A held row's words never played.
func saidStatus(status string) bool {
	return status == "" || status == VoiceDeliveryPending || status == VoiceDeliveryUnknown
}

// saidPiece is a said row's text, and when the voice began it, if its stored
// time could be read (timed).
type saidPiece struct {
	at    time.Time
	timed bool
	text  string
}

// saidRuns are the words the voice said in one exchange (voiceSaid): each
// run is the rows of one speech that follow each other with no held row
// between them, in order.
type saidRuns [][]saidPiece

// saidExchanges are the words the voice said in a session (voiceSaid), the
// runs of each exchange, in order.
type saidExchanges []saidRuns

// voiceSaid reads, in tx, the runs of words the voice said in session
// sessionID (saidStatus), by exchange. A row whose stored time cannot be
// read joins its run untimed: no message can be placed after it, so it
// counts as said after every message (said), and the end logs how many
// there are.
func voiceSaid(tx *sql.Tx, sessionID string) (saidExchanges, error) {
	rows, err := tx.Query(`SELECT exchange, speech, at, COALESCE(status, ''), COALESCE(text, '') FROM voice_record
		WHERE session_id = ? AND kind = 'said' ORDER BY exchange, at, id`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("read the words the voice said: %w", err)
	}
	defer func() { _ = rows.Close() }()
	type answer struct {
		exchange int
		speech   int64
	}
	var exchanges saidExchanges
	open := make(map[answer]int) // an answer's run still open, as an index of its exchange's runs
	current := 0                 // the exchange of the rows read last
	untimed := 0
	for rows.Next() {
		var key answer
		var at, status, text string
		if err := rows.Scan(&key.exchange, &key.speech, &at, &status, &text); err != nil {
			return nil, fmt.Errorf("read the words the voice said: %w", err)
		}
		// The rows come in exchange order: a new exchange starts its own runs.
		if len(exchanges) == 0 || key.exchange != current {
			exchanges = append(exchanges, nil)
			current = key.exchange
		}
		if !saidStatus(status) {
			delete(open, key)
			continue
		}
		began, err := time.Parse(time.RFC3339Nano, at)
		if err != nil {
			untimed++
		}
		runs := &exchanges[len(exchanges)-1]
		n, found := open[key]
		if !found {
			n = len(*runs)
			*runs = append(*runs, nil)
			open[key] = n
		}
		(*runs)[n] = append((*runs)[n], saidPiece{at: began, timed: err == nil, text: text})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the words the voice said: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("read the words the voice said: %w", err)
	}
	if untimed > 0 {
		slog.Warn("the end counts said words whose stored time cannot be read as said after every message", "session_id", sessionID, "rows", untimed)
	}
	return exchanges, nil
}

// said reports whether the words one exchange of exchanges said hold content
// (HoldsContent): the rows the voice began after at, every row when at is
// not timed (a message whose stored time cannot be read), and always a row
// whose own time cannot be read (voiceSaid). Each exchange is matched alone,
// as the loop's own clear matches the words of one exchange (internal/voice,
// heardHeldLocked), so the words of separate answers never add up to a
// message. A row is timed by its start, and a row that says a held message
// starts after the message is stored: the voice is told a message only once
// its row is in the record (internal/voice, Loop.Deliver), and the loop
// begins a new row at the first word after a held message is stored, also
// inside a speech the voice has not decided yet (saidLocked).
func (exchanges saidExchanges) said(content map[string]bool, at time.Time, timed bool) bool {
	counts := func(piece saidPiece) bool { return !timed || !piece.timed || piece.at.After(at) }
	for _, runs := range exchanges {
		if HoldsContent(runs.words(counts), content) {
			return true
		}
	}
	return false
}

// words are the content words of the rows of runs that counts keeps, joined
// within each run with nothing between them, as a row can end or begin
// inside a word (HeldResults). A row counts leaves out ends the text joined
// before it.
func (runs saidRuns) words(counts func(saidPiece) bool) map[string]bool {
	words := make(map[string]bool)
	for _, run := range runs {
		var text strings.Builder
		take := func() {
			for w := range ContentWords(text.String()) {
				words[w] = true
			}
			text.Reset()
		}
		for _, piece := range run {
			if !counts(piece) {
				take()
				continue
			}
			text.WriteString(piece.text)
		}
		take()
	}
	return words
}

// queueNoMeetingNotice queues, in tx, the notice of reply row id, which its
// write asked held and stored unheld: the meeting it was for was no longer
// recording, so no end's write will queue a notice for it. It takes the end's
// filter (noticeableReply) and key (queueUnheardNotices), so the sender gets
// one notice whichever write queues it, and none for a test session.
func queueNoMeetingNotice(tx *sql.Tx, id int64, eventID string) error {
	if _, err := tx.Exec(`INSERT OR IGNORE INTO unheard_notices(idempotency_key, target, event_id, text, queued_at, `+voiceDispatchColumns+`)
		SELECT ?, COALESCE(target, ''), event_id, ?, ?, `+voiceDispatchColumns+` FROM voice_record
		WHERE id = ? AND held = 0 AND `+noticeableReply,
		unheardNoticeKey(eventID), NoMeetingNotice, recordTime(time.Now().UTC()), id); err != nil {
		return fmt.Errorf("queue the notice of reply %d, stored as its meeting ended: %w", id, err)
	}
	return nil
}

// PendingUnheardNotices are the queued notices no send has placed with
// Envoy or Dispatch yet, oldest first.
func (s *SQLiteStore) PendingUnheardNotices() ([]UnheardNotice, error) {
	rows, err := s.db.Query(`SELECT idempotency_key, target, event_id, text, queued_at, ` + voiceDispatchColumns + ` FROM unheard_notices ORDER BY rowid ASC`)
	if err != nil {
		return nil, fmt.Errorf("query the queued unheard notices: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var notices []UnheardNotice
	for rows.Next() {
		var notice UnheardNotice
		var queuedAt string
		var comment sql.NullBool
		var id, target sql.NullString
		var attempt sql.NullInt64
		if err := rows.Scan(&notice.Key, &notice.Target, &notice.EventID, &notice.Text, &queuedAt, &comment, &id, &attempt, &target); err != nil {
			return nil, fmt.Errorf("scan a queued unheard notice: %w", err)
		}
		if id.String != "" {
			notice.Dispatch = &DispatchAddress{Comment: comment.Bool, ID: id.String, Attempt: int(attempt.Int64), Target: target.String}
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
// because Envoy or Dispatch has stored it, or the unit gave it up.
func (s *SQLiteStore) ForgetUnheardNotice(key string) error {
	if _, err := s.db.Exec(`DELETE FROM unheard_notices WHERE idempotency_key = ?`, key); err != nil {
		return fmt.Errorf("forget the unheard notice %s: %w", key, err)
	}
	return nil
}
