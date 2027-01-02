package voice

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// filingWriter files each issue, and counts them.
type filingWriter struct {
	tools.Writer
	filed chan dispatch.NewIssue
}

//nolint:gocritic // hugeParam: tools.Writer passes the issue by value.
func (w filingWriter) CreateIssue(_ context.Context, n dispatch.NewIssue) (dispatch.Created, error) {
	w.filed <- n
	return dispatch.Created{Key: "TEST-9", Link: "dispatch://TEST-9"}, nil
}

// filingStore takes every row of an act.
type filingStore struct{ tools.Store }

func (filingStore) AddVoiceItem(storage.VoiceItem) (int64, bool, error) { return 1, true, nil }
func (filingStore) SetVoiceItem(int64, *storage.VoiceItemUpdate) error  { return nil }

// TestTheRoomIsToldThatAnIssueCouldNotBeFiled fails if a filing whose project
// could not be reviewed files an issue, or leaves the room without a sign: the
// error sound plays, and the voice is told that nothing was filed, which its
// instructions have it say. The control is a filing that the review lets pass:
// it sounds no error.
func TestTheRoomIsToldThatAnIssueCouldNotBeFiled(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name   string
		review func(context.Context, *tools.ProjectQuestion) (tools.ProjectVerdict, error)
		filed  int
	}{
		{"the reviewer fails", func(context.Context, *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
			return "", errors.New("the model is away")
		}, 0},
		{"no reviewer is set", nil, 0},
		{"control: the reviewer lets it pass", func(context.Context, *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
			return tools.ProjectNamed, nil
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer := filingWriter{filed: make(chan dispatch.NewIssue, 4)}
			r := newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) {
				cfg.Tools = tools.New(&tools.Config{Writer: writer, Store: filingStore{}, NamesProject: tc.review})
			})
			c := r.wake("file an issue in garden: the gate sticks.")
			c.send(TalkEvent{Kind: Call, HandedAt: r.clock.Now(), Call: tools.Call{ID: "c1", Name: "file_issue", Args: json.RawMessage(`{"project":"GARDEN","title":"The gate sticks"}`)}})
			eventually(t, "the voice's answer", func() bool { return len(c.answersNow()) == 1 })
			c.barrier(t)
			errorSounds := func() int {
				n := 0
				for _, event := range r.timingEvents() {
					if event == "error_sound" {
						n++
					}
				}
				return n
			}
			answer := c.answersNow()[0].result
			if len(writer.filed) != tc.filed {
				t.Fatalf("%d issues filed, want %d; the voice's answer: %+v", len(writer.filed), tc.filed, answer)
			}
			if tc.filed == 1 {
				// The loop marks the exchange when it begins the sound, and the
				// sound's timing line comes later.
				r.l.mu.Lock()
				erred := r.l.ex == nil || r.l.ex.erred
				r.l.mu.Unlock()
				if answer.Status != tools.StatusOK || erred {
					t.Fatalf("a filed issue: answer %+v, error sound begun or no exchange %v; want ok, and no error sound in the open exchange", answer, erred)
				}
				return
			}
			if answer.Status != tools.StatusError || !strings.Contains(answer.Output, "nothing was filed") {
				t.Errorf("the voice is told %+v; want an error that says that nothing was filed", answer)
			}
			eventually(t, "the error sound", func() bool { return errorSounds() == 1 })
		})
	}
}

// TestTheRoomsYesFilesAnIssueInAProjectItWasAskedAbout fails if, after a review
// that is unsure of the project, the voice is not told to ask the room about it,
// if the room's yes in the same exchange or in the next does not file the issue
// once, or if another answer files it.
func TestTheRoomsYesFilesAnIssueInAProjectItWasAskedAbout(t *testing.T) {
	runParallel(t)
	const question = "Do you mean the GARDEN project?"
	review := func(_ context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
		if q.Asked == question && strings.HasSuffix(q.Answer, "yes.") {
			return tools.ProjectNamed, nil
		}
		return tools.ProjectUnsure, nil
	}
	for _, tc := range []struct {
		name, answer string
		next         bool // the room answers in the next exchange, with the wake word
		filed        int
	}{
		{"yes", "yes.", false, 1},
		{"yes, in the next exchange", "yes.", true, 1},
		{"no", "no.", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer := filingWriter{filed: make(chan dispatch.NewIssue, 4)}
			r := newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) {
				cfg.Tools = tools.New(&tools.Config{Writer: writer, Store: filingStore{}, NamesProject: review})
			})
			c := r.wake("the garden gate sticks. Please file an issue.")
			file := func(id string, answers int) tools.Result {
				c.send(TalkEvent{Kind: Call, HandedAt: r.clock.Now(), Call: tools.Call{ID: id, Name: "file_issue", Args: json.RawMessage(`{"project":"GARDEN","title":"The gate sticks"}`)}})
				eventually(t, "the voice's answer", func() bool { return len(c.answersNow()) == answers })
				return c.answersNow()[answers-1].result
			}
			if asked := file("c1", 1); asked.Status != tools.StatusRefused || !strings.Contains(asked.Output, question) || len(writer.filed) != 0 {
				t.Fatalf("the first call: %+v, %d issues filed; want the question %q and none", asked, len(writer.filed), question)
			}
			if tc.next {
				r.clock.Advance(ExchangeQuietWait + time.Second)
				eventually(t, "the exchange's end", func() bool { return !r.exchangeOpen() })
				r.hear("Wispr, "+tc.answer, true)
				eventually(t, "the next exchange", r.exchangeOpen)
			} else {
				r.hear(tc.answer, true)
			}
			if got := file("c2", 2); len(writer.filed) != tc.filed || (got.Status == tools.StatusOK) != (tc.filed == 1) {
				t.Fatalf("after %q: %+v, %d issues filed; want %d", tc.answer, got, len(writer.filed), tc.filed)
			}
		})
	}
}

