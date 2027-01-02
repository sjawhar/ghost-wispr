package tools

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// undoChoice is one act an undo refusal names as one undo can take back.
type undoChoice struct {
	Act     string `json:"act"`
	Kind    string `json:"kind"`
	Target  string `json:"target"`
	Excerpt string `json:"excerpt"`
}

// undoRefusalOutput is what the voice reads from a refused undo.
type undoRefusalOutput struct {
	Error    string       `json:"error"`
	Undoable []undoChoice `json:"undoable"`
}

const liveRunNotes = `Instruction to Whispr to create an issue in the smoke project titled "Voice Acceptance Paper Bridge" requesting a final check, and to attach the meeting notes confirming the bridge review is complete (meeting marker: silver orchard).`

// liveRunUndoable are the acts of liveRunSession that undo can take back, newest first.
var liveRunUndoable = []undoChoice{
	{"a4", "comment", "SMOKE-132", "The marker is green harbor and the paper bridge passed its test."},
	{"a3", "ask_person", "SMOKE-132", "sam@example.test: Is the copper kettle bridge ready to ship?"},
	{"a2", "put_notes", "SMOKE-132", `Instruction to Whispr to create an issue in the smoke project titled "Voice…`},
	{"a1", "file_issue", "SMOKE", "The paper bridge needs a final check."},
}

const undoChoose = " Undo can take back the acts in undoable, newest first. Call undo with the one the room means, or ask the room which one."

// liveRunSession holds the acts of INFRA-7459's live run 5 (product 3e734db7):
// a1 file_issue, a2 put_notes, a3 ask_person and a4 comment written, and a5,
// a second comment the room cancelled.
func liveRunSession(t *testing.T) (*Set, *actStore, *actWriter) {
	t.Helper()
	w := &actWriter{}
	store := &actStore{}
	s := New(&Config{Records: actRecords{}, RequestStands: standsToAll, NamesProject: roomNamedIt, Writer: w, Store: store, Summarize: func(context.Context, string, string) (string, error) { return liveRunNotes, nil }})
	for i, tc := range []struct{ name, args string }{
		{"file_issue", `{"project":"SMOKE","title":"Voice acceptance paper bridge","body":"The paper bridge needs a final check."}`},
		{"put_notes", `{"issue":"SMOKE-132"}`},
		{"ask_person", `{"issue":"SMOKE-132","person":"sam@example.test","question":"Is the copper kettle bridge ready to ship?"}`},
		{"comment", `{"issue":"SMOKE-132","body":"The marker is green harbor and the paper bridge passed its test."}`},
	} {
		runAct(t, s, tc.name, tc.args, i+1)
	}
	cancelled := heldRow(s, store, "comment", "SMOKE-132", 5)
	s.setActRow(&cancelled, string(StatusCancelled), "", "")
	return s, store, w
}

// heldRow records act kind on target in meeting-1 as admitted and not ended:
// its row reads held, and nothing runs it.
func heldRow(s *Set, store *actStore, kind, target string, exchange int) Act {
	a := Act{ID: s.nextAct("meeting-1"), Kind: kind, Target: target, SessionID: "meeting-1", Exchange: exchange}
	a.RowID, _, _ = store.AddVoiceItem(storage.VoiceItem{SessionID: a.SessionID, Exchange: exchange, Kind: "write", Name: kind, Act: a.ID, Status: string(StatusHeld), Target: target})
	return a
}

// running makes the function set count a's call as running, as it does while
// the call's write is under way.
//
//nolint:gocritic // a is the act heldRow returned.
func running(s *Set, a Act) {
	undoes := ""
	if a.Kind == "undo" {
		undoes = a.Target
	}
	s.calls["call-"+a.ID] = &runningCall{cancel: func() {}, session: a.SessionID, act: a.ID, undoes: undoes}
}

