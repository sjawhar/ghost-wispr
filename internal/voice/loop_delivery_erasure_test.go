package voice

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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

// A held decision tells the voice its answer was not heard, also after a line
// of another recording session was deleted: that leaves this conversation open.
func TestHeldContextAfterOtherSessionDeletion(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		name := "held_control"
		if deleted {
			name = "unrelated_session_deleted"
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

// TestALateAnswerWithNoRowIsToldUnheard fails if the voice is not told, at its
// decision, that the room has not heard a late answer that the record lacks: a
// wake names only what it reads in the record. The record lacks the answer when
// the unit has no recorder session. Its controls are an answer with a row, also
// after a line of another session was deleted: the wake names it, and the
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
		{"no recorder session", false, false, false},
		{"control: it has a row", true, false, true},
		{"control: another session's line was deleted before it", true, true, true},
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
				told.is(t, []string{late}, true)
			} else {
				told.is(t, nil, false)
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

// TestALateAnswerWaitsAfterADeletionElsewhere fails if a deleted line that is not
// the answer's own loses a late answer that the voice has not decided. A line of
// another recording session leaves its conversation alone: the voice goes on with
// the answer, and once it decides that this waits, the next wake tells all of it,
// what it said after the deletion too. A line of its own session ends the
// conversation, and the answer waits in the record: the next wake tells it, and
// with no wake it is still a held result when the meeting ends. The control
// deletes nothing.
//
// When the late answer says an agent's held message and the meeting then ends
// with no wake, the words decided held never played, so each way a meeting ends
// owes that agent its notice, after a deletion in another meeting too. Its
// control is the same answer decided unknown: its words may have played, so the
// end owes no notice.
func TestALateAnswerWaitsAfterADeletionElsewhere(t *testing.T) {
	runParallel(t)
	const late, after = "Kestrel lands Friday.", " Osprey lands Monday."
	for _, keeps := range []bool{true, false} {
		for _, deleted := range []string{"", "sess-0", "sess-1"} {
			t.Run(fmt.Sprintf("keeps its session %v, deleted %q", keeps, deleted), func(t *testing.T) {
				r, rec, c := lateAnswerRig(t, keeps)
				keys := sayUndecided(t, c, 713, late)
				if deleted != "" {
					r.l.SegmentsDeleted(deleted)
				}
				if deleted == "sess-1" {
					drainRecord(t, r)
					if waits := storage.HeldResultTexts(rec.rows("said")); !slices.Equal(waits, []string{late}) {
						t.Fatalf("the held results after the deletion are %q, want %q", waits, late)
					}
					openAnother(t, r, keeps).is(t, []string{late}, false)
					return
				}
				if !c.send(TalkEvent{Kind: Said, Speech: 713, Fragment: "after", Text: after}) {
					t.Fatalf("the loop did not take %q", after)
				}
				decide(t, r, c, OutcomeHeld, append(keys, "after")...)
				c.setPending(0)
				r.quiet()
				if !keeps {
					c = nil
				}
				goAhead(t, r, c, keeps).is(t, []string{late + after}, false)
			})
		}
		for _, how := range midSpeechEnds {
			for _, deleted := range []string{"", "sess-0"} {
				for _, outcome := range []Outcome{OutcomeHeld, OutcomeUnknown} {
					name := fmt.Sprintf("keeps its session %v, deleted %q, the answer says a message, decided %s, no wake, %s", keeps, deleted, deliveryStatus(outcome), how)
					t.Run(name, func(t *testing.T) {
						m := lateAnswerOnStore(t, keeps)
						m.deliver("evt-1", "agent-1", late)
						m.r.clock.Advance(time.Second)
						keys := sayUndecided(t, m.c, 713, late)
						if deleted != "" {
							m.r.l.SegmentsDeleted(deleted)
						}
						decide(t, m.r, m.c, outcome, keys...)
						m.c.setPending(0)
						m.r.quiet()
						owed, record := m.end(how)
						var want []string
						if outcome == OutcomeHeld {
							want = []string{"agent-1"}
						}
						if !slices.Equal(owed, want) {
							t.Errorf("the store owes notices to %q, want %q; the record holds %q", owed, want, record)
						}
					})
				}
			}
		}
	}
}

// lateAnswerOnStore is lateAnswerRig on a real store that records meeting
// sess-1, so that the meeting's end queues the notices it owes.
func lateAnswerOnStore(t *testing.T, keeps bool) *midSpeech {
	t.Helper()
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	r, _, c := lateAnswerRigWith(t, keeps, func(cfg *LoopConfig, _ *loopRig, _ *heldRecorder) { cfg.Recorder = store })
	return &midSpeech{t: t, store: store, r: r, c: c, started: make(map[uint64]bool)}
}

// holdQueue holds the loop's write queue still, behind what is in it, until
// release.
func holdQueue(r *loopRig) (release func()) {
	letGo := make(chan struct{})
	r.l.effects.push(func() { <-letGo })
	return sync.OnceFunc(func() { close(letGo) })
}

// splitRecorder is heldRecorder that stops, while it is armed, at the write of a
// new row with text, until letGo closes or for 1 s of the bubble's clock. A read
// of the record waits until that write is reached, for up to 1 s of the bubble's
// clock, so that a read outside the write queue sees the record between the two
// writes. A read in the queue comes before that write, or after it.
type splitRecorder struct {
	*heldRecorder
	text           string
	armed          atomic.Bool
	reached, letGo chan struct{}
}

//nolint:gocritic // hugeParam: the Recorder interface takes VoiceItem by value.
func (s *splitRecorder) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	if item.Text == s.text && s.armed.CompareAndSwap(true, false) {
		close(s.reached)
		select {
		case <-s.letGo:
		case <-time.After(time.Second):
		}
	}
	return s.heldRecorder.AddVoiceItem(item)
}

func (s *splitRecorder) VoiceItems(sessionID string) ([]storage.VoiceItem, error) {
	if s.armed.Load() {
		select {
		case <-s.reached:
		case <-time.After(time.Second):
		}
	}
	return s.heldRecorder.VoiceItems(sessionID)
}

// TestAWakeTellsARowWholeThatADecisionSplits fails if a voice is told a part of a
// late answer, because the unit read its record between the two writes of a
// decision that came after the wake: the row of "Posted XYZ" becomes "Posted",
// and " XYZ" gets a row of its own. The voice is told in the session it has open,
// or in the seed of a new one. Its controls are the same wakes with no decision.
func TestAWakeTellsARowWholeThatADecisionSplits(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name         string
		open, splits bool
	}{
		{"a session open already", true, true},
		{"a new session", false, true},
		{"control: no decision, a session open already", true, false},
		{"control: no decision, a new session", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rec := &splitRecorder{text: " XYZ", reached: make(chan struct{}), letGo: make(chan struct{})}
				r, _, c := lateAnswerRigOver(t, tc.open, func(held *heldRecorder) Recorder {
					rec.heldRecorder = held
					return rec
				}, func(r *loopRig) { r.syncJournal = true }) // the bubble has to end
				letGo := sync.OnceFunc(func() { close(rec.letGo) })
				defer letGo()
				keys := sayUndecided(t, c, 729, "Posted", " XYZ")
				from := len(c.contextsNow())
				if !tc.open {
					r.voice = newFakeTalkVoice(false)
				}
				release := holdQueue(r)
				defer release()
				r.hear("Wispr, go ahead", true)
				synctest.Wait() // the wake is taken, and the read of the record waits
				if tc.splits {
					if !c.send(TalkEvent{Kind: Delivered, Fragments: keys[1:], Outcome: OutcomeUnknown}) {
						t.Fatal("control: the loop did not take the decision")
					}
					rec.armed.Store(true)
				}
				r.clock.Advance(loopSaidSettle) // the two writes are queued
				release()
				time.Sleep(2 * time.Second) // of the bubble's clock: past a read that waits
				synctest.Wait()
				if tc.splits {
					select {
					case <-rec.reached:
					default:
						t.Fatal("control: the decision did not split the row")
					}
				}
				told := &wakeTold{by: c}
				if tc.open {
					texts := c.contextsNow()[from:]
					if len(texts) == 0 {
						t.Fatal("the wake told the voice nothing")
					}
					told.text = texts[0]
					told.read(t)
				} else {
					told.by = r.waitOpen()
					for _, result := range told.by.start.Seed.Held {
						told.results = append(told.results, result.Text)
					}
					told.unfinished = told.by.start.Unfinished
				}
				told.is(t, []string{"Posted XYZ"}, true)
			})
		})
	}
}

