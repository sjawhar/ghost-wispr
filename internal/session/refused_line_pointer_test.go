package session

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// refusedAppendStore holds the first segment of a real store between the
// stamp the flush gave it and the insert, and then refuses it when refuse is
// set, as a store whose write lock stayed taken past its busy timeout does.
type refusedAppendStore struct {
	*storage.SQLiteStore
	hold    atomic.Bool
	refuse  bool
	entered chan struct{}
	release chan struct{}
}

//nolint:gocritic // Test double matches the production Store contract.
func (s *refusedAppendStore) AppendSegment(sessionID string, seg transcribe.Segment) error {
	if s.hold.CompareAndSwap(true, false) {
		close(s.entered)
		<-s.release
		if s.refuse {
			return errors.New("database is locked")
		}
	}
	return s.SQLiteStore.AppendSegment(sessionID, seg)
}

// TestALineBehindARefusedLineIsNamed fails if a line stored while an older
// line is stamped and not yet stored is named by no pointer once the store
// refuses the older one. The roster names no line behind a stamp that is
// still pending (rangeCap), and arms nothing for it: the end of that stamp's
// store is the event that names it (Manager.SetLinesStoredHook). A flush
// whose one line the store refused stored nothing, and called no hook, so
// the stored line waited for the next line or the meeting's end. The
// manager, the roster and the store are the unit's own, wired as the unit
// wires them, at an interval of 1 s; the check waits six intervals.
// Control: when the older line is stored, the newer one is named.
func TestALineBehindARefusedLineIsNamed(t *testing.T) {
	for _, refuse := range []bool{false, true} {
		name := map[bool]string{false: "control: the older line is stored", true: "the older line is refused"}[refuse]
		t.Run(name, func(t *testing.T) {
			db, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "joined.db"))
			if err != nil {
				t.Fatalf("open the store: %v", err)
			}
			t.Cleanup(func() { _ = db.Close() })
			st := &refusedAppendStore{SQLiteStore: db, refuse: refuse, entered: make(chan struct{}), release: make(chan struct{})}
			manager := NewManager(st, nil, nil, nil, NewDetector(time.Hour), 0)
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
			if err := manager.ensureSessionStarted(time.Now().UTC()); err != nil {
				t.Fatalf("start session: %v", err)
			}
			sent := &lockedEnvoy{}
			roster := voice.NewJoinedAgents(&voice.JoinedAgentsConfig{
				Store:     db,
				Envoy:     sent,
				Meeting:   rosterMeeting(manager),
				Appends:   manager,
				PublicURL: "https://unit.example",
				Interval:  time.Second,
				Logf:      t.Logf,
			})
			manager.SetLinesStoredHook(roster.LinesStored)
			manager.SetSessionEndedHook(roster.SessionEnded)
			if err := roster.Join(context.Background(), "agent-one", storage.MessageOrder{}); err != nil {
				t.Fatalf("join the meeting: %v", err)
			}
			serveRoster(t, roster)
			// The start's sweep checks the agent, which is owed nothing yet.
			time.Sleep(200 * time.Millisecond)

			st.hold.Store(true)
			manager.buffer.AddWords(spokenWord("the older line"))
			held := make(chan error, 1)
			go func() { held <- manager.flushBuffer() }()
			<-st.entered
			time.Sleep(5 * time.Millisecond)
			manager.buffer.AddWords(spokenWord("the newer line"))
			if err := manager.flushBuffer(); err != nil {
				t.Fatalf("the newer line's flush: %v", err)
			}
			stored := time.Now()
			// The newer line's own round runs while the older one is
			// pending, and may name nothing.
			time.Sleep(300 * time.Millisecond)
			close(st.release)
			if err := <-held; (err != nil) != refuse {
				t.Fatalf("the older line's flush returned %v, want an error %v", err, refuse)
			}
			for time.Since(stored) < 6*time.Second && len(sent.all()) == 0 {
				time.Sleep(10 * time.Millisecond)
			}
			if len(sent.all()) == 0 {
				t.Fatalf("the newer line is in no pointer %s after its store, six intervals, with no later line", time.Since(stored).Round(time.Millisecond))
			}
			t.Logf("the newer line was named %s after its store", time.Since(stored).Round(time.Millisecond))
			if err := manager.ForceEndSession(context.Background()); err != nil {
				t.Fatalf("end the meeting: %v", err)
			}
			waitRoster(t, "the last pointer of the meeting", func() bool {
				return slices.ContainsFunc(sent.all(), func(m string) bool { return strings.Contains(m, "\nended: true\n") })
			})
			named := 0
			for _, message := range sent.all() {
				named += max(0, pointerField(message, "lines"))
			}
			want := map[bool]int{false: 2, true: 1}[refuse]
			if named != want {
				t.Errorf("the pointers named %d lines, want %d, each stored line once", named, want)
			}
		})
	}
}