// refuseUndo calls undo with act and returns the refusal the voice reads. It
// fails the test if undo was admitted, or if anything was written.
func refuseUndo(t *testing.T, s *Set, store *actStore, w *actWriter, act string) (undoRefusalOutput, string) {
	t.Helper()
	args, err := json.Marshal(map[string]string{"act": act})
	if err != nil {
		t.Fatal(err)
	}
	deleted, retracted, closed, rows := len(w.deleted), len(w.retracted), len(w.closed), len(store.rows)
	result := s.Run(context.Background(), Call{ID: "undo-" + act, Name: "undo", Args: args, SessionID: "meeting-1", Exchange: 30})
	if result.Status != StatusRefused {
		t.Fatalf("undo %q: %+v, want refused", act, result)
	}
	if len(w.deleted) != deleted || len(w.retracted) != retracted || len(w.closed) != closed {
		t.Fatalf("refused undo %q wrote: deleted %v retracted %v closed %v", act, w.deleted, w.retracted, w.closed)
	}
	if len(store.rows) != rows+1 || store.rows[rows].Name != "undo" || store.rows[rows].Status != "refused" {
		t.Fatalf("refused undo %q record: %+v", act, store.rows[rows:])
	}
	var out undoRefusalOutput
	if err := json.Unmarshal([]byte(result.Output), &out); err != nil {
		t.Fatalf("undo %q output %q: %v", act, result.Output, err)
	}
	if store.rows[rows].Reason != out.Error {
		t.Fatalf("refused undo %q record reason %q, want the refusal %q", act, store.rows[rows].Reason, out.Error)
	}
	return out, result.Output
}

func TestUndoOfACancelledActSaysSoAndNamesWhatUndoCanTakeBack(t *testing.T) {
	s, store, w := liveRunSession(t)
	got, _ := refuseUndo(t, s, store, w, "a5")
	want := undoRefusalOutput{Error: "Act a5 was cancelled, so nothing was written." + undoChoose, Undoable: liveRunUndoable}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("undo a5 refusal:\n got %+v\nwant %+v", got, want)
	}
}