// TestTheNextRecorderSessionIsToldNothingOfTheLast fails if the voice of the
// next recorder session is told a late answer that a conversation of the last
// one left undecided, or if the loop keeps the last one's notes for the next
// wake. The session changes once that conversation is gone, or at the wake
// that closes it. Its control is a voice of the same recorder session, which is
// told the answer.
func TestTheNextRecorderSessionIsToldNothingOfTheLast(t *testing.T) {
	runParallel(t)
	const late = "A late answer."
	for _, path := range []string{"the session changes once the conversation is gone", "the session changes at the wake", "control: the same session"} {
		t.Run(path, func(t *testing.T) {
			r, _, c := lateAnswerRig(t, true, func(r *loopRig) { r.voice.lingers = true })
			keys := sayUndecided(t, c, 713, late)
			var told *wakeTold
			if path == "the session changes at the wake" {
				r.setSession("sess-2")
				told = changeVoice(t, r, c, true, keys...)
			} else {
				endUndecided(c, keys...)
				eventually(t, "the ended conversation gone", r.noTalks)
				drainRecord(t, r)
				if path != "control: the same session" {
					r.setSession("sess-2")
				}
				told = openAnother(t, r, true)
			}
			r.l.mu.Lock()
			noted := 0 // recorder sessions whose notes of cut words the loop keeps
			for _, notes := range r.l.cutNotes {
				if len(notes) > 0 {
					noted++
				}
			}
			r.l.mu.Unlock()
			if path == "the session changes once the conversation is gone" && noted > 0 {
				t.Errorf("the loop keeps notes for the next wake of %d recorder sessions, want none: only the last one cut words", noted)
			}
			if path == "control: the same session" {
				told.is(t, []string{late}, true)
			} else {
				told.is(t, nil, false)
			}
		})
	}
}

