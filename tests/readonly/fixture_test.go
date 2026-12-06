package readonly_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// fixture is what seedFixture wrote before the recorder starts: two ended
// sessions of 4 December 2026, each with segments, a completed summary, a
// recording and stored events; the first also with a voice task and
// voice-record replies whose text is an answer marker, and the claim of a
// summary batch job whose finished result the fake provider holds. Every
// text is synthetic.
type fixture struct {
	date         string
	sessions     []string
	firstSegment int64  // the first session's first segment
	batchName    string // the first session's summary batch job
	batchSession string
	answerMarker string
	texts        []string // every text written, which a failed start's output is printed without
}

// The words the served reads ask for, each in the first session.
const (
	searchWord   = "lighthouse"
	contextWord  = "crane"
	semanticWord = "harbour"
)

// The voice record of the first session: what the voice sent an agent, and
// the agent's task.
const (
	voiceTaskID     = "evt-process-question"
	voiceQuestion   = "Ben asks the example agent whether the crane cable shipped."
	voiceTaskHolder = "session:example-agent"
)

type seededSession struct {
	id       string
	started  time.Time
	title    string
	summary  string
	segments []string // speakers 0 and 1 in turn, 5 s apart
}

func seedFixture(t *testing.T, dbPath, audioDir string) *fixture {
	t.Helper()
	if err := os.MkdirAll(audioDir, 0o750); err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("open the fixture's store: %v", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = store.Close()
		}
	}()

	day := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	f := &fixture{
		date:         "2026-12-04",
		batchName:    "batches/ghost-wispr-process-fixture",
		answerMarker: newMarker(t, "answer"),
		texts:        []string{voiceQuestion},
	}
	seeded := []seededSession{
		{
			id: "20261204090000", started: day,
			title:   "Lighthouse inspection and the harbour crane",
			summary: "The lighthouse inspection moves to Thursday; the harbour crane needs a new cable first.",
			segments: []string{
				"We moved the lighthouse inspection to Thursday.",
				"The harbour crane needs a new cable before then.",
				"Then the lighthouse report waits for the crane.",
			},
		},
		{
			id: "20261204100000", started: day.Add(time.Hour),
			title:   "Ferry timetable budget review",
			summary: "The ferry timetable keeps its winter schedule.",
			segments: []string{
				"Budget review for the ferry timetable starts now.",
				"The ferry timetable keeps the winter schedule.",
			},
		},
	}
	ctx := context.Background()
	for i := range seeded {
		s := &seeded[i]
		f.sessions = append(f.sessions, s.id)
		f.texts = append(f.texts, s.title, s.summary)
		f.texts = append(f.texts, s.segments...)
		must(t, "create session "+s.id, store.CreateSession(s.id, s.started))
		for n, text := range s.segments {
			at := float64(1 + 5*n)
			must(t, "append a segment to "+s.id, store.AppendSegment(s.id, transcribe.Segment{
				Speaker: n % 2, Text: text, StartTime: at, EndTime: at + 4,
				Timestamp: s.started.Add(time.Duration(at * float64(time.Second))),
			}))
		}
		if i == 0 {
			seedVoice(t, store, s.id, s.started, f.answerMarker)
		}
		// The recording is named as the recorder names one, and read from
		// the audio directory (recordingname.Resolve).
		recording := s.id + ".mp3"
		must(t, "end session "+s.id, store.EndSession(s.id, s.started.Add(20*time.Minute), recording, ""))
		must(t, "write the recording of "+s.id, os.WriteFile(filepath.Join(audioDir, recording), syntheticRecording(s.id), 0o640))
		if _, _, err := store.Canonicalize(s.id); err != nil {
			t.Fatalf("canonicalize %s: %v", s.id, err)
		}
		attempt, err := store.StartSummary(s.id)
		if err != nil {
			t.Fatalf("start the summary of %s: %v", s.id, err)
		}
		generation, err := store.DeletionGeneration(s.id)
		if err != nil {
			t.Fatalf("read the generation of %s: %v", s.id, err)
		}
		// A completed summary: no start-up backlog summarizes the session
		// again, so the probes' database stays still.
		must(t, "store the summary of "+s.id, store.UpdateSummaryAtGeneration(s.id, s.title, s.summary, storage.SummaryCompleted, "default", "{}", "fake-summary-model", generation))
		for _, kind := range []string{"session_ended", "summary_ready"} {
			payload := fmt.Sprintf(`{"type":%q,"version":1,"timestamp":%q,"session_id":%q}`, kind, s.started.Add(20*time.Minute).Format(time.RFC3339Nano), s.id)
			must(t, "store a "+kind+" event", store.StoreEvent(ctx, kind, payload))
		}
		if i == 0 {
			// The claim a submitted summary batch job keeps: its poll
			// (GET /api/batches/{name}) stores the job's result while this
			// attempt and generation are still the session's.
			must(t, "record the summary batch job", store.RecordSummaryBatch(f.batchName, geminiProvider,
				map[string]storage.SummaryClaim{s.id: {Generation: generation, Attempt: attempt}}))
			f.batchSession = s.id
		}
	}
	stored, err := store.StoredSegments(f.sessions[0])
	if err != nil || len(stored) == 0 {
		t.Fatalf("read the segments of %s: %d segments, %v", f.sessions[0], len(stored), err)
	}
	f.firstSegment = stored[0].ID
	// Capture paused, as deploy/pi's test instances start (seed-paused-state):
	// no microphone opens, and only a write could start a session.
	must(t, "save the paused state", store.SetAppState(storage.AppStateCapturePaused, "1"))
	closed = true
	must(t, "close the fixture's store", store.Close())
	return f
}

