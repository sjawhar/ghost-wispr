package voice

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The tests here bind an exchange to its recording session, and give each
// function call its exchange, its heard text and its record.

// unsentHas reports whether the open exchange holds a timing line of event
// for its session.
func (r *loopRig) unsentHas(event string) bool {
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	return r.l.ex != nil && slices.ContainsFunc(r.l.ex.unsent, func(e loopTiming) bool { return e.event == event })
}

// allName fails unless every timing line names want, and there is one.
func (r *loopRig) allName(t *testing.T, want string) {
	t.Helper()
	lines := r.timingLines()
	if len(lines) == 0 {
		t.Fatal("control: no timing line was written")
	}
	for _, l := range lines {
		if l.sessionID != want {
			t.Errorf("%s names session %q, want %q", l.event, l.sessionID, want)
		}
	}
}

// TestEveryTimingEventOfTheFirstExchangeNamesItsSession fails if a timing
// event of a recording session's first exchange names no session, as its wake
// and its wake sound did: the session starts when Deepgram's first
// speech_final or UtteranceEnd flushes its finals, after the wake was heard
// on an interim result.
func TestEveryTimingEventOfTheFirstExchangeNamesItsSession(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.setSession("")
			r.hear("Wispr,", false) // an interim result, before any session
			c := r.waitOpen()
			eventually(t, "the wake sound's first frame", func() bool { return r.unsentHas("wake_chime_queued") })
			r.setSession("sess-2") // Deepgram's first speech_final starts the session
			r.hear("Wispr, what is happening?", true)
			c.say(t, "It is in review.")
			r.waitTiming("wake_heard", "wake_chime_queued", "first_audio", "speech_end")
			var wakeAt, firstAt time.Time
			for _, l := range r.timingLines() {
				if l.sessionID != "sess-2" {
					t.Errorf("%s names session %q, want sess-2", l.event, l.sessionID)
				}
				switch l.event {
				case "wake_heard":
					wakeAt = l.at.Wall
				case "first_audio":
					firstAt = l.at.Wall
				}
			}
			if wakeAt.IsZero() || firstAt.IsZero() {
				t.Fatalf("wake_heard at %v, first_audio at %v", wakeAt, firstAt)
			}
			if !slices.Contains(r.notesNow(), EventExchangeStarted+":sess-2") {
				t.Errorf("/ws events %v, want voice_exchange_started for sess-2", r.notesNow())
			}
		})
	}
}

// TestTheWakeReachesTheWebSocketAsItIsHeard fails if the voice_wake of an
// exchange that opened before its recording session waits for that session to
// start, as it did until the question's first final transcript, a second or
// more after the wake (INFRA-4592 S2-0a): the page and the acceptance driver
// read the event as the wake. Before its session it names none; the
// exchange's other events still wait for the session and name it. In a
// recording session it names that session.
func TestTheWakeReachesTheWebSocketAsItIsHeard(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name+", in a recording session", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.hear("Wispr,", false)
			r.waitOpen()
			eventually(t, "voice_wake for sess-1", func() bool {
				return slices.Contains(r.notesNow(), EventWakeHeard+":sess-1")
			})
		})
		t.Run(lc.name+", before its recording session", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.setSession("")
			r.hear("Wispr,", false) // an interim result, before any session
			r.waitOpen()
			eventually(t, "voice_wake on /ws before the session starts", func() bool {
				return slices.Contains(r.notesNow(), EventWakeHeard+":")
			})
			if !r.unsentHas("wake_heard") {
				t.Fatal("control: the exchange already has its session, so the wake did not come before it")
			}
			r.startSession("sess-2")
			eventually(t, "voice_exchange_started for sess-2", func() bool {
				return slices.Contains(r.notesNow(), EventExchangeStarted+":sess-2")
			})
			wakes := 0
			for _, n := range r.notesNow() {
				if strings.HasPrefix(n, EventWakeHeard+":") {
					wakes++
				}
			}
			if wakes != 1 {
				t.Errorf("/ws events %v, want one voice_wake", r.notesNow())
			}
		})
	}
}

// TestHeldTimingLinesAreWrittenAsTheSessionStarts fails if the timing lines
// an exchange held for its session wait past the session's start for the
// next transcript, speech event or the exchange's end: the acceptance driver
// acts on first_audio as it comes.
func TestHeldTimingLinesAreWrittenAsTheSessionStarts(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.setSession("")
			c := r.wake("what is happening?")
			c.say(t, "It is in review.")
			eventually(t, "the exchange to hold its first audio", func() bool { return r.unsentHas("first_audio") })
			if lines := r.timingLines(); len(lines) != 0 {
				t.Fatalf("control: before any session the exchange wrote %+v, want its lines held", lines)
			}
			r.startSession("sess-2")
			var events []string
			for _, l := range r.timingLines() {
				events = append(events, l.event)
				if l.sessionID != "sess-2" {
					t.Errorf("%s names session %q, want sess-2", l.event, l.sessionID)
				}
			}
			if !slices.Contains(events, "first_audio") {
				t.Errorf("as the session started the exchange wrote %v, want its held first_audio among them", events)
			}
		})
	}
}

