package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestAQuestionToAnAgentNotKnownToBeSentDoesNotSayItLeftTheUnit fails if, on
// a database made by commit 78fc89d4 and migrated at this start, the session's
// page says that a question to an agent left the unit when nothing in its
// ledger row proves it was sent, or does not say so when its row proves it.
// 78fc89d4 committed the row, under a local id from uuid.NewString(), before
// it sent the question (internal/concierge/tools.go:1059,1071,1092); a stop
// between the two left a question that never left the unit. A question Envoy
// took as a duplicate kept its local id, and its agent's answer proves the
// send: the page says it left though it has no event id. The control is a
// question Envoy took (the row holds the event id Envoy gave it) and its agent
// answered: the page says it left, with the answer under it.
func TestAQuestionToAnAgentNotKnownToBeSentDoesNotSayItLeftTheUnit(t *testing.T) {
	const session = "20261130100000"
	schema, err := os.ReadFile(filepath.Join("..", "storage", "testdata", "schema-78fc89d4.sql"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ghost-wispr.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		string(schema),
		`INSERT INTO sessions(id, title, started_at, ended_at, status) VALUES('` + session + `', 'Standup', '2026-11-30T10:00:00Z', '2026-11-30T11:00:00Z', 'ended')`,
		// Committed before its send; the unit stopped before Envoy took it.
		`INSERT INTO voice_tasks(id, session_id, asked_at, issue_key, holder, state, answer_written, asked_number)
			VALUES('6f1c3b9e-2a4d-4c8e-9b1a-0d2e3f4a5b6c', '` + session + `', '2026-11-30T10:00:30.000000000Z', 'ABC-13', 'session:agent-9', 'working', '', 2)`,
		// Control: sent, given its Envoy event id, and answered.
		`INSERT INTO voice_tasks(id, session_id, asked_at, issue_key, holder, state, answer_written, spoken_at, asked_number)
			VALUES('2bb01c7fea2a9a014f1079c8462c535a', '` + session + `', '2026-11-30T10:00:13.000000000Z', 'ABC-12', 'session:agent-7', 'done', 'It merged.', '2026-11-30T10:01:30.000000000Z', 1)`,
		// Sent and answered, but it kept its local id: no event id shows the send.
		`INSERT INTO voice_tasks(id, session_id, asked_at, issue_key, holder, state, answer_written, spoken_at, asked_number)
			VALUES('8a2d4f6b-1c3e-4a5b-9d7f-2e4c6a8b0d1f', '` + session + `', '2026-11-30T10:00:50.000000000Z', 'ABC-14', 'session:agent-8', 'done', 'It is fixed.', '2026-11-30T10:02:00.000000000Z', 3)`,
	} {
		if _, err := old.Exec(stmt); err != nil {
			t.Fatalf("make the database of 78fc89d4: %v", err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatalf("the first start on the database of 78fc89d4: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	messages := map[string]map[string]any{}
	for _, exchange := range voiceRecordPage(t, getVoiceRecord(t, store, session)) {
		list, _ := exchange.(map[string]any)["messages"].([]any)
		for _, message := range list {
			fields, _ := message.(map[string]any)
			target, _ := fields["target"].(string)
			messages[target] = fields
		}
	}
	sent, unsent, kept := messages["session:agent-7"], messages["session:agent-9"], messages["session:agent-8"]
	if sent == nil || unsent == nil || kept == nil {
		t.Fatalf("UNKNOWN: the page holds the messages to %v, want all three questions'", messages)
	}
	replies, _ := sent["replies"].([]any)
	if sent["status"] != "ok" || sent["left_the_unit"] == nil || len(replies) != 1 {
		t.Fatalf("control: the sent and answered question = %v, want ok, left the unit, its one reply", sent)
	}
	if unsent["status"] == "ok" {
		t.Errorf("the question committed before its send says it was sent: status %v", unsent["status"])
	}
	if note, said := unsent["left_the_unit"]; said {
		t.Errorf("the question committed before its send says %q", note)
	}
	if keptReplies, _ := kept["replies"].([]any); kept["status"] != "ok" || kept["left_the_unit"] == nil || len(keptReplies) != 1 {
		t.Errorf("the answered question that kept its local id = %v, want ok, left the unit, its one reply", kept)
	}
}

// TestAnOldAnswerNotConfirmedHeardIsNotShownAsSaid fails if, on a database
// made by commit 78fc89d4 and migrated at this start, the session's page lists
// as said (words the room heard), not as uncertain, an answer whose question
// ended unconfirmed, stopped or failed: the log's answer is the text the voice
// was given, and those outcomes do not prove it played to its end. Each has a
// first_audio_ms, which proves only that some audio began. The control is an
// answer whose question ended answered: the page lists it as said.
func TestAnOldAnswerNotConfirmedHeardIsNotShownAsSaid(t *testing.T) {
	const session = "20261130100000"
	schema, err := os.ReadFile(filepath.Join("..", "storage", "testdata", "schema-78fc89d4.sql"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ghost-wispr.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	statements := []string{
		string(schema),
		`INSERT INTO sessions(id, title, started_at, ended_at, status) VALUES('` + session + `', 'Standup', '2026-11-30T10:00:00Z', '2026-11-30T11:00:00Z', 'ended')`,
	}
	outcomes := []string{"answered", "unconfirmed", "stopped", "failed"}
	for i, outcome := range outcomes {
		at := func(second int) string { return fmt.Sprintf("2026-11-30T10:%02d:%02d.000000000Z", i, second) }
		statements = append(statements, `INSERT INTO voice_questions(session_id, asked_at, heard_from, heard_to, heard, engine, outcome, answer, first_audio_ms, took_ms)
			VALUES('`+session+`', '`+at(3)+`', '`+at(1)+`', '`+at(2)+`', 'question `+outcome+`', 'gptlive', '`+outcome+`', 'answer `+outcome+`', 400, 2000)`)
	}
	for _, stmt := range statements {
		if _, err := old.Exec(stmt); err != nil {
			t.Fatalf("make the database of 78fc89d4: %v", err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatalf("the first start on the database of 78fc89d4: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	rr := getVoiceRecord(t, store, session)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", rr.Code, rr.Body.String())
	}
	var page []struct {
		Said []struct {
			Text string `json:"text"`
		} `json:"said"`
		Uncertain []struct {
			Text string `json:"text"`
		} `json:"uncertain"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	shown := map[string]string{}
	for _, exchange := range page {
		for _, said := range exchange.Said {
			shown[said.Text] = "said"
		}
		for _, uncertain := range exchange.Uncertain {
			shown[uncertain.Text] = "uncertain"
		}
	}
	if len(shown) != len(outcomes) {
		t.Fatalf("UNKNOWN: the page shows the answers %v, want each of the %d", shown, len(outcomes))
	}
	if shown["answer answered"] != "said" {
		t.Fatalf("control: the answered answer is shown %q, want said", shown["answer answered"])
	}
	for _, outcome := range outcomes[1:] {
		if where := shown["answer "+outcome]; where != "uncertain" {
			t.Errorf("the answer of a question that ended %s is shown %q, want uncertain", outcome, where)
		}
	}
}