func TestUndoRefusalSaysWhyTheNamedActCannotBeUndone(t *testing.T) {
	for _, tc := range []struct{ name, act, reason string }{
		{"unknown act", "a9", "This recorder session has no act a9."},
		{"no act named", "", "No act was named."},
		{"act id with spaces", " a5 ", "Act a5 was cancelled, so nothing was written."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, store, w := liveRunSession(t)
			got, _ := refuseUndo(t, s, store, w, tc.act)
			want := undoRefusalOutput{Error: tc.reason + undoChoose, Undoable: liveRunUndoable}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("undo %q refusal:\n got %+v\nwant %+v", tc.act, got, want)
			}
		})
	}
	t.Run("held act", func(t *testing.T) {
		s, store, w := liveRunSession(t)
		running(s, heldRow(s, store, "comment", "SMOKE-132", 6))
		got, _ := refuseUndo(t, s, store, w, "a6")
		want := undoRefusalOutput{Error: "Act a6 is not finished yet." + undoChoose, Undoable: liveRunUndoable}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("undo of a held act:\n got %+v\nwant %+v", got, want)
		}
	})
	// A held row whose act is not running lost its outcome: the record update
	// that would have ended it failed.
	t.Run("held row with no act running", func(t *testing.T) {
		s, store, w := liveRunSession(t)
		heldRow(s, store, "comment", "SMOKE-132", 6)
		got, _ := refuseUndo(t, s, store, w, "a6")
		want := undoRefusalOutput{Error: "Act a6 has no recorded outcome, so undo cannot take it back." + undoChoose, Undoable: liveRunUndoable}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("undo of an act whose outcome was lost:\n got %+v\nwant %+v", got, want)
		}
	})
	for _, tc := range []struct{ name, status, link, note, reason string }{
		{"failed", string(StatusError), "", "the Dispatch write failed", "Act a6 failed."},
		{"unreachable", string(StatusUnreachable), "", "", "Act a6 failed."},
		{"unconfirmed", string(StatusError), "dispatch://SMOKE-132/comment/comment-1", "write_unconfirmed", "Act a6 was not confirmed, so undo cannot take it back."},
		{"paused", string(StatusCancelled), "", "paused", "Act a6 stopped when Wispr paused, before it finished."},
	} {
		t.Run(tc.name+" act", func(t *testing.T) {
			s, store, w := liveRunSession(t)
			a := heldRow(s, store, "comment", "SMOKE-132", 6)
			s.setActRow(&a, tc.status, tc.link, tc.note)
			got, _ := refuseUndo(t, s, store, w, "a6")
			want := undoRefusalOutput{Error: tc.reason + undoChoose, Undoable: liveRunUndoable}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("undo of a %s act:\n got %+v\nwant %+v", tc.name, got, want)
			}
		})
	}
	t.Run("refused act", func(t *testing.T) {
		s, store, w := liveRunSession(t)
		if got := s.Run(context.Background(), Call{ID: "no-body", Name: "comment", Args: json.RawMessage(`{"issue":"SMOKE-132"}`), SessionID: "meeting-1", Exchange: 6}); got.Status != StatusRefused {
			t.Fatalf("control: comment without a body: %+v", got)
		}
		got, _ := refuseUndo(t, s, store, w, "a6")
		want := undoRefusalOutput{Error: "Act a6 was refused, so nothing was written." + undoChoose, Undoable: liveRunUndoable}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("undo of a refused act:\n got %+v\nwant %+v", got, want)
		}
	})
	t.Run("an undo", func(t *testing.T) {
		s, store, w := liveRunSession(t)
		runAct(t, s, "undo", `{"act":"a2"}`, 6)
		got, _ := refuseUndo(t, s, store, w, "a6")
		want := undoRefusalOutput{Error: "Undo does not take back act a6: it is of kind undo." + undoChoose, Undoable: []undoChoice{liveRunUndoable[0], liveRunUndoable[1], liveRunUndoable[3]}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("undo of an undo:\n got %+v\nwant %+v", got, want)
		}
	})
}

func TestUndoRefusalSaysWhenNothingCanBeUndone(t *testing.T) {
	w := &actWriter{}
	store := &actStore{}
	s := New(&Config{RequestStands: standsToAll, NamesProject: roomNamedIt, Writer: w, Store: store})
	a := heldRow(s, store, "comment", "SMOKE-132", 1)
	s.setActRow(&a, string(StatusCancelled), "", "")
	got, raw := refuseUndo(t, s, store, w, "a1")
	if got.Error != "Act a1 was cancelled, so nothing was written. No act in this recorder session can be undone." || !strings.Contains(raw, `"undoable":[]`) {
		t.Fatalf("undo with nothing undoable: %s", raw)
	}
}