func TestDeletionDropsProjectReviewContext(t *testing.T) {
	runParallel(t)
	const erased = "the porcelain lantern flickers"
	for _, tc := range []struct {
		name   string
		delete func(*loopRig)
	}{
		{"control without deletion", nil},
		{"segment", func(r *loopRig) { r.l.SegmentsDeleted("sess-1") }},
		{"session", func(r *loopRig) {
			r.endSession()
			r.l.SessionsDeleted([]string{"sess-1"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			questions := make(chan tools.ProjectQuestion, 4)
			writer := filingWriter{filed: make(chan dispatch.NewIssue, 1)}
			set := tools.New(&tools.Config{
				Writer: writer, Store: filingStore{},
				NamesProject: func(_ context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
					questions <- *q
					return tools.ProjectUnsure, nil
				},
			})
			r := newLoopRig(t, false, func(cfg *LoopConfig, _ *loopRig) { cfg.Tools = set })
			first := r.wake("file an issue for the garden, " + erased + ".")
			args := json.RawMessage(`{"project":"GARDEN","title":"A gate sticks"}`)
			first.send(TalkEvent{Kind: Call, HandedAt: r.clock.Now(), Call: tools.Call{ID: "first", Name: "file_issue", Args: args}})
			eventually(t, "the first filing asks about the project", func() bool { return len(first.answersNow()) == 1 })
			if answer := first.answersNow()[0].result; answer.Status != tools.StatusRefused || !strings.Contains(answer.Output, "Do you mean the GARDEN project?") {
				t.Fatalf("the first filing did not ask for confirmation: %+v", answer)
			}
			if len(questions) != 1 || !strings.Contains((<-questions).Room, erased) {
				t.Fatal("the first review did not see the words to erase")
			}
			r.endExchange()
			eventually(t, "the first conversation closes normally", first.isClosed)
			if tc.delete != nil {
				tc.delete(r)
			}

			call := tools.Call{ID: "second", Name: "file_issue", Args: args}
			if tc.name == "session" {
				// The loop refuses calls of a deleted session. Probe the set
				// directly to check whether it still holds that session's words.
				call.SessionID, call.Exchange, call.Heard = "sess-1", 2, "Please file the issue."
				set.Run(t.Context(), call)
			} else {
				second := r.wake("please file the issue.")
				second.send(TalkEvent{Kind: Call, HandedAt: r.clock.Now(), Call: call})
				eventually(t, "the second filing finishes review", func() bool { return len(second.answersNow()) == 1 })
			}
			if len(questions) != 1 {
				t.Fatalf("got %d review requests for the second filing, want one", len(questions))
			}
			q := <-questions
			if got, want := strings.Contains(q.Room+" "+q.Asked+" "+q.Answer, erased), tc.delete == nil; got != want {
				t.Fatalf("second review contains erased words = %v, want %v: %+v", got, want, q)
			}
		})
	}
}

func TestLaterSpeechCanStopFilingOnlyInItsMeeting(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name        string
		nextMeeting bool
		want        tools.Status
	}{
		{"same meeting", false, tools.StatusRefused},
		{"next meeting", true, tools.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			writer := filingWriter{filed: make(chan dispatch.NewIssue, 1)}
			r := newLoopRig(t, false, func(cfg *LoopConfig, _ *loopRig) {
				cfg.Tools = tools.New(&tools.Config{
					Writer: writer, Store: filingStore{},
					NamesProject: func(ctx context.Context, _ *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
						close(started)
						select {
						case <-release:
							return tools.ProjectNamed, nil
						case <-ctx.Done():
							return "", ctx.Err()
						}
					},
				})
			})
			first := r.wake("file an issue in garden: the gate sticks.")
			first.send(TalkEvent{Kind: Call, HandedAt: r.clock.Now(), Call: tools.Call{
				ID: "filing", Name: "file_issue", Args: json.RawMessage(`{"project":"GARDEN","title":"The gate sticks"}`),
			}})
			eventually(t, "the review starts", func() bool {
				select {
				case <-started:
					return true
				default:
					return false
				}
			})
			if tc.nextMeeting {
				r.endSession()
				r.startSession("sess-2")
			} else {
				r.quietPastWork()
				eventually(t, "the first exchange ends", func() bool { return !r.exchangeOpen() })
			}
			r.wake("no.")
			close(release)
			eventually(t, "the old filing settles", func() bool { return len(first.answersNow()) == 1 })
			got := first.answersNow()[0].result
			if got.Status != tc.want || (len(writer.filed) == 1) != (tc.want == tools.StatusOK) {
				t.Fatalf("filing status %s, %d issues filed, want %s: %s", got.Status, len(writer.filed), tc.want, got.Output)
			}
		})
	}
}

