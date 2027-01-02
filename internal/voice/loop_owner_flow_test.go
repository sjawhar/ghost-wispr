package voice

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/meeting"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// logged reports whether a log line so far holds each of parts.
func (r *loopRig) logged(parts ...string) bool {
	return slices.ContainsFunc(r.logsNow(), func(l string) bool {
		for _, p := range parts {
			if !strings.Contains(l, p) {
				return false
			}
		}
		return true
	})
}

// placed is a placement of every word of a result, and the exchange a wake
// in it opens, in o.
func placed(o meeting.Owner) *meeting.Placement {
	return &meeting.Placement{Meeting: o, Before: o, After: o}
}

// TestAResultOfNoOwnerPanicsAsItIsHeard fails if the loop takes a result
// whose meeting is of no kind, as a placement never set is: it would keep its
// words with an owner that every later read of them panics on, far from the
// result that brought it. The control is the same result placed, which the
// loop takes.
func TestAResultOfNoOwnerPanicsAsItIsHeard(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	tr := r.result("the bridge is open", true)
	tr.Placement = meeting.Placement{}
	func() {
		defer func() {
			if p := recover(); p == nil || !strings.Contains(fmt.Sprint(p), "an owner of no kind") {
				t.Errorf("a result of no owner was heard with panic %v, want the owner named", p)
			}
		}()
		r.l.Heard(tr)
	}()
	r.l.Heard(r.result("the bridge is open", true)) // placed as the rig places it
	r.l.mu.Lock()
	n := len(r.l.recent)
	r.l.mu.Unlock()
	if n != 1 {
		t.Errorf("control: the loop keeps %d turns of the room, want the placed one", n)
	}
}

// TestAWakeOfAnotherMeetingEndsTheOpenExchange fails if a wake whose words
// are another meeting's, or another epoch's, joins the open exchange or
// leaves it open beside the new one, or if a result of another epoch that is
// no wake joins it. It also fails if the conversation of the ended exchange,
// whose voice had not begun to answer, stays open until that exchange's
// quiet, as one cut short by a meeting's end or start does.
func TestAWakeOfAnotherMeetingEndsTheOpenExchange(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.setSession("") // between two meetings: the room's words wait in epoch 1
			c1 := r.wake("what is happening?")
			r.l.mu.Lock()
			first := r.l.ex
			r.l.mu.Unlock()
			r.heard(r.result("the bridge is open", true), placed(undecided("", 2)))
			r.l.mu.Lock()
			joined := slices.ContainsFunc(first.heardParts(), func(p heardPart) bool { return strings.Contains(p.text, "bridge") })
			r.l.mu.Unlock()
			if joined {
				t.Error("a result of epoch 2 joined the exchange of epoch 1")
			}
			r.heard(r.result("and the gate", true), placed(undecided("", 1)))
			r.l.mu.Lock()
			joined = slices.ContainsFunc(first.heardParts(), func(p heardPart) bool { return strings.Contains(p.text, "gate") })
			r.l.mu.Unlock()
			if !joined {
				t.Error("control: a result of epoch 1 did not join the exchange of epoch 1")
			}
			r.heard(r.result("Wispr, and now?", true), placed(undecided("", 2)))
			c2 := r.waitOpen()
			if c2 == c1 {
				t.Fatal("the wake of epoch 2 reopened the conversation of epoch 1")
			}
			r.l.mu.Lock()
			ended, second := first.ended, r.l.ex
			r.l.mu.Unlock()
			if !ended || second == first || second == nil {
				t.Errorf("after a wake of epoch 2 the exchange of epoch 1 ended %v, and the open one is it: %v", ended, second == first)
			}
			if !r.logged("voice: exchange ended (a wake of another meeting)") {
				t.Errorf("the log holds %q, want the exchange's end for the other wake", r.logsNow())
			}
			if !lc.keeps {
				r.clock.Advance(loopCheckEvery)
				eventually(t, "the conversation of the ended exchange closed at the next check", c1.isClosed)
			}
		})
	}
}

// TestAStartEndsOnlyTheOpenExchangeOfAnotherMeeting fails if a start leaves
// open an exchange of another meeting, so that the words of the new meeting
// join it, or if it cuts that exchange's call under way, whose answer reaches
// the room and its meeting's record: the exchange ends, and its calls run on.
// It also fails if a start ends the exchange whose words it decided to its
// own meeting.
func TestAStartEndsOnlyTheOpenExchangeOfAnotherMeeting(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name+", another meeting's", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.tools.hold = true
			c := r.wake("what is happening?")
			c.call(t, "c1", r.clock.Now())
			r.tools.waitRun(t)
			r.ended("sess-1")
			if !r.logged("voice: exchange ended (its recording session ended)") {
				t.Fatalf("the log holds %q, want the exchange of sess-1 ended by its end", r.logsNow())
			}
			r.started("sess-2")
			r.tools.release("c1", tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK})
			eventually(t, "the call's answer", func() bool {
				return slices.ContainsFunc(c.deliveredAnswersNow(), func(a fakeAnswer) bool { return a.callID == "c1" && a.result.Status == tools.StatusOK })
			})
			eventually(t, "the call's row, done, in sess-1", func() bool {
				rows := r.rec.rows("call")
				return len(rows) == 1 && rows[0].SessionID == "sess-1" && rows[0].Status == string(tools.StatusOK)
			})
			// Its work done, the conversation of the ended meeting closes as any
			// other does, not once a kept one would be idle.
			r.clock.Advance(loopCheckEvery)
			eventually(t, "the conversation of the ended meeting closed", c.isClosed)
		})
		t.Run(lc.name+", another meeting's, with no end between", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.tools.hold = true
			c := r.wake("what is happening?")
			c.call(t, "c1", r.clock.Now())
			r.tools.waitRun(t)
			r.started("sess-2")
			if !r.logged("voice: exchange ended (another meeting started)") {
				t.Fatalf("the log holds %q, want the exchange of sess-1 ended by the start", r.logsNow())
			}
			r.l.Heard(r.result("the bridge is open", true)) // placed as the rig places it
			r.l.mu.Lock()
			var joined bool
			for _, tk := range r.l.talks {
				for _, ex := range tk.exchanges {
					joined = joined || slices.ContainsFunc(ex.heardParts(), func(p heardPart) bool { return strings.Contains(p.text, "bridge") })
				}
			}
			r.l.mu.Unlock()
			if joined {
				t.Error("words of sess-2 joined the exchange of sess-1")
			}
			r.tools.release("c1", tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK})
			eventually(t, "the call's answer", func() bool {
				return slices.ContainsFunc(c.deliveredAnswersNow(), func(a fakeAnswer) bool { return a.callID == "c1" && a.result.Status == tools.StatusOK })
			})
		})
		t.Run(lc.name+", its own", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.setSession("")
			r.wake("what is happening?")
			r.started("sess-2") // decides the wake's epoch to sess-2
			if r.logged("voice: exchange ended") {
				t.Errorf("the log holds %q: the start ended the exchange it decided to its meeting", r.logsNow())
			}
			if !r.exchangeOpen() {
				t.Error("the exchange whose words the start decided to its meeting is not open")
			}
		})
	}
	t.Run("an exchange still undecided at a start is a broken claim", func(t *testing.T) {
		runParallel(t)
		r := newLoopRig(t, true, nil)
		r.setSession("")
		r.wake("what is happening?")
		defer func() {
			if p := recover(); p == nil || !strings.Contains(fmt.Sprint(p), "is still undecided") {
				t.Errorf("a start that left the open exchange undecided panicked with %v, want the broken claim named", p)
			}
		}()
		r.l.Apply(meeting.Started{Session: "sess-2", Seq: 2, SettledAt: r.clock.Now()}) // decides no epoch
	})
}

// TestAnEndLeavesOpenAnExchangeItsEpochHasNotDecided fails if the end of a
// meeting ends an exchange that is still undecided between that meeting and
// the next one: a wake taken while the meeting's closing was live, whose
// epoch a later fact gives to the meeting or to the next start. The exchange
// stays open until that fact, and its call waits; once the next start takes
// its words, it is that meeting's exchange: the start leaves it open, and its
// call runs in that meeting.
func TestAnEndLeavesOpenAnExchangeItsEpochHasNotDecided(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.mu.Lock()
			epoch := r.epoch
			r.mu.Unlock()
			r.heard(r.result("Wispr, what is happening?", true), placed(undecided("sess-1", epoch)))
			c := r.waitOpen()
			c.call(t, "c1", r.clock.Now())
			c.barrier(t)
			r.ended("sess-1")
			if !r.exchangeOpen() || r.logged("voice: exchange ended") {
				t.Fatalf("the end of sess-1 ended the exchange whose epoch no fact decided (log %q)", r.logsNow())
			}
			never(t, "the call ran or was answered before its exchange's meeting was decided", 100*time.Millisecond, func() bool {
				return len(r.tools.runsNow()) > 0 || len(c.answersNow()) > 0
			})
			r.started("sess-2") // decides the wake's epoch to sess-2
			call := r.tools.waitRun(t)
			if call.SessionID != "sess-2" || call.Heard != "Wispr, what is happening?" {
				t.Errorf("the call ran as session %q hearing %q, want sess-2 hearing the question", call.SessionID, call.Heard)
			}
			if !r.exchangeOpen() || r.logged("voice: exchange ended") {
				t.Errorf("the start that took the exchange's words ended it (log %q)", r.logsNow())
			}
		})
	}
}