// holdOps holds the operation queue of c's conversation still, behind what is in
// it, until release: a wake's telling waits behind it.
func holdOps(t *testing.T, r *loopRig, c *fakeTalk) (release func()) {
	t.Helper()
	letGo := make(chan struct{})
	r.talkOf(t, c).ops.push(func() { <-letGo })
	return sync.OnceFunc(func() { close(letGo) })
}

// writeFailRecorder is heldRecorder whose writes of a said row's text fail while
// failText is set, and whose next failDecisions delivery writes fail: as the
// store is down, or, while eraseDecisions is set, as for a span that was erased.
// failed counts the writes that failed.
type writeFailRecorder struct {
	*heldRecorder
	failText       atomic.Bool
	failDecisions  atomic.Int32
	eraseDecisions atomic.Bool
	failed         atomic.Int32
}

func (s *writeFailRecorder) SetVoiceItemText(id int64, text string) error {
	if s.failText.Load() {
		s.failed.Add(1)
		return errors.New("store unavailable")
	}
	return s.heldRecorder.SetVoiceItemText(id, text)
}

func (s *writeFailRecorder) SetVoiceDelivery(id int64, text, status string, held bool, exchange int, speech uint64, from, to time.Time) (bool, error) {
	if s.failDecisions.Add(-1) >= 0 {
		s.failed.Add(1)
		if s.eraseDecisions.Load() {
			return false, storage.ErrVoiceItemErased
		}
		return false, errors.New("store unavailable")
	}
	return s.heldRecorder.SetVoiceDelivery(id, text, status, held, exchange, speech, from, to)
}

