package voice

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The late answer of these tests was said in an exchange that ended before its
// recorder session started. The exchange takes that session once it starts, if
// words said in it still wait. In some of them a wake opens the next exchange
// first, which waits for the same start.

const unboundAnswer = "A held answer before the start hook."

// unboundRig is a kept voice whose exchange ended with no recorder session.
func unboundRig(t *testing.T) (*loopRig, *heldRecorder, *fakeTalk) {
	t.Helper()
	return lateAnswerRig(t, true, noSession)
}

// noSession has no recorder session start before r's first exchange.
func noSession(r *loopRig) { r.session, r.seq, r.starts = "", 0, map[uint64]string{} }

// startSettles is the manager settling the start that r's exchanges wait for,
// before the loop is told of it (SessionStarted).
func startSettles(r *loopRig) { r.setSession("sess-1") }

// movedPiece says where the fragment key of c is now: whether it belongs to the
// open exchange, whether that one has its session, and the fragment's row.
func movedPiece(t *testing.T, r *loopRig, c *fakeTalk, key string) (moved, bound bool, row *loopRow) {
	t.Helper()
	tk := r.talkOf(t, c)
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	f, target := tk.fragments[key], tk.current()
	if f == nil || target == nil {
		t.Fatalf("control: the loop has fragment %v, open exchange %v", f != nil, target != nil)
	}
	held := slices.ContainsFunc(target.said, func(s *loopSaid) bool {
		return s.status == storage.VoiceDeliveryHeld && slices.Contains(s.fragments, f)
	})
	return f.ex == target && held, target.bound, f.stored()
}

// decideInTheOpenExchange decides keys held as words of a speech of the open
// exchange, which moves them there.
func decideInTheOpenExchange(t *testing.T, c *fakeTalk, speech uint64, keys ...string) {
	t.Helper()
	c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
	c.send(TalkEvent{Kind: Delivered, Speech: speech, Fragments: keys, Outcome: OutcomeHeld})
	c.barrier(t)
}

// tellsOnce checks that the record holds each of answers in one row, which waits,
// that the next wake tells them, in order, and that the wake after it tells none
// once the room heard the voice say them. It returns the exchange of each row.
func tellsOnce(t *testing.T, r *loopRig, rec *heldRecorder, answers ...string) (exchanges []int) {
	t.Helper()
	told := openAnother(t, r, true)
	checkRows := func(when string, held bool) {
		t.Helper()
		exchanges = nil
		for _, answer := range answers {
			var rows []string
			said := rec.rows("said")
			for i := range said {
				row := &said[i]
				if strings.TrimSpace(row.Text) == answer && row.Exchange < told.exchange(r, t) {
					rows = append(rows, fmt.Sprintf("held %v", row.Held))
					exchanges = append(exchanges, row.Exchange)
				}
			}
			if !slices.Equal(rows, []string{fmt.Sprintf("held %v", held)}) {
				t.Errorf("%s, the record holds %q in the rows %q; want one, held %v", when, answer, rows, held)
			}
		}
	}
	drainRecord(t, r)
	checkRows("at the next wake", true)
	if !slices.Equal(told.results, answers) {
		t.Errorf("the next wake told %q, want %q", told.results, answers)
	}
	told.by.say(t, strings.Join(answers, " "))
	drainRecord(t, r)
	checkRows("once the room heard it", false)
	r.quietPastWork()
	goAhead(t, r, told.by, true).is(t, nil, false)
	return exchanges
}

// exchange is the number of the exchange that w's conversation is in.
func (w *wakeTold) exchange(r *loopRig, t *testing.T) int {
	t.Helper()
	tk := r.talkOf(t, w.by)
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	return tk.current().n
}