// TestTheExchangeTakesTheSessionThatStartedAfterItOpened fails if an exchange
// that opened with no session is bound to any session but the start after it
// opened, on any binding path: the session-started hook, a speech event, a
// transcript, or its end. Here that start, A, settles and ends, and a later
// one, B, becomes current, before anything binds the exchange. An exchange
// that ends before any start settles names no session, and the log says its
// session is unknown; never a later one.
func TestTheExchangeTakesTheSessionThatStartedAfterItOpened(t *testing.T) {
	runParallel(t)
	open := func(t *testing.T) (*loopRig, *fakeTalk) {
		r := newLoopRig(t, true, nil)
		r.setSession("")
		r.hear("Wispr,", false)
		c := r.waitOpen()
		eventually(t, "every line the wake holds: its sound's first frame and what it told the voice", func() bool {
			return r.unsentHas("wake_chime_queued") && r.unsentHas("wake_told")
		})
		return r, c
	}
	aThenB := func(r *loopRig) {
		r.setSession("sess-a")
		r.setSession("")
		r.setSession("sess-b")
	}
	t.Run("B's hook comes first, then A's", func(t *testing.T) {
		r, _ := open(t)
		aThenB(r)
		r.l.SessionStarted("sess-b", 3)
		if lines := r.timingLines(); len(lines) != 0 {
			t.Fatalf("B's hook wrote %+v; the exchange waits for A", lines)
		}
		r.l.SessionStarted("sess-a", 2)
		r.allName(t, "sess-a")
	})
	t.Run("a speech event before A's hook", func(t *testing.T) {
		r, c := open(t)
		aThenB(r)
		c.say(t, "Yes?")
		r.l.SessionStarted("sess-a", 2) // late: the exchange is bound already
		r.allName(t, "sess-a")
	})
	t.Run("a transcript before A's hook", func(t *testing.T) {
		r, _ := open(t)
		aThenB(r)
		r.hear("Wispr, what is happening?", true)
		r.allName(t, "sess-a")
	})
	t.Run("A's hook never comes", func(t *testing.T) {
		r, _ := open(t)
		aThenB(r)
		r.clock.Advance(loopNoWordWait + 100*time.Millisecond)
		eventually(t, "the exchange to end", func() bool { return !r.exchangeOpen() })
		r.allName(t, "sess-a")
	})
	t.Run("no start settles before the end", func(t *testing.T) {
		r, _ := open(t)
		r.clock.Advance(loopNoWordWait + 100*time.Millisecond)
		eventually(t, "the exchange to end", func() bool { return !r.exchangeOpen() })
		r.setSession("sess-b") // after the end: not the exchange's
		r.allName(t, "")
		if logs := r.logsNow(); !slices.ContainsFunc(logs, func(l string) bool { return strings.Contains(l, "its session is unknown") }) {
			t.Errorf("the log holds %q, want a line that the exchange's session is unknown", logs)
		}
	})
}

// TestACallBeforeTheBindWaitsForIt fails if a call of an exchange with no
// recording session yet runs before the session starts or under another, or
// if, once the exchange ended unbound, it or a later call runs or is recorded
// instead of being refused.
func TestACallBeforeTheBindWaitsForIt(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.setSession("")
			c := r.wake("what is happening?")
			c.call(t, "c1", r.clock.Now())
			c.barrier(t)
			never(t, "the call ran before its session started", 100*time.Millisecond, func() bool { return len(r.tools.runsNow()) > 0 })
			r.startSession("sess-2")
			call := r.tools.waitRun(t)
			if call.SessionID != "sess-2" || call.Exchange != 1 {
				t.Errorf("the call ran as session %q exchange %d, want sess-2 exchange 1", call.SessionID, call.Exchange)
			}
			eventually(t, "the call's row", func() bool { return len(r.rec.rows("call")) == 1 })
			if row := r.rec.rows("call")[0]; row.SessionID != "sess-2" || row.Exchange != 1 || row.Name != "dispatch_read" {
				t.Errorf("the call's row is %+v, want sess-2's exchange 1", row)
			}
		})
		t.Run(lc.name+", the exchange ends unbound", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.voice.lingers = true
			r.setSession("")
			c := r.wake("what is happening?")
			c.setPending(1)
			c.call(t, "c1", r.clock.Now())
			c.barrier(t)
			r.quietPastWork()
			eventually(t, "the waiting call refused", func() bool {
				a := c.answersNow()
				return len(a) == 1 && a[0].callID == "c1" && a[0].result.Status == tools.StatusRefused && strings.Contains(a[0].result.Output, refusedUnbound)
			})
			c.call(t, "c2", r.clock.Now())
			eventually(t, "the later call refused at once", func() bool {
				a := c.answersNow()
				return len(a) == 2 && a[1].callID == "c2" && a[1].result.Status == tools.StatusRefused
			})
			r.startSession("sess-2") // too late: the exchange stays unbound
			never(t, "a call of the unbound exchange ran", 100*time.Millisecond, func() bool { return len(r.tools.runsNow()) > 0 })
			if rows := r.rec.all(); len(rows) != 0 {
				t.Errorf("rows %+v were written for an exchange with no session", rows)
			}
			if logs := r.logsNow(); !slices.ContainsFunc(logs, func(l string) bool { return strings.Contains(l, refusedUnbound) && strings.Contains(l, "2 calls") }) {
				t.Errorf("the log holds %q, want a line with the count of refused calls", logs)
			}
			c.endEvents()
		})
	}
}

