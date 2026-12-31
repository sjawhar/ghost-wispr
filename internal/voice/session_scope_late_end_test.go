package voice

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// replyWriteGate is SQLite whose write of a delivered reply waits for
// release, once adding has told the test it began.
type replyWriteGate struct {
	*storage.SQLiteStore
	adding  chan struct{}
	release chan struct{}
}

//nolint:gocritic // Recorder's AddVoiceItem method takes a value.
func (s *replyWriteGate) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	if item.Kind == "reply" {
		close(s.adding)
		<-s.release
	}
	return s.SQLiteStore.AddVoiceItem(item)
}

// TestAnotherSessionsEndDoesNotRefuseADeliveryUnderWay fails if an old
// meeting's end or delete, reaching the loop while it stores an agent's
// message for the current meeting, makes that delivery fail as though the
// current meeting had changed: an event of one meeting touches no other. The
// control is a delete of the current meeting at the same moment, which must
// refuse the announcement.
func TestAnotherSessionsEndDoesNotRefuseADeliveryUnderWay(t *testing.T) {
	for _, c := range []struct {
		name    string
		event   func(l *Loop)
		refused bool
	}{
		{"the old meeting's end", func(l *Loop) { l.SessionEnded("sess-1") }, false},
		{"the old meeting's delete", func(l *Loop) { l.SessionsDeleted([]string{"sess-1"}) }, false},
		{"control: the current meeting's delete", func(l *Loop) { l.SessionsDeleted([]string{"sess-2"}) }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := &replyWriteGate{SQLiteStore: scopeStore(t, "sess-1", "sess-2"), adding: make(chan struct{}), release: make(chan struct{})}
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
			case <-store.adding:
			case <-time.After(10 * time.Second):
				t.Fatal("the delivery never wrote its reply")
			}
			c.event(r.l)
			close(store.release)
			var err error
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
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

// TestANewConversationGetsNoWordsOfAMeetingWhoseEndIsLate fails if a
// conversation of the current meeting, opened before an old meeting's end
// reaches the loop, is seeded with the old meeting's words. The control is
// the current meeting's own words, which it gets.
func TestANewConversationGetsNoWordsOfAMeetingWhoseEndIsLate(t *testing.T) {
	s := newTwoSessions(t)
	s.r.l.mu.Lock()
	seed := s.r.l.seedLocked("sess-2")
	s.r.l.mu.Unlock()
	has := func(prefix string) bool {
		return slices.ContainsFunc(seed.Recent, func(turn TurnText) bool { return strings.HasPrefix(turn.Text, prefix) })
	}
	if !has("ROOM-sess-2 ") {
		t.Fatalf("control: the seed of sess-2 lacks its own room words: %+v", seed.Recent)
	}
	if has("ROOM-sess-1 ") {
		t.Errorf("the seed of sess-2 holds the old meeting's words before its end came: %+v", seed.Recent)
	}
}

// TestAnOldMeetingsEndCutsNoSoundOfTheCurrentOne fails if an old meeting's
// end or delete, reaching the loop after the next meeting started, cuts a
// sound of the current meeting along with the old meeting's own answer
// sound. The old sound waits for the speaker to open, as a slow device
// would. The control is the current meeting's own end, which cuts its sound.
func TestAnOldMeetingsEndCutsNoSoundOfTheCurrentOne(t *testing.T) {
	for _, event := range []string{"the old meeting's end", "the old meeting's delete", "control: the current meeting's end"} {
		t.Run(event, func(t *testing.T) {
			r, _, _ := heldRig(t)
			opening, release := make(chan struct{}), make(chan struct{})
			var openingOnce, releaseOnce sync.Once
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				openingOnce.Do(func() { close(opening) })
				<-release
				return &pacedDevice{}, 48000, nil
			}})
			t.Cleanup(func() {
				releaseOnce.Do(func() { close(release) })
				_ = out.Close()
			})
			r.l.mu.Lock()
			r.l.cfg.Output = out
			r.l.playWhenLocked(AnswerChime(), func(monoclock.Stamp) {}, nil, "sess-1")
			r.l.mu.Unlock()
			waitFor(t, opening, "the old answer sound's device open")
			r.startSession("sess-2")
			current := out.Begin(audio.InputChime, new(byte))
			if err := current.Write(context.Background(), nil, ChimeFormat); err != nil {
				t.Fatalf("control: the current sound's first write: %v", err)
			}
			r.l.mu.Lock()
			r.l.sounds[&loopSound{sessionID: "sess-2", cancel: func() {}, pb: current}] = struct{}{}
			r.l.mu.Unlock()
			switch event {
			case "the old meeting's end":
				r.l.SessionEnded("sess-1")
			case "the old meeting's delete":
				r.l.SessionsDeleted([]string{"sess-1"})
			default:
				r.l.SessionEnded("sess-2")
			}
			err := current.Write(context.Background(), nil, ChimeFormat)
			if own := strings.HasPrefix(event, "control"); own != errors.Is(err, audio.ErrCancelled) {
				t.Errorf("after %s the current sound's write returned %v, want cut %v", event, err, own)
			}
			releaseOnce.Do(func() { close(release) })
		})
	}
}
