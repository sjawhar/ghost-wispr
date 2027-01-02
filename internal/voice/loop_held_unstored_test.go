package voice

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// downStore is the unit's store, whose inserts of a said row fail while down is
// set. failed counts the inserts that failed.
type downStore struct {
	*storage.SQLiteStore
	down   atomic.Bool
	failed atomic.Int32
}

//nolint:gocritic // hugeParam: voice.Recorder passes the item by value
func (s *downStore) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	if item.Kind == "said" && s.down.Load() {
		s.failed.Add(1)
		return 0, false, errors.New("store unavailable")
	}
	return s.SQLiteStore.AddVoiceItem(item)
}

// saidRows are the said rows of sess-1, each with its delivery and whether it
// waits.
func (s *downStore) saidRows(t *testing.T) (rows []string) {
	t.Helper()
	items, err := s.VoiceItems("sess-1")
	if err != nil {
		t.Fatal(err)
	}
	for i := range items {
		if it := &items[i]; it.Kind == "said" {
			rows = append(rows, fmt.Sprintf("%q %s waits %v", it.Text, it.Status, storage.HeldResult(it)))
		}
	}
	return rows
}

// unstored is a late answer that its voice has not decided, and whose insert
// failed twice: at its settle, or, when call, at a wispr_state call, which it
// makes fail. The store is still down when it returns.
func unstored(t *testing.T, keeps, call bool, answer ...string) (r *loopRig, store *downStore, c *fakeTalk, keys []string) {
	t.Helper()
	db, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.CreateSession("sess-1", loopBase.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	store = &downStore{SQLiteStore: db}
	r, _, c = lateAnswerRigWith(t, keeps, func(cfg *LoopConfig, _ *loopRig, _ *heldRecorder) {
		cfg.Recorder, cfg.Tools = store, newWatchedTools(store)
	})
	store.down.Store(true)
	keys = sayUndecided(t, c, 970, answer...)
	c.barrier(t)
	if call {
		askState(t, c, "state")
		eventually(t, "wispr_state answered", func() bool { _, answered := answerTo(c, "state"); return answered })
		if a, _ := answerTo(c, "state"); a.Status == tools.StatusOK {
			t.Errorf("wispr_state said %s while a late answer that waits could not be stored, want an error", a.Output)
		}
	} else {
		r.clock.Advance(loopSaidSettle)
		drainRecord(t, r)
	}
	if n := store.failed.Load(); n < 2 {
		t.Fatalf("control: %d inserts of the late answer failed, want two at least", n)
	}
	if rows := store.saidRows(t); len(rows) != 0 {
		t.Fatalf("control: the record holds %q though the store was down", rows)
	}
	return r, store, c, keys
}

// TestALateAnswerWhoseInsertFailedIsStoredOnceTheStoreIsBack fails if a late
// answer is lost for good when both tries to insert its row failed, whether its
// settle or a wispr_state call made them: once the store takes rows again, the
// next wake tells the voice the answer, and the record holds it once, with the
// decision that came while the store was down. It fails too if such an answer
// waits after the store is back though the room heard it meanwhile, or if
// wispr_state says that nothing waits while the answer is not stored. Its
// control has the store back before anything else happens.
func TestALateAnswerWhoseInsertFailedIsStoredOnceTheStoreIsBack(t *testing.T) {
	runParallel(t)
	const answer = "A late answer."
	row := func(status string, waits bool) []string {
		return []string{fmt.Sprintf("%q %s waits %v", answer, status, waits)}
	}
	for _, tc := range []struct {
		name string
		// while is what happens while the store is down.
		while  func(t *testing.T, r *loopRig, c *fakeTalk, keys []string)
		told   []string
		middle bool
		rows   []string // the said rows once the voice decided
	}{
		{"nothing", nil, []string{answer}, true, row(storage.VoiceDeliveryHeld, true)},
		{"the voice decides that it waits", func(t *testing.T, r *loopRig, c *fakeTalk, keys []string) {
			decide(t, r, c, OutcomeHeld, keys...)
		}, []string{answer}, false, row(storage.VoiceDeliveryHeld, true)},
		{"the voice decides that the room heard it", func(t *testing.T, r *loopRig, c *fakeTalk, keys []string) {
			decide(t, r, c, OutcomeConfirmed, keys...)
		}, nil, false, row("", false)},
		{"its conversation ends", func(t *testing.T, r *loopRig, c *fakeTalk, keys []string) {
			tk := r.talkOf(t, c)
			endUndecided(c, keys...)
			waitFor(t, tk.eventsDone, "the end of the conversation's events")
			waitFor(t, tk.gone, "the end of the conversation")
			drainRecord(t, r)
		}, []string{answer}, true, row(storage.VoiceDeliveryUnknown, true)},
	} {
		for _, keeps := range []bool{true, false} {
			for _, call := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/keeps its session %v/wispr_state %v", tc.name, keeps, call), func(t *testing.T) {
					r, store, c, keys := unstored(t, keeps, call, answer)
					if tc.while != nil {
						tc.while(t, r, c, keys)
					}
					store.down.Store(false)
					var told *wakeTold
					if c.isClosed() || tc.name == "its conversation ends" {
						told = openAnother(t, r, keeps)
					} else {
						told = goAhead(t, r, c, keeps)
					}
					told.is(t, tc.told, tc.middle)
					if tc.while == nil {
						decide(t, r, c, OutcomeHeld, keys...)
					}
					drainRecord(t, r)
					if rows := store.saidRows(t); !slices.Equal(rows, tc.rows) {
						t.Fatalf("the record's said rows are %q, want %q", rows, tc.rows)
					}
				})
			}
		}
	}
}