// A piece of a late answer that was decided to wait moves to the open exchange,
// whose start the manager has settled and the loop does not know yet. A line of
// the meeting deleted then takes neither that piece nor the one before it, which
// stays in the exchange that ended, with it.
func TestAHeldPieceMovedBeforeItsStartOutlivesADeletion(t *testing.T) {
	runParallel(t)
	for _, deleted := range []bool{false, true} {
		t.Run(fmt.Sprintf("deleted %v", deleted), func(t *testing.T) {
			r, rec, c := unboundRig(t)
			keys := sayUndecided(t, c, 2601, "The earlier part.", " The held part moved to the next exchange.")
			c.barrier(t)
			goAhead(t, r, c, true).is(t, nil, false)
			decideInTheOpenExchange(t, c, 2602, keys[1])
			if moved, bound, row := movedPiece(t, r, c, keys[1]); !moved || bound || row != nil {
				t.Fatalf("control: the piece moved %v, its exchange has its session %v, it has a row %v; want it moved, with neither", moved, bound, row != nil)
			}
			startSettles(r)
			if deleted {
				r.l.SegmentsDeleted("sess-1")
			}
			r.l.SessionStarted("sess-1", 1)
			c.send(TalkEvent{Kind: SpeechEnded, Speech: 2602})
			c.setPending(0)
			r.quietPastWork()
			drainRecord(t, r)
			exchanges := tellsOnce(t, r, rec, "The earlier part.", "The held part moved to the next exchange.")
			if !slices.Equal(exchanges, []int{1, 2}) {
				t.Errorf("the parts are of the exchanges %v, want 1 and 2", exchanges)
			}
		})
	}
}

// As above, with the piece put in its first exchange by hand: that exchange
// never wrote it, so only the move to the open exchange can give it a row.
func TestAHeldFragmentInAnExchangeWithNoStartYetOutlivesADeletion(t *testing.T) {
	runParallel(t)
	for _, deleted := range []bool{false, true} {
		t.Run(fmt.Sprintf("deleted %v", deleted), func(t *testing.T) {
			r, rec, c := unboundRig(t)
			goAhead(t, r, c, true).is(t, nil, false)
			tk := r.talkOf(t, c)
			r.l.mu.Lock()
			original, target := tk.exchanges[0], tk.current()
			f := &loopFragment{key: "moved", text: unboundAnswer, at: r.clock.Now(), speech: 2201, late: true, ex: original}
			said := &loopSaid{speech: 2201, at: f.at, status: storage.VoiceDeliveryPending, fragments: []*loopFragment{f}, dirty: true}
			f.row = said
			if tk.fragments == nil {
				tk.fragments = map[string]*loopFragment{}
			}
			tk.fragments[f.key] = f
			original.said = append(original.said, said)
			if tk.speechExchange == nil {
				tk.speechExchange = map[uint64]*loopExchange{}
			}
			tk.speechExchange[2202] = target
			r.l.deliveredLocked(tk, []string{f.key}, OutcomeHeld, false, 2202, r.clock.Now())
			r.l.unlock()
			if moved, bound, _ := movedPiece(t, r, c, f.key); !moved || bound {
				t.Fatalf("control: the piece moved %v, its exchange has its session %v; want it moved to one without", moved, bound)
			}
			startSettles(r)
			if deleted {
				r.l.SegmentsDeleted("sess-1")
			}
			r.l.SessionStarted("sess-1", 1)
			c.setPending(0)
			r.quietPastWork()
			drainRecord(t, r)
			tellsOnce(t, r, rec, unboundAnswer)
		})
	}
}

// The whole late answer moves from the exchange with no session to the open one,
// before or after that one has its session. The record gets it there.
func TestALateAnswerOfNoSessionIsStoredOnceItMovesToOne(t *testing.T) {
	runParallel(t)
	for _, settled := range []bool{false, true} {
		t.Run(fmt.Sprintf("the session is known before the move %v", settled), func(t *testing.T) {
			r, rec, c := unboundRig(t)
			keys := sayUndecided(t, c, 2501, unboundAnswer)
			c.barrier(t)
			goAhead(t, r, c, true).is(t, nil, false)
			start := func() {
				startSettles(r)
				r.l.SessionStarted("sess-1", 1)
			}
			if settled {
				start()
			}
			decideInTheOpenExchange(t, c, 2502, keys...)
			if moved, bound, _ := movedPiece(t, r, c, keys[0]); !moved || bound != settled {
				t.Fatalf("control: the answer moved %v, its exchange has its session %v; want true, %v", moved, bound, settled)
			}
			if !settled {
				start()
			}
			c.send(TalkEvent{Kind: SpeechEnded, Speech: 2502})
			c.setPending(0)
			r.quietPastWork()
			drainRecord(t, r)
			tellsOnce(t, r, rec, unboundAnswer)
		})
	}
}