// startedAt has id start recording, as started does, its start settled at on
// the manager's clock.
func (r *loopRig) startedAt(id string, at time.Time) {
	r.mu.Lock()
	r.session = id
	r.seq++
	f := meeting.Started{Session: id, Seq: r.seq, SettledAt: at, Epochs: []uint64{r.epoch}}
	r.epoch++
	r.mu.Unlock()
	r.l.Apply(f)
}

// TestTheStartLimitTakesTheFactsSentBeforeItsBarrier fails if the limit of an
// answer that waits for a start decides without the facts the stream sent
// before it: its decision runs through the Barrier, sent with the loop's lock
// free, and a start that settled before the limit, whose fact came before the
// barrier ran, keeps the answer. With no Barrier the limit drops the answer at
// once.
func TestTheStartLimitTakesTheFactsSentBeforeItsBarrier(t *testing.T) {
	runParallel(t)
	t.Run("a start settled before the limit", func(t *testing.T) {
		held := make(chan func(), 1)
		var free bool
		r, rec, c := lateAnswerRigWith(t, true, func(cfg *LoopConfig, r *loopRig, _ *heldRecorder) {
			noSession(r)
			cfg.Barrier = func(run func()) {
				if free = r.l.mu.TryLock(); free {
					r.l.mu.Unlock()
				}
				held <- run
			}
		})
		decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 3301, unboundAnswer)...)
		timer := heldTimers(t, r, loopIdleClose)
		c.endEvents()
		eventually(t, "the conversation gone", r.noTalks)
		settled := r.clock.Now() // before the limit, a wait of loopIdleClose from now
		r.clock.Advance(loopIdleClose)
		timer()
		var run func()
		select {
		case run = <-held:
		default:
			t.Fatal("the limit sent no barrier")
		}
		if !free {
			t.Error("the limit sent its barrier with the loop's lock held")
		}
		wantLost(t, r, 0)
		r.startedAt("sess-1", settled) // its fact was sent before the barrier
		run()
		drainRecord(t, r)
		if texts := heldTexts(rec); !slices.Equal(texts, []string{unboundAnswer}) {
			t.Errorf("the record holds %q, want the answer in the start that settled before the limit", texts)
		}
		wantLost(t, r, 0)
	})
	t.Run("a start settled at the limit", func(t *testing.T) {
		held := make(chan func(), 1)
		r, rec, c := lateAnswerRigWith(t, true, func(cfg *LoopConfig, r *loopRig, _ *heldRecorder) {
			noSession(r)
			cfg.Barrier = func(run func()) { held <- run }
		})
		decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 3301, unboundAnswer)...)
		timer := heldTimers(t, r, loopIdleClose)
		c.endEvents()
		eventually(t, "the conversation gone", r.noTalks)
		r.clock.Advance(loopIdleClose)
		timer()
		r.started("sess-1") // settled at the limit: too late for the answer
		(<-held)()
		drainRecord(t, r)
		if texts := heldTexts(rec); len(texts) != 0 {
			t.Errorf("the record holds %q, want the answer dropped at the limit", texts)
		}
		wantLost(t, r, 1)
		// The words the room said in it are that start's all the same.
		if rows := rec.rows("heard"); len(rows) != 1 || rows[0].SessionID != "sess-1" || !strings.Contains(rows[0].Text, "XYZ-37") {
			t.Errorf("heard rows %+v, want the question in sess-1", rows)
		}
	})
	t.Run("no barrier", func(t *testing.T) {
		r, rec, c := lateAnswerRigWith(t, true, func(cfg *LoopConfig, r *loopRig, _ *heldRecorder) {
			noSession(r)
			cfg.Barrier = nil
		})
		decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 3301, unboundAnswer)...)
		timer := heldTimers(t, r, loopIdleClose)
		c.endEvents()
		eventually(t, "the conversation gone", r.noTalks)
		r.clock.Advance(loopIdleClose)
		timer()
		wantLost(t, r, 1)
		r.started("sess-1")
		drainRecord(t, r)
		if texts := heldTexts(rec); len(texts) != 0 {
			t.Errorf("the record holds %q, want the answer dropped at the limit", texts)
		}
		// The words the room said in it are the late start's all the same.
		if rows := rec.rows("heard"); len(rows) != 1 || rows[0].SessionID != "sess-1" || !strings.Contains(rows[0].Text, "XYZ-37") {
			t.Errorf("heard rows %+v, want the question in sess-1", rows)
		}
	})
}

// refusedWith reports whether c answered call id refused, why.
func refusedWith(c *fakeTalk, id, why string) bool {
	return slices.ContainsFunc(c.answersNow(), func(a fakeAnswer) bool {
		return a.callID == id && a.result.Status == tools.StatusRefused && strings.Contains(a.result.Output, why)
	})
}

// answeredOK reports whether c took call id's answer, done.
func answeredOK(c *fakeTalk, id string) bool {
	return slices.ContainsFunc(c.deliveredAnswersNow(), func(a fakeAnswer) bool {
		return a.callID == id && a.result.Status == tools.StatusOK
	})
}

// TestAWakeWhoseWordsNoMeetingKeepsOpensNothing fails if a wake opens a voice
// when its words are no meeting's: its meeting was deleted or discarded, the
// line it was said in was deleted, its words were lost, or no meeting stores
// them. The error sound plays, and the log says why, with no word. A wake that
// is not decided yet opens, as does one said outside a deleted line, or in a
// meeting other than the deleted one.
func TestAWakeWhoseWordsNoMeetingKeepsOpensNothing(t *testing.T) {
	runParallel(t)
	for _, c := range []struct {
		name  string
		drop  func(r *loopRig)
		owner meeting.Owner
		line  string // "" for a wake that opens
	}{
		{"its meeting deleted", func(r *loopRig) { r.ended("sess-1"); r.l.SessionsDeleted([]string{"sess-1"}) }, decided("sess-1"), "voice: refused a wake of deleted meeting sess-1"},
		{"its meeting discarded", func(r *loopRig) { r.ended("sess-1"); r.deleted("sess-1") }, decided("sess-1"), "voice: refused a wake of deleted meeting sess-1"},
		{"its line deleted", func(r *loopRig) { r.l.SegmentsDeleted("sess-1", allSpans) }, decided("sess-1"), "voice: refused a wake of meeting sess-1: " + refusedErased},
		{"its words lost", func(r *loopRig) {
			r.lost("sess-1", meeting.Span{From: r.clock.Now().Add(-500 * time.Millisecond), To: r.clock.Now().Add(-500 * time.Millisecond)})
		}, decided("sess-1"), "voice: refused a wake of meeting sess-1: " + refusedLost},
		{"no meeting stores its words", func(r *loopRig) { r.ended("sess-1") }, decided(""), "voice: refused a wake of meeting : " + refusedUnbound},
		{"not decided yet, of a deleted meeting's ending", func(r *loopRig) { r.ended("sess-1"); r.l.SessionsDeleted([]string{"sess-1"}) }, undecided("sess-1", 5), ""},
		{"said after a deleted line", func(r *loopRig) {
			r.l.SegmentsDeleted("sess-1", []meeting.Span{{From: loopBase.Add(-time.Hour), To: loopBase.Add(-time.Minute)}})
		}, decided("sess-1"), ""},
		{"said after lost words", func(r *loopRig) {
			r.lost("sess-1", meeting.Span{From: r.clock.Now().Add(-4 * time.Second), To: r.clock.Now().Add(-4 * time.Second)})
		}, decided("sess-1"), ""},
		{"of a meeting other than the deleted one", func(r *loopRig) { r.l.SessionsDeleted([]string{"sess-0"}) }, decided("sess-1"), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			c.drop(r)
			r.heard(r.result("Wispr, what is happening?", true), placed(c.owner))
			if c.line == "" {
				r.waitOpen()
				if r.logged("refused a wake") {
					t.Errorf("the log holds %q, want no refusal", r.logsNow())
				}
				return
			}
			r.noOpen("a wake whose words no meeting keeps opened a conversation", 100*time.Millisecond)
			if r.exchangeOpen() {
				t.Error("a wake whose words no meeting keeps opened an exchange")
			}
			eventually(t, "the error sound", func() bool { return r.count("error_sound") == 1 })
			if i := slices.IndexFunc(r.timingLines(), func(l timingLine) bool { return l.event == "error_sound" }); r.timingLines()[i].sessionID != r.recording() {
				t.Errorf("the error sound's timing line names %q, want the meeting recording, %q", r.timingLines()[i].sessionID, r.recording())
			}
			waitSounds(t, r.l)
			if n := r.count("wake_chime_queued"); n != 0 {
				t.Errorf("the refused wake played %d wake sounds, want none", n)
			}
			if !r.logged(c.line) {
				t.Errorf("the log holds %q, want %q", r.logsNow(), c.line)
			}
			if r.logged("happening") {
				t.Errorf("the log holds %q: a word of the refused wake", r.logsNow())
			}
		})
	}
}

