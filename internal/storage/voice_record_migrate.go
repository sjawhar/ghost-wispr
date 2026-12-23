package storage

import (
	"cmp"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
)

// oldVoiceTables are the tables the voice kept before its record, each with
// the reader of its rows, in the order migrateOldVoiceTables drops them: the
// question log, one row for each turn the Concierge handled, and the ledger
// of questions sent to agents.
var oldVoiceTables = []struct {
	name string
	read func(*sql.Tx) ([]oldVoiceEntry, error)
}{{"voice_questions", readOldQuestions}, {"voice_tasks", readOldTasks}}

// oldVoiceEntry is one row of an old table as the record's rows it becomes,
// in one exchange: a question's heard row and said row, or a ledger row's
// message and the reply to it (items[1].ReplyTo is set as it is stored).
type oldVoiceEntry struct {
	sessionID string
	// start places the entry among its session's others and the record's
	// exchanges: when a question's words began, when a ledger row's question
	// was asked.
	start time.Time
	// exchange is the number numberExchanges gives the entry.
	exchange int
	items    []VoiceItem
}

// migrateOldVoiceTables moves the question log (voice_questions) and the
// ledger (voice_tasks) into the record (voice_record) and drops them, in one
// transaction: a database whose migration fails or is cut off keeps both, and
// the next start runs it again. A question becomes a heard row of the turn as
// heard and, when Wispr was given an answer, a said row of it, at when its
// first audio played (when the answer was given, if none played), both with
// the question's heard span, which a segment deletion matches. The said row
// is words the room heard only when the question's outcome proves the whole
// answer played; else it is not confirmed heard (oldAnswerStatus). A ledger
// row becomes a message (name ask_agent, the holder as its target) and, when
// the agent wrote an answer, a reply to it at when the answer was spoken
// (when the question was asked, if never). The message says the question was
// sent only on what proves it (oldTaskMessage). It has no act, as no act of
// the voice made it, and a reply Envoy delivers to it after the move goes in
// only while it has none: the Concierge kept a question's first answer only
// (voice.Loop.Deliver). Each question and each message takes an exchange of
// its own, and each session's exchanges, the record's and the moved ones, are
// numbered in the order they began (numberExchanges).
// A row of a session the database no longer has is not copied: a delete
// outside the app left it, and the start's sweep erases its words from the
// write-ahead log. voice_question_erasures stays: it covers the record. A
// database without the old tables is left as it is.
func migrateOldVoiceTables(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin moving the old voice tables into the record: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var entries []oldVoiceEntry
	var found []string
	for _, table := range oldVoiceTables {
		exists, err := tableExists(tx, table.name)
		if err != nil {
			return fmt.Errorf("check table %s before moving it into the record: %w", table.name, err)
		}
		if !exists {
			continue
		}
		found = append(found, table.name)
		of, err := table.read(tx)
		if err != nil {
			return err
		}
		entries = append(entries, of...)
	}
	if len(found) == 0 {
		return nil
	}
	slices.SortStableFunc(entries, func(a, b oldVoiceEntry) int {
		return cmp.Or(cmp.Compare(a.sessionID, b.sessionID), a.start.Compare(b.start))
	})
	if err := numberExchanges(tx, entries); err != nil {
		return err
	}
	for i := range entries {
		entry := &entries[i]
		var message int64
		for j := range entry.items {
			item := &entry.items[j]
			item.SessionID, item.Exchange = entry.sessionID, entry.exchange
			if item.Kind == "reply" {
				item.ReplyTo = &message
			}
			id, err := insertOldVoiceItem(tx, item)
			if err != nil {
				return err
			}
			if item.Kind == "message" {
				message = id
			}
		}
	}
	for _, table := range found {
		if _, err := tx.Exec(`DROP TABLE ` + table); err != nil {
			return fmt.Errorf("drop %s once it is in the record: %w", table, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit moving the old voice tables into the record: %w", err)
	}
	return nil
}

// numberExchanges numbers each session's exchanges, the ones the record
// already holds and the ones entries (sorted by session, then start) become,
// in the order they began: it renumbers the record's rows of the session and
// sets each entry's exchange. A build that ran the Concierge beside the
// exchange loop wrote both tables in one session, and VoiceItems lists a
// session by exchange: the seed of a new session and wispr_state read it in
// that order, so a moved question must not follow a newer exchange. At one
// time, the record's exchange comes first.
func numberExchanges(tx *sql.Tx, entries []oldVoiceEntry) error {
	type exchange struct {
		start  time.Time
		record int            // the record's number, when entry is nil
		entry  *oldVoiceEntry // the moved entry, else nil
	}
	for first := 0; first < len(entries); {
		sessionID := entries[first].sessionID
		var all []exchange
		rows, err := tx.Query(`SELECT exchange, MIN(at) FROM voice_record WHERE session_id = ? GROUP BY exchange ORDER BY exchange`, sessionID)
		if err != nil {
			return fmt.Errorf("read the exchanges of session %s: %w", sessionID, err)
		}
		for rows.Next() {
			var number int
			var at string
			if err := rows.Scan(&number, &at); err != nil {
				_ = rows.Close()
				return fmt.Errorf("read the exchanges of session %s: %w", sessionID, err)
			}
			start, err := time.Parse(time.RFC3339Nano, at)
			if err != nil {
				_ = rows.Close()
				return fmt.Errorf("read exchange %d of session %s: %w", number, sessionID, err)
			}
			all = append(all, exchange{start: start, record: number})
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("read the exchanges of session %s: %w", sessionID, err)
		}
		_ = rows.Close()
		recorded := len(all)
		for ; first < len(entries) && entries[first].sessionID == sessionID; first++ {
			all = append(all, exchange{start: entries[first].start, entry: &entries[first]})
		}
		slices.SortStableFunc(all, func(a, b exchange) int { return a.start.Compare(b.start) })
		// The record's rows first move past every number the session will
		// have, so that no renumbered exchange meets one not yet renumbered.
		offset := 0
		for _, e := range all {
			offset = max(offset, e.record)
		}
		offset += len(all) + 1
		if recorded > 0 {
			if _, err := tx.Exec(`UPDATE voice_record SET exchange = exchange + ? WHERE session_id = ?`, offset, sessionID); err != nil {
				return fmt.Errorf("renumber the exchanges of session %s: %w", sessionID, err)
			}
		}
		for i := range all {
			number := i + 1
			if all[i].entry != nil {
				all[i].entry.exchange = number
				continue
			}
			if _, err := tx.Exec(`UPDATE voice_record SET exchange = ? WHERE session_id = ? AND exchange = ?`, number, sessionID, all[i].record+offset); err != nil {
				return fmt.Errorf("renumber exchange %d of session %s: %w", all[i].record, sessionID, err)
			}
		}
	}
	return nil
}

// readOldQuestions reads the question log's rows of the sessions the
// database has, as the heard and said rows they become.
func readOldQuestions(tx *sql.Tx) ([]oldVoiceEntry, error) {
	rows, err := tx.Query(`SELECT session_id, asked_at, heard_from, heard_to, heard, outcome, answer, first_audio_ms FROM voice_questions
		WHERE session_id IN (SELECT id FROM sessions) ORDER BY asked_at, id`)
	if err != nil {
		return nil, fmt.Errorf("read the question log: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var entries []oldVoiceEntry
	for rows.Next() {
		var sessionID, asked, from, to, heard, outcome, answer string
		var firstAudio sql.NullInt64
		if err := rows.Scan(&sessionID, &asked, &from, &to, &heard, &outcome, &answer, &firstAudio); err != nil {
			return nil, fmt.Errorf("read the question log: %w", err)
		}
		times, err := parseOldVoiceTimes(asked, from, to)
		if err != nil {
			return nil, fmt.Errorf("read a question of session %s: %w", sessionID, err)
		}
		askedAt, heardFrom, heardTo := times[0], times[1], times[2]
		entry := oldVoiceEntry{sessionID: sessionID, start: heardFrom}
		if heard != "" {
			entry.items = append(entry.items, VoiceItem{At: heardFrom, HeardFrom: &heardFrom, HeardTo: &heardTo, Kind: "heard", Text: heard})
		}
		if answer != "" {
			saidAt := askedAt
			if firstAudio.Valid {
				saidAt = askedAt.Add(time.Duration(firstAudio.Int64) * time.Millisecond)
			}
			entry.items = append(entry.items, VoiceItem{At: saidAt, HeardFrom: &heardFrom, HeardTo: &heardTo, Kind: "said", Status: oldAnswerStatus(outcome), Text: answer})
		}
		if len(entry.items) > 0 {
			entries = append(entries, entry)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the question log: %w", err)
	}
	return entries, nil
}

// oldAnswerStatus is the status of the said row an old answer becomes: none,
// words the room heard, when the question's outcome proves the whole answer
// played; else VoiceDeliveryUnknown, which the session's page shows as not
// confirmed heard. The log's answer is the text the voice was given, not what
// played, and first_audio_ms shows only that some audio began. Main, at
// 09a3c9ae, wrote a row once its answer played to its end or was cut
// (internal/voice/questions.go:131-139), and the first cut stood over the
// Concierge's own outcome (:153-155):
//   - answered, asked_back, picked, asked_agent: the Concierge's own outcome
//     (outcomeOf, :117-129), kept only when nothing cut the answer. It
//     played to its end (questions.go:78-111, supervisor.go:2841-2845), or
//     the exchange ended with no cut and its audio played out
//     (supervisor.go:3265-3280);
//   - never_mind with an answer: the Concierge's own, its "Okay." to issues
//     it offered that the room turned down
//     (internal/concierge/answer.go:302-310), kept on the same rule. A
//     "Wispr, never mind" that cut the answer cleared it
//     (questions.go:159-161): its row has no answer and gives no said row;
//   - stopped, unconfirmed: a stop, a barge-in or the meeting's end cut the
//     answer (supervisor.go:1779,3270-3273), or no speech of the voice's own
//     shows it played (:3276-3278);
//   - failed, outage, side_talk: they stood over any cut (questions.go:153),
//     so a cut answer kept them too.
//
// An outcome the log never wrote proves nothing either.
func oldAnswerStatus(outcome string) string {
	switch outcome {
	case "answered", "asked_back", "picked", "asked_agent", "never_mind":
		return ""
	}
	return VoiceDeliveryUnknown
}

// readOldTasks reads the ledger's rows of the sessions the database has, as
// the message and reply rows they become.
func readOldTasks(tx *sql.Tx) ([]oldVoiceEntry, error) {
	rows, err := tx.Query(`SELECT id, session_id, asked_at, holder, state, answer_written, COALESCE(spoken_at, asked_at) FROM voice_tasks
		WHERE session_id IN (SELECT id FROM sessions) ORDER BY asked_at, id`)
	if err != nil {
		return nil, fmt.Errorf("read the questions to agents: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var entries []oldVoiceEntry
	for rows.Next() {
		var id, sessionID, asked, holder, state, answer, answeredAt string
		if err := rows.Scan(&id, &sessionID, &asked, &holder, &state, &answer, &answeredAt); err != nil {
			return nil, fmt.Errorf("read the questions to agents: %w", err)
		}
		times, err := parseOldVoiceTimes(asked, answeredAt)
		if err != nil {
			return nil, fmt.Errorf("read question %s to an agent: %w", id, err)
		}
		entry := oldVoiceEntry{sessionID: sessionID, start: times[0], items: []VoiceItem{oldTaskMessage(id, state, answer, holder, times[0])}}
		if answer != "" {
			entry.items = append(entry.items, VoiceItem{At: times[1], Kind: "reply", Text: answer})
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the questions to agents: %w", err)
	}
	return entries, nil
}

// The statuses of a migrated message: sent, as a message the voice sends now
// is (tools.StatusOK), or not known to have been sent.
const (
	oldTaskSent        = "ok"
	oldTaskUnconfirmed = "unconfirmed"
)

// oldTaskMessage is the message a ledger row becomes. A ledger row is no proof
// of a send: the Concierge created it, under a local id from uuid.NewString(),
// before it sent the question, and a stop between the two, or a send that
// failed with a delete of the row that failed too, left a row for a question
// that never left the unit. What proves the send is, in the row:
//   - an id that is not that local id: the event id Envoy returned for the
//     question, which the row took only once the send succeeded
//     (RekeyVoiceTask); it is the message's event id, and the only one a
//     migrated message gets, so a late reply to it finds its question;
//   - the agent's answer (answer_written, or the state done, which only an
//     answer set): the agent had the question;
//   - the state replaced: only a question whose send succeeded could be
//     replaced by a newer one.
//
// A row that still holds its local id after a send (Envoy took it as a
// duplicate, or the rekey failed) and has no answer and was not replaced
// cannot be told from one never sent: its message is unconfirmed, with no
// event id, so the session's page does not say it left the unit.
func oldTaskMessage(id, state, answer, holder string, asked time.Time) VoiceItem {
	message := VoiceItem{At: asked, Kind: "message", Name: "ask_agent", Status: oldTaskUnconfirmed, Target: holder}
	rekeyed := !localTaskID(id)
	if rekeyed {
		message.EventID = id
	}
	if rekeyed || answer != "" || state == "done" || state == "replaced" {
		message.Status = oldTaskSent
	}
	return message
}

// MovedQuestion reports whether v is a question the Concierge asked, moved
// into the record from its ledger (voice_tasks): a message with no act, since
// tools.Set gives an act to each message the voice sends. A moved question
// keeps the Concierge's first answer only (AnswerVoiceTask at 09a3c9ae): the
// Concierge could store an answer and stop before Envoy had its done, and
// Envoy then delivers that answer again, under an event ID the moved reply
// does not hold.
func (v *VoiceItem) MovedQuestion() bool { return v.Kind == "message" && v.Act == "" }

// MovedQuestionSent reports whether v is a moved question whose ledger row
// proved its send (oldTaskMessage gave it oldTaskSent). Its event id cannot
// show the send: a question Envoy took as a duplicate kept its local id.
func (v *VoiceItem) MovedQuestionSent() bool {
	return v.MovedQuestion() && v.Status == oldTaskSent
}

// localTaskID reports whether id is of the form of the local id the Concierge
// gave a ledger row before it sent its question: uuid.NewString()'s, 36
// characters with hyphens. Envoy's event ids are 32 hex digits.
func localTaskID(id string) bool {
	if len(id) != 36 {
		return false
	}
	_, err := uuid.Parse(id)
	return err == nil
}

// parseOldVoiceTimes parses the old tables' times, written in RFC 3339.
func parseOldVoiceTimes(texts ...string) ([]time.Time, error) {
	times := make([]time.Time, len(texts))
	for i, text := range texts {
		parsed, err := time.Parse(time.RFC3339Nano, text)
		if err != nil {
			return nil, err
		}
		times[i] = parsed
	}
	return times, nil
}

// insertOldVoiceItem stores a row an old table became and returns its id. It
// writes the row directly, with the record's text form of times
// (recordTime): AddVoiceItem's checks are for rows the voice writes as it
// runs, and a migrated reply has no event id to deduplicate. A redelivery of
// it finds its message, which keeps its first answer (voice.Loop.Deliver).
func insertOldVoiceItem(tx *sql.Tx, item *VoiceItem) (int64, error) {
	result, err := tx.Exec(`INSERT INTO voice_record(session_id, exchange, at, heard_from, heard_to, kind, name, status, target, text, event_id, reply_to)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		item.SessionID, item.Exchange, recordTime(item.At), optionalTime(item.HeardFrom), optionalTime(item.HeardTo), item.Kind,
		optionalText(item.Name), optionalText(item.Status), optionalText(item.Target), optionalText(item.Text), optionalText(item.EventID), item.ReplyTo)
	if err != nil {
		return 0, fmt.Errorf("move a %s row of session %s into the record: %w", item.Kind, item.SessionID, err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("move a %s row of session %s into the record: %w", item.Kind, item.SessionID, err)
	}
	return id, nil
}