// The start of its session gives an answer that waits in an ended exchange its
// place in the record, whatever the loop meets first: the hook, which records it
// at once, a deletion, a wake or the end of the conversation.
func TestALateAnswerWaitsForASessionThatStartsAfterItsExchange(t *testing.T) {
	runParallel(t)
	hook := func(r *loopRig) { r.l.SessionStarted("sess-1", 1) }
	for _, first := range []struct {
		name string
		do   func(t *testing.T, r *loopRig, rec *heldRecorder, c *fakeTalk)
		open bool // c is still open after it
	}{
		{"the hook", func(t *testing.T, r *loopRig, rec *heldRecorder, _ *fakeTalk) {
			hook(r)
			drainRecord(t, r)
			if rows := rec.rows("said"); len(rows) == 0 {
				t.Error("the record does not hold the answer once the loop is told of the start")
			}
		}, true},
		{"a wake", func(*testing.T, *loopRig, *heldRecorder, *fakeTalk) {}, true},
		{"a deletion", func(_ *testing.T, r *loopRig, _ *heldRecorder, _ *fakeTalk) {
			r.l.SegmentsDeleted("sess-1")
			hook(r)
		}, false},
		{"a deletion after the hook", func(_ *testing.T, r *loopRig, _ *heldRecorder, _ *fakeTalk) {
			hook(r)
			r.l.SegmentsDeleted("sess-1")
		}, false},
		{"the conversation's end", func(t *testing.T, r *loopRig, _ *heldRecorder, c *fakeTalk) {
			c.endEvents()
			eventually(t, "the conversation gone", r.noTalks)
			hook(r)
		}, false},
	} {
		for _, lc := range lifecycles {
			for _, decided := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/decided %v", first.name, lc.name, decided), func(t *testing.T) {
					r, rec, c := lateAnswerRig(t, lc.keeps, noSession)
					keys := sayUndecided(t, c, 2701, "The late", " answer.")
					if decided {
						decide(t, r, c, OutcomeHeld, keys...)
					}
					if rows := rec.all(); len(rows) != 0 {
						t.Fatalf("control: the record holds %+v before any session", rows)
					}
					startSettles(r)
					first.do(t, r, rec, c)
					var told *wakeTold
					if first.open {
						told = goAhead(t, r, c, lc.keeps)
					} else {
						told = openAnother(t, r, lc.keeps)
					}
					if want := []string{"The late answer."}; !slices.Equal(told.results, want) {
						t.Errorf("the wake told %q, want %q", told.results, want)
					}
					drainRecord(t, r)
					if held := heldTexts(rec); strings.Join(held, "") != "The late answer." {
						t.Errorf("the record holds %q, want the answer once", held)
					}
				})
			}
		}
	}
}

// Words that come once the session has started, in an exchange that ended before
// it, are recorded as they settle, or as their conversation ends first, without a
// wake. What the room heard in that exchange is not: no session recorded it.
func TestALateAnswerAfterTheStartIsRecordedAsItSettles(t *testing.T) {
	runParallel(t)
	for _, ends := range []bool{false, true} {
		t.Run(fmt.Sprintf("its conversation ends first %v", ends), func(t *testing.T) {
			r, rec, c := sayBeforeTheSession(t)
			startSettles(r)
			r.l.SessionStarted("sess-1", 1)
			keys := sayUndecided(t, c, 2801, "It ships on Friday.")
			if ends {
				c.endEvents()
				eventually(t, "the conversation gone", r.noTalks)
				drainRecord(t, r)
			} else {
				decide(t, r, c, OutcomeHeld, keys...)
			}
			rows := rec.rows("said")
			if len(rows) != 1 || rows[0].Text != "It ships on Friday." || !rows[0].Held {
				t.Fatalf("the record holds %+v, want the late answer alone, held", rows)
			}
		})
	}
}

