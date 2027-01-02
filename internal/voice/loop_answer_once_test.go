package voice

import (
	"cmp"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// TestADeletionAnswersACallOnce fails if a call that a deletion's close
// refuses gets a second answer, or none, or if its row loses the result's
// outcome once the answer went. The voice turns down an answer to a call
// while one is under way or once one was delivered, as both voices do
// (fakeTalk.Answer). So the close may refuse a call only once its result
// failed or never went out: a result that the voice has, which the loop has
// not noted yet, gets no refusal, and a
// result under way that the close cancels gets the refusal once it failed. A
// result's Answer that returns only after the close, as a voice's write that
// its context does not end, holds a close at once for loopRefuseWait at most.
// Controls: a result the loop noted, and one still queued. The row reads the
// result's status or refused; a deleted session's row takes no write. Each row
// runs in a testing/synctest bubble (bubbleRig), so the close has done all it
// does before the result's Answer returns.
func TestADeletionAnswersACallOnce(t *testing.T) {
	runParallel(t)
	const (
		delivered = "delivered, not noted"
		underWay  = "under way, then cancelled"
		held      = "delivered, its Answer held past the close"
		noted     = "control: noted"
		queued    = "control: queued"
	)
	ok, refused := tools.StatusOK, tools.StatusRefused
	for _, deletion := range []struct {
		name    string
		why     string
		session bool
		run     func(*Loop)
	}{
		{"segments", refusedErased, false, func(l *Loop) { l.SegmentsDeleted("sess-1", allSpans) }},
		{"session", refusedDeleted, true, func(l *Loop) { l.SessionsDeleted([]string{"sess-1"}) }},
	} {
		for _, lc := range []struct {
			name         string
			keeps, atEnd bool
		}{
			{"a session an exchange", false, false},
			{"kept session, closed at once", true, false},
			{"kept session, closed at its exchange's end", true, true},
		} {
			for _, st := range []struct {
				name string
				// Before the deletion: the answers the voice was asked and got,
				// and whether the loop has the call open, its answer not noted.
				askedBefore, gotBefore int
				open                   bool
				// After it: what the voice was asked and what it got.
				asked, got []tools.Status
			}{
				{delivered, 1, 1, true, []tools.Status{ok}, []tools.Status{ok}},
				{held, 1, 1, true, []tools.Status{ok}, []tools.Status{ok}},
				{underWay, 1, 0, true, []tools.Status{ok, refused}, []tools.Status{refused}},
				{noted, 1, 1, false, []tools.Status{ok}, []tools.Status{ok}},
				{queued, 0, 0, true, []tools.Status{refused}, []tools.Status{refused}},
			} {
				if st.name == held && lc.atEnd {
					continue // the close waits for the queue, and the result's operation on it, as before
				}
				t.Run(deletion.name+"/"+lc.name+"/"+st.name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						r := bubbleRig(t, lc.keeps, nil)
						r.tools.hold = true
						c := r.wake("what is happening?")
						c.barrier(t)
						tk := r.talkOf(t, c)
						releaseAnswer, release := func() {}, func() {}
						switch st.name {
						case delivered, held:
							releaseAnswer = holdAnswers(t, c, false)
						case underWay:
							releaseAnswer = holdAnswers(t, c, true)
						case queued:
							entered, gate := make(chan struct{}), make(chan struct{})
							r.l.mu.Lock()
							tk.ops.push(func() { close(entered); <-gate })
							r.l.mu.Unlock()
							waitFor(t, entered, "the operation queue to reach its gate")
							release = sync.OnceFunc(func() { close(gate) })
							t.Cleanup(release)
						}
						c.call(t, "call-1", time.Time{})
						r.tools.waitRun(t)
						r.tools.release("call-1", okResult)
						synctest.Wait()
						r.l.mu.Lock()
						open := tk.calls["call-1"] != nil
						r.l.mu.Unlock()
						if asked, got := len(c.answersNow()), len(c.deliveredAnswersNow()); asked != st.askedBefore || got != st.gotBefore || open != st.open {
							t.Fatalf("control: before the deletion the voice was asked %d answers and got %d, the call open %v; want %d, %d, %v",
								asked, got, open, st.askedBefore, st.gotBefore, st.open)
						}
						if lc.keeps && !lc.atEnd {
							r.quietPastWork() // the exchange ends, and the deletion closes the session at once
							synctest.Wait()
							if r.exchangeOpen() {
								t.Fatal("control: the exchange did not end")
							}
						}
						deletion.run(r.l)
						if lc.atEnd {
							if c.isClosed() || !r.exchangeOpen() {
								t.Fatal("control: the deletion did not wait for the exchange's end")
							}
							r.quietPastWork()
						}
						synctest.Wait()
						if st.name == held {
							time.Sleep(loopRefuseWait) // on the bubble's clock, from the deletion
							synctest.Wait()
							if !c.isClosed() {
								t.Errorf("the conversation was not closed %v after the deletion, its result's Answer held", loopRefuseWait)
							}
						}
						releaseAnswer()
						release()
						synctest.Wait() // the result's operation has done all it does
						eventually(t, "the deleted conversation closed", c.isClosed)
						drainRecord(t, r)
						asked, got := answerStatuses(c)
						for _, a := range c.deliveredAnswersNow() {
							if a.result.Status == refused && a.result.Output != Refusal(deletion.why).Output {
								t.Errorf("the refusal reads %s, want %s", a.result.Output, Refusal(deletion.why).Output)
							}
						}
						if !slices.Equal(asked, st.asked) || !slices.Equal(got, st.got) {
							t.Errorf("the voice was asked to answer the call with %v and got %v, want asked %v and got %v", asked, got, st.asked, st.got)
						}
						want := string(st.got[0])
						if deletion.session {
							want = string(ok) // the result's, from before the deletion
						}
						if rows := r.rec.rows("call"); len(rows) != 1 || rows[0].Status != want {
							t.Errorf("call rows = %+v, want one that reads %s", rows, want)
						}
					})
				})
			}
		}
	}
}

