package server

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestAQuestionToAnAgentNotKnownToBeSentDoesNotSayItLeftTheUnit fails if, on
// a database made by commit 78fc89d4 and migrated at this start, the session's
// page says that a question to an agent left the unit when nothing in its
// ledger row proves it was sent. 78fc89d4 committed the row, under a local id
// from uuid.NewString(), before it sent the question
// (internal/concierge/tools.go:1059,1071,1092); a stop between the two left a
// question that never left the unit. The control is a question Envoy took
// (the row holds the event id Envoy gave it) and its agent answered: the page
// says it left, with the answer under it.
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
	sent, unsent := messages["session:agent-7"], messages["session:agent-9"]
	if sent == nil || unsent == nil {
		t.Fatalf("UNKNOWN: the page holds the messages to %v, want both questions'", messages)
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
}