// seedVoice gives session id, while it records, a voice task whose written
// answer is marker, and the voice record of the question the voice sent the
// agent and two replies whose text is marker: agent answers, which no answer
// of the read-only listener may carry.
func seedVoice(t *testing.T, store *storage.SQLiteStore, id string, started time.Time, marker string) {
	t.Helper()
	must(t, "create the voice task", store.CreateVoiceTask(&storage.VoiceTask{
		ID: voiceTaskID, SessionID: id, AskedAt: started.Add(2 * time.Minute),
		IssueKey: "EX-1", Holder: voiceTaskHolder, AskedNumber: 1,
	}))
	if answered, err := store.AnswerVoiceTask(voiceTaskID, marker); err != nil || !answered {
		t.Fatalf("answer the voice task: answered %t, %v", answered, err)
	}
	message, inserted, err := store.AddVoiceItem(storage.VoiceItem{
		SessionID: id, Exchange: 1, At: started.Add(2 * time.Minute), Kind: "message", Act: "a1",
		Name: "ask_agent", Status: "sent", Target: voiceTaskHolder, EventID: voiceTaskID, Text: voiceQuestion,
	})
	if err != nil || !inserted {
		t.Fatalf("add the voice record's message: inserted %t, %v", inserted, err)
	}
	for n, reply := range []struct {
		event   string
		replyTo *int64
	}{
		{"evt-process-reply-1", &message},
		{"evt-process-reply-2", nil},
	} {
		if _, inserted, err := store.AddVoiceItem(storage.VoiceItem{
			SessionID: id, Exchange: 2, At: started.Add(time.Duration(3+n) * time.Minute), Kind: "reply",
			EventID: reply.event, ReplyTo: reply.replyTo, Text: marker, Held: true,
		}); err != nil || !inserted {
			t.Fatalf("add voice-record reply %d: inserted %t, %v", n+1, inserted, err)
		}
	}
}

// syntheticRecording is a session's recording file: bytes the audio route
// serves, not sound.
func syntheticRecording(id string) []byte {
	data := []byte("ID3")
	for i := range 4096 {
		data = append(data, byte(i*31+len(id)))
	}
	return data
}

func must(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

// newMarker is a fresh random marker of lowercase letters and digits, so
// JSON, a URL's query and a log line all hold it as it is.
func newMarker(t *testing.T, kind string) string {
	t.Helper()
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return "gw" + kind + "marker" + hex.EncodeToString(b)
}

// markerForms are the forms a reader may hold marker in: as it is, and
// percent-encoded byte by byte in upper and in lower case, as a raw request
// path carries it.
func markerForms(marker string) []string {
	return []string{marker, percentEncode(marker, upperHex), percentEncode(marker, lowerHex)}
}

// The hex digits of a percent-encoding, in either case.
const (
	upperHex = "0123456789ABCDEF"
	lowerHex = "0123456789abcdef"
)

// percentEncode encodes every byte of s as %XX, with digits.
func percentEncode(s, digits string) string {
	var b strings.Builder
	for i := range len(s) {
		b.WriteByte('%')
		b.WriteByte(digits[s[i]>>4])
		b.WriteByte(digits[s[i]&0xf])
	}
	return b.String()
}

func containsAny(data []byte, needles []string) bool {
	for _, needle := range needles {
		if bytes.Contains(data, []byte(needle)) {
			return true
		}
	}
	return false
}

// openDatabase opens the recorder's database read only, beside the running
// recorder: its WAL journal lets these reads run while it writes.
func openDatabase(path string) (*sql.DB, error) {
	return sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}).String())
}

