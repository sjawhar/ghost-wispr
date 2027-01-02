package voice

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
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
				cfg.Tools = tools.New(&tools.Config{Writer: writer, Store: filingStore{}, RequestStands: standsToAll, NamesProject: tc.review})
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
		asked := false
		for _, s := range q.Conversation {
			switch {
			case s.Speaker == "assistant" && s.Words == question:
				asked = true
			case asked && s.Speaker == "room" && strings.HasSuffix(s.Words, "yes."):
				return tools.ProjectNamed, nil
			}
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
				cfg.Tools = tools.New(&tools.Config{Writer: writer, Store: filingStore{}, RequestStands: standsToAll, NamesProject: review})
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
			c.say(t, question)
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