// Words said just before the exchange ended are not decided when its session
// starts. Decided to wait, they are told with the late words after them, and what
// the room heard before is still not recorded.
func TestWordsUndecidedAtTheStartWaitWithTheLateOnes(t *testing.T) {
	runParallel(t)
	r, rec, c := sayBeforeTheSession(t, "The bridge", " is up.")
	late := sayUndecided(t, c, 2802, "It ships", " on Friday.")
	startSettles(r)
	r.l.SessionStarted("sess-1", 1)
	keys := []string{"undecided-2801-0", "undecided-2801-1"}
	decide(t, r, c, OutcomeHeld, append(keys, late...)...)
	if rows := rec.rows("said"); slices.ContainsFunc(rows, func(row storage.VoiceItem) bool { return !row.Held }) {
		t.Errorf("the record holds %+v, want only what waits", rows)
	}
	c.setPending(0)
	goAhead(t, r, c, true).is(t, []string{"The bridge is up.", "It ships on Friday."}, false)
}

// sayBeforeTheSession is unboundRig, whose kept voice then says in another
// exchange "One moment.", which the room hears, and words, not decided. That
// exchange ends with no recorder session either.
func sayBeforeTheSession(t *testing.T, words ...string) (*loopRig, *heldRecorder, *fakeTalk) {
	t.Helper()
	r, rec, c := unboundRig(t)
	c.setPending(0)
	goAhead(t, r, c, true).is(t, nil, false)
	c.say(t, "One moment.")
	sayUndecided(t, c, 2801, words...)
	c.setPending(1)
	r.quietPastWork()
	if !c.isHeld() || len(rec.all()) != 0 {
		t.Fatalf("control: the exchange ended %v and the record holds %+v; want it ended, and nothing", c.isHeld(), rec.all())
	}
	return r, rec, c
}

// A wake that cuts a late answer before its session starts has no record to tell
// it from. The next wake tells it, and that the voice may have been in the middle
// of it, though the answer is decided by then.
func TestAWakeBeforeTheSessionLeavesTheMiddleToTheNext(t *testing.T) {
	runParallel(t)
	r, _, c := unboundRig(t)
	keys := sayUndecided(t, c, 2901, unboundAnswer)
	goAhead(t, r, c, true).is(t, nil, false)
	startSettles(r)
	r.l.SessionStarted("sess-1", 1)
	decide(t, r, c, OutcomeHeld, keys...)
	c.setPending(0)
	r.quietPastWork()
	goAhead(t, r, c, true).is(t, []string{unboundAnswer}, true)
}

// A call that waits for its exchange's session does not start as a deletion
// gives the exchange that session. It starts once, when the loop is told of the
// start, and what else the exchange held is written. Any event of the voice or
// line of the exchange starts it too, so the test runs in a testing/synctest
// bubble: when the deletion comes, none is on its way.
func TestACallThatWaitsStartsOnceAfterADeletion(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		r, rec, c := lateAnswerRig(t, true, noSession, func(r *loopRig) { r.syncJournal = true }) // as bubbleRig
		goAhead(t, r, c, true).is(t, nil, false)
		c.call(t, "c1", time.Time{})
		c.call(t, "c1", time.Time{}) // refused as a duplicate, in a row that waits too
		synctest.Wait()
		before := len(r.timingLines())
		startSettles(r)
		r.l.SegmentsDeleted("sess-1")
		synctest.Wait()
		if runs := r.tools.runsNow(); len(runs) != 0 {
			t.Fatalf("the deletion started the calls %+v", runs)
		}
		r.l.SessionStarted("sess-1", 1)
		synctest.Wait()
		if runs := r.tools.runsNow(); len(runs) != 1 || runs[0].SessionID != "sess-1" {
			t.Errorf("the calls %+v ran, want one, of sess-1", runs)
		} else if runs[0].Heard != "" || !runs[0].HeardFrom.IsZero() || !runs[0].HeardTo.IsZero() {
			t.Errorf("the queued call kept deleted speech: %q", runs[0].Heard)
		}
		if rows := rec.rows("call"); len(rows) != 2 {
			t.Errorf("the record holds the call rows %+v, want the call's and the duplicate's", rows)
		}
		var events []string
		for _, line := range r.timingLines()[before:] {
			events = append(events, line.event+":"+line.sessionID)
		}
		if !slices.Contains(events, "wake_heard:sess-1") || !slices.Contains(r.notesNow(), EventExchangeStarted+":sess-1") {
			t.Errorf("the loop wrote the timing lines %q and the events %q, want the exchange's", events, r.notesNow())
		}
	})
}