func TestDeletedProjectReviewCannotRestoreItsQuestion(t *testing.T) {
	runParallel(t)
	const erased = "the paper compass wobbles"
	questions := make(chan tools.ProjectQuestion, 4)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	writer := filingWriter{filed: make(chan dispatch.NewIssue, 1)}
	functions := &watchedTools{
		Set: tools.New(&tools.Config{
			Writer: writer, Store: filingStore{},
			NamesProject: func(_ context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
				questions <- *q
				if strings.Contains(q.Room, erased) {
					<-release // simulate a reply that arrives despite cancellation
				}
				return tools.ProjectUnsure, nil
			},
		}),
		returned: make(chan string, 2),
	}
	r := newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) { cfg.Tools = functions })
	t.Cleanup(unblock)
	first := r.wake("file an issue in garden, " + erased + ".")
	args := json.RawMessage(`{"project":"GARDEN","title":"A gate sticks"}`)
	first.send(TalkEvent{Kind: Call, HandedAt: r.clock.Now(), Call: tools.Call{ID: "first", Name: "file_issue", Args: args}})
	eventually(t, "the first review reads the room", func() bool { return len(questions) == 1 })
	if q := <-questions; !strings.Contains(q.Room, erased) {
		t.Fatalf("first review did not see the words to erase: %+v", q)
	}
	r.l.SegmentsDeleted("sess-1")
	unblock()
	eventually(t, "the cancelled review returns", func() bool { return len(functions.returned) == 1 })
	r.endExchange()
	eventually(t, "the deleted conversation closes", first.isClosed)
	second := r.wake("please file the issue.")
	second.send(TalkEvent{Kind: Call, HandedAt: r.clock.Now(), Call: tools.Call{ID: "second", Name: "file_issue", Args: args}})
	eventually(t, "the second filing finishes review", func() bool { return len(second.answersNow()) == 1 })
	if len(questions) != 1 {
		t.Fatalf("got %d review requests after releasing the first review, want one", len(questions))
	}
	if q := <-questions; strings.Contains(q.Room+" "+q.Asked+" "+q.Answer, erased) {
		t.Fatalf("the deleted review restored the erased words: %+v", q)
	}
}

func TestDeletedSpeechNeverReachesAQueuedProjectReview(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		questions := make(chan tools.ProjectQuestion, 2)
		writer := filingWriter{filed: make(chan dispatch.NewIssue, 1)}
		r := newLoopRig(t, true, func(cfg *LoopConfig, r *loopRig) {
			noSession(r)
			r.syncJournal = true
			cfg.Tools = tools.New(&tools.Config{
				Writer: writer, Store: filingStore{},
				NamesProject: func(_ context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
					questions <- *q
					return tools.ProjectUnsure, nil
				},
			})
		})
		first := r.wake("file an issue in garden, the amber funnel rattles.")
		first.send(TalkEvent{Kind: Call, HandedAt: r.clock.Now(), Call: tools.Call{
			ID: "waiting", Name: "file_issue", Args: json.RawMessage(`{"project":"GARDEN","title":"A gate sticks"}`),
		}})
		synctest.Wait()
		if len(questions) != 0 {
			t.Fatal("a filing ran before the recording session was known")
		}
		startSettles(r)
		r.l.SegmentsDeleted("sess-1")
		r.l.SessionStarted("sess-1", 1)
		synctest.Wait()
		if len(questions) != 0 {
			t.Fatalf("a queued filing sent a review after deletion: %+v", <-questions)
		}
		r.endExchange()
		eventually(t, "the queued filing is refused", func() bool { return len(first.answersNow()) == 1 })
		if result := first.answersNow()[0].result; result.Status != tools.StatusRefused || !strings.Contains(result.Output, refusedErased) {
			t.Errorf("queued filing returned %+v, want a deletion refusal", result)
		}
	})
}

func TestDeletedSpeechIsForgottenAfterTheLaterExchangeCloses(t *testing.T) {
	runParallel(t)
	const erased = "the violet cylinder tilts"
	r := newLoopRig(t, false, nil)
	r.tools.hold = true
	first := r.wake("please file an issue.")
	first.call(t, "first", r.clock.Now())
	call := r.tools.waitRun(t)
	r.endExchange()
	later := r.wake(erased)
	r.endExchange()
	eventually(t, "the later conversation closes", later.isClosed)
	if said, followed := call.HeardLater(); !followed || !strings.Contains(said, erased) {
		t.Fatalf("control: later exchange gave %q, %v", said, followed)
	}
	r.l.SegmentsDeleted("sess-1")
	if said, followed := call.HeardLater(); said != "" || followed {
		t.Errorf("after deletion the filing can still read %q, %v", said, followed)
	}
}