// TestACallIsRefusedOnceTheWordsItHeardAreNoMeetingsWords fails if a call runs
// on, or is answered done, once the words its exchange heard are no meeting's:
// its meeting was deleted before the start that took its words, its words were
// lost or their line deleted as it ran, or a fact decided them into a deleted
// line after the delete. The journal names the exchange and the meeting, with
// no word. Its control is the same call where the deleted or lost words are
// others, or the words were decided into another meeting: it is answered.
func TestACallIsRefusedOnceTheWordsItHeardAreNoMeetingsWords(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name+", its meeting deleted before its start", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.setSession("")
			c := r.wake("what is happening?")
			c.call(t, "c1", r.clock.Now())
			c.barrier(t)
			r.l.SessionsDeleted([]string{"sess-2"})
			r.started("sess-2") // decides the exchange's words to the deleted meeting
			eventually(t, "the call refused", func() bool { return refusedWith(c, "c1", refusedDeleted) })
			if runs := r.tools.runsNow(); len(runs) != 0 {
				t.Errorf("the call ran: %+v", runs)
			}
			// A kept conversation finishes its exchange first, as at a delete
			// of its meeting's session.
			r.quiet()
			eventually(t, "the conversation of the deleted meeting closed", c.isClosed)
			if !r.logged("voice: refused a call of exchange 1 of meeting sess-2: " + refusedDeleted) {
				t.Errorf("the log holds %q, want the refused call named", r.logsNow())
			}
			drainRecord(t, r)
			if rows := r.rec.all(); slices.ContainsFunc(rows, func(it storage.VoiceItem) bool { return it.SessionID == "sess-2" }) {
				t.Errorf("rows %+v were written for the deleted meeting", rows)
			}
		})
		for _, d := range []struct {
			name   string
			covers bool
			drop   func(r *loopRig, words []Word)
			why    string
		}{
			{"its words lost", true, func(r *loopRig, w []Word) { r.lost("sess-1", meeting.Span{From: w[1].At, To: w[1].At}) }, refusedLost},
			{"its line deleted", true, func(r *loopRig, w []Word) {
				r.l.SegmentsDeleted("sess-1", []meeting.Span{{From: w[1].At.Add(-time.Second), To: w[1].At.Add(time.Second)}})
			}, refusedErased},
			{"control: words lost before it", false, func(r *loopRig, w []Word) {
				r.lost("sess-1", meeting.Span{From: w[0].At.Add(-time.Minute), To: w[0].At.Add(-time.Minute)})
			}, refusedLost},
			{"control: a line deleted before it", false, func(r *loopRig, w []Word) {
				r.l.SegmentsDeleted("sess-1", []meeting.Span{{From: w[0].At.Add(-time.Hour), To: w[0].At.Add(-time.Minute)}})
			}, refusedErased},
		} {
			t.Run(lc.name+", "+d.name, func(t *testing.T) {
				r := newLoopRig(t, lc.keeps, nil)
				r.tools.hold = true
				tr := r.result("Wispr, what is happening?", true)
				r.l.Heard(tr)
				c := r.waitOpen()
				c.call(t, "c1", r.clock.Now())
				r.tools.waitRun(t)
				d.drop(r, tr.Words)
				if !d.covers {
					r.tools.release("c1", okResult)
					eventually(t, "the call answered", func() bool { return answeredOK(c, "c1") })
					if r.logged("refused a call") {
						t.Errorf("the log holds %q, want no refusal", r.logsNow())
					}
					return
				}
				eventually(t, "the call refused", func() bool { return refusedWith(c, "c1", d.why) })
				if ctx := r.tools.ctxOf("c1"); ctx == nil || ctx.Err() == nil {
					t.Error("the refused call runs on")
				}
				if !r.logged("voice: refused a call of exchange 1 of meeting sess-1: " + d.why) {
					t.Errorf("the log holds %q, want the refused call named", r.logsNow())
				}
				r.tools.release("c1", okResult)
				never(t, "the refused call answered done", 100*time.Millisecond, func() bool { return answeredOK(c, "c1") })
				if d.why == refusedErased { // a conversation that heard deleted words closes, once its exchange ends
					r.quiet()
					eventually(t, "the conversation that heard the deleted line closed", c.isClosed)
				}
			})
		}
		for _, later := range []struct {
			name    string
			decide  func(r *loopRig)
			refused bool
		}{
			{"decided into the deleted line after the delete", func(r *loopRig) {
				r.l.Apply(meeting.Settled{Session: "sess-1", Epoch: 5, Why: meeting.SettleFailed})
			}, true},
			{"control: decided into the next meeting", func(r *loopRig) {
				r.ended("sess-1")
				r.l.Apply(meeting.Started{Session: "sess-2", Seq: 2, SettledAt: r.clock.Now(), Epochs: []uint64{5}})
			}, false},
			// The call heard them at once; they are now words of a deleted line.
			{"decided into the next meeting, whose line is deleted", func(r *loopRig) {
				r.ended("sess-1")
				r.l.Apply(meeting.Started{Session: "sess-2", Seq: 2, SettledAt: r.clock.Now(), Epochs: []uint64{5}})
				r.l.SegmentsDeleted("sess-2", allSpans)
			}, true},
		} {
			t.Run(lc.name+", words "+later.name, func(t *testing.T) {
				r := newLoopRig(t, lc.keeps, nil)
				r.tools.hold = true
				// A wake said while sess-1 is saved: its exchange is sess-1's,
				// its words wait for the end's outcome.
				r.heard(r.result("Wispr, what is happening?", true), &meeting.Placement{Meeting: decided("sess-1"), Before: undecided("sess-1", 5), After: undecided("sess-1", 5)})
				c := r.waitOpen()
				c.call(t, "c1", r.clock.Now())
				r.tools.waitRun(t)
				r.l.SegmentsDeleted("sess-1", allSpans)
				never(t, "the call refused before its words were decided", 100*time.Millisecond, func() bool { return len(c.answersNow()) > 0 })
				later.decide(r)
				if later.refused {
					eventually(t, "the call refused", func() bool { return refusedWith(c, "c1", refusedErased) })
					if !r.logged("voice: refused a call of exchange 1 of meeting sess-1: " + refusedErased) {
						t.Errorf("the log holds %q, want the refused call named", r.logsNow())
					}
					return
				}
				r.tools.release("c1", okResult)
				eventually(t, "the call answered", func() bool { return answeredOK(c, "c1") })
			})
		}
	}
}

// TestASeedHoldsOnlyWordsItsMeetingKeeps fails if a new conversation's seed
// holds the room's words of another meeting, words not decided yet into its
// own, or words decided into a deleted line of it, or lacks its meeting's
// words: those said before another meeting ended, or decided into its meeting
// after they were said.
func TestASeedHoldsOnlyWordsItsMeetingKeeps(t *testing.T) {
	runParallel(t)
	t.Run("a start with no end between", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		r.hear("ALPHA-MARK the budget is due.", true)
		r.started("sess-2")
		r.hear("BRAVO-MARK the launch moved.", true)
		c := r.wake("what is happening?")
		if seedHas(c.start.Seed, "ALPHA-MARK") || !seedHas(c.start.Seed, "BRAVO-MARK") {
			t.Errorf("the seed of sess-2 is %+v, want its own words and none of sess-1's", c.start.Seed)
		}
	})
	t.Run("a result split between two owners", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		tr := r.result("ALPHA-MARK budget BRAVO-MARK launch", true)
		r.heard(tr, &meeting.Placement{Meeting: decided("sess-1"), Before: decided("sess-1"), After: undecided("", 1), Split: 2})
		c := r.wake("what is happening?")
		if !seedHas(c.start.Seed, "ALPHA-MARK") || seedHas(c.start.Seed, "BRAVO-MARK") {
			t.Errorf("the seed of sess-1 is %+v, want the words before the split and none after it", c.start.Seed)
		}
	})
	t.Run("an end after the next start", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		r.hear("ALPHA-MARK the budget is due.", true)
		r.started("sess-2")
		r.hear("BRAVO-MARK the launch moved.", true)
		r.l.Apply(meeting.Ended{Session: "sess-1"})
		r.l.RedCheckFailed() // its timing line names the meeting recording
		eventually(t, "the error sound", func() bool { return r.count("error_sound") == 1 })
		if i := slices.IndexFunc(r.timingLines(), func(l timingLine) bool { return l.event == "error_sound" }); r.timingLines()[i].sessionID != "sess-2" {
			t.Errorf("after the end of sess-1 the meeting recording is %q, want sess-2", r.timingLines()[i].sessionID)
		}
		c := r.wake("what is happening?")
		if seedHas(c.start.Seed, "ALPHA-MARK") || !seedHas(c.start.Seed, "BRAVO-MARK") {
			t.Errorf("the seed of sess-2 is %+v, want its own words and none of sess-1's", c.start.Seed)
		}
	})
	t.Run("words decided into the meeting after they were said", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		r.heard(r.result("CHARLIE-MARK the budget is due.", true), placed(undecided("sess-1", 7)))
		c1 := r.wake("what is happening?")
		if seedHas(c1.start.Seed, "CHARLIE-MARK") {
			t.Errorf("the seed %+v holds words not decided into its meeting yet", c1.start.Seed)
		}
		r.quiet()
		eventually(t, "the conversation closed", c1.isClosed)
		r.l.Apply(meeting.Settled{Session: "sess-1", Epoch: 7, Why: meeting.SettleFailed})
		c2 := r.wake("and now?")
		if !seedHas(c2.start.Seed, "CHARLIE-MARK") {
			t.Errorf("the seed %+v lacks words decided into its meeting", c2.start.Seed)
		}
	})
	t.Run("saved turns of another meeting", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		c1 := r.wake("what is happening?")
		c1.setSaved(turn("user", "SAVED-MARK what is happening?"))
		c1.say(t, "It is in review.")
		r.quiet()
		eventually(t, "the conversation closed", c1.isClosed)
		r.started("sess-2")
		c2 := r.wake("and now?")
		if seedHas(c2.start.Seed, "SAVED-MARK") {
			t.Errorf("the seed of sess-2 %+v holds a saved turn of sess-1", c2.start.Seed)
		}
	})
	t.Run("saved turns among lost words", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		c1 := r.wake("what is happening?")
		c1.setSaved(SeedTurn{Role: "user", Text: "SAVED-LOST what is happening?", At: loopBase}, SeedTurn{Role: "user", Text: "SAVED-KEPT and now?", At: loopBase.Add(time.Minute)})
		c1.say(t, "It is in review.")
		r.quiet()
		eventually(t, "the conversation closed", c1.isClosed)
		r.lost("sess-1", meeting.Span{From: loopBase, To: loopBase})
		c2 := r.wake("and now?")
		if seedHas(c2.start.Seed, "SAVED-LOST") || !seedHas(c2.start.Seed, "SAVED-KEPT") {
			t.Errorf("the seed is %+v, want the saved turn said after the lost words and not the one among them", c2.start.Seed)
		}
	})
	t.Run("words decided into a deleted line", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		tr := r.result("ECHO-MARK the budget is due.", true)
		r.heard(tr, placed(undecided("sess-1", 7)))
		r.l.SegmentsDeleted("sess-1", []meeting.Span{{From: tr.Words[0].At, To: tr.Words[len(tr.Words)-1].At}})
		r.l.Apply(meeting.Settled{Session: "sess-1", Epoch: 7, Why: meeting.SettleFailed})
		r.clock.Advance(5 * time.Second)
		r.hear("FOXTROT-MARK the launch moved.", true)
		c := r.wake("what is happening?")
		if seedHas(c.start.Seed, "ECHO-MARK") || !seedHas(c.start.Seed, "FOXTROT-MARK") {
			t.Errorf("the seed is %+v, want the words after the deleted line and none in it", c.start.Seed)
		}
	})
}

