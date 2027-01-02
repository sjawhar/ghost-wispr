package tools

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// failingStatusStore fails the first record update that sets status, and
// leaves the row as it was, as a record update that fails once does. onAdd,
// when set, runs as each row is added: as the function set admits a write.
type failingStatusStore struct {
	*runnerStore
	status string
	failed bool // guarded by runnerStore.mu
	onAdd  func()
}

//nolint:gocritic // Store takes VoiceItem by value.
func (s *failingStatusStore) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	if s.onAdd != nil {
		s.onAdd()
	}
	return s.runnerStore.AddVoiceItem(item)
}

func (s *failingStatusStore) SetVoiceItem(id int64, u *storage.VoiceItemUpdate) error {
	s.mu.Lock()
	fail := s.status != "" && u.Status == s.status && !s.failed
	if fail {
		s.failed = true
	}
	s.mu.Unlock()
	if fail {
		return errors.New("disk I/O error")
	}
	return s.runnerStore.SetVoiceItem(id, u)
}

// undoRig is a runner rig whose session holds comment a1, written with link
// dispatch://TEST-9/comment/c1, and whose record fails the first update to
// status failStatus ("" fails none).
func undoRig(t *testing.T, failStatus string) (*runnerRig, *failingStatusStore) {
	t.Helper()
	r := newRunnerRig(t)
	store := &failingStatusStore{runnerStore: r.store, status: failStatus}
	r.set.actConfig.Store = store
	r.store.rows = append(r.store.rows, storage.VoiceItem{ID: 1, SessionID: "meeting", Exchange: 1, Kind: "write", Name: "comment", Act: "a1", Status: "ok", Target: "TEST-9", Link: "dispatch://TEST-9/comment/c1", Text: "The marker is green harbor."})
	r.set.actNumbers["meeting"] = 1
	return r, store
}

func (r *runnerRig) undo(ctx context.Context, callID string) Result {
	return r.set.Run(ctx, Call{ID: callID, Name: "undo", Args: json.RawMessage(`{"act":"a1"}`), SessionID: "meeting", Exchange: 1})
}

func (r *runnerRig) row(t *testing.T, act string) storage.VoiceItem {
	t.Helper()
	rows, _ := r.store.VoiceItems("meeting")
	for i := range rows {
		if rows[i].Act == act {
			return rows[i]
		}
	}
	t.Fatalf("no row for act %s in %+v", act, rows)
	return storage.VoiceItem{}
}

// TestACancelledUndoReleasesItsActWhenItsRecordFails is a reviewer's probe of PR
// #269: the room pauses as undo a2 of comment a1 is admitted, before it is
// sent, and the record of the cancel fails once, so a2's row stays held.
// Once a2's call has returned, nothing is undoing a1, so a new undo of it
// deletes the comment once.
func TestACancelledUndoReleasesItsActWhenItsRecordFails(t *testing.T) {
	for _, tc := range []struct{ name, fail, a2 string }{
		{"normal storage", "", "cancelled"},
		{"the cancel's record fails", string(StatusCancelled), "held"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, store := undoRig(t, tc.fail)
			ctx, pause := context.WithCancel(context.Background())
			t.Cleanup(pause)
			store.onAdd = pause
			if got := r.undo(ctx, "undo-1"); got.Status != StatusCancelled {
				t.Fatalf("undo a1 with a pause: %+v", got)
			}
			store.onAdd = nil
			if len(r.writer.deleted) != 0 {
				t.Fatalf("the cancelled undo deleted %v", r.writer.deleted)
			}
			if got := r.row(t, "a2"); got.Status != tc.a2 {
				t.Fatalf("control: undo a2's row is %s, want %s", got.Status, tc.a2)
			}
			if got := r.undo(context.Background(), "undo-2"); got.Status != StatusOK {
				t.Fatalf("undo a1 again, with nothing undoing it: %+v", got)
			}
			if len(r.writer.deleted) != 1 || r.writer.deleted[0] != "c1" {
				t.Fatalf("deleted %v, want c1 once", r.writer.deleted)
			}
		})
	}
}

// TestAnUndoThatDeletedStaysDoneWhenItsRecordFails: undo a2 deletes comment
// a1, and the record of its success fails once, so a2's row stays held. A new
// undo of a1 is refused as already undone, and nothing is deleted again.
func TestAnUndoThatDeletedStaysDoneWhenItsRecordFails(t *testing.T) {
	r, _ := undoRig(t, string(StatusOK))
	if got := r.undo(context.Background(), "undo-1"); got.Status != StatusOK {
		t.Fatalf("undo a1: %+v", got)
	}
	if got := r.row(t, "a2"); got.Status != string(StatusHeld) || len(r.writer.deleted) != 1 {
		t.Fatalf("control: undo a2's row is %s and deleted %v, want held and c1", got.Status, r.writer.deleted)
	}
	got := r.undo(context.Background(), "undo-2")
	var out undoRefusalOutput
	if err := json.Unmarshal([]byte(got.Output), &out); err != nil || got.Status != StatusRefused || out.Error != "Act a1 was already undone by a2. No act in this recorder session can be undone." {
		t.Fatalf("undo a1 after a2 deleted it: %+v", got)
	}
	if len(r.writer.deleted) != 1 {
		t.Fatalf("deleted %v, want c1 once", r.writer.deleted)
	}
}