// TestNoFunctionRunsForADeletedRecording fails if a function runs for a call whose
// recording was deleted before the loop was told of that recording's start: a call
// that comes after the deletion, and one that waits for the start. The start settled
// before the deletion, so the exchange can still find it (SessionOfStart), also once
// the notice of it comes. The voice gets one refusal, which says why, unless the
// deletion closed it first, and none for a call it withdrew. The record gets no row,
// also none that waited for the start, the room no answer sound, and the log one line
// for each refused call, also where the loop was told of the start before the
// deletion. Control: a deletion of another recording, after which the function runs.
// Each row runs in a testing/synctest bubble (bubbleRig).
func TestNoFunctionRunsForADeletedRecording(t *testing.T) {
	runParallel(t)
	const (
		after   = "the call comes after the deletion"
		waits   = "the call waits for the start"
		taken   = "the call waits, and a deletion of lines took the start" // takeStartsLocked starts no call
		told    = "the loop is told of the start before the deletion"
		another = "control: another recording is deleted"
	)
	for _, lc := range lifecycles {
		for _, when := range []string{after, waits, taken, told, another} {
			if when == taken && !lc.keeps {
				continue // the deletion of lines closes its session at once
			}
			t.Run(lc.name+"/"+when, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := bubbleRig(t, lc.keeps, func(_ *LoopConfig, r *loopRig) { noSession(r) })
					c := r.wake("what is happening?")
					c.barrier(t)
					synctest.Wait()
					call := TalkEvent{Kind: Call, Call: tools.Call{ID: "c1", Name: "dispatch_read", Args: json.RawMessage(`{"ref":"dispatch://INFRA-1027"}`)}}
					waiting := when != after && when != told
					if when == waits { // the voice withdraws one call, and below it repeats the other's ID
						withdrawn := call
						withdrawn.Call.ID = "c0"
						c.deliver(withdrawn)
						c.deliver(TalkEvent{Kind: Cancelled, CallID: "c0"})
					}
					if waiting {
						c.deliver(call)
						synctest.Wait()
					}
					if when == waits {
						c.deliver(call) // its refused row waits for the start too
						synctest.Wait()
					}
					startSettles(r)
					switch when {
					case taken:
						r.l.SegmentsDeleted("sess-1")
					case told:
						r.l.SessionStarted("sess-1", 1)
					}
					synctest.Wait()
					r.l.mu.Lock()
					bound := r.l.ex.bound
					r.l.mu.Unlock()
					if want := when == taken || when == told; bound != want || len(r.tools.runsNow()) != 0 {
						t.Fatalf("control: before the deletion the exchange has its session %v, want %v, and %d functions ran", bound, want, len(r.tools.runsNow()))
					}
					r.setSession("") // the recording ended
					gone := "sess-1"
					if when == another {
						gone = "sess-0"
					}
					r.l.SessionsDeleted([]string{gone})
					synctest.Wait()
					if !waiting && !c.isClosed() {
						c.deliver(call)
						synctest.Wait()
					}
					if when != another && !c.isClosed() {
						if asked, _ := answerStatuses(c); len(asked) != 1 {
							t.Errorf("the voice was asked to answer %d times before its exchange ended, want once", len(asked))
						}
					}
					r.l.SessionStarted("sess-1", 1) // the notice comes late
					synctest.Wait()
					r.quietPastWork()
					synctest.Wait()
					drainRecord(t, r)

					runs, rows := r.tools.runsNow(), r.rec.rows("call")
					asked, got := c.answersNow(), c.deliveredAnswersNow()
					if when == another {
						if len(runs) != 1 || runs[0].SessionID != "sess-1" || len(rows) != 1 || len(got) != 1 || got[0].result.Status != tools.StatusOK {
							t.Errorf("the functions %+v ran, with the rows %+v and the answers %+v; want the call's of sess-1", runs, rows, got)
						}
						return
					}
					if len(runs) != 0 {
						t.Errorf("the functions %+v ran for a deleted recording", runs)
					}
					want := 1
					if !lc.keeps && !waiting {
						want = 0 // the deletion closed the voice before the call
					}
					if len(asked) != want || len(got) != want || want == 1 && (got[0].callID != "c1" || got[0].result != Refusal(refusedDeleted)) {
						t.Errorf("the voice was asked to answer with %+v and got %+v; want %d refusal that says %q", asked, got, want, refusedDeleted)
					}
					if all := r.rec.all(); len(all) != 0 {
						t.Errorf("the record holds %+v of the deleted recording", all)
					}
					if n := r.count("answer_ready"); n != 0 {
						t.Errorf("%d answer sounds were queued, want none", n)
					}
					refused := slices.DeleteFunc(r.logsNow(), func(line string) bool { return !strings.Contains(line, refusedDeleted) })
					if len(refused) != want {
						t.Errorf("the log says %q, want %d line(s) that a call was refused", refused, want)
					}
					if !c.isClosed() {
						t.Error("the voice that heard the deleted recording is still open after its exchange")
					}
				})
			})
		}
	}
}

// TestADeletionLeavesTheNextRecordingItsCallAndAnswer fails if the deletion of a
// recording that ended takes what waits for the next one: a call of the open
// exchange, or an answer said after its exchange. The next start settles after the
// deletion, or before it with no word of it to the loop yet.
func TestADeletionLeavesTheNextRecordingItsCallAndAnswer(t *testing.T) {
	runParallel(t)
	ended := func(r *loopRig) { r.session = "" } // sess-1, start 1, is over as the exchange opens
	for _, settled := range []bool{false, true} {
		start := func(r *loopRig) {
			if settled {
				r.setSession("sess-2")
			}
			r.l.SessionsDeleted([]string{"sess-1"})
			if !settled {
				r.setSession("sess-2")
			}
			r.l.SessionStarted("sess-2", 2)
		}
		for _, lc := range lifecycles {
			t.Run(fmt.Sprintf("a call, %s, the next start settled %v", lc.name, settled), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := bubbleRig(t, lc.keeps, func(_ *LoopConfig, r *loopRig) { ended(r) })
					c := r.wake("what is happening?")
					c.call(t, "c1", time.Time{})
					synctest.Wait()
					start(r)
					synctest.Wait()
					drainRecord(t, r)
					runs, rows := r.tools.runsNow(), r.rec.rows("call")
					if len(runs) != 1 || runs[0].SessionID != "sess-2" || len(rows) != 1 || rows[0].SessionID != "sess-2" {
						t.Errorf("the functions %+v ran, with the rows %+v; want the call's, of sess-2", runs, rows)
					}
				})
			})
			t.Run(fmt.Sprintf("an answer, %s, the next start settled %v", lc.name, settled), func(t *testing.T) {
				r, rec, c := lateAnswerRig(t, lc.keeps, ended)
				decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 3301, unboundAnswer)...)
				start(r)
				drainRecord(t, r)
				if held := heldTexts(rec); !slices.Equal(held, []string{unboundAnswer}) {
					t.Errorf("the next recording holds %q, want the answer that waited for it", held)
				}
				wantLost(t, r, 0)
			})
		}
	}
}