// TestATextWriteThatFailedIsWrittenAgainOrToldUnheard fails if a wake tells the
// voice part of a late answer because the write of its row's new text failed
// twice, though the store is back before the wake: the unit writes the text
// again before it reads the record. It also fails if the voice is not told, at
// the answer's decision, that the room has not heard it, when the wake told
// only the words that the record holds: the store is still down at the
// telling, or the write that tries the text again fails and the decision's
// write is queued after the read. Its control is the text stored: the wake
// tells the whole answer, and the decision tells the voice nothing more.
func TestATextWriteThatFailedIsWrittenAgainOrToldUnheard(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name        string
		fail, back  bool // the text writes fail; the store is back before the wake
		readWaits   bool // the decision comes while the read waits behind the wake's failed write
		results     []string
		toldUnheard bool // the decision tells the voice that the room has not heard the answer
	}{
		{name: "the store is back before the wake", fail: true, back: true, results: []string{"Posted XYZ"}},
		{name: "the store is still down at the telling", fail: true, results: []string{"Posted"}, toldUnheard: true},
		{name: "the decision's write comes after the read", fail: true, readWaits: true, results: []string{"Posted"}, toldUnheard: true},
		{name: "control: the text write is stored", results: []string{"Posted XYZ"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rec := &writeFailRecorder{}
				r, _, c := lateAnswerRigOver(t, true, func(h *heldRecorder) Recorder {
					rec.heldRecorder = h
					return rec
				}, func(r *loopRig) { r.syncJournal = true }) // the bubble has to end
				keys := sayUndecided(t, c, 731, "Posted")
				r.clock.Advance(loopSaidSettle) // the row of "Posted" is written
				synctest.Wait()
				send := func(ev TalkEvent) {
					t.Helper()
					if !c.send(ev) {
						t.Fatalf("control: the loop did not take %+v", ev)
					}
				}
				decide := func() {
					t.Helper()
					send(TalkEvent{Kind: Delivered, Fragments: keys, Outcome: OutcomeHeld})
					r.clock.Advance(loopSaidSettle)
					synctest.Wait()
				}
				rec.failText.Store(tc.fail)
				send(TalkEvent{Kind: Said, Speech: 731, Fragment: "more", Text: " XYZ"}) // it joins the row of "Posted"
				keys = append(keys, "more")
				r.clock.Advance(loopSaidSettle) // the row's new text is written, or fails
				synctest.Wait()
				if tc.fail && rec.failed.Load() == 0 {
					t.Fatal("control: no write of the row's text failed")
				}
				if tc.back {
					rec.failText.Store(false)
				}
				release := holdOps(t, r, c)
				defer release()
				wakeWrites := func() {}
				if tc.readWaits {
					wakeWrites = holdQueue(r) // the wake's write of the text waits behind it
					defer wakeWrites()
				}
				from := len(c.contextsNow())
				r.hear("Wispr, go ahead", true)
				synctest.Wait() // the wake's writes are queued, and the telling waits
				if tc.readWaits {
					read := holdQueue(r) // the telling's read waits behind it
					defer read()
					release()
					synctest.Wait() // the telling queued its read
					wakeWrites()
					synctest.Wait() // the wake's write of the text failed
					decide()        // its write is queued after the read
					rec.failText.Store(false)
					read()
				} else {
					release()
				}
				synctest.Wait()
				texts := slices.DeleteFunc(slices.Clone(c.contextsNow()[from:]), func(s string) bool { return s == heldAnswerContext })
				if len(texts) != 1 {
					t.Fatalf("the wake told the voice %q, want one context", texts)
				}
				told := &wakeTold{by: c, text: texts[0]}
				told.read(t)
				told.is(t, tc.results, true)
				if !tc.readWaits {
					from = len(c.contextsNow())
					decide()
				}
				if got := slices.Contains(c.contextsNow()[from:], heldAnswerContext); got != tc.toldUnheard {
					t.Fatalf("the decision told the voice %q: %v, want %v; it was told %q", heldAnswerContext, got, tc.toldUnheard, c.contextsNow()[from:])
				}
			})
		})
	}
}