// databaseRows reads every row of every table, virtual and internal tables
// included, each row as the text of its values joined by a unit separator,
// each table's rows sorted.
func databaseRows(db *sql.DB) (map[string][]string, error) {
	names, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list the tables: %w", err)
	}
	var tables []string
	for names.Next() {
		var name string
		if err := names.Scan(&name); err != nil {
			_ = names.Close()
			return nil, fmt.Errorf("list the tables: %w", err)
		}
		tables = append(tables, name)
	}
	if err := names.Close(); err != nil {
		return nil, fmt.Errorf("list the tables: %w", err)
	}
	all := make(map[string][]string, len(tables))
	for _, name := range tables {
		rows, err := tableRows(db, name)
		if err != nil {
			return nil, err
		}
		all[name] = rows
	}
	return all, nil
}

func tableRows(db *sql.DB, name string) ([]string, error) {
	rows, err := db.Query(`SELECT * FROM "` + strings.ReplaceAll(name, `"`, `""`) + `"`)
	if err != nil {
		return nil, fmt.Errorf("read table %s: %w", name, err)
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("read table %s: %w", name, err)
	}
	values := make([]any, len(columns))
	targets := make([]any, len(columns))
	for i := range values {
		targets[i] = &values[i]
	}
	var out []string
	for rows.Next() {
		if err := rows.Scan(targets...); err != nil {
			return nil, fmt.Errorf("read table %s: %w", name, err)
		}
		parts := make([]string, len(values))
		for i, value := range values {
			parts[i] = valueText(value)
		}
		out = append(out, strings.Join(parts, "\x1f"))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read table %s: %w", name, err)
	}
	slices.Sort(out)
	return out, nil
}

func valueText(value any) string {
	switch v := value.(type) {
	case nil:
		return "NULL"
	case []byte:
		return string(v)
	case string:
		return v
	case time.Time:
		return v.UTC().Format(time.RFC3339Nano)
	default:
		return fmt.Sprint(v)
	}
}

func hashRows(rows []string) string {
	sum := sha256.New()
	for _, row := range rows {
		_, _ = sum.Write([]byte(row))
		_, _ = sum.Write([]byte{0x1e})
	}
	return hex.EncodeToString(sum.Sum(nil))[:16]
}

// tableState is one table's row count and the hash of every value of it.
type tableState struct {
	rows int
	hash string
}

// recorderState is what a probe must leave as it found it: every table of
// the database, the stored events (the mcp_events table) among them, the
// sessions recording, and the fake provider's requests by kind.
type recorderState struct {
	tables       map[string]tableState
	summaryReady int
	recording    int
	provider     map[string]int
}

func (r *recorder) state(t *testing.T) *recorderState {
	t.Helper()
	db, err := openDatabase(r.dbPath)
	if err != nil {
		t.Fatalf("open the recorder's database: %v", err)
	}
	defer func() { _ = db.Close() }()
	all, err := databaseRows(db)
	if err != nil {
		t.Fatalf("read the recorder's database: %v", err)
	}
	s := &recorderState{tables: make(map[string]tableState, len(all)), provider: r.provider.kinds()}
	for name, rows := range all {
		s.tables[name] = tableState{rows: len(rows), hash: hashRows(rows)}
	}
	for _, count := range []struct {
		into  *int
		query string
	}{
		{&s.summaryReady, `SELECT COUNT(*) FROM mcp_events WHERE event_type = 'summary_ready'`},
		{&s.recording, `SELECT COUNT(*) FROM sessions WHERE status = 'active'`},
	} {
		if err := db.QueryRow(count.query).Scan(count.into); err != nil {
			t.Fatalf("count in the recorder's database (%s): %v", count.query, err)
		}
	}
	return s
}

func (s *recorderState) totalRows() int {
	total := 0
	for _, table := range s.tables {
		total += table.rows
	}
	return total
}

// databaseHash is the hash of every table's hash, by table name.
func (s *recorderState) databaseHash() string {
	names := slices.Sorted(maps.Keys(s.tables))
	rows := make([]string, len(names))
	for i, name := range names {
		rows[i] = name + "=" + s.tables[name].hash
	}
	return hashRows(rows)
}

func (s *recorderState) log(t *testing.T, when string) {
	t.Helper()
	t.Logf("state %s: database %d tables, %d rows, text hash %s; events %d (summary_ready %d); sessions recording %d; fake provider requests %s",
		when, len(s.tables), s.totalRows(), s.databaseHash(), s.tables["mcp_events"].rows, s.summaryReady, s.recording, kindsText(s.provider))
}