// TestAPauseEndsADeletionsRefusals fails if a deletion's close refuses a call
// after a pause that came while the close waited for the call's result, which
// then failed: nothing answers a call after a pause. Nor may the pause wait for
// that result: it closes the conversation within 500 ms. Each row runs in a
// testing/synctest bubble (bubbleRig).
func TestAPauseEndsADeletionsRefusals(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := bubbleRig(t, lc.keeps, nil)
				r.tools.hold = true
				c := r.wake("what is happening?")
				c.barrier(t)
				releaseAnswer := holdAnswers(t, c, true)
				c.call(t, "call-1", time.Time{})
				r.tools.waitRun(t)
				r.tools.release("call-1", okResult)
				synctest.Wait()
				if lc.keeps {
					r.quietPastWork() // the exchange ends, and the deletion closes the session at once
					synctest.Wait()
				}
				r.l.SegmentsDeleted("sess-1", allSpans)
				synctest.Wait()
				if asked, _ := answerStatuses(c); !slices.Equal(asked, []tools.Status{tools.StatusOK}) || c.isClosed() {
					t.Fatalf("control: the close did not wait for the result under way: asked %v, closed %v", asked, c.isClosed())
				}
				at := time.Now()
				r.closeGate()
				synctest.Wait()
				c.mu.Lock()
				closed, closedAt := c.closed, c.closedAt
				c.mu.Unlock()
				if !closed || closedAt.Sub(at) > 500*time.Millisecond {
					t.Errorf("the pause closed the conversation %v, after %v; want it closed within 500ms", closed, closedAt.Sub(at))
				}
				releaseAnswer()
				time.Sleep(loopRefuseWait) // on the bubble's clock: the close's wait is over
				synctest.Wait()
				if asked, got := answerStatuses(c); !slices.Equal(asked, []tools.Status{tools.StatusOK}) || len(got) != 0 {
					t.Errorf("the voice was asked to answer the call with %v and got %v, want asked [ok] and got none after the pause", asked, got)
				}
			})
		})
	}
}