// TestADecisionDoesNotTellAgainWhatARowOfMoreWordsTold fails if a decision
// tells the voice that the room has not heard words that a wake told it, when
// the row that the wake read holds more than those words' run: the space before
// them, which is a run of its own and has no row, or words that another
// decision takes out of the run while the read waits. In each control, the row
// holds what the run holds as the wake reads it.
func TestADecisionDoesNotTellAgainWhatARowOfMoreWordsTold(t *testing.T) {
	runParallel(t)
	type decision struct {
		piece   int
		outcome Outcome
	}
	spaced := []string{"Posted", " ", "XYZ"}
	split := []decision{{0, OutcomeHeld}, {1, OutcomeConfirmed}}
	for _, tc := range []struct {
		name                      string
		pieces                    []string
		before, duringRead, after []decision // around the wake's read of the record
		result                    string
	}{
		{name: "the space before them is a run of its own", pieces: spaced,
			before: []decision{{0, OutcomeConfirmed}, {1, OutcomeUnknown}}, after: []decision{{2, OutcomeHeld}}, result: "XYZ"},
		{name: "control: the space is in their run", pieces: spaced,
			before: []decision{{0, OutcomeConfirmed}}, after: []decision{{2, OutcomeHeld}}, result: "XYZ"},
		{name: "a decision splits the run while the read waits", pieces: []string{"Posted", " XYZ"},
			duringRead: split, result: "Posted XYZ"},
		{name: "control: the decision comes after the telling", pieces: []string{"Posted", " XYZ"},
			after: split, result: "Posted XYZ"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, rec, c := lateAnswerRig(t, true, func(r *loopRig) { r.syncJournal = true })
				keys := sayUndecided(t, c, 753, tc.pieces...)
				decideAll := func(decisions []decision) {
					t.Helper()
					for _, d := range decisions {
						if !c.send(TalkEvent{Kind: Delivered, Fragments: []string{keys[d.piece]}, Outcome: d.outcome}) {
							t.Fatalf("the loop did not take the decision on %q", tc.pieces[d.piece])
						}
					}
					r.clock.Advance(loopSaidSettle)
					synctest.Wait() // the rows are written, or queued behind what holds the queue
				}
				decideAll(tc.before)
				if last := rec.all()[len(rec.all())-1].Text; strings.TrimSpace(last) != tc.result {
					t.Fatalf("control: the last row holds %q, want %q", last, tc.result)
				}
				read := holdQueue(r)
				defer read()
				from := len(c.contextsNow())
				r.hear("Wispr, go ahead", true)
				synctest.Wait() // the telling queued its read
				if len(tc.duringRead) > 0 {
					decideAll(tc.duringRead)
				}
				read()
				synctest.Wait()
				if len(tc.after) > 0 {
					decideAll(tc.after)
				}
				texts := slices.Clone(c.contextsNow()[from:])
				if len(texts) != 1 {
					t.Fatalf("the voice was told %q, want the wake's one text", texts)
				}
				told := &wakeTold{by: c, text: texts[0]}
				told.read(t)
				told.is(t, []string{tc.result}, true)
			})
		})
	}
}

