package voice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

var errToolRowWrite = errors.New("injected tool row write failure")

// noHolderAgents finds no live holder for any role, and noAudibleEnd's
// read-back has no audible end: neither reaches a backend write or send.
type noHolderAgents struct{ tools.Agents }

func (*noHolderAgents) Role(context.Context, string) (envoy.RoleHolder, error) {
	return envoy.RoleHolder{}, nil
}

type noBackendWriter struct{ tools.Writer }

type noAudibleEnd struct{}

func (noAudibleEnd) Say(context.Context, string) (monoclock.Stamp, error) {
	return monoclock.Stamp{}, tools.ErrNoAudibleEnd
}

// toolRowFailingStore fails the tool rows' writes on request: a write row's
// insert, or a message or write row's status update.
type toolRowFailingStore struct {
	*storage.SQLiteStore
	mu         sync.Mutex
	failInsert bool
	failStatus bool
	failures   int
}

//nolint:gocritic // hugeParam: voice.Recorder passes the item by value
func (s *toolRowFailingStore) AddVoiceItem(row storage.VoiceItem) (int64, bool, error) {
	if row.Kind == "write" && s.failInsert {
		s.mu.Lock()
		s.failures++
		s.mu.Unlock()
		return 0, false, errToolRowWrite
	}
	return s.SQLiteStore.AddVoiceItem(row)
}

func (s *toolRowFailingStore) SetVoiceItem(id int64, u *storage.VoiceItemUpdate) error {
	var kind string
	if err := s.DB().QueryRow(`SELECT kind FROM voice_record WHERE id = ?`, id).Scan(&kind); err != nil {
		return err
	}
	if (kind == "message" || kind == "write") && u.Status != "" && s.failStatus {
		s.mu.Lock()
		s.failures++
		s.mu.Unlock()
		return errToolRowWrite
	}
	return s.SQLiteStore.SetVoiceItem(id, u)
}

// TestDeliverySettledDoesNotCoverToolRows checks delivery_settled's contract
// against the three tool-row histories of Sol's eighth review of #274, with
// the real function set and SQLite: a refused message whose refusal status is
// not stored, a refused write whose row is not stored, and a failed act whose
// final status is not stored. Each conversation also says a confirmed answer.
// At the line, the answer's delivery row is stored and confirmed and the line
// says complete, whether or not the tool row's write failed: tool rows are
// not delivery rows, and their storage failures are logged, outside the line.
// Control: with healthy storage the tool rows end refused or error.
func TestDeliverySettledDoesNotCoverToolRows(t *testing.T) {
	for _, history := range []string{"message_status", "rejected_write_insert", "act_status"} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fail=%v", history, fail), func(t *testing.T) {
				db, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "record.db"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				if err := db.CreateSession("sess-1", loopBase.Add(-time.Minute)); err != nil {
					t.Fatal(err)
				}
				store := &toolRowFailingStore{SQLiteStore: db, failInsert: fail && history == "rejected_write_insert",
					failStatus: fail && history != "rejected_write_insert"}
				lines := make(chan settledLine, 2)
				r := newLoopRig(t, true, func(cfg *LoopConfig, rig *loopRig) {
					cfg.Recorder = store
					cfg.Tools = tools.New(&tools.Config{Store: store, Agents: &noHolderAgents{}, Writer: &noBackendWriter{}, Speak: noAudibleEnd{}})
					timing := cfg.Timing
					cfg.Timing = func(event, session string, at monoclock.Stamp, kv ...any) {
						timing(event, session, at, kv...)
						if event != "delivery_settled" {
							return
						}
						line := settledLine{sessionID: session, at: at.Mono}
						for i := 0; i+1 < len(kv); i += 2 {
							switch kv[i] {
							case "exchanges":
								line.exchanges = fmt.Sprint(kv[i+1])
							case "complete":
								line.complete = kv[i+1]
							}
						}
						line.rows, _ = store.VoiceItems(session)
						lines <- line
					}
				})
				r.voice.lingers = true
				c := r.wake("please carry out the request")
				t.Cleanup(c.endEvents)
				c.setPending(1)
				r.l.mu.Lock()
				tk := r.l.ex.talk
				r.l.mu.Unlock()
				name, kind := "ask_agent", "message"
				args := json.RawMessage(`{"target":"role:missing-holder","text":"A local fixture."}`)
				switch history {
				case "rejected_write_insert":
					name, kind = "comment", "write"
					args = json.RawMessage(`{"issue":"","body":"A local fixture."}`)
				case "act_status":
					name, kind = "comment", "write"
					args = json.RawMessage(`{"issue":"INFRA-1","body":"A local fixture."}`)
				}
				if !c.send(TalkEvent{Kind: Call, Call: tools.Call{ID: "tool-call", Name: name, Args: args}}) {
					t.Fatal("control: the loop did not take the call")
				}
				eventually(t, "the call's answer", func() bool { return len(c.answersNow()) == 1 })
				if history == "act_status" {
					eventually(t, "the act runner to finish", func() bool { return !r.l.cfg.Tools.Busy() })
				}
				for _, e := range []TalkEvent{
					{Kind: SpeechStarted, Speech: 41, At: r.clock.Now()},
					{Kind: Said, Speech: 41, Fragment: "answer", Text: "It is done."},
					{Kind: Delivered, Speech: 41, Fragments: []string{"answer"}, Outcome: OutcomeConfirmed},
					{Kind: SpeechEnded, Speech: 41},
				} {
					if !c.send(e) {
						t.Fatalf("control: the loop did not take %+v", e)
					}
				}
				c.endEvents()
				waitClosed(t, "the talk's event reader", tk.eventsDone)
				line := nextSettled(t, lines)
				waitClosed(t, "the talk", tk.gone)
				var said, toolRows []storage.VoiceItem
				for _, row := range line.rows {
					switch row.Kind {
					case "said":
						said = append(said, row)
					case kind:
						toolRows = append(toolRows, row)
					}
				}
				if len(said) != 1 || said[0].Text != "It is done." || said[0].Status != "" {
					t.Fatalf("delivery rows at delivery_settled = %+v, want the confirmed answer", said)
				}
				if line.complete != true || line.exchanges != "1" {
					t.Fatalf("delivery_settled complete %v exchanges %q, want true and \"1\" (tool row failed: %v)", line.complete, line.exchanges, fail)
				}
				store.mu.Lock()
				failures := store.failures
				store.mu.Unlock()
				if fail != (failures > 0) {
					t.Fatalf("control: %d injected tool row failures, want some: %v", failures, fail)
				}
				// The tool row is what its own writes left: no part of the line.
				want := string(tools.StatusRefused)
				switch {
				case fail && history == "rejected_write_insert":
					want = ""
				case fail:
					want = string(tools.StatusHeld)
				case history == "act_status":
					want = string(tools.StatusError)
				}
				if want == "" && len(toolRows) != 0 || want != "" && (len(toolRows) != 1 || toolRows[0].Status != want) {
					t.Fatalf("control: %s rows = %+v, want status %q", kind, toolRows, want)
				}
			})
		}
	}
}