// TestACallRepeatedAfterADeletionIsAnsweredOnce fails if a call that the voice
// makes again with the ID of one not settled, once its session was deleted,
// gets a refusal beside the first one's result, or if a stop can then no longer
// cancel the first. The repeat is dropped, as it is in a session that stands.
// Controls: a call with another ID, and one with the ID of a call answered
// before, each of which gets its refusal. No call gets a row after the
// deletion. Each row runs in a testing/synctest bubble (bubbleRig).
func TestACallRepeatedAfterADeletionIsAnsweredOnce(t *testing.T) {
	runParallel(t)
	const (
		running  = "the first runs"
		stopped  = "the first runs, then a stop"
		unnoted  = "the first's result delivered, not noted"
		other    = "control: another ID"
		answered = "control: the first answered before"
	)
	ok, refused := tools.StatusOK, tools.StatusRefused
	for _, tc := range []struct {
		name  string
		again string
		want  []tools.Status // what the voice was asked, and got
	}{
		{running, "call-1", []tools.Status{ok}},
		{stopped, "call-1", nil},
		{unnoted, "call-1", []tools.Status{ok}},
		{other, "call-2", []tools.Status{refused, ok}},
		{answered, "call-1", []tools.Status{ok, refused}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := bubbleRig(t, true, nil) // a kept session goes on to its exchange's end
				r.tools.hold = true
				c := r.wake("what is happening?")
				c.barrier(t)
				var releaseAnswer func() // set when the first's Answer is held
				if tc.name == unnoted {
					releaseAnswer = holdAnswers(t, c, false)
				}
				c.call(t, "call-1", time.Time{})
				r.tools.waitRun(t)
				first := r.tools.ctxOf("call-1")
				if tc.name == unnoted || tc.name == answered {
					r.tools.release("call-1", okResult)
					synctest.Wait()
				}
				r.l.SessionsDeleted([]string{"sess-1"})
				synctest.Wait()
				if c.isClosed() || !r.exchangeOpen() {
					t.Fatal("control: the deletion did not wait for the exchange's end")
				}
				c.call(t, tc.again, time.Time{})
				synctest.Wait()
				switch tc.name {
				case stopped:
					r.l.Stop("button")
					synctest.Wait()
					if first.Err() == nil {
						t.Error("the first call still runs after the stop: its repeat took its cancel handle")
					}
				case unnoted:
					releaseAnswer()
				case running, other:
					r.tools.release("call-1", okResult)
				}
				synctest.Wait()
				asked, got := answerStatuses(c)
				if !slices.Equal(asked, tc.want) || !slices.Equal(got, tc.want) {
					t.Errorf("the voice was asked to answer with %v and got %v, want %v", asked, got, tc.want)
				}
				if runs := len(r.tools.runsNow()); runs != 1 {
					t.Errorf("the function set ran %d calls, want the first alone", runs)
				}
				drainRecord(t, r)
				if rows := r.rec.rows("call"); len(rows) != 1 {
					t.Errorf("call rows = %+v, want the first's alone", rows)
				}
			})
		})
	}
}