// TestADecisionWhoseWriteFailsStaysAHeldResult fails if a late answer stops
// waiting because the write of its decision that it waits failed twice: the
// write that then marks it unknown has to keep it a held result, with the answer
// sound and LED 2 of one, and the next wake tells it. The decision comes before
// the wake, or after it as the telling waits, or after a wake that cut the
// answer's first word, when its last word came late in the next exchange and
// joined the answer's row. Its controls are the decision stored, and two that do
// not wait: a decision that the room heard it, and one whose span was erased.
func TestADecisionWhoseWriteFailsStaysAHeldResult(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name       string
		outcome    Outcome
		failures   int32 // the delivery writes that fail
		erased     bool  // they fail as for an erased span
		afterWake  bool  // the decision comes after the wake, as the telling waits
		joins      bool  // "Z" comes late after a wake that cut "Posted XY", and joins its row
		results    []string
		unfinished bool
	}{
		{name: "decided held before the wake", outcome: OutcomeHeld, failures: 2, results: []string{"Posted XYZ"}},
		{name: "decided held after the wake", outcome: OutcomeHeld, failures: 2, afterWake: true, results: []string{"Posted XYZ"}, unfinished: true},
		{name: "decided held once the end of a word joined the answer after a wake", outcome: OutcomeHeld, failures: 2, joins: true, results: []string{"Posted XYZ"}},
		{name: "control: the decision is stored", outcome: OutcomeHeld, results: []string{"Posted XYZ"}},
		{name: "control: the room heard it", outcome: OutcomeConfirmed, failures: 2},
		{name: "control: its span was erased", outcome: OutcomeHeld, failures: 1, erased: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rec := &writeFailRecorder{}
				r, _, c := lateAnswerRigOver(t, true, func(h *heldRecorder) Recorder {
					rec.heldRecorder = h
					return rec
				}, func(r *loopRig) { r.syncJournal = true }) // the bubble has to end
				light := r.l.cfg.Waiting.(*fakeWaitingLight)
				var keys []string
				if tc.joins {
					keys = sayUndecided(t, c, 732, "Posted XY")
					r.clock.Advance(loopSaidSettle)
					synctest.Wait()
					goAhead(t, r, c, true).is(t, []string{"Posted XY"}, true)
					c.setPending(0)
					r.quiet()
					synctest.Wait()
					if !c.isHeld() {
						t.Fatal("control: the exchange of the wake did not end")
					}
					if !c.send(TalkEvent{Kind: Said, Speech: 732, Fragment: "more", Text: "Z"}) {
						t.Fatal("control: the loop did not take the end of the word")
					}
					keys = append(keys, "more")
				} else {
					keys = sayUndecided(t, c, 732, "Posted", " XYZ")
				}
				r.clock.Advance(loopSaidSettle) // the row of "Posted XYZ" is written
				synctest.Wait()
				if got := heldTexts(rec.heldRecorder); !slices.Equal(got, []string{"Posted XYZ"}) {
					t.Fatalf("control: before the decision the record holds %q, want one row of \"Posted XYZ\"", got)
				}
				rec.eraseDecisions.Store(tc.erased)
				rec.failDecisions.Store(tc.failures)
				decide := func() {
					t.Helper()
					if !c.send(TalkEvent{Kind: Delivered, Fragments: keys, Outcome: tc.outcome}) {
						t.Fatal("control: the loop did not take the decision")
					}
					r.clock.Advance(loopSaidSettle)
					synctest.Wait()
					if n := rec.failDecisions.Load(); n > 0 {
						t.Fatalf("control: %d failures of a delivery write were not used", n)
					}
					waits := tc.results != nil
					// The answer sound plays where the loop notes that a held result is
					// ready (signalHeldLocked).
					if n := r.count("answer_ready"); n != 0 && !waits || n != 1 && waits {
						t.Fatalf("%d held results ready, with their answer sound, want one if the answer waits (%v)", n, waits)
					}
					if light.lit() != waits {
						t.Fatalf("LED 2 lit: %v, want %v", light.lit(), waits)
					}
				}
				release := holdOps(t, r, c)
				defer release()
				if !tc.afterWake {
					decide()
				}
				from := len(c.contextsNow())
				r.hear("Wispr, go ahead", true)
				synctest.Wait() // the wake's writes are done, and the telling waits
				if tc.afterWake {
					decide()
				}
				release()
				synctest.Wait()
				if got := storage.HeldResultTexts(rec.all()); !slices.Equal(got, tc.results) {
					t.Fatalf("held results = %q, want %q", got, tc.results)
				}
				if tc.erased {
					return // the deletion closed the conversation (SegmentsDeleted): no voice is told
				}
				texts := slices.DeleteFunc(slices.Clone(c.contextsNow()[from:]), func(s string) bool { return s == heldAnswerContext })
				if len(texts) != 1 {
					t.Fatalf("the wake told the voice %q, want one context", texts)
				}
				told := &wakeTold{by: c, text: texts[0]}
				told.read(t)
				told.is(t, tc.results, tc.unfinished)
			})
		})
	}
}

// TestAWordAWakeLeftWaitingStaysInItsAnswer fails if a word that a wake left
// waiting becomes a held result of its own when it is left unknown under a speech
// that started after the wake, as GPT-Live names the speech whose audio played a
// word. The answer stays one result. Its controls are the same decision under the
// answer's own speech, and under none.
func TestAWordAWakeLeftWaitingStaysInItsAnswer(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name   string
		speech uint64 // the speech the decision names
	}{
		{"under a speech that started after the wake", 900},
		{"control: under the answer's own speech", 730},
		{"control: under no speech", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, rec, c := lateAnswerRig(t, true, func(r *loopRig) { r.syncJournal = true }) // the bubble has to end
				keys := sayUndecided(t, c, 730, "Posted", " XYZ")
				r.hear("Wispr, go ahead", true)
				synctest.Wait()
				if !c.send(TalkEvent{Kind: SpeechStarted, Speech: 900, At: r.clock.Now()}) {
					t.Fatal("control: the loop did not take the speech start")
				}
				if !c.send(TalkEvent{Kind: Delivered, Fragments: keys[1:], Outcome: OutcomeUnknown, Speech: tc.speech}) {
					t.Fatal("control: the loop did not take the decision")
				}
				r.clock.Advance(loopSaidSettle)
				drainRecord(t, r)
				if got := storage.HeldResultTexts(rec.all()); !slices.Equal(got, []string{"Posted XYZ"}) {
					t.Fatalf("held results = %q, want [\"Posted XYZ\"]: the word the wake left waiting is a result of its own", got)
				}
			})
		})
	}
}