// TestAQuestionAfterADeleteLeavesTheDeletedExchange fails if a question asked while the next
// recording runs goes to an exchange that was open before the deleted one started. That
// one's words are the deleted recording's, so a call in it is refused, also where the loop
// hears of that recording's start late. The question opens its own exchange, and its
// function runs with its words only. Control: another recording is deleted, and the question
// stays in the exchange that is open.
func TestAQuestionAfterADeleteLeavesTheDeletedExchange(t *testing.T) {
	runParallel(t)
	for _, told := range []bool{true, false} {
		for _, nextFirst := range []bool{true, false} {
			for _, gone := range []string{"sess-1", "sess-0"} {
				t.Run(fmt.Sprintf("told of its start %v, the next starts before the deletion %v, %s deleted", told, nextFirst, gone), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						r := bubbleRig(t, true, func(_ *LoopConfig, r *loopRig) { noSession(r) })
						c := r.wake("what is happening?")
						c.barrier(t)
						synctest.Wait()
						startSettles(r)
						if told {
							r.l.SessionStarted("sess-1", 1)
						}
						r.setSession("") // the recording ended
						if nextFirst {
							r.setSession("sess-2")
						}
						r.l.SessionsDeleted([]string{gone})
						synctest.Wait()
						if !nextFirst {
							r.setSession("sess-2")
						}
						r.l.SessionStarted("sess-2", 2)
						if gone != "sess-1" {
							r.hear("Wispr, what is next?", true)
						}
						c.call(t, "c1", time.Time{})
						synctest.Wait()

						runs, got := r.tools.runsNow(), c.deliveredAnswersNow()
						if gone != "sess-1" {
							if len(runs) != 1 || len(got) != 1 || got[0].result.Status != tools.StatusOK {
								t.Errorf("the functions %+v ran and the voice got %+v; want the question's function", runs, got)
							}
							return
						}
						if len(runs) != 0 || len(got) != 1 || got[0].result != Refusal(refusedDeleted) {
							t.Errorf("the functions %+v ran and the voice got %+v; want one refusal that says %q", runs, got, refusedDeleted)
						}
						r.wake("what is next?").call(t, "c2", time.Time{})
						synctest.Wait()
						if runs := r.tools.runsNow(); len(runs) != 1 || runs[0].SessionID != "sess-2" || runs[0].Heard != "Wispr, what is next?" {
							t.Errorf("the question ran the functions %+v, want one of sess-2 with its words only", runs)
						}
					})
				})
			}
		}
	}
}

// TestNoFunctionStartsWhileItsRecordingIsDeleted fails if a function starts for a
// recording after its delete began (HoldCalls): the store can have deleted it, and the
// loop is told only later. The call waits. It is refused once the recording is deleted,
// with no row and one line in the log, and it runs, late, if the delete failed. Of two
// deletes of one recording, the end of one starts nothing while the other goes on. A
// call that waits for its start waits for the delete too, and no delete waits for that
// call. Controls: the delete of another recording holds no call, and its end refuses
// none that waits for a start.
func TestNoFunctionStartsWhileItsRecordingIsDeleted(t *testing.T) {
	runParallel(t)
	const (
		deleted   = "the delete succeeds"
		failed    = "the delete fails"
		one       = "one of two deletes fails, the other succeeds"
		started   = "the recording's start is told during the delete, which fails"
		another   = "control: another recording is deleted"
		unstarted = "control: another recording is deleted while the call waits for a start"
	)
	for _, lc := range lifecycles {
		for _, when := range []string{deleted, failed, one, started, another, unstarted} {
			t.Run(lc.name+"/"+when, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					waits, other := when == started || when == unstarted, when == another || when == unstarted
					r := bubbleRig(t, lc.keeps, func(_ *LoopConfig, r *loopRig) {
						if waits {
							noSession(r)
						}
					})
					c := r.wake("what is happening?")
					c.barrier(t)
					synctest.Wait()
					id := "sess-1"
					if other {
						id = "sess-0"
					}
					if waits { // the call waits for its start as the delete begins
						c.call(t, "c1", time.Time{})
						synctest.Wait()
					}
					release := r.l.HoldCalls([]string{id})
					end := func() {}
					if when == one {
						end = r.l.HoldCalls([]string{id})
					}
					if !waits {
						c.call(t, "c1", time.Time{})
					}
					synctest.Wait()
					if when == started {
						startSettles(r)
						r.l.SessionStarted("sess-1", 1)
					}
					end()
					synctest.Wait()
					want := 0
					if when == another {
						want = 1
					}
					if runs := r.tools.runsNow(); len(runs) != want {
						t.Errorf("during the delete the functions %+v ran, want %d", runs, want)
					}

					if when == deleted || when == one {
						r.l.SessionsDeleted([]string{id})
					}
					release()
					synctest.Wait()
					if when == unstarted {
						startSettles(r)
						r.l.SessionStarted("sess-1", 1)
						synctest.Wait()
					}
					drainRecord(t, r)
					runs, rows, got := r.tools.runsNow(), r.rec.rows("call"), c.deliveredAnswersNow()
					if when == deleted || when == one {
						refused := slices.DeleteFunc(r.logsNow(), func(line string) bool { return !strings.Contains(line, refusedDeleted) })
						if len(runs) != 0 || len(rows) != 0 || len(got) != 1 || got[0].result != Refusal(refusedDeleted) || len(refused) != 1 {
							t.Errorf("the functions %+v ran, with the rows %+v, the answers %+v and the log %q; want one refusal that says %q, in the log too", runs, rows, got, refused, refusedDeleted)
						}
						return
					}
					if len(runs) != 1 || runs[0].SessionID != "sess-1" || len(rows) != 1 || rows[0].Status != string(tools.StatusOK) || len(got) != 1 || got[0].result.Status != tools.StatusOK {
						t.Errorf("the functions %+v ran, with the rows %+v and the answers %+v; want the call's, of sess-1", runs, rows, got)
					}
				})
			})
		}
	}
}