// TestACloseKeepsTheOutcomeOfAnAnswerThatWent fails if a close that cuts a
// call's answer in flight leaves its row refused or dropped although the answer
// went: the row shows the function's outcome, and a close overwrites it only
// for an answer that did not go. The voice has the result, the loop has not
// noted it, and a pause, the voice turned off or a session's cap closes the
// conversation then. Control: an answer the close cut before it went, whose
// row keeps refused or dropped. No close answers the call, and none waits for
// its answer: the conversation is closed before the Answer returns, and a
// pause closes it within 500 ms of the bubble's clock. After the loop's Close
// the row's late write goes nowhere, as Close ended the queue of record
// writes: the row keeps refused. A call the voice withdrew keeps cancelled,
// whatever its Answer returned. Each row runs in a testing/synctest bubble
// (bubbleRig).
func TestACloseKeepsTheOutcomeOfAnAnswerThatWent(t *testing.T) {
	runParallel(t)
	for _, ev := range []struct {
		name         string
		cut, got     string // the row of an answer the close cut, and of a result the voice got: "" is the result's own status
		kept, closes bool   // it closes a kept session too, not only one an exchange; it closes the conversation
		run          func(*loopRig, *fakeTalk)
	}{
		{"pause", "refused", "", true, true, func(r *loopRig, _ *fakeTalk) { r.closeGate() }},
		{"voice off", rowDropped, "", true, true, func(r *loopRig, _ *fakeTalk) { r.setEnabled(false) }},
		{"cap", rowDropped, "", false, true, func(r *loopRig, _ *fakeTalk) {
			r.quietPastWork()
			r.clock.Advance(loopExchangeCap + time.Second)
		}},
		{"shutdown", "refused", "refused", true, true, func(r *loopRig, _ *fakeTalk) { r.l.Close() }},
		{"withdrawn by the voice", "cancelled", "cancelled", true, false, func(_ *loopRig, c *fakeTalk) {
			c.send(TalkEvent{Kind: Cancelled, CallID: "call-1"})
		}},
	} {
		for _, lc := range lifecycles {
			if lc.keeps && !ev.kept {
				continue
			}
			for _, st := range []struct {
				name      string
				delivered bool
				status    tools.Status // the result's
				row       string       // what the record calls that status
			}{
				{"the voice got the result", true, tools.StatusOK, "ok"},
				{"the voice got an error", true, tools.StatusError, "error"},
				{"the voice got a result with no status", true, "", "ok"},
				{"control: cut before it went", false, tools.StatusOK, "ok"},
			} {
				t.Run(ev.name+"/"+lc.name+"/"+st.name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						r := bubbleRig(t, lc.keeps, nil)
						r.tools.hold = true
						c := r.wake("what is happening?")
						c.barrier(t)
						tk := r.talkOf(t, c)
						releaseAnswer := holdAnswers(t, c, !st.delivered)
						c.call(t, "call-1", time.Time{})
						r.tools.waitRun(t)
						r.tools.release("call-1", tools.Result{Output: okResult.Output, Status: st.status})
						synctest.Wait()
						r.l.mu.Lock()
						open := tk.calls["call-1"] != nil
						r.l.mu.Unlock()
						if asked, got := len(c.answersNow()), len(c.deliveredAnswersNow()); asked != 1 || (got == 1) != st.delivered || !open {
							t.Fatalf("control: before the close the voice was asked %d answers and got %d, the call open %v", asked, got, open)
						}
						at := time.Now()
						ev.run(r, c)
						synctest.Wait()
						c.mu.Lock()
						closed, closedAt := c.closed, c.closedAt
						c.mu.Unlock()
						if closed != ev.closes {
							t.Errorf("the conversation closed %v while its answer was in flight, want %v", closed, ev.closes)
						} else if ev.name == "pause" && closedAt.Sub(at) > 500*time.Millisecond {
							t.Errorf("the pause closed the conversation after %v, want at most 500ms", closedAt.Sub(at))
						}
						releaseAnswer()
						synctest.Wait() // the result's operation has done all it does
						if ev.name != "shutdown" {
							drainRecord(t, r)
						}
						asked, got := answerStatuses(c)
						wantGot, want := []tools.Status(nil), ev.cut
						if st.delivered {
							wantGot, want = []tools.Status{st.status}, cmp.Or(ev.got, st.row)
						}
						if !slices.Equal(asked, []tools.Status{st.status}) || !slices.Equal(got, wantGot) {
							t.Errorf("the voice was asked to answer the call with %q and got %q, want asked [%q] and got %q", asked, got, st.status, wantGot)
						}
						if rows := r.rec.rows("call"); len(rows) != 1 || rows[0].Status != want {
							t.Errorf("call rows = %+v, want one that reads %s", rows, want)
						}
					})
				})
			}
		}
	}
}