// An answer that waits gives its ended exchange the session, and not the calls
// of that exchange: they stay refused, as they were at its end.
func TestACallOfAnExchangeThatEndedWithNoSessionStaysRefused(t *testing.T) {
	runParallel(t)
	r, rec, c := unboundRig(t)
	sayUndecided(t, c, 3001, unboundAnswer)
	startSettles(r)
	r.l.SessionStarted("sess-1", 1)
	c.call(t, "c1", time.Time{})
	eventually(t, "the call refused", func() bool {
		a := c.answersNow()
		return len(a) == 1 && a[0].callID == "c1" && a[0].result.Status == tools.StatusRefused && strings.Contains(a[0].result.Output, refusedUnbound)
	})
	drainRecord(t, r)
	if runs, rows := r.tools.runsNow(), rec.rows("said"); len(runs) != 0 || len(rows) != 1 {
		t.Errorf("the calls %+v ran and the record holds the answer in %+v; want none, and one row", runs, rows)
	}
}

// An ended exchange that has no words that wait takes no session: the next wake
// opens a new conversation, whose exchange is the first of the session.
func TestAnEndedExchangeWithNothingThatWaitsTakesNoSession(t *testing.T) {
	runParallel(t)
	r, rec, c := unboundRig(t)
	c.setPending(0)
	startSettles(r)
	r.l.SessionStarted("sess-1", 1)
	next := r.wake("what is happening?")
	next.say(t, "It is in review.")
	r.quiet()
	drainRecord(t, r)
	eventually(t, "the first conversation closed", c.isClosed)
	if rows := rec.rows("said"); len(rows) != 1 || rows[0].SessionID != "sess-1" || rows[0].Exchange != 1 {
		t.Errorf("the record holds %+v, want the answer in exchange 1 of sess-1", rows)
	}
}

// What the room heard before the session started ends an answer that waits, as it
// does in a session, also when the exchange in which the voice said it ended
// first, with late words of its own or none, or the answer is decided only after
// the start, or its conversation, which heard it too, is gone before the start.
// Its controls: a session throughout, and other words said.
func TestAnAnswerHeardBeforeTheSessionStartsWaitsNoMore(t *testing.T) {
	runParallel(t)
	const late = "The late words after it."
	for _, tc := range []struct {
		name    string
		says    string
		session bool // there is one throughout
		ends    bool // the exchange that hears it ends before the start
		late    bool // and the voice says late words in it
		gone    bool // and the conversation is gone, which decides what was not
		want    []string
	}{
		{name: "control: a session throughout", says: unboundAnswer, session: true},
		{name: "control: other words", says: "Something else entirely.", want: []string{unboundAnswer}},
		{name: "the exchange is open", says: unboundAnswer},
		{name: "the exchange ended", says: unboundAnswer, ends: true},
		{name: "the exchange ended with late words", says: unboundAnswer, ends: true, late: true, want: []string{late}},
		{name: "control: other words, and the conversation is gone", says: "Something else entirely.", ends: true, gone: true, want: []string{unboundAnswer}},
		{name: "the conversation is gone", says: unboundAnswer, ends: true, gone: true},
		{name: "the conversation with late words is gone", says: unboundAnswer, ends: true, late: true, gone: true, want: []string{late}},
	} {
		for _, after := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/decided after the start %v", tc.name, after), func(t *testing.T) {
				change := noSession
				if tc.session {
					change = func(*loopRig) {}
				}
				r, rec, c := lateAnswerRig(t, true, change)
				keys := sayUndecided(t, c, 3101, unboundAnswer)
				r.clock.Advance(time.Second) // what the room hears counts only after them
				if !after {
					decide(t, r, c, OutcomeHeld, keys...)
				}
				goAhead(t, r, c, true)
				c.say(t, tc.says)
				if tc.ends {
					c.setPending(1)
					r.quietPastWork()
				}
				if tc.late {
					decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 3102, late)...)
				}
				if tc.gone {
					c.endEvents()
					eventually(t, "the conversation gone", r.noTalks)
				}
				if !tc.session {
					if rows := rec.all(); len(rows) != 0 {
						t.Fatalf("control: the record holds %+v before any session", rows)
					}
					startSettles(r)
					r.l.SessionStarted("sess-1", 1)
				}
				if after && !tc.gone {
					decide(t, r, c, OutcomeHeld, keys...)
				}
				c.setPending(0)
				r.quietPastWork()
				drainRecord(t, r)
				if told := openAnother(t, r, true); !slices.Equal(told.results, tc.want) {
					t.Errorf("the next wake told %q, want %q", told.results, tc.want)
				}
			})
		}
	}
}