// TestTheEndOfADeleteLeavesTheExchangesOfOtherRecordingsAlone fails if the end of a
// hold (HoldCalls) gives an exchange of another recording its recorder session, or
// starts a call that waits for it: the start has settled, and the loop is not told of
// it yet. Control: once the loop is told, the exchange has its session and the call
// runs.
func TestTheEndOfADeleteLeavesTheExchangesOfOtherRecordingsAlone(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := bubbleRig(t, lc.keeps, func(_ *LoopConfig, r *loopRig) { noSession(r) })
				c := r.wake("what is happening?")
				c.barrier(t)
				c.call(t, "c1", time.Time{})
				synctest.Wait()
				startSettles(r)
				check := func(when string, wantBound bool, wantRuns int) {
					t.Helper()
					synctest.Wait()
					r.l.mu.Lock()
					bound := r.l.ex.bound
					r.l.mu.Unlock()
					if runs := r.tools.runsNow(); bound != wantBound || len(runs) != wantRuns {
						t.Errorf("%s the exchange has its session: %v, and the functions %+v ran; want %v and %d", when, bound, runs, wantBound, wantRuns)
					}
				}
				release := r.l.HoldCalls([]string{"sess-0"})
				check("during the delete of another recording", false, 0)
				release()
				check("after the delete of another recording", false, 0)
				r.l.SessionStarted("sess-1", 1)
				check("control: once the loop is told of the start", true, 1)
			})
		})
	}
}

// TestAHeldCallKeepsItsRowAsItsConversationCloses fails if a call that waits for a
// delete leaves no row as its conversation closes, though the delete then fails and
// the recording stays. Its row reads as that of a call whose function runs as the
// conversation closes, which is the control. The held call's function does not run.
func TestAHeldCallKeepsItsRowAsItsConversationCloses(t *testing.T) {
	runParallel(t)
	refused, cancelled := string(tools.StatusRefused), string(tools.StatusCancelled)
	for _, tc := range []struct {
		name, status string
		keeps        []bool
		close        func(*testing.T, *loopRig, *fakeTalk)
	}{
		{"a pause", refused, []bool{true, false}, func(_ *testing.T, r *loopRig, _ *fakeTalk) { r.closeGate() }},
		{"the Mute button", refused, []bool{true, false}, func(_ *testing.T, r *loopRig, _ *fakeTalk) { r.l.Stop("Jabra button") }},
		{"the shutdown", refused, []bool{true, false}, func(_ *testing.T, r *loopRig, _ *fakeTalk) { r.l.Close() }},
		{"the end of its voice's session", rowDropped, []bool{true, false}, func(_ *testing.T, _ *loopRig, c *fakeTalk) { c.endEvents() }},
		{"a deletion of its words", refused, []bool{false}, func(_ *testing.T, r *loopRig, _ *fakeTalk) { r.l.SegmentsDeleted("sess-1") }},
		{"a pause, once the voice withdrew it", cancelled, []bool{true, false}, func(t *testing.T, r *loopRig, c *fakeTalk) {
			c.deliver(TalkEvent{Kind: Cancelled, CallID: "c1"})
			c.barrier(t)
			r.closeGate()
		}},
	} {
		for _, keeps := range tc.keeps {
			for _, held := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/kept session %v/held %v", tc.name, keeps, held), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						r := bubbleRig(t, keeps, func(_ *LoopConfig, r *loopRig) { r.tools.hold = !held })
						c := r.wake("what is happening?")
						c.barrier(t)
						synctest.Wait()
						release, want := func() {}, 1
						if held {
							release, want = r.l.HoldCalls([]string{"sess-1"}), 0
						}
						c.call(t, "c1", time.Time{})
						synctest.Wait()
						tc.close(t, r, c)
						synctest.Wait()
						if !c.isClosed() {
							t.Error("control: the conversation is still open")
						}
						release() // the delete failed
						synctest.Wait()
						if runs := r.tools.runsNow(); len(runs) != want {
							t.Errorf("the functions %+v ran, want %d", runs, want)
						}
						if rows := r.rec.rows("call"); len(rows) != 1 || rows[0].Status != tc.status || rows[0].SessionID != "sess-1" {
							t.Errorf("the record holds the rows %+v, want the call's, %q", rows, tc.status)
						}
					})
				})
			}
		}
	}
}

// TestAWaitingCallHasNoneOfTheWordsThatAreDeleted fails if a call that waits, for the
// end of a delete or for its recording's start, still has the words that its exchange
// heard once a deletion of lines erased them. Control: with no such deletion it has them.
func TestAWaitingCallHasNoneOfTheWordsThatAreDeleted(t *testing.T) {
	runParallel(t)
	for _, held := range []bool{true, false} {
		for _, erased := range []bool{true, false} {
			t.Run(fmt.Sprintf("waits for a delete %v, its words are deleted %v", held, erased), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := bubbleRig(t, true, func(_ *LoopConfig, r *loopRig) {
						if !held {
							noSession(r)
						}
					})
					c := r.wake("what is happening?")
					c.barrier(t)
					synctest.Wait()
					end := func() { r.l.SessionStarted("sess-1", 1) }
					if held {
						end = r.l.HoldCalls([]string{"sess-1"})
					}
					c.call(t, "c1", time.Time{})
					synctest.Wait()
					if runs := r.tools.runsNow(); len(runs) != 0 {
						t.Fatalf("control: the functions %+v ran, want a call that waits", runs)
					}
					if !held {
						startSettles(r)
					}
					if erased {
						r.l.SegmentsDeleted("sess-1")
					}
					end()
					synctest.Wait()
					runs := r.tools.runsNow()
					if len(runs) != 1 {
						t.Fatalf("the functions %+v ran, want the call's", runs)
					}
					if got := runs[0]; erased != (got.Heard == "") || erased != got.HeardFrom.IsZero() || erased != got.HeardTo.IsZero() {
						t.Errorf("the function got the words %q, heard from %v to %v", got.Heard, got.HeardFrom, got.HeardTo)
					}
				})
			})
		}
	}
}

