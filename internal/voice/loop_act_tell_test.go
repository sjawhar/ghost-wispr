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

// readBackTold is the start of what the act runner tells the voice once it
// has read a write back to the room.
const readBackTold = "Wispr said to the room: "

// instantSpeaker reads each sentence at once: its audible end is now.
type instantSpeaker struct{}

func (instantSpeaker) Say(context.Context, string) (monoclock.Stamp, error) {
	return monoclock.Now(), nil
}

// commentWriter takes each comment.
type commentWriter struct{ tools.Writer }

func (commentWriter) Comment(context.Context, string, string) (dispatch.Created, error) {
	return dispatch.Created{Key: "INFRA-1"}, nil
}

// toldTools is the real function set, with the loop's Tell hook observed:
// the first read-back Tell's start (entered) and what it returned (told).
type toldTools struct {
	*tools.Set
	entered chan struct{}
	told    chan error
}

func (s *toldTools) SetActHooks(h tools.ActHooks) {
	tell := h.Tell
	h.Tell = func(ctx context.Context, text string) error {
		if !strings.HasPrefix(text, readBackTold) {
			return tell(ctx, text)
		}
		select {
		case s.entered <- struct{}{}:
		default:
		}
		err := tell(ctx, text)
		select {
		case s.told <- err:
		default:
		}
		return err
	}
	s.Set.SetActHooks(h)
}

// TestAnActsReadBackReachesTheConversationStillOpening fails if what the act
// runner tells the voice of a write is lost while the talk its hooks belong
// to is still opening, with the real function set and act runner. A session
// that lasts one exchange stays open while it owes an answer, and the next
// wake gives the function set the next talk's hooks before that talk's
// conversation opens: a write the first conversation hands over then is
// admitted with those hooks, and its read-back is told through them. It must
// reach the next conversation once that one opens, and not the first.
// Control: the next conversation is open before the write.
func TestAnActsReadBackReachesTheConversationStillOpening(t *testing.T) {
	runParallel(t)
	for _, control := range []bool{false, true} {
		name := "the next conversation is still opening"
		if control {
			name = "control: the next conversation is open"
		}
		t.Run(name, func(t *testing.T) {
			db, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "record.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			if err := db.CreateSession("sess-1", loopBase.Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
			set := &toldTools{
				Set:     tools.New(&tools.Config{Store: db, Writer: commentWriter{}, Speak: instantSpeaker{}}),
				entered: make(chan struct{}, 1), told: make(chan error, 1),
			}
			r := newLoopRig(t, false, func(cfg *LoopConfig, _ *loopRig) { cfg.Tools = set })
			first := r.wake("what is happening?")
			first.setPending(1) // it owes an answer, so it stays open past its exchange
			first.say(t, "Let me check.")
			r.quiet()
			release := func() {}
			if !control {
				gate := make(chan struct{})
				release = sync.OnceFunc(func() { close(gate) })
				t.Cleanup(release)
				r.voice.mu.Lock()
				r.voice.openGate = gate
				r.voice.mu.Unlock()
			}
			r.hear("Wispr, write a comment on INFRA-1", true)
			installed := func() bool {
				r.l.mu.Lock()
				defer r.l.mu.Unlock()
				return len(r.l.talks) == 2 && r.l.talks[1].conv != nil
			}
			var second *fakeTalk
			if control {
				second = r.waitOpen()
				eventually(t, "the next conversation installed", installed)
			}
			args := json.RawMessage(`{"issue":"INFRA-1","body":"A local fixture."}`)
			if !first.send(TalkEvent{Kind: Call, Call: tools.Call{ID: "write", Name: "comment", Args: args}}) {
				t.Fatal("the first conversation's write did not reach the loop")
			}
			select {
			case <-set.entered:
			case <-time.After(testWait):
				t.Fatal("the act runner did not tell the voice the read-back")
			}
			r.l.mu.Lock()
			n := len(r.l.talks)
			firstOpen := n == 2 && !r.l.talks[0].closing && r.l.talks[0].conv != nil
			r.l.mu.Unlock()
			if !firstOpen || installed() != control {
				t.Fatalf("the read-back was told with %d talks, the first open %v, the next installed %v: not the state under test", n, firstOpen, installed())
			}
			release()
			if !control {
				second = r.waitOpen()
			}
			select {
			case err := <-set.told:
				if err != nil {
					t.Fatalf("the act's read-back was told %v, want it given to the conversation that opened", err)
				}
			case <-time.After(testWait):
				t.Fatal("the act runner's Tell did not return once the next conversation opened")
			}
			told := func(c *fakeTalk) bool {
				return slices.ContainsFunc(c.contextsNow(), func(s string) bool { return strings.HasPrefix(s, readBackTold) })
			}
			if !told(second) || told(first) {
				t.Fatalf("the read-back reached the next conversation %v and the first %v, want the next alone", told(second), told(first))
			}
		})
	}
}
