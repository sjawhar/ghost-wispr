package voice

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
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
// fragment has no record run: a deletion in another recording session cleared
// this conversation's heard span without closing it.
func TestHeldContextAfterOtherSessionDeletion(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		name := "held_control"
		if deleted {
			name = "unrelated_session_deleted"
		}
		t.Run(name, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			c := r.wake("first question")
			c.setPending(1)
			r.l.mu.Lock()
			tk := r.l.ex.talk
			r.l.mu.Unlock()
			r.quiet()
			if deleted {
				r.l.SegmentsDeleted("sess-0")
			}
			c.send(TalkEvent{Kind: Said, Speech: 12, Fragment: "held-fragment", Text: "A late answer."})
			c.send(TalkEvent{Kind: Delivered, Speech: 12, Fragments: []string{"held-fragment"}, Outcome: OutcomeHeld})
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

// TestALateAnswerWithNoRowIsToldUnheard fails if a wake tells the voice that
// the room heard everything while a late answer that the record lacks is
// undecided, or if the voice is not told, at its decision, that the room has not
// heard it: a wake names what it reads in the record. The record lacks
// the answer when another session was deleted, and when the unit has no recorder
// session. Its control is an answer with a row: the wake names it, and the
// decision tells the voice nothing more.
func TestALateAnswerWithNoRowIsToldUnheard(t *testing.T) {
	runParallel(t)
	const late = "A late answer."
	for _, tc := range []struct {
		name    string
		session bool
		deleted bool
		row     bool
	}{
		{"another session deleted", true, true, false},
		{"no recorder session", false, false, false},
		{"control: it has a row", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, c := lateAnswerRig(t, true, func(r *loopRig) {
				if !tc.session {
					r.session, r.starts = "", map[uint64]string{}
				}
			})
			if tc.deleted {
				r.l.SegmentsDeleted("sess-0")
			}
			keys := sayUndecided(t, c, 713, late)
			from := len(c.contextsNow())
			if told := goAhead(t, r, c, true); tc.row {
				told.is(t, []string{late}, true, true)
			} else {
				told.is(t, nil, false, false)
			}
			decide(t, r, c, OutcomeHeld, keys...)
			c.setPending(0)
			r.quiet()
			goAhead(t, r, c, true) // told after whatever the decision told it
			if told := slices.Contains(c.contextsNow()[from:], heldAnswerContext); told == tc.row {
				t.Fatalf("the decision told the voice %q: %v, want %v; it was told %q", heldAnswerContext, told, !tc.row, c.contextsNow()[from:])
			}
		})
	}
}

// TestAWakeWaitsForWhatAnEndedVoiceLeft fails if a wake with no recorder session
// tells the next voice that the room heard everything, when a conversation that
// ended before said words that the room is not known to have heard. The loop
// notes those in the write queue, so the telling has to wait for that queue,
// which the test holds still. Its control is an answer that the room heard.
func TestAWakeWaitsForWhatAnEndedVoiceLeft(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name    string
		outcome Outcome
	}{{"left unknown", OutcomeUnknown}, {"control: heard", OutcomeConfirmed}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, _, c := lateAnswerRig(t, true, func(r *loopRig) {
					r.syncJournal = true // the bubble has to end
					r.session, r.starts = "", map[uint64]string{}
				})
				keys := sayUndecided(t, c, 727, "A late answer.")
				letGo := make(chan struct{})
				r.l.effects.push(func() { <-letGo })
				c.send(TalkEvent{Kind: Delivered, Fragments: keys, Outcome: tc.outcome, AtClose: true})
				c.endEvents()
				synctest.Wait()
				if !r.noTalks() {
					t.Fatal("control: the ended conversation is not gone")
				}
				r.voice = newFakeTalkVoice(true)
				told := &wakeTold{by: r.wake("go ahead")}
				synctest.Wait() // the telling waits for the queue, or has come too early
				close(letGo)
				synctest.Wait()
				told.by.toldAtOpen(t)
				told.text = told.by.contextsNow()[0]
				told.read()
				told.is(t, nil, false, tc.outcome == OutcomeConfirmed)
			})
		})
	}
}

// TestNoLaterVoiceIsToldTheRoomHeardAnAnswerItMissed fails if a voice that keeps
// its session is told that the room heard everything, when the room is not known
// to have heard a late answer that the record lacks and that another
// conversation of the recorder session said: one that closes, or one that is
// gone. Its controls are an answer with a row, which the voice is told each
// time, and the voice of the next recorder session, which is told nothing of it.
func TestNoLaterVoiceIsToldTheRoomHeardAnAnswerItMissed(t *testing.T) {
	runParallel(t)
	const late = "A late answer."
	for _, lack := range []string{"another session deleted", "no recorder session", "its write failed", "control: it has a row"} {
		for _, path := range []string{
			"a change of voice", "two changes of voice", "a change from a voice that opens a session per exchange",
			"the vendor ended the session", "control: the next recorder session", "control: a new recorder session at the wake",
		} {
			t.Run(lack+", "+path, func(t *testing.T) {
				keeps := path != "a change from a voice that opens a session per exchange"
				r, rec, c := lateAnswerRig(t, keeps, func(r *loopRig) {
					r.voice.lingers = keeps
					if lack == "no recorder session" {
						r.session, r.starts = "", map[uint64]string{}
					}
				})
				switch lack {
				case "another session deleted":
					r.l.SegmentsDeleted("sess-0")
				case "its write failed":
					rec.mu2.Lock()
					rec.fail = true
					rec.mu2.Unlock()
				}
				keys := sayUndecided(t, c, 713, late)
				var told *wakeTold
				switch path {
				case "a change of voice", "two changes of voice":
					told = changeVoice(t, r, c, true, keys...)
				case "control: a new recorder session at the wake":
					r.setSession("sess-2")
					told = changeVoice(t, r, c, true, keys...)
				case "a change from a voice that opens a session per exchange":
					told = openAnother(t, r, true)
				default:
					endUndecided(c, keys...)
					eventually(t, "the ended conversation gone", r.noTalks)
					drainRecord(t, r)
					if path == "control: the next recorder session" {
						r.setSession("sess-2")
					}
					told = openAnother(t, r, true)
				}
				r.l.mu.Lock()
				noted := len(r.l.wakeNotes)
				r.l.mu.Unlock()
				if path == "control: the next recorder session" && noted > 1 {
					t.Errorf("the loop keeps notes for the next wake of %d recorder sessions, want this one's alone", noted)
				}
				row := lack == "control: it has a row"
				check := func(told *wakeTold, undecided bool) { // at the wake
					t.Helper()
					switch {
					case strings.HasPrefix(path, "control"):
						told.is(t, nil, false, true)
					case !row:
						told.is(t, nil, false, false)
					default:
						told.is(t, []string{late}, undecided, true)
					}
				}
				check(told, true)
				if path == "two changes of voice" {
					r.quiet()
					told = changeVoice(t, r, told.by, true)
					check(told, false)
				}
				r.quiet()
				check(goAhead(t, r, told.by, true), path == "a change from a voice that opens a session per exchange")
			})
		}
	}
}
