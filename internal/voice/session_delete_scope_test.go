package voice

import (
	"encoding/json"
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
				// Each event of the conversation, and the open's telling,
				// binds the exchange as the loop handles it (bindLocked); one
				// handled after the start below settled starts the call with
				// the words before the delete. So wait until both are handled
				// and nothing that binds is left: barrier returns once the
				// loop took its own event, which binds too, but the room's
				// turn starting is taken only once the call's events were
				// handled, and binds nothing (onTalkLocked); opsDone returns
				// once the queue that tells has run the telling.
				if !c.deliver(TalkEvent{Kind: UserSpeechStarted}) {
					t.Fatal("the loop did not read the conversation's events")
				}
				r.opsDone(t, c)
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
				switch event {
				case "its words deleted":
					if withWords || lc.keeps && len(runs) != 1 {
						t.Errorf("after its words were deleted the waiting call ran %d times with heard %q, want none of them, and once in a kept conversation", len(runs), heard)
					}
				case "it deleted":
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

// TestACallThatStartedWithWordsALineDeleteThenErasedIsRefused fails if a call
// the voice made before its meeting's start reached the loop, which the start
// then ran with the words heard before it, gets any answer but the refusal
// when a line delete of that meeting reaches the loop while it runs, or an
// answer that carries those words: the function's result can hold them. It is
// the order TestACallWaitingForItsStartGetsNoneOfTheDeletedWords does not
// take, the start before the delete. It runs a voice with a session for each
// exchange, whose conversation the delete closes at once; a kept one finishes
// its exchange first (deleteTalksLocked). The control is a line delete of
// another meeting, after which the voice gets the result with the words.
func TestACallThatStartedWithWordsALineDeleteThenErasedIsRefused(t *testing.T) {
	const words = "words heard before the start"
	for _, event := range []string{"its words deleted", "control: another meeting's words deleted"} {
		t.Run(event, func(t *testing.T) {
			control := strings.HasPrefix(event, "control")
			r := newLoopRig(t, false, nil)
			r.tools.hold = true
			r.setSession("")
			c := r.wake(words)
			c.call(t, "started", r.clock.Now())
			r.startSession("sess-2")
			run := r.tools.waitRun(t)
			if !strings.Contains(run.Heard, words) {
				t.Fatalf("setup: the call started with heard %q, want the words heard before the start", run.Heard)
			}
			deleted := "sess-2"
			if control {
				deleted = "sess-3"
			}
			r.l.SegmentsDeleted(deleted)
			out, err := json.Marshal(map[string]string{"heard": run.Heard})
			if err != nil {
				t.Fatal(err)
			}
			r.tools.release("started", tools.Result{Output: string(out), Status: tools.StatusOK})
			asked := func() (answers []string, carried bool) {
				for _, a := range c.answersNow() {
					if a.callID == "started" {
						answers = append(answers, string(a.result.Status)+" "+a.result.Output)
						carried = carried || strings.Contains(a.result.Output, words)
					}
				}
				return answers, carried
			}
			eventually(t, "an answer to the call", func() bool { answers, _ := asked(); return len(answers) > 0 })
			if control {
				if answers, carried := asked(); len(answers) != 1 || !carried {
					t.Errorf("after another meeting's line delete the voice was asked to answer the call with %q, want its result with the words", answers)
				}
				return
			}
			if _, carried := asked(); !carried {
				// Once the conversation closed, no answer can follow.
				eventually(t, "the conversation of the deleted words closed", c.isClosed)
				drainRecord(t, r)
			}
			if answers, carried := asked(); carried || len(answers) != 1 || answers[0] != string(tools.StatusRefused)+" "+Refusal(refusedErased).Output {
				t.Errorf("after the line delete of the words the call started with, the voice was asked to answer it with %q; want the refusal alone, %s", answers, Refusal(refusedErased).Output)
			}
		})
	}
}

// TestAKeptConversationAnswersACallThatStartedBeforeALineDelete fails if a
// kept conversation does not answer with its result, once, a call that the
// start ran with the words heard before it, when a line delete of that
// meeting came while the call ran and its result came after the delete,
// before the exchange's end; or if the delete does not close the
// conversation at that end. A kept conversation finishes its exchange after a
// delete (deleteTalksLocked), and a delete does not reach what a function
// already read: TestACallRepeatedAfterADeletionIsAnsweredOnce has the same
// for a session delete. The control is a line delete of another meeting,
// which leaves the conversation open.
func TestAKeptConversationAnswersACallThatStartedBeforeALineDelete(t *testing.T) {
	const words = "words heard before the start"
	for _, event := range []string{"its words deleted", "control: another meeting's words deleted"} {
		t.Run(event, func(t *testing.T) {
			control := strings.HasPrefix(event, "control")
			r := newLoopRig(t, true, nil)
			r.tools.hold = true
			r.setSession("")
			c := r.wake(words)
			c.toldAtOpen(t)
			tk := r.talkOf(t, c)
			c.call(t, "started", r.clock.Now())
			r.startSession("sess-2")
			run := r.tools.waitRun(t)
			if !strings.Contains(run.Heard, words) {
				t.Fatalf("setup: the call started with heard %q, want the words heard before the start", run.Heard)
			}
			deleted := "sess-2"
			if control {
				deleted = "sess-3"
			}
			r.l.SegmentsDeleted(deleted)
			out, err := json.Marshal(map[string]string{"heard": run.Heard})
			if err != nil {
				t.Fatal(err)
			}
			result := string(tools.StatusOK) + " " + string(out)
			r.tools.release("started", tools.Result{Output: string(out), Status: tools.StatusOK})
			answered := func() (answers []string) {
				for _, a := range c.answersNow() {
					if a.callID == "started" {
						answers = append(answers, string(a.result.Status)+" "+a.result.Output)
					}
				}
				return answers
			}
			eventually(t, "an answer to the call", func() bool { return len(answered()) > 0 })
			// The call settles after the voice took its answer; an exchange that
			// ends before that finds the call still running.
			eventually(t, "the call settled", func() bool {
				r.l.mu.Lock()
				defer r.l.mu.Unlock()
				call := tk.calls["started"]
				return call == nil || call.settled
			})
			r.quietPastWork()
			eventually(t, "the exchange to end", func() bool { return !r.exchangeOpen() })
			r.l.mu.Lock()
			closing := tk.closing
			r.l.mu.Unlock()
			drainRecord(t, r)
			if answers := answered(); len(answers) != 1 || answers[0] != result {
				t.Errorf("after %s the voice was asked to answer the call with %q, want its result alone, %q", event, answers, result)
			}
			if closing == control {
				t.Errorf("after %s the conversation is closing %v at its exchange's end, want %v", event, closing, !control)
			}
		})
	}
}