// TestAWakeReadsAnAnswerThatADecisionMovesWhole fails if a voice is told part of
// a late answer, or a word of it twice, because the unit read its record between
// the two writes of a decision that came after the wake and moved the answer's
// first word, which the room heard, to the exchange of the voice's reply: the row
// of "Posted XYZ" goes to that exchange as "Posted", and " XYZ" gets a row of its
// own in the answer's exchange. Each exchange writes its row when its own settle
// ends, so either can come first. Its controls are the same decision with no
// move, and a telling that reads the record at the wake.
func TestAWakeReadsAnAnswerThatADecisionMovesWhole(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name        string
		moves, late bool   // the decision moves the word; the telling reads the record only after the decision
		first       string // the exchange whose row is written first: "reply" by the settles, or "answer"
	}{
		{"the reply's exchange writes first", true, true, "reply"},
		{"the answer's exchange writes first", true, true, "answer"},
		{"control: no move", false, true, "reply"},
		{"control: the record read at the wake", true, false, "reply"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, held, c := lateAnswerRig(t, true, func(r *loopRig) { r.syncJournal = true }) // the bubble has to end
				keys := sayUndecided(t, c, 729, "Posted", " XYZ")
				from := len(c.contextsNow())
				release := func() {}
				if tc.late {
					release = holdOps(t, r, c)
					defer release()
				}
				r.hear("Wispr, go ahead", true)
				synctest.Wait() // the wake is taken and has written "Posted XYZ"
				send := func(ev TalkEvent) {
					t.Helper()
					if !c.send(ev) {
						t.Fatalf("control: the loop did not take %+v", ev)
					}
				}
				const reply = 800 // the voice's reply to the wake, in exchange 2
				send(TalkEvent{Kind: SpeechStarted, Speech: reply, At: r.clock.Now()})
				owner := uint64(0)
				if tc.moves {
					owner = reply
				}
				send(TalkEvent{Kind: Delivered, Speech: owner, Fragments: keys[:1], Outcome: OutcomeConfirmed})
				if tc.first == "answer" {
					// The answer's exchange writes " XYZ" first, as its settle timer
					// would when it runs before the reply's at the same instant.
					r.l.mu.Lock()
					var first, next *loopExchange
					if len(r.l.talks) == 1 && len(r.l.talks[0].exchanges) == 2 {
						first, next = r.l.talks[0].exchanges[0], r.l.talks[0].exchanges[1]
					}
					timers := first != nil && r.l.settling[first] != nil && r.l.settling[next] != nil
					if timers {
						r.l.flushSaidLocked(first)
					}
					r.l.unlock()
					if !timers {
						t.Fatal("control: there are not two exchanges, each with its settle timer")
					}
				} else {
					// " XYZ" is decided 100 ms later, so the reply's exchange writes
					// first.
					r.clock.Advance(100 * time.Millisecond)
					send(TalkEvent{Kind: Delivered, Fragments: keys[1:], Outcome: OutcomeUnknown})
					r.clock.Advance(loopSaidSettle - 100*time.Millisecond)
				}
				synctest.Wait()
				release() // the telling reads the record now
				synctest.Wait()
				texts := c.contextsNow()[from:]
				if len(texts) == 0 {
					t.Fatal("the wake told the voice nothing")
				}
				told := &wakeTold{by: c, text: texts[0]}
				told.read(t)
				r.clock.Advance(loopSaidSettle)
				drainRecord(t, r)
				wantExchange := 1
				if tc.moves {
					wantExchange = 2
				}
				if i := slices.IndexFunc(held.all(), func(row storage.VoiceItem) bool { return row.Kind == "said" && row.Text == "Posted" }); i < 0 {
					t.Fatalf("control: no row of \"Posted\" in %+v", held.all())
				} else if row := held.all()[i]; row.Exchange != wantExchange {
					t.Fatalf("control: the row of %q is in exchange %d, want %d", row.Text, row.Exchange, wantExchange)
				}
				before, after := []string{"Posted XYZ"}, []string{"XYZ"}
				if (!slices.Equal(told.results, before) && !slices.Equal(told.results, after)) || !told.unfinished {
					t.Fatalf("the wake told the voice the results %q, in the middle of its last answer: %v; want the record before both writes %q or after both %q, and true; the text was %q",
						told.results, told.unfinished, before, after, told.text)
				}
			})
		})
	}
}
