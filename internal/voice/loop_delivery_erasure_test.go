package voice

import (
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
// tells the voice that the room heard everything, when a conversation that ended
// before said words that the room is not known to have heard. The loop notes
// those in the write queue, so the telling has to wait for that queue, which
// the test holds still. The voice is told as its session opens, or in a session
// that was open already. Its controls are an answer that the room heard.
func TestAWakeWaitsForWhatAnEndedVoiceLeft(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name    string
		open    bool // the voice's session is open before the other one ends
		outcome Outcome
	}{
		{"left unknown, a new session", false, OutcomeUnknown},
		{"left unknown, a session open already", true, OutcomeUnknown},
		{"control: heard, a new session", false, OutcomeConfirmed},
		{"control: heard, a session open already", true, OutcomeConfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Where the wake opens the other voice's session first, c has to stay open
				// beside it, as only a voice with a session for each exchange does.
				r, _, c := lateAnswerRig(t, !tc.open, func(r *loopRig) {
					r.syncJournal = true // the bubble has to end
					r.session, r.starts = "", map[uint64]string{}
				})
				keys := sayUndecided(t, c, 727, "A late answer.")
				var by *fakeTalk
				from, left := 0, 0 // what it was told before, and the conversations left
				if tc.open {
					by = openAnother(t, r, true).by
					r.quiet()
					synctest.Wait()
					from, left = len(by.contextsNow()), 1
				}
				letGo := make(chan struct{})
				release := sync.OnceFunc(func() { close(letGo) })
				defer release()
				r.l.effects.push(func() { <-letGo })
				if !c.send(TalkEvent{Kind: Delivered, Fragments: keys, Outcome: tc.outcome, AtClose: true}) {
					t.Fatal("control: the loop did not take the decision")
				}
				c.endEvents()
				synctest.Wait()
				if n := r.countTalks(); n != left {
					t.Fatalf("control: %d conversations once one ended, want %d", n, left)
				}
				if !tc.open {
					r.voice = newFakeTalkVoice(true)
				}
				r.hear("Wispr, go ahead", true)
				synctest.Wait() // the telling waits for the queue, or has come too early
				release()
				synctest.Wait()
				if !tc.open {
					by = r.waitOpen()
				}
				told := by.contextsNow()[from:]
				if len(told) != 1 {
					t.Fatalf("the wake told the voice %q, want one context", told)
				}
				got := &wakeTold{by: by, text: told[0]}
				got.read()
				got.is(t, nil, false, tc.outcome == OutcomeConfirmed)
			})
		})
	}
}

// TestAWordThatComesBeforeTheTellingIsNotToldHeard fails if a wake tells the
// voice that the room heard everything else, when a word came between the wake
// and the telling and is not known heard. The telling waits for the write
// queue, which the test holds still meanwhile, and again behind the telling's
// place in it, so that the record lacks the word as the voice is told. The word
// is the told voice's own, or one of another voice, whose session then ends
// before the telling. Its controls are the same word decided heard before the
// telling, and no such word.
func TestAWordThatComesBeforeTheTellingIsNotToldHeard(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name         string
		other        bool // another voice says the word, and its session ends
		comes, heard bool
	}{
		{"undecided", false, true, false},
		{"unknown, of a voice that is gone", true, true, false},
		{"control: decided heard", false, true, true},
		{"control: no such word", false, false, false},
		{"control: no such word, of a voice that is gone", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// The other voice has to stay open beside the told one, as only a voice
				// with a session for each exchange does.
				r, _, c := lateAnswerRig(t, !tc.other, func(r *loopRig) { r.syncJournal = true }) // the bubble has to end
				keys := sayUndecided(t, c, 728, "Posted:")
				by := c
				if tc.other {
					by = openAnother(t, r, true).by
					r.quiet()
					synctest.Wait()
				}
				from := len(by.contextsNow())
				release := holdQueue(r)
				defer release()
				r.hear("Wispr, go ahead", true)
				synctest.Wait() // the wake is taken, and the telling waits
				if n := len(by.contextsNow()); n != from {
					t.Fatalf("control: the wake told the voice %q before the queue let go", by.contextsNow()[from:])
				}
				releaseLater := holdQueue(r)
				defer releaseLater()
				send := func(ev TalkEvent) {
					if !c.send(ev) {
						t.Fatalf("control: the loop did not take %+v", ev)
					}
				}
				if tc.comes {
					send(TalkEvent{Kind: Said, Speech: 728, Fragment: "since", Text: " XYZ"})
					keys = append(keys, "since")
				}
				if tc.heard {
					send(TalkEvent{Kind: Delivered, Fragments: []string{"since"}, Outcome: OutcomeConfirmed})
				}
				if tc.other {
					send(TalkEvent{Kind: Delivered, Fragments: keys, Outcome: OutcomeUnknown, AtClose: true})
					c.endEvents()
				}
				synctest.Wait()
				if n := r.countTalks(); n != 1 {
					t.Fatalf("control: %d conversations before the telling, want the told one alone", n)
				}
				release()
				synctest.Wait()
				told := by.contextsNow()[from:]
				if len(told) != 1 {
					t.Fatalf("the wake told the voice %q, want one context", told)
				}
				got := &wakeTold{by: by, text: told[0]}
				got.read()
				if tc.other && slices.Equal(got.results, []string{"Posted: XYZ"}) {
					return // the word waits too, so a unit can also tell it
				}
				got.is(t, []string{"Posted:"}, true, !tc.comes || tc.heard)
			})
		})
	}
}

// holdQueue holds the loop's write queue still, behind what is in it, until
// release.
func holdQueue(r *loopRig) (release func()) {
	letGo := make(chan struct{})
	r.l.effects.push(func() { <-letGo })
	return sync.OnceFunc(func() { close(letGo) })
}

// splitRecorder is heldRecorder that stops, while it is armed, at the write of a
// new row with text, until letGo closes. A read of the record waits until that
// write is reached, for up to 1 s of the bubble's clock: a read in the write
// queue comes before it or after it.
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
		<-s.letGo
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
// or in the seed of a new one. Whether it is also told that the room may have
// missed other words is not checked: with the whole answer told, both are true.
// Its controls are the same wakes with no decision.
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
					told.read()
				} else {
					told.by = r.waitOpen()
					for _, result := range told.by.start.Seed.Held {
						told.results = append(told.results, result.Text)
					}
					told.unfinished = told.by.start.Unfinished
				}
				told.is(t, []string{"Posted XYZ"}, true, told.heardRest)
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