// TestAConversationOfAnotherMeetingIsNotReused fails if a wake of a meeting
// that started after the kept conversation's meeting, with no end between,
// reuses that conversation: it opens its own, and the old one closes.
func TestAConversationOfAnotherMeetingIsNotReused(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	c1 := r.wake("what is happening?")
	r.quiet()
	eventually(t, "the input muted", c1.muted)
	r.started("sess-2")
	c2 := r.wake("and now?")
	if c2 == c1 {
		t.Fatal("the wake of sess-2 reused the conversation of sess-1")
	}
	eventually(t, "the conversation of sess-1 closed", c1.isClosed)
}

// TestAConversationSeededWithDeletedWordsTakesNoNewExchange fails if a
// conversation whose seed holds words of a deleted line, though none of its
// exchanges heard one, takes the next exchange, or if it is cut short in the
// exchange it is in. In no exchange, it closes at the delete, and the next wake
// opens a conversation whose seed holds none of those words. In an exchange, its
// call, which heard none of them, is answered, and it closes at that exchange's
// end. The control deletes a line the seed does not hold: the next wake goes on
// in the same conversation.
func TestAConversationSeededWithDeletedWordsTakesNoNewExchange(t *testing.T) {
	runParallel(t)
	seededRig := func(t *testing.T, keeps bool) (*loopRig, meeting.Span) {
		r := newLoopRig(t, keeps, nil)
		tr := r.result("GOLF-MARK the budget is due.", true)
		r.l.Heard(tr)
		r.clock.Advance(5 * time.Second)
		return r, meeting.Span{From: tr.Words[0].At, To: tr.Words[len(tr.Words)-1].At}
	}
	for _, c := range []struct {
		name   string
		seeded bool
	}{
		{"a line its seed holds", true},
		{"control: a line its seed does not hold", false},
	} {
		t.Run("in no exchange, "+c.name, func(t *testing.T) {
			r, span := seededRig(t, true)
			c1 := r.wake("what is happening?")
			if !seedHas(c1.start.Seed, "GOLF-MARK") {
				t.Fatalf("control: the seed %+v does not hold the room's words before the wake", c1.start.Seed)
			}
			r.quiet()
			eventually(t, "the input muted", c1.muted)
			if !c.seeded {
				span = meeting.Span{From: loopBase.Add(-time.Hour), To: loopBase.Add(-59 * time.Minute)}
			}
			r.l.SegmentsDeleted("sess-1", []meeting.Span{span})
			if c.seeded {
				eventually(t, "the seeded conversation closed at the delete", c1.isClosed)
			}
			if !c.seeded {
				r.clock.Advance(time.Second)
				r.hear("Wispr, and now?", true)
				select {
				case <-r.voice.opened:
					t.Fatal("the wake opened a new conversation after a delete of a line its seed does not hold")
				case <-time.After(100 * time.Millisecond):
				}
				if c1.isClosed() {
					t.Fatal("the conversation closed at a delete of a line its seed does not hold")
				}
				return
			}
			c2 := r.wake("and now?")
			if c2 == c1 {
				t.Fatal("the next wake went on in the conversation whose seed holds the deleted words")
			}
			if seedHas(c2.start.Seed, "GOLF-MARK") {
				t.Errorf("the new conversation's seed %+v holds the deleted words", c2.start.Seed)
			}
		})
	}
	t.Run("in no exchange, a line its saved turns hold", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		c1 := r.wake("what is happening?")
		c1.setSaved(SeedTurn{Role: "user", Text: "SAVED-MARK what is happening?", At: loopBase.Add(-time.Minute)})
		c1.say(t, "It is in review.")
		r.quiet()
		eventually(t, "the input muted", c1.muted)
		r.clock.Advance(loopIdleClose)
		eventually(t, "the idle conversation closed", c1.isClosed)
		c2 := r.wake("and now?")
		if !seedHas(c2.start.Seed, "SAVED-MARK") {
			t.Fatalf("control: the seed %+v does not hold the saved turn", c2.start.Seed)
		}
		r.quiet()
		eventually(t, "the input muted", c2.muted)
		r.l.SegmentsDeleted("sess-1", []meeting.Span{{From: loopBase.Add(-time.Minute), To: loopBase.Add(-time.Minute)}})
		eventually(t, "the conversation seeded with the saved turn closed at the delete", c2.isClosed)
	})
	for _, lc := range lifecycles {
		t.Run("in an exchange, "+lc.name, func(t *testing.T) {
			r, span := seededRig(t, lc.keeps)
			r.tools.hold = true
			c1 := r.wake("what is happening?")
			c1.call(t, "c1", r.clock.Now())
			r.tools.waitRun(t)
			r.l.SegmentsDeleted("sess-1", []meeting.Span{span})
			never(t, "the conversation closed in its exchange", 100*time.Millisecond, c1.isClosed)
			r.tools.release("c1", tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK})
			eventually(t, "the call's answer, done", func() bool { return answeredOK(c1, "c1") })
			c1.say(t, "It is in review.")
			r.quietPastWork()
			eventually(t, "the conversation closed at its exchange's end", c1.isClosed)
			drainRecord(t, r)
			if rows := r.rec.rows("heard"); len(rows) != 0 {
				t.Errorf("heard rows %+v, want none from a conversation whose seed holds deleted words", rows)
			}
		})
	}
}

// refusingRecorder is heldRecorder that refuses the next delivery write, while
// refuse is set, as the store refuses a write over a span a line delete
// erased. Its erasure rows are the fake's.
type refusingRecorder struct {
	*heldRecorder
	refuse atomic.Bool
}

func (s *refusingRecorder) SetVoiceDelivery(id int64, text, status string, held bool, exchange int, speech uint64, from, to time.Time) (bool, error) {
	if s.refuse.CompareAndSwap(true, false) {
		return false, storage.ErrVoiceItemErased
	}
	return s.heldRecorder.SetVoiceDelivery(id, text, status, held, exchange, speech, from, to)
}

// refusedWrite is a kept conversation c of meeting sess-1 over a real store.
// Its seed holds a word said before its wake, at seedAt. Its first exchange
// leaves a said row pending. Its second exchange hears its wake from from to
// t0, then more words, to a later time. A line delete then erases the part
// after t0 and a span around the seed word (erased), with no notice yet, and
// the answer's decision, which moves the row to the second exchange's whole
// span, is refused as erased. The row's fallback, at its own span in the
// first exchange, is stored.
type refusedWrite struct {
	r                *loopRig
	c                *fakeTalk
	store            *storage.SQLiteStore
	seedAt, from, t0 time.Time
	erased           []storage.ErasedSpan
}

// unreadErasures is the store whose erasure rows cannot be read.
type unreadErasures struct{ *storage.SQLiteStore }

func (unreadErasures) VoiceErasures(string) ([]storage.ErasedSpan, error) {
	return nil, errors.New("store unavailable")
}

