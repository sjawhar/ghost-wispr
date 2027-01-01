package voice

import (
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// TestADeleteBeforeItsStartReachesTheLoopDropsTheWordsHeardInIt fails if a
// meeting's words, heard by a conversation that opened before the meeting
// started, survive a delete of that meeting that comes after the start
// settled and before SessionStarted reaches the loop. The control is a
// delete of another meeting, which keeps them.
func TestADeleteBeforeItsStartReachesTheLoopDropsTheWordsHeardInIt(t *testing.T) {
	for _, event := range []string{"its words deleted", "it deleted", "control: another meeting deleted"} {
		t.Run(event, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			r.setSession("")
			c := r.wake("words heard before the start")
			c.toldAtOpen(t)
			r.l.mu.Lock()
			ex := r.l.ex
			if ex == nil || ex.bound {
				r.l.mu.Unlock()
				t.Fatalf("setup: want an open exchange with no session settled, got %+v", ex)
			}
			r.l.mu.Unlock()
			r.setSession("sess-2")
			switch event {
			case "its words deleted":
				r.l.SegmentsDeleted("sess-2")
			case "it deleted":
				r.l.SessionsDeleted([]string{"sess-2"})
			default:
				r.l.SessionsDeleted([]string{"sess-3"})
			}
			r.l.SessionStarted("sess-2", 2)
			r.l.mu.Lock()
			text, from, to := ex.heardText()
			deleted, noRows, sessionID := ex.deleted, ex.talk.noRows, ex.sessionID
			r.l.mu.Unlock()
			if sessionID != "sess-2" {
				t.Fatalf("setup: the exchange settled on %q, want sess-2", sessionID)
			}
			kept := strings.Contains(text, "words heard before the start") && !from.IsZero() && !to.IsZero()
			if strings.HasPrefix(event, "control") {
				if !kept || deleted || noRows {
					t.Errorf("another meeting's delete dropped this meeting's words: heard %q, deleted %v, noRows %v", text, deleted, noRows)
				}
				return
			}
			if kept || text != "" || !from.IsZero() || !to.IsZero() {
				t.Errorf("after %s the exchange still holds heard %q with span %v-%v", event, text, from, to)
			}
			if !noRows {
				t.Errorf("after %s the conversation may still record what it says", event)
			}
			if event == "it deleted" && !deleted {
				t.Errorf("after the meeting's delete the exchange is not marked deleted, so its rows can still be written")
			}
		})
	}
}

// TestACallWaitingForItsStartGetsNoneOfTheDeletedWords fails if a call the
// voice made before its meeting's start reached the loop runs with the words
// a delete of that meeting removed meanwhile. A session delete refuses the
// call, as it refuses one that comes after the delete, and the voice gets the
// refusal, in a kept conversation and in one that is not; a segment delete
// leaves it no heard text, and in a kept conversation the call still runs
// once. The control is a delete of another meeting, after which the call runs
// with the words.
func TestACallWaitingForItsStartGetsNoneOfTheDeletedWords(t *testing.T) {
	for _, lc := range lifecycles {
		for _, event := range []string{"its words deleted", "it deleted", "control: another meeting deleted"} {
			t.Run(lc.name+"/"+event, func(t *testing.T) {
				r := newLoopRig(t, lc.keeps, nil)
				r.setSession("")
				c := r.wake("words heard before the start")
				if lc.keeps {
					c.toldAtOpen(t)
				}
				c.call(t, "waiting", r.clock.Now())
				c.barrier(t)
				r.l.mu.Lock()
				waiting := len(r.l.ex.waiting)
				r.l.mu.Unlock()
				if waiting != 1 {
					t.Fatalf("setup: %d calls wait for the session, want 1", waiting)
				}
				r.setSession("sess-2")
				switch event {
				case "its words deleted":
					r.l.SegmentsDeleted("sess-2")
				case "it deleted":
					r.l.SessionsDeleted([]string{"sess-2"})
				default:
					r.l.SessionsDeleted([]string{"sess-3"})
				}
				r.l.SessionStarted("sess-2", 2)
				// A call that neither runs nor is refused fails below, by the
				// answers the voice got, not by the harness's wait.
				for deadline := time.Now().Add(callSettleWait); len(r.tools.runsNow()) == 0 && len(c.answersNow()) == 0 && time.Now().Before(deadline); {
					time.Sleep(time.Millisecond)
				}
				drainRecord(t, r)
				runs := r.tools.runsNow()
				var heard []string
				withWords := false
				for _, run := range runs {
					heard = append(heard, run.Heard)
					withWords = withWords || strings.Contains(run.Heard, "words heard before the start")
				}
				var answers []string
				refusals := 0
				for _, a := range c.answersNow() {
					if a.callID != "waiting" {
						continue
					}
					answers = append(answers, string(a.result.Status))
					if a.result.Status == tools.StatusRefused {
						refusals++
					}
				}
				switch {
				case event == "its words deleted":
					if withWords || lc.keeps && len(runs) != 1 {
						t.Errorf("after its words were deleted the waiting call ran %d times with heard %q, want none of them, and once in a kept conversation", len(runs), heard)
					}
				case event == "it deleted":
					if len(runs) != 0 || refusals != 1 || len(answers) != 1 {
						t.Errorf("after the meeting's delete the waiting call ran %d times with heard %q, and the voice got the answers %q; want no run and one answer, the refusal", len(runs), heard, answers)
					}
				default:
					if len(runs) != 1 || !withWords {
						t.Errorf("after another meeting's delete the waiting call ran %d times with heard %q, want once with the words", len(runs), heard)
					}
				}
			})
		}
	}
}

// callSettleWait bounds how long TestACallWaitingForItsStartGetsNoneOfTheDeletedWords
// waits for the waiting call to run or be refused: the loop does either at
// the start hook, on its own goroutines, in far less.
const callSettleWait = 5 * time.Second