// TestALateRowWriteBringsBackNoErasedRow fails if the late write of a call's
// row, once the voice got the result that a pause cut, brings back the row
// that the session's deletion erased meanwhile, before the loop heard of it.
// Controls: the record holds the row, refused, before the deletion, and the
// late write runs against the erased row: the log says it found none.
func TestALateRowWriteBringsBackNoErasedRow(t *testing.T) {
	runParallel(t)
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateSession("sess-1", loopBase.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	r := newLoopRig(t, false, func(cfg *LoopConfig, _ *loopRig) { cfg.Recorder = store })
	r.tools.hold = true
	c := r.wake("what is happening?")
	c.barrier(t)
	done := make(chan struct{}) // the result's Answer returns once this is taken
	c.mu.Lock()
	c.answerDone = done
	c.mu.Unlock()
	c.call(t, "call-1", time.Time{})
	r.tools.waitRun(t)
	r.tools.release("call-1", okResult)
	eventually(t, "the voice to get the result", func() bool { return len(c.deliveredAnswersNow()) == 1 })
	r.closeGate()
	eventually(t, "the paused conversation to close", c.isClosed)
	drainRecord(t, r)
	items, err := store.VoiceItems("sess-1")
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	for _, item := range items {
		if item.Kind == "call" && item.Status == string(tools.StatusRefused) {
			id = item.ID
		}
	}
	if id == 0 {
		t.Fatalf("control: the record holds no refused call row: %+v", items)
	}
	if err := store.EndSession("sess-1", loopBase, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DeleteSession("sess-1", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.answerDone = nil
	c.mu.Unlock()
	waitFor(t, done, "the result's Answer to return")
	eventually(t, "the late write of the row", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return slices.ContainsFunc(r.logs, func(line string) bool {
			return strings.Contains(line, "record a call's status") && strings.Contains(line, sql.ErrNoRows.Error())
		})
	})
	drainRecord(t, r)
	var n int
	if err := store.DB().QueryRow(`SELECT COUNT(*) FROM voice_record WHERE id = ? OR session_id = ?`, id, "sess-1").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("the late write left %d rows of the deleted session, want none", n)
	}
}

// holdAnswers makes each later Answer of c return only once release is
// called: after the voice got the answer, or, gated, after the close cancelled
// it before it went. release lets a later Answer run through and takes the
// held one's return. A test in a testing/synctest bubble that ends early
// leaves no Answer held, which would end the whole run.
func holdAnswers(t *testing.T, c *fakeTalk, gated bool) (release func()) {
	t.Helper()
	done := make(chan struct{})
	c.mu.Lock()
	c.answerDone = done
	if gated {
		c.answerGate, c.answering = make(chan struct{}), make(chan struct{}, 8)
	}
	c.mu.Unlock()
	t.Cleanup(func() {
		select {
		case <-done:
		case <-time.After(2 * loopVoiceWait): // on the bubble's clock, past a gated Answer's own time: none is held
		}
	})
	return func() {
		t.Helper()
		c.mu.Lock()
		c.answerGate, c.answerDone = nil, nil
		c.mu.Unlock()
		waitFor(t, done, "the held Answer to return")
	}
}

// TestAFailedAnswerKeepsTheFunctionsOutcome fails if a call's row loses its
// function's outcome when the answer fails to reach the voice, or if no
// journal line says that the answer failed. The row shows the outcome, as the
// session page does for each write: a function that ran reads ok also when
// its answer failed after it. The answer fails at the end of its own time,
// with the voice's session open or ended meanwhile by the voice. Control: an
// answer that went, with no such journal line. Each row runs in a
// testing/synctest bubble (bubbleRig).
func TestAFailedAnswerKeepsTheFunctionsOutcome(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name          string
		fails, closes bool // the answer never goes; the voice ends its session while the answer is under way
	}{
		{"the answer fails", true, false},
		{"the answer fails, the voice's session ended", true, true},
		{"control: the answer went", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := bubbleRig(t, true, nil)
				r.tools.hold = true
				c := r.wake("what is happening?")
				c.barrier(t)
				releaseAnswer := holdAnswers(t, c, tc.fails)
				c.call(t, "call-1", time.Time{})
				r.tools.waitRun(t)
				r.tools.release("call-1", okResult)
				synctest.Wait()
				if tc.closes {
					c.send(TalkEvent{Kind: Closed, Err: errors.New("session expired")})
				}
				time.Sleep(loopVoiceWait) // on the bubble's clock: the answer's own time is over
				releaseAnswer()
				synctest.Wait()
				drainRecord(t, r)
				asked, got := answerStatuses(c)
				wantGot := []tools.Status{tools.StatusOK}
				if tc.fails {
					wantGot = nil
				}
				if !slices.Equal(asked, []tools.Status{tools.StatusOK}) || !slices.Equal(got, wantGot) {
					t.Fatalf("control: the voice was asked to answer the call with %v and got %v, want asked [ok] and got %v", asked, got, wantGot)
				}
				if rows := r.rec.rows("call"); len(rows) != 1 || rows[0].Status != string(tools.StatusOK) {
					t.Errorf("call rows = %+v, want one that reads the function's outcome, ok", rows)
				}
				r.mu.Lock()
				logged := slices.ContainsFunc(r.logs, func(line string) bool { return strings.HasPrefix(line, "voice: answer a function call: ") })
				r.mu.Unlock()
				if logged != tc.fails {
					t.Errorf("the journal says the answer failed: %v, want %v", logged, tc.fails)
				}
			})
		})
	}
}

// answerStatuses is the status of each answer the voice was asked, and of each
// it got.
func answerStatuses(c *fakeTalk) (asked, got []tools.Status) {
	for _, a := range c.answersNow() {
		asked = append(asked, a.result.Status)
	}
	for _, a := range c.deliveredAnswersNow() {
		got = append(got, a.result.Status)
	}
	return asked, got
}