func newRefusedWrite(t *testing.T, recorder func(*storage.SQLiteStore) Recorder) *refusedWrite {
	t.Helper()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateSession("sess-1", loopBase.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	w := &refusedWrite{store: store}
	w.r = newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) { cfg.Recorder = recorder(store) })
	r := w.r
	seed := r.result("WS-MARK the budget is due.", true)
	r.l.Heard(seed)
	w.seedAt = seed.Words[0].At
	r.clock.Advance(5 * time.Second)
	w.c = r.wake("FIRST-MARK question")
	c := w.c
	if !seedHas(c.start.Seed, "WS-MARK") {
		t.Fatalf("control: the seed %+v does not hold the word said before the wake", c.start.Seed)
	}
	c.setPending(1)
	c.send(TalkEvent{Kind: Said, Speech: 11, Text: "A provisional answer.", Fragment: "answer"})
	c.send(TalkEvent{Kind: SpeechEnded, Speech: 11})
	r.quietPastWork()
	drainRecord(t, r)
	r.hear("Wispr, SECOND-MARK question", true)
	eventually(t, "second exchange", r.exchangeOpen)
	c.send(TalkEvent{Kind: SpeechStarted, Speech: 12})
	r.l.mu.Lock()
	w.from, w.t0 = r.l.saidSpanLocked(r.l.ex)
	r.l.mu.Unlock()
	r.clock.Advance(2 * time.Second)
	r.hear("and THIRD-MARK more", true)
	r.l.mu.Lock()
	_, to := r.l.saidSpanLocked(r.l.ex)
	r.l.mu.Unlock()
	if w.t0.Sub(w.from) < 300*time.Millisecond || !to.After(w.t0.Add(time.Second)) {
		t.Fatalf("control: the second exchange's span is %v to %v, then to %v", w.from, w.t0, to)
	}
	w.erased = []storage.ErasedSpan{
		{From: w.t0.Add(time.Millisecond), To: to},
		{From: w.seedAt.Add(-100 * time.Millisecond), To: w.seedAt.Add(300 * time.Millisecond)},
	}
	const sqlTime = "2006-01-02T15:04:05.000000000Z07:00"
	for _, s := range w.erased {
		if _, err := store.DB().Exec(`INSERT INTO voice_question_erasures(session_id, heard_from, heard_to) VALUES (?, ?, ?)`,
			"sess-1", s.From.UTC().Format(sqlTime), s.To.UTC().Format(sqlTime)); err != nil {
			t.Fatal(err)
		}
	}
	c.send(TalkEvent{Kind: Delivered, Speech: 12, Fragments: []string{"answer"}, Outcome: OutcomeConfirmed})
	r.clock.Advance(loopSaidSettle)
	drainRecord(t, r)
	items, err := store.VoiceItems("sess-1")
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(items, func(item storage.VoiceItem) bool { return item.Kind == "said" }); i < 0 ||
		items[i].Status != storage.VoiceDeliveryUnknown || items[i].Exchange != 1 {
		t.Fatalf("control: the store did not refuse the move and keep the row in its own exchange: %+v", items)
	}
	return w
}

// wakeAt hears a wake whose words were all said at at.
func (w *refusedWrite) wakeAt(at time.Time, question string) {
	tr := w.r.result("Wispr, "+question, true)
	for i := range tr.Words {
		tr.Words[i].At = at
	}
	tr.From = at
	w.r.l.Heard(tr)
}

// refusedWake checks that the last wake opened nothing, with the error sound
// and the wake line of an erased line.
func (w *refusedWrite) refusedWake(t *testing.T, sounds int) {
	t.Helper()
	r := w.r
	r.noOpen("a wake among erased words opened a conversation", 100*time.Millisecond)
	if r.exchangeOpen() {
		t.Error("a wake among erased words opened an exchange")
	}
	eventually(t, "the error sound", func() bool { return r.count("error_sound") == sounds+1 })
	if line := fmt.Sprintf(wakeRefused, "sess-1", refusedErased); !r.logged(line) {
		t.Errorf("the log holds %q, want %q", r.logsNow(), line)
	}
}

// TestARefusedRowWriteAppliesTheStoresSpansBeforeTheNotice fails if, when the
// store refuses a said row's write as erased, the loop waits for the delete's
// notice, or takes another span than the store's erased ones. Before the
// notice: the conversation that heard erased words closes, discarded, at the
// end of its exchange; a later wake said in the part of the write's span that
// was not erased is answered; and a later wake said in an erased span the
// write did not cover is refused. The late notice then closes nothing more and
// keeps no span twice.
func TestARefusedRowWriteAppliesTheStoresSpansBeforeTheNotice(t *testing.T) {
	runParallel(t)
	w := newRefusedWrite(t, func(s *storage.SQLiteStore) Recorder { return s })
	r, c := w.r, w.c
	if c.isClosed() {
		t.Fatal("the conversation closed before its exchange ended")
	}
	c.send(TalkEvent{Kind: SpeechEnded, Speech: 12})
	r.quietPastWork()
	eventually(t, "the conversation closed at its exchange's end", c.isClosed)
	r.l.mu.Lock()
	saved := slices.Clone(r.l.saved)
	r.l.mu.Unlock()
	if len(saved) != 0 {
		t.Errorf("the closed conversation was saved: %+v", saved)
	}
	w.wakeAt(w.from, "is it done?")
	c2 := r.waitOpen()
	if r.logged("refused a wake") {
		t.Errorf("the log holds %q, want no refusal of a wake outside the erased spans", r.logsNow())
	}
	if seedHas(c2.start.Seed, "WS-MARK") {
		t.Errorf("the next seed %+v holds an erased word", c2.start.Seed)
	}
	r.quietPastWork()
	eventually(t, "the input muted", c2.muted)
	sounds := r.count("error_sound")
	w.wakeAt(w.seedAt, "what was due?")
	w.refusedWake(t, sounds)
	spans, err := w.store.VoiceErasures("sess-1")
	if err != nil || len(spans) != len(w.erased) {
		t.Fatalf("control: the store reads %+v (%v), want its %d spans", spans, err, len(w.erased))
	}
	r.l.SegmentsDeleted("sess-1", spans)
	never(t, "the later conversation closed at the notice", 100*time.Millisecond, c2.isClosed)
	r.l.mu.Lock()
	kept := len(r.l.erased["sess-1"])
	r.l.mu.Unlock()
	if kept != len(w.erased) {
		t.Errorf("the loop keeps %d erased spans after the notice, want the store's %d", kept, len(w.erased))
	}
}

// TestAnErasedWriteWhoseSpansCannotBeReadClosesItsMeetingsConversations fails
// if, when the store refuses a said row's write as erased and the meeting's
// erased spans cannot be read, a conversation of the meeting goes on: each
// closes as after a line delete, a kept one at the end of its exchange, with
// a log line of the failed read that holds no word. No span is kept: the next
// seed holds nothing said before, and a later wake in the write's span is
// answered, until the delete's notice brings the spans, and a wake in one is
// refused. The control reads a span that the conversation neither heard nor
// was seeded with: it goes on.
func TestAnErasedWriteWhoseSpansCannotBeReadClosesItsMeetingsConversations(t *testing.T) {
	runParallel(t)
	t.Run("control: the read gives a span it did not hear", func(t *testing.T) {
		rec := &refusingRecorder{heldRecorder: &heldRecorder{fakeLoopRecorder: &fakeLoopRecorder{}}}
		rec.addErasure("sess-1", storage.ErasedSpan{From: loopBase.Add(-time.Hour), To: loopBase.Add(-59 * time.Minute)})
		r := newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) { cfg.Recorder = rec })
		c := r.wake("first question")
		c.setPending(1)
		c.send(TalkEvent{Kind: Said, Speech: 11, Text: "A provisional answer.", Fragment: "answer"})
		c.send(TalkEvent{Kind: SpeechEnded, Speech: 11})
		r.quietPastWork()
		drainRecord(t, r)
		r.hear("Wispr, another question", true)
		eventually(t, "second exchange", r.exchangeOpen)
		c.send(TalkEvent{Kind: SpeechStarted, Speech: 12})
		rec.refuse.Store(true)
		c.send(TalkEvent{Kind: Delivered, Speech: 12, Fragments: []string{"answer"}, Outcome: OutcomeConfirmed})
		r.clock.Advance(loopSaidSettle)
		drainRecord(t, r)
		eventually(t, "the refused write", func() bool { return !rec.refuse.Load() })
		drainRecord(t, r)
		c.send(TalkEvent{Kind: SpeechEnded, Speech: 12})
		r.quietPastWork()
		eventually(t, "control: the exchange's end, its input muted", c.muted)
		never(t, "the conversation closed", 100*time.Millisecond, c.isClosed)
	})
	t.Run("the read fails", func(t *testing.T) {
		w := newRefusedWrite(t, func(s *storage.SQLiteStore) Recorder { return unreadErasures{s} })
		r, c := w.r, w.c
		if c.isClosed() {
			t.Fatal("the conversation closed before its exchange ended")
		}
		c.send(TalkEvent{Kind: SpeechEnded, Speech: 12})
		r.quietPastWork()
		eventually(t, "the conversation closed at its exchange's end", c.isClosed)
		if !r.logged("voice: read the erased spans of meeting sess-1", "store unavailable") {
			t.Errorf("no log line of the failed read in %q", r.logsNow())
		}
		for _, word := range []string{"WS-MARK", "FIRST-MARK", "SECOND-MARK", "THIRD-MARK", "provisional"} {
			if r.logged(word) {
				t.Errorf("the log holds %q: a word", r.logsNow())
			}
		}
		w.wakeAt(w.from, "is it done?")
		c2 := r.waitOpen()
		if r.logged("refused a wake") {
			t.Errorf("the log holds %q, want no refusal: no span is kept", r.logsNow())
		}
		for _, turn := range c2.start.Seed.Turns {
			for _, word := range []string{"WS-MARK", "FIRST-MARK", "SECOND-MARK", "THIRD-MARK", "provisional"} {
				if strings.Contains(turn.Text, word) {
					t.Errorf("the next seed %+v holds a turn said before the refused write", c2.start.Seed)
				}
			}
		}
		r.quietPastWork()
		eventually(t, "the input muted", c2.muted)
		spans, err := w.store.VoiceErasures("sess-1")
		if err != nil || len(spans) != len(w.erased) {
			t.Fatalf("control: the store reads %+v (%v), want its %d spans", spans, err, len(w.erased))
		}
		r.l.SegmentsDeleted("sess-1", spans)
		sounds := r.count("error_sound")
		w.wakeAt(w.erased[0].From.Add(time.Millisecond), "and then?")
		w.refusedWake(t, sounds)
	})
}

