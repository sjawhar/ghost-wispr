package voice

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// A segment deletion that does not reach a written pending row leaves the row
// stored. Its run is dropped, so the row must be decided unknown then, not
// left "not confirmed heard yet" forever. The control ends the events with no
// deletion and finds the same row unknown.
func TestDeletionFinalizesSurvivingPendingRow(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		name := "events_end_control"
		if deleted {
			name = "delete_other_span_then_end"
		}
		t.Run(name, func(t *testing.T) {
			store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "voice.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			if err := store.CreateSession("sess-1", loopBase.Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
			r := newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) { cfg.Recorder = store })
			c := r.wake("first question")
			c.setPending(1)
			r.l.mu.Lock()
			tk := r.l.ex.talk
			r.l.mu.Unlock()
			c.send(TalkEvent{Kind: Said, Speech: 11, Fragment: "f", Text: "A provisional answer."})
			c.send(TalkEvent{Kind: SpeechEnded, Speech: 11})
			r.quietPastWork()
			drainRecord(t, r)
			id := pendingSaidRow(t, store, "sess-1")
			if deleted {
				const layout = "2006-01-02T15:04:05.000000000Z07:00"
				from, to := loopBase.Add(-10*time.Second), loopBase.Add(-9*time.Second)
				if _, err := store.DB().Exec(`INSERT INTO voice_question_erasures(session_id, heard_from, heard_to) VALUES (?, ?, ?)`,
					"sess-1", from.UTC().Format(layout), to.UTC().Format(layout)); err != nil {
					t.Fatal(err)
				}
				r.l.SegmentsDeleted("sess-1")
			}
			c.endEvents()
			select {
			case <-tk.eventsDone:
			case <-time.After(testWait):
				t.Fatal("events did not end")
			}
			drainRecord(t, r)
			items, err := store.VoiceItems("sess-1")
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range items {
				if item.ID == id {
					if item.Status != storage.VoiceDeliveryUnknown || item.Exchange != 1 {
						t.Fatalf("surviving row after events ended: %+v; want delivery_unknown in exchange 1", item)
					}
					return
				}
			}
			t.Fatal("a non-overlapping erasure removed the source row")
		})
	}
}

// A run whose row was never written stays absent after a deletion: deciding
// it must not create a row.
func TestDeletionDoesNotRecreateAnUnwrittenRun(t *testing.T) {
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateSession("sess-1", loopBase.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	r := newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) { cfg.Recorder = store })
	c := r.wake("first question")
	c.setPending(1)
	r.l.mu.Lock()
	tk := r.l.ex.talk
	r.l.mu.Unlock()
	c.send(TalkEvent{Kind: Said, Speech: 11, Fragment: "f", Text: "Never written."})
	r.l.SegmentsDeleted("sess-1")
	c.endEvents()
	select {
	case <-tk.eventsDone:
	case <-time.After(testWait):
		t.Fatal("events did not end")
	}
	drainRecord(t, r)
	items, err := store.VoiceItems("sess-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.Kind == "said" {
			t.Fatalf("a deleted run was written: %+v", item)
		}
	}
}

// A held decision tells the voice its answer was not heard even when the
// fragment has no record run: a segment delete of the conversation's own
// recording session, while its exchange still runs, leaves it open until that
// exchange ends, and records nothing it says.
func TestHeldContextAfterSegmentDeletion(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		name := "held_control"
		if deleted {
			name = "own_session_segments_deleted"
		}
		t.Run(name, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			c := r.wake("first question")
			c.barrier(t) // wake returns before the loop has the conversation
			c.toldAtOpen(t)
			c.setPending(1)
			r.l.mu.Lock()
			tk := r.l.ex.talk
			r.l.mu.Unlock()
			r.quiet()
			if deleted {
				r.l.SegmentsDeleted("sess-1")
				r.l.mu.Lock()
				open := r.l.ex != nil && r.l.ex.talk == tk && !tk.closing
				r.l.mu.Unlock()
				if !open {
					t.Fatal("control: the segment delete closed the conversation before its exchange ended")
				}
			}
			c.send(TalkEvent{Kind: Said, Speech: 12, Fragment: "held-fragment", Text: "A late answer."})
			c.send(TalkEvent{Kind: Delivered, Speech: 12, Fragments: []string{"held-fragment"}, Outcome: OutcomeHeld})
			r.l.mu.Lock()
			inRun := tk.fragments["held-fragment"].row != nil
			r.l.mu.Unlock()
			if inRun == deleted {
				t.Fatalf("control: the fragment is in a record run %v, want %v", inRun, !deleted)
			}
			ready := make(chan struct{})
			r.l.mu.Lock()
			tk.ops.push(func() { close(ready) })
			r.l.mu.Unlock()
			select {
			case <-ready:
			case <-time.After(testWait):
				t.Fatal("voice operations not consumed")
			}
			if !slices.Contains(c.contextsNow(), heldAnswerContext) {
				t.Fatal("the voice was not told the late answer was unheard")
			}
		})
	}
}

func pendingSaidRow(t *testing.T, store *storage.SQLiteStore, sessionID string) int64 {
	t.Helper()
	items, err := store.VoiceItems(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range items {
		item := &items[i]
		if item.Kind == "said" {
			if item.Status != storage.VoiceDeliveryPending {
				t.Fatalf("control: said row status %q, want pending", item.Status)
			}
			return item.ID
		}
	}
	t.Fatal("control: no pending said row")
	return 0
}