// TestADeleteWaitsForAFunctionThatTheLoopStarts fails if HoldCalls returns before a
// function that the loop started has begun, which the delete could then overtake, or
// if it waits on for that function to end. It waits also for the function of a call
// that the voice withdrew. If the function set does not say that the function has
// begun, HoldCalls waits for its end, and not for ever.
func TestADeleteWaitsForAFunctionThatTheLoopStarts(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name              string
		withdrawn, silent bool
	}{
		{"it begins", false, false},
		{"the voice withdrew its call", true, false},
		{"the function set does not say that it has begun", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pause := make(chan struct{})
				r := bubbleRig(t, true, func(_ *LoopConfig, r *loopRig) {
					r.tools.hold, r.tools.pause, r.tools.silent = true, pause, tc.silent
				})
				c := r.wake("what is happening?")
				c.call(t, "c1", time.Time{})
				var want []tools.Status
				if tc.withdrawn {
					c.deliver(TalkEvent{Kind: Cancelled, CallID: "c1"})
				} else {
					want = []tools.Status{tools.StatusOK}
				}
				synctest.Wait()
				held := make(chan struct{})
				go func() {
					defer close(held)
					r.l.HoldCalls([]string{"sess-1"})()
				}()
				goesOn := func() bool {
					synctest.Wait()
					select {
					case <-held:
						return true
					default:
						return false
					}
				}
				if goesOn() {
					t.Error("the delete went on before a function that the loop started had begun")
				}
				close(pause)
				if got := goesOn(); got == tc.silent {
					t.Errorf("while the function runs, the delete goes on: %v, want %v", got, !tc.silent)
				}
				r.tools.release("c1", tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK})
				if !goesOn() {
					t.Error("the delete waits on after the function ended")
				}
				if _, got := answerStatuses(c); !slices.Equal(got, want) {
					t.Errorf("the voice got the answers %q to a function that ran over a delete that failed, want %q", got, want)
				}
				r.l.mu.Lock()
				defer r.l.mu.Unlock()
				if n := len(r.l.starting); n != 0 {
					t.Errorf("the loop still has %d functions that it started, after they ended", n)
				}
			})
		})
	}
}

// TestNoFunctionBeginsAfterTheStoreDeletedItsRecording fails if a function that the
// loop started begins after the store committed the delete of its recording: the
// goroutine of the function can get no CPU before it enters Tools.Run. Control: a
// function that ended before the delete does not hold it up.
func TestNoFunctionBeginsAfterTheStoreDeletedItsRecording(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, paused := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/paused before it begins %v", lc.name, paused), func(t *testing.T) {
				store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "voice.db"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = store.Close() })
				if err := store.CreateSession("sess-1", loopBase.Add(-time.Minute)); err != nil {
					t.Fatal(err)
				}
				pause := make(chan struct{})
				r := newLoopRig(t, lc.keeps, func(cfg *LoopConfig, r *loopRig) {
					cfg.Recorder = store
					if paused {
						r.tools.pause = pause
					}
				})
				c := r.wake("what is happening?")
				c.barrier(t)
				if err := store.EndSession("sess-1", loopBase, "", ""); err != nil {
					t.Fatal(err)
				}
				r.setSession("")
				held, atCommit := make(chan struct{}), 0
				store.SetSessionDeleteHooks(func(ids []string) func() {
					release := r.l.HoldCalls(ids)
					close(held)
					return release
				}, func(ids []string) {
					atCommit = len(r.tools.runsNow())
					r.l.SessionsDeleted(ids)
				})
				c.call(t, "c1", time.Time{})
				c.barrier(t) // the loop has started the function's goroutine
				if !paused {
					r.tools.waitRun(t)
				}
				deleted := make(chan error, 1)
				go func() {
					_, err := store.DeleteSession("sess-1", "")
					deleted <- err
				}()
				if paused {
					select {
					case <-held: // nothing stops the delete: it commits before the function begins
						err := <-deleted
						deleted <- err
					case <-time.After(100 * time.Millisecond):
					}
					close(pause)
					r.tools.waitRun(t)
				}
				select {
				case err := <-deleted:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(testWait):
					t.Fatal("the delete did not end")
				}
				if runs := r.tools.runsNow(); atCommit != 1 || len(runs) != 1 {
					t.Errorf("%d functions had begun as the recording was deleted, and %d at the end, want 1 and 1", atCommit, len(runs))
				}
			})
		}
	}
}

// heldTools are the real functions. Each one gets no CPU before it begins until begin closes.
type heldTools struct {
	*tools.Set
	begin chan struct{}
}

func (h *heldTools) Run(ctx context.Context, call tools.Call) tools.Result { //nolint:gocritic // The Tools interface takes it by value.
	<-h.begin
	return h.Set.Run(ctx, call)
}

// sentMessages are the agents and the record of a message function.
type sentMessages struct {
	tools.Agents
	tools.Store
	mu             sync.Mutex
	sent, recorded string
}

func (s *sentMessages) Send(_ context.Context, r *envoy.SendRequest) (envoy.SendResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent += r.Message
	return envoy.SendResult{EventID: "event-1", RecipientState: envoy.StateLive}, nil
}

