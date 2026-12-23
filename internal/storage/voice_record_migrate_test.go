package storage

import (
	"bytes"
	"database/sql"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// oldVoiceTime is the text form commit 78fc89d4 gave the question log's and
// the ledger's times: fixed width, in UTC.
const oldVoiceTime = "2006-01-02T15:04:05.000000000Z07:00"

// migratedStarted is when the old sessions of the migration tests start.
var migratedStarted = time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

// oldDatabase makes, at a new path, the database a unit on commit 78fc89d4
// made at its first start (testdata/schema-78fc89d4.sql), and returns its
// path with a connection to it that has foreign keys off, as the sqlite3
// shell's has.
func oldDatabase(t *testing.T) (string, *sql.DB) {
	t.Helper()
	schema, err := os.ReadFile(filepath.Join("testdata", "schema-78fc89d4.sql"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ghost-wispr.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(string(schema)); err != nil {
		t.Fatalf("make the database of 78fc89d4: %v", err)
	}
	return path, db
}

// oldExec runs query on old, failing the test on an error.
func oldExec(t *testing.T, old *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := old.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// oldQuestion writes a question-log row of session sessionID, asked asked
// after migratedStarted and heard from from to to, as 78fc89d4 wrote one.
// outcome is how its turn ended; firstAudio is its first_audio_ms, nil when
// no audio played.
func oldQuestion(t *testing.T, old *sql.DB, sessionID string, asked, from, to time.Duration, heard, outcome, answer string, firstAudio any) {
	t.Helper()
	at := func(d time.Duration) string { return migratedStarted.Add(d).UTC().Format(oldVoiceTime) }
	oldExec(t, old, `INSERT INTO voice_questions(session_id, asked_at, heard_from, heard_to, heard, vendor_wording, engine, issue_key, outcome, answer, first_audio_ms, took_ms)
		VALUES(?, ?, ?, ?, ?, 'the vendor wording', 'gptlive', 'ABC-12', ?, ?, ?, 4200)`,
		sessionID, at(asked), at(from), at(to), heard, outcome, answer, firstAudio)
}

// oldTask writes a ledger row (voice_tasks) of session sessionID, asked
// asked after migratedStarted, as 78fc89d4 wrote one. spoken is when its
// answer was spoken after migratedStarted, or negative for never.
func oldTask(t *testing.T, old *sql.DB, id, sessionID string, asked time.Duration, holder, state, answer string, spoken time.Duration) {
	t.Helper()
	var spokenAt any
	if spoken >= 0 {
		spokenAt = migratedStarted.Add(spoken).UTC().Format(oldVoiceTime)
	}
	oldExec(t, old, `INSERT INTO voice_tasks(id, session_id, asked_at, issue_key, holder, state, answer_written, spoken_at, asked_number)
		VALUES(?, ?, ?, 'ABC-12', ?, ?, ?, ?, 1)`,
		id, sessionID, migratedStarted.Add(asked).UTC().Format(oldVoiceTime), holder, state, answer, spokenAt)
}

// The ids a ledger row held at 78fc89d4. The Concierge created each row with
// a local id from uuid.NewString() before it sent the question
// (internal/concierge/tools.go:1059,1071), and gave it the event id Envoy
// returned once the send succeeded (RekeyVoiceTask, :1139); a send Envoy
// answered as a duplicate, or a rekey that failed, left the local id. Envoy's
// event ids are 32 hex digits, as the Pi's hub gave them
// (report-pi-voice.md:981).
const (
	sentEventA = "2bb01c7fea2a9a014f1079c8462c535a"
	sentEventB = "e214b1065fa269553d9e9c9537434dd5"
	sentEventC = "440ff0431ba1fc6354a3e1590843b2bc"
	localPre   = "6f1c3b9e-2a4d-4c8e-9b1a-0d2e3f4a5b6c"
	localEnded = "0a9b8c7d-6e5f-4a3b-8c2d-1e0f9a8b7c6d"
	localReply = "5d4c3b2a-1f0e-4d9c-8b7a-6f5e4d3c2b1a"
	localSwap  = "9e8d7c6b-5a4f-4e3d-9c2b-1a0f9e8d7c6b"
)

// oldVoiceRows writes, in old, two ended sessions' question-log and ledger
// rows, a row of each for a session the database no longer has (a delete
// outside the app leaves them), and a span a segment deletion erased. The
// ledger rows are each state 78fc89d4 could leave: sent and rekeyed (sentEventA
// answered, sentEventB cancelled when its meeting ended); committed before its
// send and never sent, or sent with no word back (localPre working, localEnded
// cancelled); and sent but left with its local id (localReply answered, Envoy
// having held it as a duplicate; localSwap replaced by a newer question,
// which only a sent question can be). Each question ended asked_agent, an
// outcome that proves its answer played.
func oldVoiceRows(t *testing.T, old *sql.DB) {
	t.Helper()
	for _, id := range []string{"s1", "s2"} {
		oldExec(t, old, `INSERT INTO sessions(id, started_at, ended_at, status) VALUES(?, ?, ?, 'ended')`,
			id, migratedStarted.Format(time.RFC3339Nano), migratedStarted.Add(time.Hour).Format(time.RFC3339Nano))
	}
	never := time.Duration(-1)
	oldQuestion(t, old, "s1", 12*time.Second, 8*time.Second, 11*time.Second, "Wispr, what is happening with ABC-12?", "asked_agent", "ABC-12 is in review. I asked its agent.", 1250)
	oldTask(t, old, sentEventA, "s1", 13*time.Second, "session:agent-7", "done", "It merged.\n<b>x</b>", 90*time.Second)
	oldQuestion(t, old, "s1", 60*time.Second, 58*time.Second, 59*time.Second, "okay, let's move on", "asked_agent", "", nil)
	oldTask(t, old, sentEventB, "s1", 70*time.Second, "session:agent-8", "cancelled", "", never)
	oldQuestion(t, old, "s2", 5*time.Second, 2*time.Second, 4*time.Second, "Wispr, never mind", "asked_agent", "Okay.", nil)
	oldTask(t, old, localPre, "s2", 30*time.Second, "session:agent-9", "working", "", never)
	oldTask(t, old, localEnded, "s2", 40*time.Second, "session:agent-9", "cancelled", "", never)
	oldTask(t, old, localReply, "s2", 50*time.Second, "session:agent-6", "done", "Shipped.", 80*time.Second)
	oldTask(t, old, localSwap, "s2", 60*time.Second, "session:agent-5", "replaced", "", never)
	oldQuestion(t, old, "gone", 5*time.Second, 2*time.Second, 4*time.Second, "words of a deleted session", "asked_agent", "its answer", nil)
	oldTask(t, old, sentEventC, "gone", 6*time.Second, "session:agent-1", "done", "an answer of a deleted session", never)
	oldExec(t, old, `INSERT INTO voice_question_erasures(session_id, heard_from, heard_to) VALUES('s1', '', ?)`,
		migratedStarted.Add(time.Second).UTC().Format(oldVoiceTime))
}

// describeRecord is session sessionID's record, one line per row in the
// order VoiceItems lists them, each time as an offset from migratedStarted
// and a reply's message as its line number.
func describeRecord(t *testing.T, store *SQLiteStore, sessionID string) []string {
	t.Helper()
	items, err := store.VoiceItems(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	offset := func(at *time.Time) string {
		if at == nil {
			return "-"
		}
		return at.Sub(migratedStarted).String()
	}
	line := map[int64]int{}
	described := []string{}
	for i := range items {
		item := &items[i]
		line[item.ID] = i + 1
		replyTo := "-"
		if item.ReplyTo != nil {
			replyTo = fmt.Sprintf("line %d", line[*item.ReplyTo])
		}
		described = append(described, fmt.Sprintf("%d %s at %s heard %s..%s name %q act %q status %q target %q event %q reply to %s held %v announced %s text %q",
			item.Exchange, item.Kind, offset(&item.At), offset(item.HeardFrom), offset(item.HeardTo), item.Name, item.Act, item.Status, item.Target, item.EventID,
			replyTo, item.Held, offset(item.AnnouncedAt), item.Text))
	}
	return described
}

// voiceSchema lists the database's tables, indexes and triggers with their
// SQL, by name.
func voiceSchema(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT type, name, COALESCE(sql, '') FROM sqlite_master ORDER BY type, name`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var schema []string
	for rows.Next() {
		var kind, name, text string
		if err := rows.Scan(&kind, &name, &text); err != nil {
			t.Fatal(err)
		}
		schema = append(schema, kind+" "+name+" "+text)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return schema
}

// oldVoiceTablesLeft lists the tables and indexes of the question log and
// the ledger db still has.
func oldVoiceTablesLeft(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE tbl_name IN ('voice_questions', 'voice_tasks') ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var left []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		left = append(left, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return left
}

func countRows(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// TestOldVoiceTablesMigrateIntoTheRecord fails if, at the first start on a
// database made by commit 78fc89d4, a question-log row (voice_questions)
// does not become a heard row and, when it holds an answer, a said row, both
// with its heard span; if a ledger row (voice_tasks) does not become a
// message row with its holder as the target and, when it holds the agent's
// written answer, a reply to that message; if a message says it was sent
// ("ok") without what proves it was (an id Envoy gave, an answer, or a newer
// question that replaced it), or takes as its Envoy event id the local id the
// Concierge made before it sent; if each question and each message does not
// get an exchange of its own, in the order they happened; if a row of a
// session the database no longer has is copied; if the two tables are not
// dropped, or voice_question_erasures is; or if a second start changes
// anything.
func TestOldVoiceTablesMigrateIntoTheRecord(t *testing.T) {
	path, old := oldDatabase(t)
	oldVoiceRows(t, old)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatalf("the first start on the database of 78fc89d4: %v", err)
	}
	want := map[string][]string{
		"s1": {
			`1 heard at 8s heard 8s..11s name "" act "" status "" target "" event "" reply to - held false announced - text "Wispr, what is happening with ABC-12?"`,
			`1 said at 13.25s heard 8s..11s name "" act "" status "" target "" event "" reply to - held false announced - text "ABC-12 is in review. I asked its agent."`,
			`2 message at 13s heard -..- name "ask_agent" act "" status "ok" target "session:agent-7" event "` + sentEventA + `" reply to - held false announced - text ""`,
			`2 reply at 1m30s heard -..- name "" act "" status "" target "" event "" reply to line 3 held false announced - text "It merged.\n<b>x</b>"`,
			`3 heard at 58s heard 58s..59s name "" act "" status "" target "" event "" reply to - held false announced - text "okay, let's move on"`,
			`4 message at 1m10s heard -..- name "ask_agent" act "" status "ok" target "session:agent-8" event "` + sentEventB + `" reply to - held false announced - text ""`,
		},
		"s2": {
			`1 heard at 2s heard 2s..4s name "" act "" status "" target "" event "" reply to - held false announced - text "Wispr, never mind"`,
			`1 said at 5s heard 2s..4s name "" act "" status "" target "" event "" reply to - held false announced - text "Okay."`,
			`2 message at 30s heard -..- name "ask_agent" act "" status "unconfirmed" target "session:agent-9" event "" reply to - held false announced - text ""`,
			`3 message at 40s heard -..- name "ask_agent" act "" status "unconfirmed" target "session:agent-9" event "" reply to - held false announced - text ""`,
			`4 message at 50s heard -..- name "ask_agent" act "" status "ok" target "session:agent-6" event "" reply to - held false announced - text ""`,
			`4 reply at 1m20s heard -..- name "" act "" status "" target "" event "" reply to line 5 held false announced - text "Shipped."`,
			`5 message at 1m0s heard -..- name "ask_agent" act "" status "ok" target "session:agent-5" event "" reply to - held false announced - text ""`,
		},
	}
	for _, id := range []string{"s1", "s2"} {
		if got := describeRecord(t, store, id); !slices.Equal(got, want[id]) {
			t.Errorf("the record of %s after the migration =\n%s\nwant\n%s", id, strings.Join(got, "\n"), strings.Join(want[id], "\n"))
		}
	}
	if n := countRows(t, store.DB(), `SELECT count(*) FROM voice_record WHERE session_id = 'gone'`); n != 0 {
		t.Errorf("the record holds %d rows of a session the database no longer has, want none", n)
	}
	if left := oldVoiceTablesLeft(t, store.DB()); len(left) != 0 {
		t.Errorf("after the migration the database still has %q", left)
	}
	if n := countRows(t, store.DB(), `SELECT count(*) FROM voice_question_erasures`); n != 1 {
		t.Errorf("voice_question_erasures holds %d rows after the migration, want its 1", n)
	}

	schema := voiceSchema(t, store.DB())
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = NewSQLiteStore(path)
	if err != nil {
		t.Fatalf("the second start: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for _, id := range []string{"s1", "s2"} {
		if got := describeRecord(t, store, id); !slices.Equal(got, want[id]) {
			t.Errorf("the record of %s after a second start =\n%s\nwant it unchanged", id, strings.Join(got, "\n"))
		}
	}
	if again := voiceSchema(t, store.DB()); !slices.Equal(again, schema) {
		t.Errorf("a second start changed the schema:\n%s\nwas\n%s", strings.Join(again, "\n"), strings.Join(schema, "\n"))
	}
}

// TestAnOldAnswerItsOutcomeDoesNotProvePlayedIsNotConfirmedHeard fails if, at
// the first start on a database made by commit 78fc89d4, a question-log answer
// whose outcome does not prove the whole answer played (unconfirmed, stopped,
// failed, outage, side_talk, or an outcome the log never wrote) becomes a
// said row with no status, which the session's page shows as words the room
// heard; or if an answer whose outcome proves it played (answered, asked_back,
// picked, asked_agent, and never_mind, which keeps an answer only when no cut
// cleared it) does not. Each row has a first_audio_ms: audio that began is no
// proof that the whole answer played. The answered row is the control.
func TestAnOldAnswerItsOutcomeDoesNotProvePlayedIsNotConfirmedHeard(t *testing.T) {
	path, old := oldDatabase(t)
	oldExec(t, old, `INSERT INTO sessions(id, started_at, ended_at, status) VALUES('s', ?, ?, 'ended')`,
		migratedStarted.Format(time.RFC3339Nano), migratedStarted.Add(time.Hour).Format(time.RFC3339Nano))
	want := map[string]string{
		"answered": "", "asked_back": "", "picked": "", "asked_agent": "", "never_mind": "",
		"unconfirmed": VoiceDeliveryUnknown, "stopped": VoiceDeliveryUnknown, "failed": VoiceDeliveryUnknown,
		"outage": VoiceDeliveryUnknown, "side_talk": VoiceDeliveryUnknown, "no_such_outcome": VoiceDeliveryUnknown,
	}
	outcomes := slices.Sorted(maps.Keys(want))
	for i, outcome := range outcomes {
		from := time.Duration(i) * time.Minute
		oldQuestion(t, old, "s", from+2*time.Second, from, from+time.Second, "question "+outcome, outcome, "answer "+outcome, 300)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatalf("the first start on the database of 78fc89d4: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	items, err := store.VoiceItems("s")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for i := range items {
		if items[i].Kind == "said" {
			got[strings.TrimPrefix(items[i].Text, "answer ")] = items[i].Status
		}
	}
	if len(got) != len(want) {
		t.Fatalf("UNKNOWN: the record holds the said rows %q, want one of each of the %d answers", got, len(want))
	}
	if status, ok := got["answered"]; !ok || status != "" {
		t.Fatalf("control: the answered answer's said row has status %q, want none", status)
	}
	for _, outcome := range outcomes {
		if got[outcome] != want[outcome] {
			t.Errorf("the said row of an answer that ended %s has status %q, want %q", outcome, got[outcome], want[outcome])
		}
	}
}

// TestMovedExchangesAreNumberedInTimeOrderWithTheRecords fails if, on a
// database whose session has rows in both the old tables and the record (a
// build that ran the Concierge beside the exchange loop wrote both), the
// session's exchanges are not numbered in the order they began: VoiceItems
// lists a session by exchange, and the seed of a new session and wispr_state
// read it in that order. A row the record held keeps its kind, time and text,
// and a second start changes nothing.
func TestMovedExchangesAreNumberedInTimeOrderWithTheRecords(t *testing.T) {
	path, old := oldDatabase(t)
	at := func(d time.Duration) string { return migratedStarted.Add(d).UTC().Format(oldVoiceTime) }
	oldExec(t, old, `INSERT INTO sessions(id, title, started_at, status) VALUES('s3', 'Planning', ?, 'ended')`, at(0))
	oldExec(t, old, `CREATE TABLE voice_record `+voiceRecordSchema)
	// The record's exchanges: one at 20 s, one at 2 min.
	oldExec(t, old, `INSERT INTO voice_record(session_id, exchange, at, kind, text) VALUES('s3', 1, ?, 'heard', 'Wispr, what time is it?')`, at(20*time.Second))
	oldExec(t, old, `INSERT INTO voice_record(session_id, exchange, at, kind, text) VALUES('s3', 1, ?, 'said', 'Ten past ten.')`, at(22*time.Second))
	oldExec(t, old, `INSERT INTO voice_record(session_id, exchange, at, kind, text) VALUES('s3', 2, ?, 'heard', 'Wispr, thanks')`, at(2*time.Minute))
	// The old tables' rows: a question to an agent at 10 s, a question at 1 min.
	oldTask(t, old, sentEventA, "s3", 10*time.Second, "session:agent-7", "working", "", -1)
	oldQuestion(t, old, "s3", 61*time.Second, time.Minute, 61*time.Second, "Wispr, what is happening with ABC-12?", "answered", "ABC-12 is in review.", 1500)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	want := []string{
		`1 message at 10s heard -..- name "ask_agent" act "" status "ok" target "session:agent-7" event "` + sentEventA + `" reply to - held false announced - text ""`,
		`2 heard at 20s heard -..- name "" act "" status "" target "" event "" reply to - held false announced - text "Wispr, what time is it?"`,
		`2 said at 22s heard -..- name "" act "" status "" target "" event "" reply to - held false announced - text "Ten past ten."`,
		`3 heard at 1m0s heard 1m0s..1m1s name "" act "" status "" target "" event "" reply to - held false announced - text "Wispr, what is happening with ABC-12?"`,
		`3 said at 1m2.5s heard 1m0s..1m1s name "" act "" status "" target "" event "" reply to - held false announced - text "ABC-12 is in review."`,
		`4 heard at 2m0s heard -..- name "" act "" status "" target "" event "" reply to - held false announced - text "Wispr, thanks"`,
	}
	for _, start := range []string{"the first start", "a second start"} {
		store, err := NewSQLiteStore(path)
		if err != nil {
			t.Fatalf("%s: %v", start, err)
		}
		if got := describeRecord(t, store, "s3"); !slices.Equal(got, want) {
			t.Errorf("the record of s3 after %s =\n%s\nwant\n%s", start, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// TestAMigrationThatFailsPartWayLeavesTheOldTables fails if a migration of
// the question log and the ledger that fails at its last step, the drop of
// voice_tasks, leaves the record holding copied rows or the old tables
// without theirs; or if the next start, once nothing stops it, does not copy
// each row once. A crash part way is the same case: the migration is one
// transaction, which SQLite rolls back.
func TestAMigrationThatFailsPartWayLeavesTheOldTables(t *testing.T) {
	path, old := oldDatabase(t)
	oldVoiceRows(t, old)
	// A table that holds a ledger row's id makes the drop of voice_tasks fail
	// on the store's connection, which has foreign keys on. The rows of the
	// session the database no longer has go first: deleting a row whose own
	// parent is missing takes one off SQLite's count of violations, and would
	// offset the pinned row's.
	oldExec(t, old, `DELETE FROM voice_questions WHERE session_id = 'gone'; DELETE FROM voice_tasks WHERE session_id = 'gone';
		CREATE TABLE pinned_task (id TEXT REFERENCES voice_tasks(id))`)
	oldExec(t, old, `INSERT INTO pinned_task VALUES(?)`, sentEventA)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	if store, err := NewSQLiteStore(path); err == nil {
		_ = store.Close()
		t.Fatal("control: the start succeeded though a row held the ledger; nothing stopped the migration")
	} else {
		t.Logf("the stopped start: %v", err)
	}
	after, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for table, want := range map[string]int{"voice_questions": 3, "voice_tasks": 6, "voice_record": 0} {
		if n := countRows(t, after, `SELECT count(*) FROM `+table); n != want {
			t.Errorf("after the stopped migration %s holds %d rows, want %d", table, n, want)
		}
	}
	oldExec(t, after, `DROP TABLE pinned_task`)
	if err := after.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatalf("the next start: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if n := countRows(t, store.DB(), `SELECT count(*) FROM voice_record`); n != 13 {
		t.Errorf("the next start left %d rows in the record, want each of the 13 once", n)
	}
	if left := oldVoiceTablesLeft(t, store.DB()); len(left) != 0 {
		t.Errorf("after the next start the database still has %q", left)
	}
}

// TestTheUpgradeBackupHoldsNoOldRowOfADeletedSession fails if the
// pre-migration backup of the first start on a database made by commit
// 78fc89d4, which it takes before the question log and the ledger move into
// the record, holds their rows of a session deleted outside the app (with
// foreign keys off, as the sqlite3 shell's connection is): the start sweeps
// what deleted sessions left before it takes the backup. The control: the
// backup holds a kept session's question.
func TestTheUpgradeBackupHoldsNoOldRowOfADeletedSession(t *testing.T) {
	path, old := oldDatabase(t)
	oldVoiceRows(t, old)
	oldExec(t, old, `INSERT INTO sessions(id, started_at, ended_at, status) VALUES('deleted', ?, ?, 'ended')`,
		migratedStarted.Format(time.RFC3339Nano), migratedStarted.Add(time.Hour).Format(time.RFC3339Nano))
	oldQuestion(t, old, "deleted", 5*time.Second, 2*time.Second, 4*time.Second, "deleted-session question words", "asked_agent", "deleted-session answer words", nil)
	oldTask(t, old, "evt-deleted", "deleted", 6*time.Second, "session:agent-1", "done", "deleted-session reply words", -1)
	oldExec(t, old, `DELETE FROM sessions WHERE id = 'deleted'`)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatalf("the first start on the database of 78fc89d4: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	backup, err := os.ReadFile(preMigrationBackupPath(path))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(backup, []byte("Wispr, what is happening with ABC-12?")) {
		t.Fatal("control: the backup holds no question of a kept session")
	}
	for _, words := range []string{"deleted-session question words", "deleted-session answer words", "deleted-session reply words"} {
		if bytes.Contains(backup, []byte(words)) {
			t.Errorf("the backup holds %q of the deleted session", words)
		}
	}
}

// TestASegmentDeleteAfterTheMigrationErasesItsHeardRows fails if, on a
// database made by commit 78fc89d4 and migrated at this start, "Delete text"
// of a segment leaves the room's words or Wispr's that a question-log row
// heard in it became, in the record, in a file of the database, or in the
// pre-migration backup, which keeps the question log in the old schema; or if
// it takes the words heard in another segment, or the ledger's message and
// the agent's reply.
func TestASegmentDeleteAfterTheMigrationErasesItsHeardRows(t *testing.T) {
	path, old := oldDatabase(t)
	started := time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC)
	oldExec(t, old, `INSERT INTO sessions(id, started_at, ended_at, status, audio_path) VALUES('s', ?, ?, 'ended', 'recording.mp3')`,
		started.Format(time.RFC3339Nano), started.Add(6*time.Second).Format(time.RFC3339Nano))
	// "deleted segment words" is heard 10:00:02 to 10:00:04, "after bridge"
	// 10:00:04 to 10:00:06.
	for i, text := range []string{"before bridge", "deleted segment words", "after bridge"} {
		segment := transcribeSegment(text, i, started)
		oldExec(t, old, `INSERT INTO segments(session_id, speaker, text, start_time, end_time, timestamp) VALUES('s', ?, ?, ?, ?, ?)`,
			i%2, text, segment.StartTime, segment.EndTime, segment.Timestamp.UTC().Format(time.RFC3339Nano))
	}
	at := func(d time.Duration) string { return started.Add(d).UTC().Format(oldVoiceTime) }
	question := func(asked, from, to time.Duration, words string) {
		oldExec(t, old, `INSERT INTO voice_questions(session_id, asked_at, heard_from, heard_to, heard, vendor_wording, engine, issue_key, outcome, answer, first_audio_ms, took_ms)
			VALUES('s', ?, ?, ?, ?, ?, 'gptlive', '', 'answered', ?, 300, 900)`,
			at(asked), at(from), at(to), "heard "+words, "vendor "+words, "said "+words)
	}
	question(3800*time.Millisecond, 2500*time.Millisecond, 3500*time.Millisecond, "deleted-words-marker")
	oldExec(t, old, `INSERT INTO voice_tasks(id, session_id, asked_at, holder, state, answer_written) VALUES('evt-1', 's', ?, 'session:agent-7', 'done', 'reply kept words')`, at(4*time.Second))
	question(6*time.Second, 5500*time.Millisecond, 5900*time.Millisecond, "kept words")
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatalf("the first start on the database of 78fc89d4: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	assertBackupHolds(t, path, "deleted-words-marker", true)
	if got, want := voiceRecordRows(t, store), []string{"s heard heard deleted-words-marker", "s said said deleted-words-marker", "s message ", "s reply reply kept words", "s heard heard kept words", "s said said kept words"}; !slices.Equal(got, want) {
		t.Fatalf("control: the migrated record = %q, want %q", got, want)
	}

	if err := deleteRefinedTextTestSegment(t, store, "s", segmentID(t, store, "s", "deleted segment words"), TextDeletionSpan{AudioPath: "recording.mp3", Start: 2, End: 4, SHA256: "b"}); err != nil {
		t.Fatalf("delete the segment: %v", err)
	}
	if got, want := voiceRecordRows(t, store), []string{"s message ", "s reply reply kept words", "s heard heard kept words", "s said said kept words"}; !slices.Equal(got, want) {
		t.Fatalf("the record after the delete = %q, want %q", got, want)
	}
	assertDatabaseFilesLack(t, path, "deleted-words-marker", "kept words")
	assertBackupHolds(t, path, "deleted-words-marker", false)
}
