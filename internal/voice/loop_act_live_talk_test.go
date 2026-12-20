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
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// actSettleWait bounds the wait for an act to end: its read-back, its 10 s
// cancel window in real time, its write and its outcome sentence.
const actSettleWait = 30 * time.Second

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

// roomSpeaker records each sentence read to the room, and ends it at once.
type roomSpeaker struct {
	mu   sync.Mutex
	said []string
}

func (s *roomSpeaker) Say(_ context.Context, text string) (monoclock.Stamp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.said = append(s.said, text)
	return monoclock.Now(), nil
}

func (s *roomSpeaker) saidNow() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.said)
}

// TestAnAdmittedWriteIsNotCancelledByARoutineClose fails if a write the room
// asked for, admitted by the real function set, is cancelled by a
// conversation's routine close instead of read back, written and reported.
// The first conversation, a session an exchange, owes an answer and stays
// open past its exchange; then it hands over a comment.
//   - a later talk closed: the room woke again and that second talk closed
//     before the write, so the hooks the function set held were a closed
//     talk's (Sol's re-review of #308 at 6874ec3d).
//   - its session's work ended: the first conversation's own answer ended
//     during the act, so it went idle while the act still ran.
//
// Control: the first conversation still owes an answer and no later talk
// opens.
func TestAnAdmittedWriteIsNotCancelledByARoutineClose(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct{ name, close string }{
		{"a later talk closed before the write", "later"},
		{"its session's work ended during the act", "idle"},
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
			writer, speaker := &countingWriter{}, &roomSpeaker{}
			set := tools.New(&tools.Config{Store: db, Writer: writer, Speak: speaker})
			r := newLoopRig(t, false, func(cfg *LoopConfig, _ *loopRig) { cfg.Tools = set })
			first := r.wake("what is happening?")
			first.setPending(1) // it owes an answer, so it stays open past its exchange
			first.say(t, "Let me check.")
			r.quiet()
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
			// The act has ended once the function set is no longer busy: the
			// runner records the write's status before it says the outcome,
			// so the row alone does not say the room heard it yet.
			deadline := time.Now().Add(actSettleWait)
			for row := write(); row.Status == "" || row.Status == string(tools.StatusHeld) || set.Busy(); row = write() {
				if time.Now().After(deadline) {
					t.Fatalf("the act did not end within %v: write row %+v, busy %v", actSettleWait, row, set.Busy())
				}
				time.Sleep(20 * time.Millisecond)
			}
			row := write()
			said := speaker.saidNow()
			readBack := slices.ContainsFunc(said, func(s string) bool { return strings.HasPrefix(s, "I will comment on INFRA-1") })
			if row.Status != string(tools.StatusOK) || writer.count() != 1 || !readBack || !slices.Contains(said, "Done: INFRA-1.") {
				t.Fatalf("the write row is %s (%s), Dispatch took %d comments, the room heard %q: want ok, one comment, the read-back and the outcome", row.Status, row.Reason, writer.count(), said)
			}
			toldOf := func(c *fakeTalk) bool {
				return c != nil && slices.ContainsFunc(c.contextsNow(), func(s string) bool { return strings.HasPrefix(s, "Wispr said to the room: ") })
			}
			if !toldOf(first) || toldOf(second) {
				t.Fatalf("the act was told to the first conversation %v and to the closed one %v: want the open one alone", toldOf(first), toldOf(second))
			}
			if tc.close == "idle" {
				eventually(t, "the act to end", func() bool { return !set.Busy() })
				r.clock.Advance(loopCheckEvery)
				eventually(t, "the first conversation to close once the act ended", first.isClosed)
			}
		})
	}
}