func (*sentMessages) AddVoiceItem(storage.VoiceItem) (int64, bool, error) { return 1, true, nil } //nolint:gocritic // The Store interface takes it by value.

func (s *sentMessages) SetVoiceItem(_ int64, update *storage.VoiceItemUpdate) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if update.Text != "" {
		s.recorded = update.Text
	}
	return nil
}

// TestAMessageThatBeginsAfterADeleteQuotesNoneOfItsWords fails if a message quotes words
// of a recording that was deleted before the function began. The call is one of the
// recording before it, which is kept, so the delete does not hold it: the loop starts it
// during the delete, and its goroutine gets no CPU until the delete is committed.
func TestAMessageThatBeginsAfterADeleteQuotesNoneOfItsWords(t *testing.T) {
	runParallel(t)
	const asked, secret = "what is happening?", "the code is four seven."
	for _, lc := range lifecycles {
		for _, deleted := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/deleted %v", lc.name, deleted), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					out := &sentMessages{}
					held := &heldTools{Set: tools.New(&tools.Config{Agents: out, Store: out}), begin: make(chan struct{})}
					r := bubbleRig(t, lc.keeps, func(cfg *LoopConfig, _ *loopRig) { cfg.Tools = held })
					c := r.wake(asked)
					r.setSession("sess-2")
					r.hear(secret, true)
					release := r.l.HoldCalls([]string{"sess-2"})
					c.send(TalkEvent{Kind: Call, Call: tools.Call{ID: "c1", Name: "tell_agent", Args: json.RawMessage(`{"target":"worker","text":"Please look."}`)}})
					synctest.Wait()
					if deleted {
						r.l.SessionsDeleted([]string{"sess-2"})
					}
					release()
					close(held.begin)
					synctest.Wait()
					out.mu.Lock()
					defer out.mu.Unlock()
					for where, text := range map[string]string{"message": out.sent, "record": out.recorded} {
						if !strings.Contains(text, asked) || strings.Contains(text, secret) == deleted {
							t.Errorf("the %s has %q, want the question, and the words of sess-2 only if that is kept", where, text)
						}
					}
				})
			})
		}
	}
}

// TestACancelledCallReachesToolsCancel fails if a call the voice withdraws
// does not reach the function set's Cancel, or its row does not read
// cancelled.
func TestACancelledCallReachesToolsCancel(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.tools.hold = true
			c := r.wake("what is happening?")
			c.call(t, "c1", r.clock.Now())
			r.tools.waitRun(t)
			c.send(TalkEvent{Kind: Cancelled, CallID: "c1"})
			eventually(t, "Tools.Cancel of the withdrawn call", func() bool { return slices.Contains(r.tools.cancelsNow(), "c1") })
			eventually(t, "its row to read cancelled", func() bool {
				rows := r.rec.rows("call")
				return len(rows) == 1 && rows[0].Status == "cancelled"
			})
		})
	}
}

// TestACancelledCallIsNotAnswered fails if a withdrawn call is answered or
// timed as answered, or its row changes from cancelled, or a session an
// exchange whose only call was withdrawn stays open once its exchange ended.
func TestACancelledCallIsNotAnswered(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.tools.hold = true
			c := r.wake("what is happening?")
			c.call(t, "c1", r.clock.Now())
			r.tools.waitRun(t)
			c.setPending(1)
			c.send(TalkEvent{Kind: Cancelled, CallID: "c1"})
			c.setPending(0) // the vendor's own count drops the withdrawn call
			r.tools.release("c1", okResult)
			never(t, "the withdrawn call was answered", 100*time.Millisecond, func() bool { return len(c.answersNow()) > 0 })
			if n := r.count("function_result"); n != 0 {
				t.Errorf("%d function_result lines for a withdrawn call", n)
			}
			if rows := r.rec.rows("call"); len(rows) != 1 || rows[0].Status != "cancelled" {
				t.Errorf("rows %+v, want the call's row to stay cancelled", rows)
			}
			if lc.keeps {
				return
			}
			c.say(t, "Never mind.")
			r.quiet()
			eventually(t, "the session to close once its exchange ended", c.isClosed)
		})
	}
}