// TestALateAnswerHeardBeforeItsRowIsStoredDoesNotWait fails if a late answer
// waits once its row is stored though the room heard another conversation say it
// while the store was down. Its control is that conversation saying something
// else.
func TestALateAnswerHeardBeforeItsRowIsStoredDoesNotWait(t *testing.T) {
	runParallel(t)
	const answer = "The bridge reopens on Friday."
	for says, waits := range map[string][]string{
		answer:                         nil,
		"Nothing else happened today.": {answer},
	} {
		t.Run("the room hears "+says, func(t *testing.T) {
			r, store, c, keys := unstored(t, false, false, answer)
			r.voice = newFakeTalkVoice(true)
			next := r.wake("go ahead")
			next.barrier(t)
			r.clock.Advance(10 * time.Millisecond)
			next.say(t, says)
			drainRecord(t, r)
			decide(t, r, c, OutcomeHeld, keys...)
			if rows := store.saidRows(t); slices.ContainsFunc(rows, func(row string) bool { return strings.Contains(row, answer+`" d`) }) {
				t.Fatalf("control: the late answer has a row while the store is down: %q", rows)
			}
			store.down.Store(false)
			r.quiet()
			goAhead(t, r, next, true).is(t, waits, waits != nil) // no wake told a voice of its middle yet
		})
	}
}

// TestAWakeThatCannotStoreALateAnswerDoesNotSayNoneWaits fails if a wake tells
// the voice that no result waits while a late answer could not be stored, if a
// session does not open for it, or if the wake after the store is back does not
// tell the voice that answer, and that it may have been in the middle of it. It
// fails too if the first wake writes a line of how many results are held, which
// would leave that answer out, or if the second writes none.
func TestAWakeThatCannotStoreALateAnswerDoesNotSayNoneWaits(t *testing.T) {
	runParallel(t)
	const answer = "A late answer."
	t.Run("the voice keeps its session", func(t *testing.T) {
		r, store, c, _ := unstored(t, true, false, answer)
		before := len(c.contextsNow())
		r.hear("Wispr, go ahead", true)
		eventually(t, "the wake", r.exchangeOpen)
		r.opsDone(t, c)
		if told := slices.DeleteFunc(c.contextsNow()[before:], func(s string) bool { return s == heldAnswerContext }); len(told) != 0 {
			t.Fatalf("the wake told the voice %q while the late answer was not stored", told)
		}
		store.down.Store(false)
		c.setPending(0)
		r.quiet()
		eventually(t, "the end of the exchange", func() bool { return !r.exchangeOpen() })
		goAhead(t, r, c, true).is(t, []string{answer}, true)
	})
	for _, stored := range [][]string{nil, {"Build 3 is green."}} {
		t.Run(fmt.Sprintf("the wake opens a session, %d results stored", len(stored)), func(t *testing.T) {
			r, store, c, keys := unstored(t, false, false, answer)
			for _, text := range stored {
				if _, _, err := store.AddVoiceItem(storage.VoiceItem{SessionID: "sess-1", Kind: "reply", Held: true, Text: text, At: loopBase}); err != nil {
					t.Fatal(err)
				}
			}
			tk := r.talkOf(t, c)
			endUndecided(c, keys...)
			waitFor(t, tk.gone, "the end of the conversation")
			before := len(wakeToldLines(r))
			openAnother(t, r, false).is(t, stored, false)
			store.down.Store(false)
			r.quiet()
			eventually(t, "the end of the exchange", func() bool { return !r.exchangeOpen() })
			if lines := wakeToldLines(r)[before:]; len(lines) != 0 {
				t.Errorf("the wake wrote %q while the late answer was not stored, want no line of what is held", lines)
			}
			before = len(wakeToldLines(r))
			goAhead(t, r, nil, false).is(t, append(slices.Clone(stored), answer), true)
			r.quiet()
			eventually(t, "the end of the next exchange", func() bool { return !r.exchangeOpen() })
			want := []string{fmt.Sprintf("sess-1: [voice %s text held held %d]", r.voice.engine, len(stored)+1)}
			if lines := wakeToldLines(r)[before:]; !slices.Equal(lines, want) {
				t.Errorf("the wake after the store was back wrote %q, want %q", lines, want)
			}
		})
	}
}