// A start that settles while a conversation that ended still closes, or once it
// is gone, gives its answer the session too. The conversation's delivery_settled line came before
// the answer's row, so one more line, after the row, names its exchange. Its
// control: a start that settles while the conversation is open adds no line, as
// a reader of the record judges the conversation's words at the first that names
// them.
func TestAStartWhileTheConversationClosesRecordsItsAnswer(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name string
		open bool
		gone bool
		want []string
	}{
		{name: "control: it is open", open: true, want: []string{"sess-1 [exchanges 1 complete true] rows 1"}},
		{name: "it closes", want: []string{" [exchanges  complete true] rows 0", "sess-1 [exchanges 1 complete true] rows 1"}},
		{name: "it is gone", gone: true, want: []string{" [exchanges  complete true] rows 0", "sess-1 [exchanges 1 complete true] rows 1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var lines []string // each delivery_settled line, and how many rows of words were stored then
			r, _, c := lateAnswerRigWith(t, true, func(cfg *LoopConfig, r *loopRig, rec *heldRecorder) {
				noSession(r)
				r.syncJournal = true // each line is written in the turn of the queue that it is about
				timing := cfg.Timing
				cfg.Timing = func(event, sessionID string, at monoclock.Stamp, kv ...any) {
					timing(event, sessionID, at, kv...)
					if event == "delivery_settled" {
						mu.Lock()
						defer mu.Unlock()
						lines = append(lines, fmt.Sprintf("%s %v rows %d", sessionID, kv, len(rec.rows("said"))))
					}
				}
			})
			settled := func() []string {
				mu.Lock()
				defer mu.Unlock()
				return slices.Clone(lines)
			}
			sayUndecided(t, c, 3201, unboundAnswer)
			gate := make(chan struct{})
			r.talkOf(t, c).ops.push(func() { <-gate }) // the close waits for the voice's queue
			starts := func() {
				startSettles(r)
				r.l.SessionStarted("sess-1", 1)
			}
			if tc.open {
				starts()
			}
			c.endEvents()
			eventually(t, "the delivery_settled line", func() bool { return len(settled()) > 0 })
			if !tc.open && !tc.gone {
				starts()
			}
			close(gate)
			eventually(t, "the conversation gone", r.noTalks)
			if tc.gone {
				starts()
			}
			drainRecord(t, r)
			if !slices.Equal(settled(), tc.want) {
				t.Errorf("the delivery_settled lines are %q, want %q", settled(), tc.want)
			}
			if told := openAnother(t, r, true); !slices.Equal(told.results, []string{unboundAnswer}) {
				t.Errorf("the next wake told %q, want the answer", told.results)
			}
		})
	}
}
