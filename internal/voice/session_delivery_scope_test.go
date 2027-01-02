package voice

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

func scopeStore(t *testing.T, ids ...string) *storage.SQLiteStore {
	t.Helper()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "record.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for _, id := range ids {
		if err := store.CreateSession(id, loopBase.Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

// replyWriteGate holds a delivered reply's write, so that another meeting's
// end can come while the delivery is under way.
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
			// Cleanups run last first: this one runs before the rig's close,
			// which would wait for a delivery that holds its write.
			release := sync.OnceFunc(func() { close(store.release) })
			t.Cleanup(release)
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
			release()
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

// TestAnotherSessionsEndDuringAStoredReplyReadStillTellsIt fails if an old
// meeting's end or delete, reaching the loop while a delivery for the
// current meeting reads back its stored reply, keeps the reply from the
// current meeting's open conversation or from its waiting light. The same
// events of the current meeting refuse the reply
// (TestSessionEndOrDeleteDuringStoredReplyReadDoesNotAnnounce).
func TestAnotherSessionsEndDuringAStoredReplyReadStillTellsIt(t *testing.T) {
	runParallel(t)
	for _, event := range []string{"end", "delete"} {
		t.Run("the old meeting's "+event, func(t *testing.T) {
			r, rec, light := heldRig(t)
			c := r.wake("what is the bridge status?")
			c.toldAtOpen(t)
			blocked := &blockedStoredReplyRead{heldRecorder: rec, entered: make(chan struct{}), release: make(chan struct{})}
			r.l.cfg.Recorder = blocked
			var release sync.Once
			t.Cleanup(func() { release.Do(func() { close(blocked.release) }) })
			m := message()
			done := make(chan error, 1)
			go func() { done <- r.l.Deliver(context.Background(), m) }()
			select {
			case <-blocked.entered:
			case <-time.After(testWait):
				t.Fatal("control: the stored reply read did not block")
			}
			if event == "end" {
				r.l.SessionEnded("sess-0")
			} else {
				r.l.SessionsDeleted([]string{"sess-0"})
			}
			release.Do(func() { close(blocked.release) })
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("the old meeting's %s refused the current meeting's reply: %v", event, err)
				}
			case <-time.After(testWait):
				t.Fatal("the delivery did not finish")
			}
			waitSounds(t, r.l)
			if !light.lit() {
				t.Errorf("after the old meeting's %s the waiting light is off for the current meeting's reply", event)
			}
			if told := strings.Join(c.contextsNow(), " "); !strings.Contains(told, m.Text) {
				t.Errorf("after the old meeting's %s the open conversation was not told the reply: %q", event, told)
			}
		})
	}
}