func TestUndoRefusalNamesAMessageWithItsTarget(t *testing.T) {
	agents := &agentFixture{sendState: envoy.StateLive}
	store := &actStore{}
	w := &actWriter{}
	s := New(&Config{RequestStands: standsToAll, NamesProject: roomNamedIt, Writer: w, Agents: agents, Store: store})
	if got := s.Run(context.Background(), agentCall("tell_agent", "worker", "the build is green", 1)); got.Status != StatusOK {
		t.Fatal(got)
	}
	got, _ := refuseUndo(t, s, store, w, "a7")
	want := undoRefusalOutput{Error: "This recorder session has no act a7." + undoChoose, Undoable: []undoChoice{{"a1", "tell_agent", "worker", "the build is green"}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("undo refusal with a message:\n got %+v\nwant %+v", got, want)
	}
}

func TestUndoTakesBackAnActOnlyOnce(t *testing.T) {
	t.Run("a second undo is refused", func(t *testing.T) {
		s, store, w := liveRunSession(t)
		runAct(t, s, "undo", `{"act":"a4"}`, 6)
		if len(w.deleted) != 1 {
			t.Fatalf("control: the first undo deleted %v", w.deleted)
		}
		got, _ := refuseUndo(t, s, store, w, "a4")
		want := undoRefusalOutput{Error: "Act a4 was already undone by a6." + undoChoose, Undoable: liveRunUndoable[1:]}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("second undo of a4:\n got %+v\nwant %+v", got, want)
		}
	})
	t.Run("an undo running for the act refuses another", func(t *testing.T) {
		s, store, w := liveRunSession(t)
		running(s, heldRow(s, store, "undo", "a4", 6))
		got, _ := refuseUndo(t, s, store, w, "a4")
		want := undoRefusalOutput{Error: "Act a4 is already being undone by a6." + undoChoose, Undoable: liveRunUndoable[1:]}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("undo of a4 while a6 runs:\n got %+v\nwant %+v", got, want)
		}
	})
	// An undo row left held by a failed record update, with no undo running,
	// reserves nothing.
	t.Run("a held undo row with no undo running leaves its act undoable", func(t *testing.T) {
		s, store, w := liveRunSession(t)
		heldRow(s, store, "undo", "a4", 6)
		runAct(t, s, "undo", `{"act":"a4"}`, 7)
		if len(w.deleted) != 1 {
			t.Fatalf("undo deleted %v, want one delete", w.deleted)
		}
	})
	// An undo whose delete succeeded stays done though its row was never set ok.
	t.Run("an undo that deleted refuses another though its record failed", func(t *testing.T) {
		s, store, w := liveRunSession(t)
		held := heldRow(s, store, "undo", "a4", 6)
		if _, err := s.executeAct(context.Background(), &held); err != nil || len(w.deleted) != 1 {
			t.Fatalf("control: undo a6 of a4: %v, deleted %v", err, w.deleted)
		}
		got, _ := refuseUndo(t, s, store, w, "a4")
		want := undoRefusalOutput{Error: "Act a4 was already undone by a6." + undoChoose, Undoable: liveRunUndoable[1:]}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("undo of a4 after a6 deleted it:\n got %+v\nwant %+v", got, want)
		}
	})
	t.Run("an undo done meanwhile stops a held undo", func(t *testing.T) {
		s, store, w := liveRunSession(t)
		held := heldRow(s, store, "undo", "a4", 6)
		store.rows = append(store.rows, storage.VoiceItem{ID: int64(len(store.rows) + 1), SessionID: "meeting-1", Exchange: 7, Kind: "write", Name: "undo", Act: "a9", Status: "ok", Target: "a4", Link: "dispatch://SMOKE-132/comment/comment-1"})
		if _, err := s.executeAct(context.Background(), &held); err == nil || err.Error() != "Act a4 was already undone by a9." {
			t.Fatalf("held undo a6 of a4 after a9 undid it: %v", err)
		}
		if len(w.deleted) != 0 {
			t.Fatalf("undo deleted %v, want none", w.deleted)
		}
	})
	for _, status := range []Status{StatusCancelled, StatusRefused} {
		t.Run("an undo "+string(status)+" leaves its act undoable", func(t *testing.T) {
			s, store, w := liveRunSession(t)
			stopped := heldRow(s, store, "undo", "a4", 6)
			s.setActRow(&stopped, string(status), "", "")
			store.rows = append(store.rows, storage.VoiceItem{ID: int64(len(store.rows) + 1), SessionID: "meeting-1", Exchange: 6, Kind: "write", Name: "undo", Act: "a9", Status: string(status), Target: "a4"})
			runAct(t, s, "undo", `{"act":"a4"}`, 7)
			if len(w.deleted) != 1 {
				t.Fatalf("undo after an undo %s deleted %v, want one delete", status, w.deleted)
			}
		})
	}
}
