package voice

import (
	"errors"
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
				// When another voice's session opens before c ends, c has to stay open
				// beside it, and only a voice with a session for each exchange does: a
				// wake closes a kept session when it opens another voice's.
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
				release := holdQueue(r)
				defer release()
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
// queue, which the test holds still meanwhile, and then holds the word's writes
// for 1 s behind the telling's place in it, so that a read queued at the wake
// lacks the word. The word is the told voice's own, or one of another voice,
// whose session then ends before the telling. Its controls are the same word
// decided heard before the telling, and no such word.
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
				// When another voice's session opens before c ends, c has to stay open
				// beside it, and only a voice with a session for each exchange does: a
				// wake closes a kept session when it opens another voice's.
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
				r.l.effects.push(func() { time.Sleep(time.Second) }) // the telling's read comes first, or 1 s later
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
				time.Sleep(2 * time.Second)
				told := by.contextsNow()[from:]
				if len(told) != 1 {
					t.Fatalf("the wake told the voice %q, want one context", told)
				}
				got := &wakeTold{by: by, text: told[0]}
				got.read()
				if tc.other && slices.Equal(got.results, []string{"Posted: XYZ"}) {
					got.is(t, []string{"Posted: XYZ"}, true, got.heardRest) // the word waits too, so a unit can also tell it
					return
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
// or in the seed of a new one. Whether it is also told that the room heard
// everything else, or that it may have missed other words, is not checked: with
// the whole answer told, either is right. Its controls are the same wakes with no
// decision.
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
				told.is(t, []string{"Posted XYZ"}, true, told.heardRest) // heardRest: not checked (above)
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

// holdOps holds the operation queue of c's conversation still, behind what is in
// it, until release: a wake's telling waits behind it.
func holdOps(t *testing.T, r *loopRig, c *fakeTalk) (release func()) {
	t.Helper()
	r.l.mu.Lock()
	var tk *talk
	if i := slices.IndexFunc(r.l.talks, func(x *talk) bool { return x.conv == c }); i >= 0 {
		tk = r.l.talks[i]
	}
	r.l.mu.Unlock()
	if tk == nil {
		t.Fatal("control: the loop has no conversation of c")
	}
	letGo := make(chan struct{})
	tk.ops.push(func() { <-letGo })
	return sync.OnceFunc(func() { close(letGo) })
}

// writeFailRecorder is heldRecorder whose writes of a said row's text fail while
// failText is set, and whose next failDecisions delivery writes fail. failed
// counts the writes that failed.
type writeFailRecorder struct {
	*heldRecorder
	failText      atomic.Bool
	failDecisions atomic.Int32
	failed        atomic.Int32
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
		return false, errors.New("store unavailable")
	}
	return s.heldRecorder.SetVoiceDelivery(id, text, status, held, exchange, speech, from, to)
}

// TestAWordAFailedWriteLeftOutIsNotToldHeard fails if a wake tells the voice that
// the room heard everything else, when the record lacks words of a late answer
// because a write of its row failed: the write of its new text, or its decision
// and the fallback to unknown, each tried twice. That holds also when the
// conversation that said the answer is gone before the wake. Once the store is
// back, the unit writes the text again before it reads the record, and the voice
// is told the whole answer. Its controls are a decision whose fallback is stored,
// which the record shows as words the room may have missed, the text stored,
// and a row whose insert failed.
func TestAWordAFailedWriteLeftOutIsNotToldHeard(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name                  string
		insert, text, back    bool  // the row's insert fails; its text writes fail; the store is back before the telling
		held, unknown         bool  // the answer is decided held before the wake, or unknown after it
		decisions             int32 // the delivery writes that fail
		gone                  bool  // the conversation ends before the wake, and another voice is told
		results               []string
		unfinished, heardRest bool
	}{
		{name: "a text write fails", text: true, results: []string{"Posted"}, unfinished: true},
		{name: "a decision and its fallback fail", held: true, decisions: 3, results: []string{"Posted"}},
		{name: "each write fails, and the conversation is gone before the wake", text: true, decisions: 3, gone: true, results: []string{"Posted"}, unfinished: true},
		{name: "a text write fails, and the store is back before the telling", text: true, back: true, results: []string{"Posted XYZ"}, unfinished: true, heardRest: true},
		{name: "control: a decision fails twice, and its fallback is stored", unknown: true, decisions: 2},
		{name: "control: the text write is stored", results: []string{"Posted XYZ"}, unfinished: true, heardRest: true},
		{name: "control: the row's insert fails", insert: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rec := &writeFailRecorder{}
				r, held, c := lateAnswerRigOver(t, true, func(h *heldRecorder) Recorder {
					rec.heldRecorder = h
					return rec
				}, func(r *loopRig) { r.syncJournal = true }) // the bubble has to end
				if tc.insert {
					held.mu2.Lock()
					held.fail = true
					held.mu2.Unlock()
				}
				keys := sayUndecided(t, c, 731, "Posted")
				r.clock.Advance(loopSaidSettle) // the row of "Posted" is written
				synctest.Wait()
				send := func(ev TalkEvent) {
					t.Helper()
					if !c.send(ev) {
						t.Fatalf("control: the loop did not take %+v", ev)
					}
				}
				rec.failText.Store(tc.text)
				rec.failDecisions.Store(tc.decisions)
				send(TalkEvent{Kind: Said, Speech: 731, Fragment: "more", Text: " XYZ"}) // it joins the row of "Posted"
				keys = append(keys, "more")
				var told *wakeTold
				if tc.gone {
					r.clock.Advance(loopSaidSettle) // the row's new text is written
					synctest.Wait()
					send(TalkEvent{Kind: Delivered, Fragments: keys, Outcome: OutcomeUnknown, AtClose: true})
					c.endEvents()
					eventually(t, "the ended conversation gone", r.noTalks)
					drainRecord(t, r)
					rec.failText.Store(false)
					told = openAnother(t, r, true)
				} else {
					if tc.held {
						send(TalkEvent{Kind: Delivered, Fragments: keys, Outcome: OutcomeHeld})
					}
					release := holdOps(t, r, c)
					defer release()
					from := len(c.contextsNow())
					r.hear("Wispr, go ahead", true)
					synctest.Wait() // the wake's writes are done, and the telling waits
					if tc.unknown {
						send(TalkEvent{Kind: Delivered, Fragments: keys, Outcome: OutcomeUnknown})
						r.clock.Advance(loopSaidSettle)
						synctest.Wait()
					}
					if tc.back {
						rec.failText.Store(false)
					}
					release()
					synctest.Wait()
					texts := slices.DeleteFunc(slices.Clone(c.contextsNow()[from:]), func(s string) bool { return s == heldAnswerContext })
					if len(texts) != 1 {
						t.Fatalf("the wake told the voice %q, want one context", texts)
					}
					told = &wakeTold{by: c, text: texts[0]}
					told.read()
				}
				if tc.text && rec.failed.Load() == 0 {
					t.Fatal("control: no write of the row's text failed")
				}
				if n := rec.failDecisions.Load(); n > 0 {
					t.Fatalf("control: %d failures of a delivery write were not used", n)
				}
				told.is(t, tc.results, tc.unfinished, tc.heardRest)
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
					timers := first != nil && first.saidTimer != nil && next.saidTimer != nil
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
				told.read()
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