// TestTurnsSavedBeforeTheirMeetingIsDecidedJoinIt fails if a conversation
// that closes before its meeting is decided loses its turns, or gives them to
// a meeting other than the one decided.
func TestTurnsSavedBeforeTheirMeetingIsDecidedJoinIt(t *testing.T) {
	runParallel(t)
	for _, c := range []struct {
		name   string
		decide func(r *loopRig)
		joins  bool
	}{
		{"decided to the next start", func(r *loopRig) { r.started("sess-2") }, true},
		{"decided to no meeting", func(r *loopRig) { r.settled("", meeting.SettleDropped); r.started("sess-2") }, false},
		{"the voice turned off before the decision", func(r *loopRig) { r.setEnabled(false); r.setEnabled(true); r.started("sess-2") }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newLoopRig(t, false, nil)
			r.setSession("")
			c1 := r.wake("what is happening?")
			c1.setSaved(turn("user", "SAVED-MARK what is happening?"))
			c1.say(t, "It is in review.")
			r.quiet()
			eventually(t, "the conversation closed", c1.isClosed)
			c.decide(r)
			next := r.wake("and when does it ship?")
			if got := seedHas(next.start.Seed, "SAVED-MARK"); got != c.joins {
				t.Errorf("the seed of sess-2 %+v holds the saved turn: %v, want %v", next.start.Seed, got, c.joins)
			}
		})
	}
}

// TestADeleteOfNoMeetingClosesNothing fails if a delete that names no meeting
// closes the conversations whose meeting is not decided yet.
func TestADeleteOfNoMeetingClosesNothing(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, false, nil)
	r.setSession("")
	c := r.wake("what is happening?")
	r.l.SessionsDeleted([]string{""})
	never(t, "the undecided conversation closed", 100*time.Millisecond, c.isClosed)
	r.l.SessionsDeleted([]string{"sess-2"})
	r.started("sess-2")
	eventually(t, "control: the conversation of the deleted meeting closed", c.isClosed)
}

// splitWake is a wake said as sess-1's end saves: its wake word is sess-1's,
// and the words after it wait in epoch 5 for the end's outcome.
var splitWake = meeting.Placement{Meeting: decided("sess-1"), Before: decided("sess-1"), After: undecided("sess-1", 5), Split: 1}

// TestAnExchangeRecordsOnlyWordsOfItsMeeting fails if the heard row of an
// exchange holds words that are not its meeting's, is written before its
// words are decided, or is not written once no word can go to its meeting;
// or if the said row of such an exchange waits for its words, or takes a span
// of words that are not its meeting's.
func TestAnExchangeRecordsOnlyWordsOfItsMeeting(t *testing.T) {
	runParallel(t)
	for _, c := range []struct {
		name  string
		then  func(r *loopRig, w []Word)
		heard string // "" for no heard row
	}{
		{"nothing decided", func(*loopRig, []Word) {}, ""},
		{"no word can go to its meeting any more", func(r *loopRig, w []Word) { r.closed("sess-1") }, "Wispr,"},
		{"its end failed", func(r *loopRig, w []Word) {
			r.l.Apply(meeting.Settled{Session: "sess-1", Epoch: 5, Why: meeting.SettleFailed})
		}, "Wispr, what is happening?"},
		{"the next meeting started", func(r *loopRig, w []Word) {
			r.ended("sess-1")
			r.l.Apply(meeting.Started{Session: "sess-2", Seq: 2, SettledAt: r.clock.Now(), Epochs: []uint64{5}})
		}, "Wispr,"},
		{"its end failed, the line of the words after the wake deleted", func(r *loopRig, w []Word) {
			r.l.SegmentsDeleted("sess-1", []meeting.Span{{From: w[1].At, To: w[len(w)-1].At}})
			r.l.Apply(meeting.Settled{Session: "sess-1", Epoch: 5, Why: meeting.SettleFailed})
		}, "Wispr,"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newLoopRig(t, false, nil)
			tr := r.result("Wispr, what is happening?", true)
			r.heard(tr, &splitWake)
			conv := r.waitOpen()
			conv.say(t, "It is in review.")
			r.quiet()
			eventually(t, "the said row", func() bool { return len(r.rec.rows("said")) == 1 })
			said := r.rec.rows("said")[0]
			from, to := tr.Words[0].At, tr.Words[0].At.Add(150*time.Millisecond)
			if said.SessionID != "sess-1" || said.HeardFrom == nil || !said.HeardFrom.Equal(from) || said.HeardTo == nil || !said.HeardTo.Equal(to) {
				t.Errorf("the said row is %+v, want sess-1's with the wake word's span %v to %v", said, from, to)
			}
			eventually(t, "the conversation closed, its work done", conv.isClosed)
			drainRecord(t, r)
			if rows := r.rec.rows("heard"); len(rows) != 0 {
				t.Fatalf("heard rows %+v were written before the exchange's words were decided", rows)
			}
			c.then(r, tr.Words)
			drainRecord(t, r)
			rows := r.rec.rows("heard")
			if c.heard == "" {
				if len(rows) != 0 {
					t.Errorf("heard rows %+v, want none", rows)
				}
				return
			}
			if len(rows) != 1 || rows[0].SessionID != "sess-1" || rows[0].Text != c.heard {
				t.Errorf("heard rows %+v, want one of sess-1 holding %q", rows, c.heard)
			}
		})
	}
}

// TestAnExchangeWhoseWordsAreAllUndecidedRecordsThemOnlyInTheirMeeting fails
// if the said row of an exchange whose words all wait for their meeting waits
// with them, or is written with a span other than the exchange's, or if its
// heard row is written in its meeting once they went to another.
func TestAnExchangeWhoseWordsAreAllUndecidedRecordsThemOnlyInTheirMeeting(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, false, nil)
	tr := r.result("Wispr, what is happening?", true)
	r.heard(tr, &meeting.Placement{Meeting: decided("sess-1"), Before: undecided("sess-1", 5), After: undecided("sess-1", 5)})
	c := r.waitOpen()
	c.say(t, "It is in review.")
	r.quiet()
	eventually(t, "the said row", func() bool { return len(r.rec.rows("said")) == 1 })
	said := r.rec.rows("said")[0]
	from, to := tr.Words[0].At, tr.Words[len(tr.Words)-1].At.Add(150*time.Millisecond)
	if said.SessionID != "sess-1" || said.HeardFrom == nil || !said.HeardFrom.Equal(from) || said.HeardTo == nil || !said.HeardTo.Equal(to) {
		t.Errorf("the said row is %+v, want sess-1's with the exchange's span %v to %v", said, from, to)
	}
	r.ended("sess-1")
	r.l.Apply(meeting.Started{Session: "sess-2", Seq: 2, SettledAt: r.clock.Now(), Epochs: []uint64{5}})
	r.closed("sess-1")
	drainRecord(t, r)
	if rows := r.rec.rows("heard"); len(rows) != 0 {
		t.Errorf("heard rows %+v, want none: every word went to sess-2", rows)
	}
}

