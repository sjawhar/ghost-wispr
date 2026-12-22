package voice

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// countingWriter takes each comment and counts it.
type countingWriter struct {
	tools.Writer
	mu       sync.Mutex
	comments int
}

func (w *countingWriter) Comment(context.Context, string, string) (dispatch.Created, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.comments++
	return dispatch.Created{Key: "INFRA-1"}, nil
}

func (w *countingWriter) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.comments
}

// TestAnAdmittedWriteIsNotCancelledByARoutineClose fails if a write the room
// asked for, admitted by the real function set, is cancelled by a
// conversation's routine close instead of written and answered.
// The first conversation, a session an exchange, owes an answer and stays
// open past its exchange; then it hands over a comment.
//   - a later talk closed: the room woke again and that second talk closed
//     before the write (Sol's re-review of #308 at 6874ec3d).
//   - its session's work ended: the first conversation's own answer ended
//     once the write was answered, so it went idle.
//
// Control: the first conversation still owes an answer and no later talk
// opens.
func TestAnAdmittedWriteIsNotCancelledByARoutineClose(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct{ name, close string }{
		{"a later talk closed before the write", "later"},
		{"its session's work ended after the write", "idle"},
		{"control: its session still owes an answer", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "record.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			if err := db.CreateSession("sess-1", loopBase.Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
			writer := &countingWriter{}
			set := tools.New(&tools.Config{Store: db, Writer: writer})
			r := newLoopRig(t, false, func(cfg *LoopConfig, _ *loopRig) { cfg.Tools = set })
			first := r.wake("what is happening?")
			first.setPending(1) // it owes an answer, so it stays open past its exchange
			first.say(t, "Let me check.")
			r.quietPastWork()
			eventually(t, "the first exchange to end", func() bool { return !r.exchangeOpen() })
			var second *fakeTalk
			if tc.close == "later" {
				r.hear("Wispr, what time is it?", true)
				second = r.waitOpen()
				second.say(t, "It is noon.")
				r.quiet()
				eventually(t, "the second conversation to close", second.isClosed)
			}
			if first.isClosed() {
				t.Fatal("not the state under test: the first conversation closed")
			}
			args := json.RawMessage(`{"issue":"INFRA-1","body":"A local fixture."}`)
			if !first.send(TalkEvent{Kind: Call, Call: tools.Call{ID: "write", Name: "comment", Args: args}}) {
				t.Fatal("the first conversation's write did not reach the loop")
			}
			if tc.close == "idle" {
				eventually(t, "the write's answer", func() bool {
					return slices.ContainsFunc(first.deliveredAnswersNow(), func(a fakeAnswer) bool { return a.callID == "write" })
				})
				first.setPending(0) // the vendor's answer ended: its work is done
				r.clock.Advance(loopCheckEvery)
			}
			write := func() storage.VoiceItem {
				rows, _ := db.VoiceItems("sess-1")
				for _, row := range rows {
					if row.Kind == "write" {
						return row
					}
				}
				return storage.VoiceItem{}
			}
			eventually(t, "the write to end", func() bool {
				row := write()
				return row.Status != "" && row.Status != string(tools.StatusHeld)
			})
			if row := write(); row.Status != string(tools.StatusOK) || writer.count() != 1 {
				t.Fatalf("the write row is %s (%s) and Dispatch took %d comments: want ok and one comment", row.Status, row.Reason, writer.count())
			}
			answered := func(c *fakeTalk) bool {
				return c != nil && slices.ContainsFunc(c.deliveredAnswersNow(), func(a fakeAnswer) bool {
					return a.callID == "write" && strings.Contains(a.result.Output, "INFRA-1")
				})
			}
			eventually(t, "the write's answer to the first conversation", func() bool { return answered(first) })
			if answered(second) {
				t.Fatal("the closed conversation was answered the write")
			}
			if tc.close == "idle" {
				r.clock.Advance(loopCheckEvery)
				eventually(t, "the first conversation to close once its work ended", first.isClosed)
			}
		})
	}
}