// TestADeletedLateAnswerWhoseInsertFailedStaysAbsent fails if a late answer that
// could not be stored is stored after its words were deleted: the store erased
// their span, or the recorder session was deleted. Its control deletes nothing,
// and the answer is stored.
func TestADeletedLateAnswerWhoseInsertFailedStaysAbsent(t *testing.T) {
	runParallel(t)
	const answer = "A late answer."
	for _, tc := range []struct {
		name   string
		delete func(t *testing.T, r *loopRig, store *downStore)
		stored bool
	}{
		{"nothing is deleted", func(*testing.T, *loopRig, *downStore) {}, true},
		{"the store erased its span", func(t *testing.T, _ *loopRig, store *downStore) {
			eraseHeardIn(t, store.SQLiteStore, loopBase.Add(-time.Minute), loopBase.Add(time.Minute))
		}, false},
		{"its meeting is deleted", func(_ *testing.T, r *loopRig, _ *downStore) {
			r.l.SessionsDeleted([]string{"sess-1"})
			r.startSession("sess-2") // a deleted meeting takes no wake
		}, false},
	} {
		for _, gone := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/its conversation is gone %v", tc.name, gone), func(t *testing.T) {
				r, store, c, keys := unstored(t, false, false, answer)
				if gone {
					tk := r.talkOf(t, c)
					endUndecided(c, keys...)
					waitFor(t, tk.gone, "the end of the conversation")
				}
				drainRecord(t, r)
				tc.delete(t, r, store)
				drainRecord(t, r)
				store.down.Store(false)
				told := openAnother(t, r, true)
				if !gone {
					endUndecided(c, keys...)
				}
				r.clock.Advance(loopSaidSettle)
				drainRecord(t, r)
				rows := store.saidRows(t)
				if tc.stored {
					if len(rows) != 1 || len(told.results) != 1 {
						t.Fatalf("control: the record's said rows are %q and the wake told %q, want the late answer in each", rows, told.results)
					}
					return
				}
				if len(rows) != 0 || len(told.results) != 0 {
					t.Fatalf("the record's said rows are %q and the wake told %q, want none of deleted words", rows, told.results)
				}
			})
		}
	}
}

// storeNow brings store back and has the loop store what it is owed.
func storeNow(t *testing.T, r *loopRig, store *downStore) {
	t.Helper()
	store.down.Store(false)
	r.l.mu.Lock()
	r.l.effects.push(r.l.storeOwed)
	r.l.mu.Unlock()
	drainRecord(t, r)
}

// TestADeletedLineKeepsBothPartsOfAnAnswer fails if a line deleted elsewhere in
// the meeting takes a part of an answer that was decided just before, so that no
// settle wrote it: the start that the room heard stays in the record, and the end
// that it did not hear waits.
func TestADeletedLineKeepsBothPartsOfAnAnswer(t *testing.T) {
	runParallel(t)
	const heard, waits = "The bridge is up.", " It ships on Friday."
	for _, stored := range []bool{true, false} {
		t.Run(fmt.Sprintf("the answer has its row %v", stored), func(t *testing.T) {
			r, store, c, keys := unstored(t, false, false, heard, waits)
			if stored {
				storeNow(t, r, store)
			}
			for i, outcome := range []Outcome{OutcomeConfirmed, OutcomeHeld} {
				if !c.send(TalkEvent{Kind: Delivered, Fragments: keys[i : i+1], Outcome: outcome}) {
					t.Fatalf("the loop did not take the decision on %q", keys[i])
				}
			}
			eraseHeardIn(t, store.SQLiteStore, loopBase.Add(-50*time.Minute), loopBase.Add(-49*time.Minute))
			r.l.SegmentsDeleted("sess-1", storeErasures(t, store.SQLiteStore))
			drainRecord(t, r)
			store.down.Store(false)
			openAnother(t, r, true).is(t, []string{strings.TrimSpace(waits)}, false)
			drainRecord(t, r)
			rows := store.saidRows(t)
			slices.Sort(rows) // the test clock gives both parts one time, so their order in the record is open
			want := []string{fmt.Sprintf("%q %s waits true", waits, storage.VoiceDeliveryHeld), fmt.Sprintf("%q  waits false", heard)}
			if !slices.Equal(rows, want) {
				t.Fatalf("the record's said rows are %q, want %q", rows, want)
			}
		})
	}
}