// TestAnExchangeEndedOnAnInterimRecordsWhatItsFinalDecides fails if the heard
// row of an exchange that its meeting's end cut short while it held an
// interim is written before that interim's final decides its words, holds the
// interim's words once the final took them to another meeting or to none, or
// once no word can go to the meeting any more with no final come, or lacks the
// final's words when it took them to the exchange's meeting; if it holds the
// words before the wake word of the exchange's own wake, or the words of a
// later final that are not the interim's; or if a final with no timed words
// breaks the loop or decides the interim. The interim either opened the
// exchange (the wake's own) or joined it (the room's, after a wake).
func TestAnExchangeEndedOnAnInterimRecordsWhatItsFinalDecides(t *testing.T) {
	runParallel(t)
	const room = "what is happening"
	for _, c := range []struct {
		name  string
		wake  string // the wake said before the interim, "" when the interim is the wake's own
		text  string // the interim's
		then  func(r *loopRig, final func(meeting.Owner))
		heard string // "" for no heard row
	}{
		{"the wake's own, its final of no meeting after the close", "", "Wispr, what is happening", func(r *loopRig, final func(meeting.Owner)) {
			r.closed("sess-1")
			final(decided(""))
		}, ""},
		{"the wake's own, no final by the close", "", "Wispr, what is happening", func(r *loopRig, _ func(meeting.Owner)) { r.closed("sess-1") }, ""},
		{"the wake's own after other words, its final of the meeting", "", "So Wispr, what is happening", func(r *loopRig, final func(meeting.Owner)) {
			final(decided("sess-1"))
		}, "Wispr, what is happening"},
		{"the room's, its final of the meeting", "Wispr,", room, func(r *loopRig, final func(meeting.Owner)) {
			final(decided("sess-1"))
		}, "Wispr, what is happening"},
		{"the room's, its final of the next meeting", "Wispr,", room, func(r *loopRig, final func(meeting.Owner)) {
			r.started("sess-2")
			final(decided("sess-2"))
		}, "Wispr,"},
		{"the room's, no final by the close", "Wispr,", room, func(r *loopRig, _ func(meeting.Owner)) { r.closed("sess-1") }, "Wispr,"},
		{"the room's, a later final of the meeting that is not its, then the close", "Wispr,", room, func(r *loopRig, _ func(meeting.Owner)) {
			r.clock.Advance(2 * time.Second)
			r.heard(r.result("and it ships", true), placed(decided("sess-1")))
			drainRecord(r.t, r)
			if rows := r.rec.rows("heard"); len(rows) != 0 {
				r.t.Errorf("heard rows %+v were written when a final of other words came", rows)
			}
			r.closed("sess-1")
		}, "Wispr,"},
		{"the room's, a final with no timed words, then the close", "Wispr,", room, func(r *loopRig, _ func(meeting.Owner)) {
			untimed := r.result(room, true)
			untimed.Words, untimed.From, untimed.FromExact = nil, time.Time{}, false
			r.heard(untimed, placed(decided("sess-1")))
			drainRecord(r.t, r)
			if rows := r.rec.rows("heard"); len(rows) != 0 {
				r.t.Errorf("heard rows %+v were written when a final with no timed words came", rows)
			}
			r.closed("sess-1")
		}, "Wispr,"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newLoopRig(t, false, nil)
			if c.wake != "" {
				r.hear(c.wake, true)
			}
			interim := r.result(c.text, false)
			r.heard(interim, placed(decided("sess-1")))
			r.waitOpen()
			r.ended("sess-1")
			if r.exchangeOpen() {
				t.Fatal("control: the exchange is still open after its meeting's end")
			}
			drainRecord(t, r)
			if rows := r.rec.rows("heard"); len(rows) != 0 {
				t.Fatalf("heard rows %+v were written before the interim's final decided its words", rows)
			}
			c.then(r, func(o meeting.Owner) {
				// The interim's final: the same words, captured when the
				// interim's were, as Deepgram's are.
				final := r.result(c.text, true)
				for i := range final.Words {
					final.Words[i].At = interim.Words[i].At
				}
				final.From = interim.From
				r.heard(final, placed(o))
			})
			drainRecord(t, r)
			rows := r.rec.rows("heard")
			if c.heard == "" {
				if len(rows) != 0 {
					t.Errorf("heard rows %+v, want none", rows)
				}
				return
			}
			if len(rows) != 1 || rows[0].SessionID != "sess-1" || rows[0].Text != c.heard {
				t.Errorf("heard rows %+v, want one of sess-1 holding %q", rows, c.heard)
			}
		})
	}
}

// TestACallAfterItsMeetingClosedHearsTheInterimItsExchangeEndedWith fails if
// the close of a meeting takes from its exchange the words of the interim the
// exchange ended with: a call of the exchange made after the close hears what
// the room said, as no final replaced it, while no heard row holds those
// words, as no final can take them to the meeting any more.
func TestACallAfterItsMeetingClosedHearsTheInterimItsExchangeEndedWith(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, false, nil)
	r.heard(r.result("Wispr, what is happening", false), placed(decided("sess-1")))
	c := r.waitOpen()
	r.ended("sess-1")
	r.closed("sess-1")
	drainRecord(t, r)
	c.call(t, "c1", r.clock.Now())
	if call := r.tools.waitRun(t); call.Heard != "Wispr, what is happening" {
		t.Errorf("the call heard %q, want the interim's words", call.Heard)
	}
	drainRecord(t, r)
	if rows := r.rec.rows("heard"); len(rows) != 0 {
		t.Errorf("heard rows %+v, want none", rows)
	}
}

// TestACallOfAWakeSaidWhileItsMeetingIsSavedHearsItsQuestion fails if a call
// of an exchange opened by a wake said while its meeting was saved does not
// hear the question its exchange heard, once the next meeting's start took
// those words: the person asked it of that meeting, and the call is its
// answer. No heard row of the meeting holds them. It also fails if such a
// call hears words the next meeting stores when its exchange's wake was said
// before the meeting's recording closed, or was said after a failed end that
// stores no word, or when its exchange opened after the meeting's end; or if
// a call reaches a function once its conversation closed.
func TestACallOfAWakeSaidWhileItsMeetingIsSavedHearsItsQuestion(t *testing.T) {
	runParallel(t)
	const question = "Wispr, what is happening?"
	saved := meeting.Placement{Meeting: decided("sess-1"), Before: undecided("sess-1", 5), After: undecided("sess-1", 5)}
	// endAndStart ends sess-1, closes it, and starts sess-2 with the words of
	// epoch 5.
	endAndStart := func(r *loopRig) {
		r.ended("sess-1")
		r.closed("sess-1")
		r.l.Apply(meeting.Started{Session: "sess-2", Seq: 2, SettledAt: r.clock.Now(), Epochs: []uint64{5}})
	}
	for _, lc := range lifecycles {
		t.Run(lc.name+", a wake said while its meeting is saved", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.heard(r.result(question, true), &saved)
			c := r.waitOpen()
			endAndStart(r)
			c.call(t, "c1", r.clock.Now())
			if call := r.tools.waitRun(t); call.SessionID != "sess-1" || call.Heard != question {
				t.Errorf("the call ran as session %q hearing %q, want sess-1 hearing %q", call.SessionID, call.Heard, question)
			}
			drainRecord(t, r)
			if rows := r.rec.rows("heard"); len(rows) != 0 {
				t.Errorf("heard rows %+v, want none: sess-2 stores every word", rows)
			}
		})
		t.Run(lc.name+", control: a wake said before the close", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.heard(r.result(question, true), placed(decided("sess-1")))
			c := r.waitOpen()
			r.heard(r.result("and the gate", true), &saved) // said after the close, it joins the open exchange
			endAndStart(r)
			c.call(t, "c1", r.clock.Now())
			if call := r.tools.waitRun(t); call.Heard != question {
				t.Errorf("the call heard %q, want only %q: sess-2 stores the words said after the close", call.Heard, question)
			}
		})
		t.Run(lc.name+", control: a wake said after a failed end that stores no word", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			sealed := meeting.Placement{Meeting: decided("sess-1"), Before: undecided("", 5), After: undecided("", 5)}
			r.heard(r.result(question, true), &sealed)
			c := r.waitOpen()
			endAndStart(r)
			c.call(t, "c1", r.clock.Now())
			if call := r.tools.waitRun(t); call.Heard != "" {
				t.Errorf("the call heard %q, want nothing: sess-1 stores none of its words", call.Heard)
			}
		})
		t.Run(lc.name+", control: an exchange opened after its meeting's end", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.heard(r.result(question, true), &saved)
			first := r.waitOpen()
			endAndStart(r)
			r.heard(r.result("Wispr, and the gate?", true), placed(decided("sess-2")))
			c := r.waitOpen()
			if c == first {
				t.Fatal("the wake of sess-2 reopened the conversation of sess-1")
			}
			c.call(t, "c1", r.clock.Now())
			if call := r.tools.waitRun(t); call.SessionID != "sess-2" || call.Heard != "Wispr, and the gate?" {
				t.Errorf("the call ran as session %q hearing %q, want sess-2 hearing only its own question", call.SessionID, call.Heard)
			}
		})
		t.Run(lc.name+", control: a call once its conversation closed", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.heard(r.result(question, true), &saved)
			c := r.waitOpen()
			endAndStart(r)
			r.quiet()
			r.clock.Advance(loopCheckEvery)
			eventually(t, "the conversation closed at its exchange's quiet", c.isClosed)
			c.offer(TalkEvent{Kind: Call, Call: tools.Call{ID: "c1", Name: "dispatch_read"}, HandedAt: r.clock.Now()}, 100*time.Millisecond)
			never(t, "a call of the closed conversation reached a function", 100*time.Millisecond, func() bool { return len(r.tools.runsNow()) > 0 })
		})
	}
}