// changedTables names each table whose rows or hash differ in after.
func (s *recorderState) changedTables(after *recorderState) []string {
	var changed []string
	for name, was := range s.tables {
		now, ok := after.tables[name]
		switch {
		case !ok:
			changed = append(changed, name+" (gone)")
		case now.rows != was.rows:
			changed = append(changed, fmt.Sprintf("%s (rows %d to %d)", name, was.rows, now.rows))
		case now.hash != was.hash:
			changed = append(changed, name+" (text hash)")
		}
	}
	for name := range after.tables {
		if _, ok := s.tables[name]; !ok {
			changed = append(changed, name+" (new)")
		}
	}
	slices.Sort(changed)
	return changed
}

// changes says each difference of after from s.
func (s *recorderState) changes(after *recorderState) []string {
	return s.changesBeside(s.changedTables(after), after)
}

// changesBeside is tables, the changes changedTables found, and each other
// difference of after from s: the sessions recording and the fake provider's
// requests. The stored events are the mcp_events table, so tables holds
// their change.
func (s *recorderState) changesBeside(tables []string, after *recorderState) []string {
	changes := slices.Clone(tables)
	if after.recording != s.recording {
		changes = append(changes, fmt.Sprintf("sessions recording %d to %d", s.recording, after.recording))
	}
	if added := providerAdded(s.provider, after.provider); len(added) > 0 {
		changes = append(changes, "fake provider requests "+kindsText(added))
	}
	return changes
}

// providerAdded is the requests of each kind the fake provider received
// between two states.
func providerAdded(before, after map[string]int) map[string]int {
	added := map[string]int{}
	for kind, n := range after {
		if n > before[kind] {
			added[kind] = n - before[kind]
		}
	}
	return added
}

func kindsText(counts map[string]int) string {
	if len(counts) == 0 {
		return "none"
	}
	kinds := slices.Sorted(maps.Keys(counts))
	parts := make([]string, len(kinds))
	for i, kind := range kinds {
		parts[i] = fmt.Sprintf("%s=%d", kind, counts[kind])
	}
	return strings.Join(parts, " ")
}

// sessionColumn is one column of one session row, read from the database.
func (r *recorder) sessionColumn(t *testing.T, id, column string) string {
	t.Helper()
	db, err := openDatabase(r.dbPath)
	if err != nil {
		t.Fatalf("open the recorder's database: %v", err)
	}
	defer func() { _ = db.Close() }()
	var value string
	if err := db.QueryRow(`SELECT `+column+` FROM sessions WHERE id = ?`, id).Scan(&value); err != nil {
		t.Fatalf("read %s of session %s: %v", column, id, err)
	}
	return value
}

// embeddedSessions counts the sessions the recorder has stored embeddings of.
func (r *recorder) embeddedSessions(t *testing.T) int {
	t.Helper()
	db, err := openDatabase(r.dbPath)
	if err != nil {
		t.Fatalf("open the recorder's database: %v", err)
	}
	defer func() { _ = db.Close() }()
	var n int
	if err := db.QueryRow(`SELECT COUNT(DISTINCT session_id) FROM embeddings`).Scan(&n); err != nil {
		t.Fatalf("count the embedded sessions: %v", err)
	}
	return n
}

// settle waits for the recorder's start to finish its own work: the search
// index of the seeded sessions, which the start embeds through the fake
// provider, and then for its state to hold still between two reads, so a
// later change is a probe's.
func (r *recorder) settle(t *testing.T) {
	t.Helper()
	began := time.Now()
	for r.embeddedSessions(t) < len(r.fixture.sessions) {
		select {
		case <-r.exited:
			t.Fatalf("the recorder exited during its start's search index: %s", exitText(r.exitErr))
		default:
		}
		if time.Since(began) > 60*time.Second {
			t.Fatalf("within 60 s of its start, the recorder embedded %d of the %d seeded sessions for semantic search (the fake provider received %s)",
				r.embeddedSessions(t), len(r.fixture.sessions), kindsText(r.provider.kinds()))
		}
		time.Sleep(200 * time.Millisecond)
	}
	previous := r.state(t)
	for reads := 2; ; reads++ {
		time.Sleep(500 * time.Millisecond)
		current := r.state(t)
		changes := previous.changes(current)
		if len(changes) == 0 {
			t.Logf("recorder settled %.1f s after its start's index began to be awaited: %d sessions embedded; its state held still between reads %d and %d, 0.5 s apart",
				time.Since(began).Seconds(), len(r.fixture.sessions), reads-1, reads)
			current.log(t, "after the start")
			return
		}
		if reads == 20 {
			t.Fatalf("the recorder's state still changed 10 s after its start's index: %s", strings.Join(changes, "; "))
		}
		previous = current
	}
}