// TestACallCarriesItsExchangesHeardText fails if a call does not carry what
// the room said in its exchange, from the wake word on, by the call's
// arrival, with its capture times, and nothing else.
func TestACallCarriesItsExchangesHeardText(t *testing.T) {
	runParallel(t)
	t.Run("the wake's words arrive 1.5 s after they were said", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		tr := r.result("Okay. Wispr, what is happening?", true)
		for i := range tr.Words {
			tr.Words[i].At = tr.Words[i].At.Add(-1500 * time.Millisecond)
		}
		r.l.OnTranscript(tr)
		c := r.waitOpen()
		c.call(t, "c1", r.clock.Now())
		call := r.tools.waitRun(t)
		if call.Heard != "Wispr, what is happening?" {
			t.Errorf("Heard is %q, want the words from the wake word on", call.Heard)
		}
		if !call.HeardFrom.Equal(tr.Words[1].At) {
			t.Errorf("HeardFrom is %v, want the wake word's capture %v", call.HeardFrom, tr.Words[1].At)
		}
		last := tr.Words[len(tr.Words)-1]
		if want := last.At.Add(150 * time.Millisecond); !call.HeardTo.Equal(want) {
			t.Errorf("HeardTo is %v, want the last word's capture end %v", call.HeardTo, want)
		}
		if call.SessionID != "sess-1" || call.Exchange != 1 || !call.At.Equal(r.clock.Now()) {
			t.Errorf("the call is session %q exchange %d at %v, want sess-1 exchange 1 at its arrival", call.SessionID, call.Exchange, call.At)
		}
	})
	t.Run("a request followed by silence", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		c := r.wake("what is happening with INFRA-1027?")
		c.call(t, "c1", time.Time{})
		if call := r.tools.waitRun(t); call.Heard != "Wispr, what is happening with INFRA-1027?" {
			t.Errorf("Heard is %q, want the whole request at once", call.Heard)
		}
	})
	t.Run("results with no word timings", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		from := r.clock.Now().Add(-2 * time.Second)
		r.l.OnTranscript(&Transcript{Text: "Wispr, what is happening?", IsFinal: true, GateOpen: true, At: r.clock.Now(), From: from})
		c := r.waitOpen()
		r.clock.Advance(time.Second)
		r.l.OnTranscript(&Transcript{Text: "And the budget.", IsFinal: true, GateOpen: true, At: r.clock.Now()})
		c.call(t, "c1", r.clock.Now())
		call := r.tools.waitRun(t)
		if call.Heard != "Wispr, what is happening? And the budget." {
			t.Errorf("Heard is %q, want both untimed finals", call.Heard)
		}
		if !call.HeardFrom.Equal(from) || !call.HeardTo.Equal(r.clock.Now()) {
			t.Errorf("heard from %v to %v, want from the result's capture start %v to the last result's arrival %v", call.HeardFrom, call.HeardTo, from, r.clock.Now())
		}
	})
	t.Run("Wispr's own line heard back", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		c := r.wake("what is happening?")
		id := c.startSpeaking(t)
		c.send(TalkEvent{Kind: Said, Text: "It is in review.", Speech: id})
		r.hear("It is in review.", true)
		c.call(t, "c1", r.clock.Now())
		if call := r.tools.waitRun(t); call.Heard != "Wispr, what is happening?" {
			t.Errorf("Heard is %q, want none of Wispr's own words", call.Heard)
		}
		c.endSpeaking(t, id)
	})
	t.Run("results before the session started", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		r.setSession("")
		r.hear("Wispr, MARKER what", false)
		c := r.waitOpen()
		r.hear("Wispr, MARKER what is happening?", true)
		r.hear("And the budget?", true)
		c.call(t, "c1", time.Time{})
		c.barrier(t)
		r.startSession("sess-2")
		call := r.tools.waitRun(t)
		if call.Heard != "Wispr, MARKER what is happening? And the budget?" {
			t.Errorf("Heard is %q, want the words heard before the session started", call.Heard)
		}
	})
	for _, lc := range lifecycles {
		t.Run(lc.name+", the next exchange's wake captured before this one ended", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			first := r.wake("what is happening?")
			handed := r.clock.Now()
			first.setPending(1)
			first.say(t, "Let me check.")
			r.clock.Advance(loopWorkWait + 500*time.Millisecond) // the exchange ended 0.5 s ago, its voice still working
			tr := r.result("Wispr, NEXT what is the budget?", true)
			shift := -tr.Words[0].At.Sub(r.clock.Now().Add(-800 * time.Millisecond))
			for i := range tr.Words {
				tr.Words[i].At = tr.Words[i].At.Add(shift)
			}
			r.l.OnTranscript(tr)
			if !lc.keeps {
				r.waitOpen()
			}
			first.call(t, "late", handed)
			call := r.tools.waitRun(t)
			if strings.Contains(call.Heard, "NEXT") || call.Heard != "Wispr, what is happening?" {
				t.Errorf("the late call of exchange 1 heard %q, want none of exchange 2's words", call.Heard)
			}
		})
	}
	t.Run("a segment delete before the call", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		c := r.wake("what is happening?")
		c.barrier(t) // the loop reads its events: the kept session is open, not still opening
		r.l.SegmentsDeleted("sess-1")
		c.call(t, "c1", r.clock.Now())
		if call := r.tools.waitRun(t); call.Heard != "" {
			t.Errorf("Heard is %q after a segment delete, want nothing", call.Heard)
		}
	})
}

// TestALateCallTakesTheExchangeOfItsHandover fails if a call is given the
// exchange open when it arrives rather than the one it was handed over in.
func TestALateCallTakesTheExchangeOfItsHandover(t *testing.T) {
	runParallel(t)
	kept := func(t *testing.T, handedBetween bool) {
		r := newLoopRig(t, true, nil)
		c := r.wake("what is happening?")
		handed := r.clock.Now()
		c.say(t, "Let me check.")
		r.quiet()
		eventually(t, "the first exchange to end", func() bool { return !r.exchangeOpen() })
		if handedBetween {
			r.clock.Advance(time.Second)
			handed = r.clock.Now()
		}
		r.clock.Advance(5 * time.Second)
		r.hear("Wispr, what is the budget?", true)
		eventually(t, "the second exchange", r.exchangeOpen)
		c.call(t, "late", handed)
		if call := r.tools.waitRun(t); call.Exchange != 1 || call.Heard != "Wispr, what is happening?" {
			t.Errorf("the late call is of exchange %d and heard %q, want exchange 1's", call.Exchange, call.Heard)
		}
		c.call(t, "now", r.clock.Now())
		if call := r.tools.waitRun(t); call.Exchange != 2 {
			t.Errorf("control: a call handed over in exchange 2 is of exchange %d", call.Exchange)
		}
	}
	t.Run("kept session, handed over in exchange 1", func(t *testing.T) { kept(t, false) })
	t.Run("kept session, handed over between exchanges", func(t *testing.T) { kept(t, true) })
	t.Run("a session an exchange", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		first := r.wake("what is happening?")
		first.setPending(1)
		first.say(t, "Let me check.")
		r.quietPastWork()
		second := r.wake("what is the budget?")
		first.call(t, "late", time.Time{})
		if call := r.tools.waitRun(t); call.Exchange != 1 {
			t.Errorf("the first session's call is of exchange %d, want 1", call.Exchange)
		}
		second.call(t, "now", time.Time{})
		if call := r.tools.waitRun(t); call.Exchange != 2 {
			t.Errorf("control: the second session's call is of exchange %d, want 2", call.Exchange)
		}
	})
}