// TestACallOfAWakeSaidWhileItsMeetingIsSavedIsRefusedForADeletedLineOfTheNext
// fails if a call of an exchange opened by a wake said while its meeting was
// saved runs on, is answered done, or starts, once the words of its question
// are in a deleted line of the next meeting: that meeting's start decided
// them after the notice of the delete. Such a call heard those words, so it
// is refused as a call of a deleted line of its own meeting is, with the same
// journal line. Control: a delete of another line of the next meeting
// refuses nothing.
func TestACallOfAWakeSaidWhileItsMeetingIsSavedIsRefusedForADeletedLineOfTheNext(t *testing.T) {
	runParallel(t)
	saved := meeting.Placement{Meeting: decided("sess-1"), Before: undecided("sess-1", 5), After: undecided("sess-1", 5)}
	for _, lc := range lifecycles {
		for _, d := range []struct {
			name    string
			covers  bool
			running bool // the call runs when the delete comes; else it comes after the start
		}{
			{"a call under way, its question's line deleted", true, true},
			{"a call after the start, its question's line deleted", true, false},
			{"control: a call under way, another line deleted", false, true},
			{"control: a call after the start, another line deleted", false, false},
		} {
			t.Run(lc.name+", "+d.name, func(t *testing.T) {
				r := newLoopRig(t, lc.keeps, nil)
				r.tools.hold = true
				tr := r.result("Wispr, what is happening?", true)
				r.heard(tr, &saved)
				c := r.waitOpen()
				if d.running {
					c.call(t, "c1", r.clock.Now())
					r.tools.waitRun(t)
				}
				r.ended("sess-1")
				r.closed("sess-1")
				span := meeting.Span{From: tr.Words[1].At.Add(-time.Second), To: tr.Words[1].At.Add(time.Second)}
				if !d.covers {
					span = meeting.Span{From: tr.Words[0].At.Add(-time.Hour), To: tr.Words[0].At.Add(-time.Minute)}
				}
				r.l.SegmentsDeleted("sess-2", []meeting.Span{span}) // its notice comes before the start's fact
				r.l.Apply(meeting.Started{Session: "sess-2", Seq: 2, SettledAt: r.clock.Now(), Epochs: []uint64{5}})
				if !d.running {
					c.call(t, "c1", r.clock.Now())
				}
				if !d.covers {
					if !d.running {
						r.tools.waitRun(t)
					}
					r.tools.release("c1", okResult)
					eventually(t, "the call answered", func() bool { return answeredOK(c, "c1") })
					if r.logged("refused a call") {
						t.Errorf("the log holds %q, want no refusal", r.logsNow())
					}
					return
				}
				eventually(t, "the call refused", func() bool { return refusedWith(c, "c1", refusedErased) })
				if !r.logged("voice: refused a call of exchange 1 of meeting sess-1: " + refusedErased) {
					t.Errorf("the log holds %q, want the refused call named", r.logsNow())
				}
				if d.running {
					if ctx := r.tools.ctxOf("c1"); ctx == nil || ctx.Err() == nil {
						t.Error("the refused call runs on")
					}
					r.tools.release("c1", okResult)
				} else if runs := r.tools.runsNow(); len(runs) != 0 {
					t.Errorf("the refused call ran: %+v", runs)
				}
				never(t, "the refused call answered done", 100*time.Millisecond, func() bool { return answeredOK(c, "c1") })
			})
		}
	}
}

// TestAnEndCutsOnlyItsOwnMeetingsSounds fails if the end of a meeting cuts an
// answer sound of another meeting, or leaves its own playing.
func TestAnEndCutsOnlyItsOwnMeetingsSounds(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	cut := map[string]bool{}
	r.l.mu.Lock()
	for _, id := range []string{"sess-1", "sess-2"} {
		r.l.sounds[&loopSound{sessionID: id, answer: true, cancel: func() { cut[id] = true }}] = struct{}{}
	}
	r.l.mu.Unlock()
	r.ended("sess-1")
	r.l.mu.Lock()
	var left []string
	for s := range r.l.sounds {
		left = append(left, s.sessionID)
	}
	gotCut := maps.Clone(cut)
	r.l.mu.Unlock()
	if !gotCut["sess-1"] || gotCut["sess-2"] || !slices.Equal(left, []string{"sess-2"}) {
		t.Errorf("the end of sess-1 cut %v and left %q, want sess-1's cut and sess-2's playing", gotCut, left)
	}
}

// TestAWakeTellsTheHeldResultsTheRecordHeldAtTheWake fails if what a wake
// tells the voice of its meeting's held results is read after the wake, when
// the voice's queue runs the telling: an end of the meeting that came between
// has cleared them by then.
func TestAWakeTellsTheHeldResultsTheRecordHeldAtTheWake(t *testing.T) {
	runParallel(t)
	const answer = "Posted the note."
	r, rec, c := lateAnswerRig(t, true)
	decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 3301, answer)...)
	if texts := heldTexts(rec); !slices.Equal(texts, []string{answer}) {
		t.Fatalf("control: the record holds %q before the wake, want the held answer", texts)
	}
	gate := make(chan struct{})
	r.talkOf(t, c).ops.push(func() { <-gate }) // the voice's queue runs nothing until the gate opens
	from := len(c.contextsNow())
	r.hear("Wispr, go ahead", true)
	r.ended("sess-1")
	drainRecord(t, r)
	if texts := heldTexts(rec); len(texts) != 0 {
		t.Fatalf("control: the record holds %q after the end, want the held answers cleared", texts)
	}
	close(gate)
	eventually(t, "the held results told at the wake", func() bool {
		return slices.ContainsFunc(c.contextsNow()[from:], func(s string) bool { return strings.Contains(s, answer) })
	})
}

// TestAWakeThatOpensAKeptVoiceTellsTheHeldResultsTheRecordHeldAtTheWake fails
// if a wake that opens a voice that keeps its session, while no conversation
// closes, leaves the read of its meeting's held results to the opening: an end
// of the meeting that came right after the wake has cleared them by then.
func TestAWakeThatOpensAKeptVoiceTellsTheHeldResultsTheRecordHeldAtTheWake(t *testing.T) {
	runParallel(t)
	const answer = "Posted the note."
	r, rec, c := lateAnswerRig(t, true)
	decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 3301, answer)...)
	c.endEvents()
	eventually(t, "the conversation gone", r.noTalks)
	if texts := heldTexts(rec); !slices.Equal(texts, []string{answer}) {
		t.Fatalf("control: the record holds %q before the wake, want the held answer", texts)
	}
	r.voice = newFakeTalkVoice(true)
	r.hear("Wispr, go ahead", true)
	r.ended("sess-1") // as the wake's hold ends, before the opening runs
	drainRecord(t, r)
	if texts := heldTexts(rec); len(texts) != 0 {
		t.Fatalf("control: the record holds %q after the end, want the held answers cleared", texts)
	}
	next := r.waitOpen()
	next.toldAtOpen(t)
	if told := next.contextsNow()[0]; !strings.Contains(told, answer) {
		t.Errorf("the new voice was told %q at its open, want the held answer the record held at the wake", told)
	}
}

// scopeStore is a record with sessions ids.
func scopeStore(t *testing.T, ids ...string) *storage.SQLiteStore {
	t.Helper()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "record.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for _, id := range ids {
		if err := store.CreateSession(id, loopBase.Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

// TestAnotherSessionsEndDoesNotRefuseADeliveryUnderWay fails if an old
// meeting's end, discard or delete, reaching the loop while it stores an
// agent's message for the current meeting, makes that delivery fail as though
// the current meeting had changed: an event of one meeting touches no other.
// The control is a delete of the current meeting at the same moment, which
// must refuse the announcement.
func TestAnotherSessionsEndDoesNotRefuseADeliveryUnderWay(t *testing.T) {
	runParallel(t)
	for _, c := range []struct {
		name    string
		event   func(l *Loop)
		refused bool
	}{
		{"the old meeting's end", func(l *Loop) { l.Apply(meeting.Ended{Session: "sess-1"}) }, false},
		{"the old meeting's discard", func(l *Loop) { l.Apply(meeting.Deleted{Session: "sess-1"}) }, false},
		{"the old meeting's delete", func(l *Loop) { l.SessionsDeleted([]string{"sess-1"}) }, false},
		{"control: the current meeting's delete", func(l *Loop) { l.SessionsDeleted([]string{"sess-2"}) }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			// endedReplyRecorder (held_disable_test.go) holds the reply's write,
			// so another meeting's event can come while the delivery is under way.
			store := &endedReplyRecorder{SQLiteStore: scopeStore(t, "sess-1", "sess-2"), entered: make(chan bool, 1), release: make(chan struct{})}
			r := newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) {
				cfg.Recorder = store
				cfg.Red = func() bool { return true }
			})
			r.startSession("sess-2")
			done := make(chan error, 1)
			go func() {
				done <- r.l.Deliver(context.Background(), &envoy.Message{EventID: "evt-1", SourceSession: "agent-1", Text: "The bridge is ready.", IssuedAt: r.clock.Now()})
			}()
			select {
			case <-store.entered:
			case <-time.After(testWait):
				t.Fatal("the delivery never wrote its reply")
			}
			c.event(r.l)
			close(store.release)
			var err error
			select {
			case err = <-done:
			case <-time.After(testWait):
				t.Fatal("the delivery did not return")
			}
			if (err != nil) != c.refused {
				t.Fatalf("the delivery returned %v, want refused %v", err, c.refused)
			}
			item, found, readErr := store.VoiceReplyByEvent("evt-1")
			if readErr != nil || !found {
				t.Fatalf("read the reply: found %v, %v", found, readErr)
			}
			if announced := item.AnnouncedAt != nil; announced == c.refused {
				t.Errorf("the reply was announced %v, want %v", announced, !c.refused)
			}
		})
	}
}
