package voice

import (
	"context"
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
// end or delete, reaching the loop after the next meeting started, cuts the
// current meeting's sound along with the old meeting's own. Both sounds have
// begun and wait for the speaker to open, as with a slow device, so neither
// has played when the old meeting's event comes. The control ends both meetings, and the
// speaker then plays nothing.
func TestAnOldMeetingsEndCutsNoSoundOfTheCurrentOne(t *testing.T) {
	for _, event := range []string{"the old meeting's end", "the old meeting's delete", "control: both meetings' ends"} {
		t.Run(event, func(t *testing.T) {
			r, _, _ := heldRig(t)
			dev := &loudDevice{}
			opening, release := make(chan struct{}), make(chan struct{})
			var openingOnce, releaseOnce sync.Once
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				openingOnce.Do(func() { close(opening) })
				<-release
				return dev, 48000, nil
			}})
			t.Cleanup(func() {
				releaseOnce.Do(func() { close(release) })
				_ = out.Close()
			})
			r.l.mu.Lock()
			r.l.cfg.Output = out
			r.l.playWhenLocked(AnswerChime(), func(monoclock.Stamp) {}, nil, "sess-1")
			r.l.mu.Unlock()
			waitFor(t, opening, "the old meeting's sound opening the speaker")
			r.startSession("sess-2")
			// The sound asks whether it may play its first frame once its
			// playback has begun.
			begun := make(chan struct{})
			var begunOnce sync.Once
			r.l.mu.Lock()
			r.l.playWhenLocked(AnswerChime(), func(monoclock.Stamp) {}, func() bool {
				begunOnce.Do(func() { close(begun) })
				return true
			}, "sess-2")
			r.l.mu.Unlock()
			waitFor(t, begun, "the current meeting's sound to begin")
			switch event {
			case "the old meeting's end":
				r.l.SessionEnded("sess-1")
			case "the old meeting's delete":
				r.l.SessionsDeleted([]string{"sess-1"})
			default:
				r.l.SessionEnded("sess-1")
				r.l.SessionEnded("sess-2")
			}
			releaseOnce.Do(func() { close(release) })
			eventually(t, "the sounds to finish", func() bool {
				r.l.mu.Lock()
				defer r.l.mu.Unlock()
				return len(r.l.sounds) == 0
			})
			played := dev.loudSamples() > 0
			if want := !strings.HasPrefix(event, "control"); played != want {
				t.Errorf("after %s the speaker played a sound: %v, want %v", event, played, want)
			}
		})
	}
}

// loudDevice is a paced speaker that counts the samples it plays that are
// not silence.
type loudDevice struct {
	pacedDevice
	mu   sync.Mutex
	loud int
}

func (d *loudDevice) Write(frame []int16) error {
	n := 0
	for _, s := range frame {
		if s != 0 {
			n++
		}
	}
	d.mu.Lock()
	d.loud += n
	d.mu.Unlock()
	return d.pacedDevice.Write(frame)
}

func (d *loudDevice) loudSamples() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.loud
}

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

// TestAWordKeepsItsMeetingOnceTheStartRecordForgetsTheStart fails if a word
// heard before its meeting's start settled survives that meeting's end when
// the end reaches the loop after the start record forgot the start. Words
// keep coming while meetings start, and the next meeting's word pins the
// earlier one. The control is the next meeting's word, which the end keeps.
func TestAWordKeepsItsMeetingOnceTheStartRecordForgetsTheStart(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	kept := func(prefix string) bool {
		r.l.mu.Lock()
		defer r.l.mu.Unlock()
		return slices.ContainsFunc(r.l.recent, func(turn recentTurn) bool { return strings.HasPrefix(turn.Text, prefix) })
	}
	r.setSession("")
	r.hear("BEFORE-START the room talks as the recording starts.", true)
	r.setSession("sess-2")
	r.setSession("sess-3")
	r.hear("NEXT-MEETING the room talks on.", true)
	r.mu.Lock()
	delete(r.starts, 2)
	r.mu.Unlock()
	r.l.SessionEnded("sess-2")
	if !kept("NEXT-MEETING") {
		t.Fatal("control: the end of sess-2 dropped the next meeting's word")
	}
	if kept("BEFORE-START") {
		t.Error("the end of sess-2, after the start record forgot its start, kept the word said waiting for it")
	}
}
