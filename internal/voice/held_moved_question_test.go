package voice

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestARedeliveredAnswerToAMovedQuestionIsNotRecordedTwice fails if an agent's
// answer that the Concierge stored in its ledger (voice_tasks), and the first
// start on a database made by commit 78fc89d4 moved into the record as a reply
// with no event ID, goes in again when Envoy delivers its frame once more: the
// Concierge could store the answer and stop before Envoy had its done
// (internal/envoy/session.go:715-727). It fails too if a further answer to a
// moved question goes in, as the Concierge kept a question's first answer
// only (AnswerVoiceTask at 09a3c9ae), or if a moved question that had no
// answer does not take its first. The control: a message the voice sent, with
// an act, takes a reply by its event ID, a redelivery of that event is still
// one reply, and a second reply under a new event ID goes in too.
func TestARedeliveredAnswerToAMovedQuestionIsNotRecordedTwice(t *testing.T) {
	runParallel(t)
	const (
		moved      = "20261130100000"
		answered   = "2bb01c7fea2a9a014f1079c8462c535a"
		unanswered = "e214b1065fa269553d9e9c9537434dd5"
	)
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
		`INSERT INTO sessions(id, started_at, ended_at, status) VALUES('` + moved + `', '2026-11-30T10:00:00Z', '2026-11-30T11:00:00Z', 'ended')`,
		// Sent, given its Envoy event ID, and answered.
		`INSERT INTO voice_tasks(id, session_id, asked_at, issue_key, holder, state, answer_written, spoken_at, asked_number)
			VALUES('` + answered + `', '` + moved + `', '2026-11-30T10:00:13.000000000Z', 'ABC-12', 'session:agent-7', 'done', 'It merged.', '2026-11-30T10:01:30.000000000Z', 1)`,
		// Sent, given its Envoy event ID, and cancelled with no answer.
		`INSERT INTO voice_tasks(id, session_id, asked_at, issue_key, holder, state, answer_written, asked_number)
			VALUES('` + unanswered + `', '` + moved + `', '2026-11-30T10:01:10.000000000Z', 'ABC-13', 'session:agent-8', 'cancelled', '', 2)`,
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
	if err := store.CreateSession("sess-1", loopBase); err != nil {
		t.Fatal(err)
	}
	r := newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) {
		c.Recorder = store
		c.Waiting = &fakeWaitingLight{}
		c.Red = func() bool { return true }
	})
	messageOf := func(eventID string) storage.VoiceItem {
		t.Helper()
		message, found, err := store.VoiceItemByEvent(eventID)
		if err != nil || !found {
			t.Fatalf("the message of event %s: found %t, error %v", eventID, found, err)
		}
		return message
	}
	replies := func(message *storage.VoiceItem) []string {
		t.Helper()
		items, err := store.VoiceItems(message.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		texts := []string{}
		for i := range items {
			if items[i].Kind == "reply" && items[i].ReplyTo != nil && *items[i].ReplyTo == message.ID {
				texts = append(texts, items[i].Text)
			}
		}
		return texts
	}
	deliver := func(eventID, inReplyTo, source, text string) {
		t.Helper()
		m := &envoy.Message{EventID: eventID, SourceSession: source, InReplyTo: inReplyTo, Text: text, IssuedAt: loopBase}
		if err := r.l.Deliver(context.Background(), m); err != nil {
			t.Fatalf("deliver %s in reply to %s: %v", eventID, inReplyTo, err)
		}
	}
	expect := func(what string, message *storage.VoiceItem, want ...string) {
		t.Helper()
		if got := replies(message); !slices.Equal(got, want) {
			t.Errorf("%s: the replies are %q, want %q", what, got, want)
		}
	}

	// The control: a message the voice sent, as tools.Set records one.
	if _, inserted, err := store.AddVoiceItem(storage.VoiceItem{SessionID: "sess-1", Exchange: 1, At: loopBase, Kind: "message",
		Name: "ask_agent", Act: "a1", Status: "ok", Target: "session:agent-7", EventID: "ask-new"}); err != nil || !inserted {
		t.Fatalf("control: record the message the voice sent: inserted %t, error %v", inserted, err)
	}
	sent := messageOf("ask-new")
	deliver("reply-new-1", "ask-new", "agent-7", "The bridge is ready.")
	deliver("reply-new-1", "ask-new", "agent-7", "The bridge is ready.")
	expect("control: a reply to a message the voice sent, delivered twice", &sent, "The bridge is ready.")
	deliver("reply-new-2", "ask-new", "agent-7", "It is green too.")
	expect("control: a second reply under a new event ID", &sent, "The bridge is ready.", "It is green too.")

	done := messageOf(answered)
	expect("control: the moved answer", &done, "It merged.")
	deliver("answer-1", answered, "agent-7", "It merged.")
	deliver("answer-1", answered, "agent-7", "It merged.")
	expect("the moved answer's frame, delivered again twice", &done, "It merged.")
	deliver("answer-2", answered, "agent-7", "It merged, and it shipped.")
	expect("a further answer to a moved question", &done, "It merged.")

	cancelled := messageOf(unanswered)
	expect("control: a moved question with no answer", &cancelled)
	deliver("late-1", unanswered, "agent-8", "Done after all.")
	expect("the first answer to a moved question with none", &cancelled, "Done after all.")
	deliver("late-1", unanswered, "agent-8", "Done after all.")
	deliver("late-2", unanswered, "agent-8", "And merged.")
	expect("a redelivery and a further answer to it", &cancelled, "Done after all.")
}