// TestADeletedLineTakesAnUnstoredAnswerAsAStoredOne fails if a line deleted from
// the meeting of a late answer whose row could not be stored does to it what it
// does not do to one that has its row, which is each case's control: an answer
// decided to wait waits on, also when no write of the decision came before the
// deletion; one that is still undecided waits on, undecided while its
// conversation goes on (a line deleted elsewhere closes no conversation), and as
// one does that its conversation left undecided once it ends; and one that was
// heard with the deleted line is gone.
func TestADeletedLineTakesAnUnstoredAnswerAsAStoredOne(t *testing.T) {
	runParallel(t)
	const answer = "A late answer."
	row := func(status string, waits bool) []string {
		return []string{fmt.Sprintf("%q %s waits %v", answer, status, waits)}
	}
	for _, tc := range []struct {
		name   string
		before func(t *testing.T, r *loopRig, c *fakeTalk, keys []string)
		told   []string
		rows   []string
		open   bool // its conversation goes on after a line deleted elsewhere, and decides the answer as it ends
	}{
		{"decided to wait", func(t *testing.T, r *loopRig, c *fakeTalk, keys []string) {
			decide(t, r, c, OutcomeHeld, keys...)
		}, []string{answer}, row(storage.VoiceDeliveryHeld, true), false},
		{"decided to wait just before", func(t *testing.T, _ *loopRig, c *fakeTalk, keys []string) {
			if !c.send(TalkEvent{Kind: Delivered, Fragments: keys, Outcome: OutcomeHeld}) {
				t.Fatal("the loop did not take the decision")
			}
		}, []string{answer}, row(storage.VoiceDeliveryHeld, true), false},
		{"left undecided by its conversation", func(t *testing.T, r *loopRig, c *fakeTalk, keys []string) {
			tk := r.talkOf(t, c)
			endUndecided(c, keys...)
			waitFor(t, tk.gone, "the end of the conversation")
			drainRecord(t, r)
		}, []string{answer}, row(storage.VoiceDeliveryUnknown, true), false},
		{"still undecided", func(*testing.T, *loopRig, *fakeTalk, []string) {}, []string{answer}, row(storage.VoiceDeliveryUnknown, true), true},
	} {
		for _, stored := range []bool{true, false} {
			for _, heardWith := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/it has its row %v/the line was heard with it %v", tc.name, stored, heardWith), func(t *testing.T) {
					r, store, c, keys := unstored(t, false, false, answer)
					if stored {
						storeNow(t, r, store)
					}
					tc.before(t, r, c, keys)
					var tk *talk
					if tc.open {
						tk = r.talkOf(t, c)
					}
					if rows := store.saidRows(t); len(rows) != 0 != stored {
						t.Fatalf("control: the record holds %q before the deletion", rows)
					}
					from, to := loopBase.Add(-50*time.Minute), loopBase.Add(-49*time.Minute)
					told, want := tc.told, tc.rows
					if heardWith {
						// The deleted line runs up to the delete: the next wake is
						// said after it.
						from, to = loopBase.Add(-time.Minute), r.clock.Now()
						told, want = nil, nil
					}
					eraseHeardIn(t, store.SQLiteStore, from, to)
					r.l.SegmentsDeleted("sess-1", storeErasures(t, store.SQLiteStore))
					r.clock.Advance(2 * time.Second) // past the erased span's slack
					drainRecord(t, r)
					store.down.Store(false)
					if next := openAnother(t, r, true); !slices.Equal(next.results, told) {
						t.Fatalf("the wake told the voice the results %q, want %q", next.results, told)
					}
					drainRecord(t, r)
					if tc.open && !heardWith {
						if rows, pending := store.saidRows(t), row(storage.VoiceDeliveryPending, true); !slices.Equal(rows, pending) {
							t.Fatalf("the record's said rows are %q while the conversation goes on, want %q", rows, pending)
						}
						endUndecided(c, keys...)
						waitFor(t, tk.gone, "the end of the conversation")
						drainRecord(t, r)
					}
					if rows := store.saidRows(t); !slices.Equal(rows, want) {
						t.Fatalf("the record's said rows are %q, want %q", rows, want)
					}
				})
			}
		}
	}
}