// TestDeliverySettledDoesNotWaitForALateCallStatus checks delivery_settled's
// contract against Sol's late call-status history (his eighth review of #274):
// a call answered ok, a stop after the reader ended but before the record
// queue reached the line, which queues the call's refused status behind it.
// The line comes once the conversation's delivery rows (its heard row here)
// are stored, says complete, and does not wait for the call's status, whose
// failure is logged outside the line. Control: the stop before the reader
// ends, whose refused status is stored before the line.
func TestDeliverySettledDoesNotWaitForALateCallStatus(t *testing.T) {
	for _, when := range []string{"stop before the reader ends", "stop after the reader ends"} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fail=%v", when, fail), func(t *testing.T) {
				r, rec, lines := newSettledRig(t)
				r.voice.lingers, r.tools.hold = true, true
				c := r.wake("please read the issue")
				t.Cleanup(c.endEvents)
				c.setPending(1)
				releaseAnswer := c.blockAnswers()
				t.Cleanup(releaseAnswer)
				r.l.mu.Lock()
				tk := r.l.ex.talk
				r.l.mu.Unlock()
				c.call(t, "late-status", time.Time{})
				r.tools.waitRun(t)
				r.tools.release("late-status", tools.Result{Status: tools.StatusOK})
				c.waitAnswering(t)
				drainRecord(t, r)
				calls := r.rec.rows("call")
				if len(calls) != 1 || calls[0].Status != string(tools.StatusOK) {
					t.Fatalf("control: call rows = %+v, want one ok", calls)
				}
				rec.failCallStatus(fail)
				entered, release := rec.holdHeard()
				t.Cleanup(release)
				if when == "stop before the reader ends" {
					r.l.Stop("button")
				}
				c.endEvents()
				waitClosed(t, "the talk's event reader", tk.eventsDone)
				waitClosed(t, "the heard row's insert", entered)
				if when == "stop after the reader ends" {
					r.l.Stop("button")
				}
				select {
				case line := <-lines:
					t.Fatalf("delivery_settled came while the heard row's insert was held: %+v", line)
				case <-time.After(50 * time.Millisecond):
				}
				release()
				line := nextSettled(t, lines)
				drainRecord(t, r)
				if line.complete != true || line.exchanges != "1" {
					t.Fatalf("delivery_settled complete %v exchanges %q, want true and \"1\" (call status failed: %v)", line.complete, line.exchanges, fail)
				}
				var heard []storage.VoiceItem
				for _, row := range line.rows {
					if row.Kind == "heard" {
						heard = append(heard, row)
					}
				}
				if len(heard) != 1 {
					t.Fatalf("delivery rows at delivery_settled: heard %+v, want the exchange's heard row", heard)
				}
				// The call row is no part of the line: when the line was made its
				// status was refused only when the stop came before the reader
				// ended and the write was stored. The journal writes the line
				// after it was made, so the row read then can be later than the
				// line: the write's own time says on which side of it it came.
				stored, storedAt := rec.callStatusStored()
				refusedAtLine := stored && storedAt < line.at
				if want := when == "stop before the reader ends" && !fail; refusedAtLine != want {
					t.Fatalf("control: call status stored before delivery_settled = %v, want %v (stored %v at %d, line at %d)", refusedAtLine, want, stored, storedAt, line.at)
				}
				if got := r.rec.rows("call"); fail != (got[0].Status == string(tools.StatusOK)) {
					t.Fatalf("control: call row after the queue drained = %+v (status write failed: %v)", got, fail)
				}
			})
		}
	}
}
