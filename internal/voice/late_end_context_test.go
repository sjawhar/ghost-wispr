package voice

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// recentTexts are the texts of the recent turns in the seed of a conversation
// of sessionID's meeting.
func recentTexts(l *Loop, sessionID string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var texts []string
	for _, turn := range l.seedLocked(sessionID, sessionID).Recent {
		texts = append(texts, turn.Text)
	}
	return texts
}

// TestALateEndOfTheOldMeetingKeepsTheNewMeetingsVoiceContext fails if the end
// of one meeting, when it comes after the next meeting started, drops what
// the loop holds of the next meeting: the room's words heard in it and its
// saved conversation, which seed the next voice it opens. The session
// manager runs the old meeting's end hook after it let go of the lock, so the
// next meeting can start first (its capture pause opens the gate once the old
// end waits before its clearing write). The old meeting's own words go, as
// they did. The control is the old meeting's end before the next meeting
// starts, which drops its words.
func TestALateEndOfTheOldMeetingKeepsTheNewMeetingsVoiceContext(t *testing.T) {
	const (
		oldWords = "The old meeting picked option red."
		newWords = "The new meeting chose option blue."
	)
	for _, late := range []bool{false, true} {
		name := "control: the old meeting ends before the new one starts"
		if late {
			name = "the old meeting's end comes after the new one started"
		}
		t.Run(name, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			r.startSession("old-meeting")
			r.hear(oldWords, true)
			if got := recentTexts(r.l, "old-meeting"); !slices.Equal(got, []string{oldWords}) {
				t.Fatalf("control: the old meeting's seed holds %q, want its words", got)
			}
			if !late {
				r.endSession()
			}
			r.startSession("new-meeting")
			r.hear(newWords, true)
			saved := []SeedTurn{{Role: "assistant", Text: "Option blue is chosen.", At: r.clock.Now()}}
			r.l.mu.Lock()
			r.l.saved, r.l.savedFor = slices.Clone(saved), "new-meeting"
			r.l.mu.Unlock()
			if late {
				r.l.SessionEnded("old-meeting")
			}
			if got := recentTexts(r.l, "new-meeting"); !slices.Equal(got, []string{newWords}) {
				t.Errorf("the new meeting's seed holds the room's words %q, want only the new meeting's %q", got, newWords)
			}
			r.l.mu.Lock()
			turns := r.l.seedLocked("new-meeting", "new-meeting").Turns
			r.l.mu.Unlock()
			if !slices.Equal(turns, saved) {
				t.Errorf("the new meeting's seed holds the saved conversation %+v, want %+v", turns, saved)
			}
		})
	}
}

// TestAMeetingsEndDropsTheWordsThatOpenedIt fails if the room's words heard
// before a meeting's start settled, with no meeting current, outlive that
// meeting's end and seed the voice of the meeting after it. Such words opened
// the meeting, or came after the one before it ended, so they are its words.
// The control is a meeting that has not ended: its seed holds them.
func TestAMeetingsEndDropsTheWordsThatOpenedIt(t *testing.T) {
	const first = "Good morning, the review starts now."
	for _, ends := range []bool{false, true} {
		name := "control: the meeting has not ended"
		if ends {
			name = "the meeting ended"
		}
		t.Run(name, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			r.endSession()
			r.hear(first, true)
			r.startSession("opened-meeting")
			if ends {
				r.endSession()
				r.startSession("next-meeting")
				if got := recentTexts(r.l, "next-meeting"); len(got) != 0 {
					t.Errorf("the next meeting's seed holds the room's words %q, want none of the ended meeting's", got)
				}
				return
			}
			if got := recentTexts(r.l, "opened-meeting"); !slices.Equal(got, []string{first}) {
				t.Errorf("control: the meeting's seed holds %q, want the words that opened it", got)
			}
		})
	}
}

// heldCount is a store whose first CountSegments waits until the test lets
// it go: the session manager calls it in a meeting's end after it let go of
// its lock and before the end's hooks run.
type heldCount struct {
	*storage.SQLiteStore
	entered, release chan struct{}
	once             sync.Once
}

func (s *heldCount) CountSegments(id string) (int, error) {
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})
	return s.SQLiteStore.CountSegments(id)
}

// TestAManagersLateEndOfTheOldMeetingKeepsTheNewMeetingsVoiceContext is
// TestALateEndOfTheOldMeetingKeepsTheNewMeetingsVoiceContext with the real
// session.Manager on the real store, its hooks the loop's, as main wires
// them: the old meeting's end stops after it let go of the manager's lock,
// the next meeting starts and the room is heard in it, and then the old end
// runs its hooks.
func TestAManagersLateEndOfTheOldMeetingKeepsTheNewMeetingsVoiceContext(t *testing.T) {
	const newWords = "The new meeting chose option blue."
	db := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	store := &heldCount{SQLiteStore: db, entered: make(chan struct{}), release: make(chan struct{})}
	manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
	manager.SetMinSessionSegments(1)
	clock := fakeclock.New(t, time.Now().UTC())
	l := NewLoop(&LoopConfig{
		Recorder: db, Clock: clock, Detector: transcript.New([]string{"Wispr"}),
		Enabled: func() bool { return true },
		Session: manager.SettledSession,
	})
	defer l.Close()
	manager.SetSessionStartedHook(l.SessionStarted)
	manager.SetSessionEndedHook(l.SessionEnded)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	defer func() { _ = manager.StopBackground(ctx) }()
	old, err := manager.ManualStartSession(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- manager.ForceEndSession(ctx) }()
	waitFor(t, store.entered, "the old meeting's end to let go of the manager's lock")
	newer, err := manager.ManualStartSession(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if newer == old {
		t.Fatalf("control: the new meeting has the old one's id %s", old)
	}
	l.OnTranscript(&Transcript{
		Text: newWords, IsFinal: true, SpeechFinal: true, GateOpen: true, At: clock.Now(),
		Words: []Word{{Text: newWords, At: clock.Now()}},
	})
	if got := recentTexts(l, newer); !slices.Equal(got, []string{newWords}) {
		t.Fatalf("control: the new meeting's seed holds %q before the old end's hooks, want its words", got)
	}
	close(store.release)
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	if err := manager.StopBackground(ctx); err != nil {
		t.Fatal(err)
	}
	if active, _ := manager.ActiveSession(); active != newer {
		t.Fatalf("control: the current meeting is %q after the old end, want %s", active, newer)
	}
	if got := recentTexts(l, newer); !slices.Equal(got, []string{newWords}) {
		t.Errorf("after the old meeting %s ended, the new meeting %s's seed holds the room's words %q, want %q", old, newer, got, newWords)
	}
}

// TestASeedReadAfterItsMeetingEndedHoldsThatMeetingsWordsOnly fails if a
// conversation of one meeting, whose open waits for a closing conversation to
// save its turns, reads a seed without that meeting's room words, or with the
// next meeting's, when the session manager moved off the meeting before the
// seed is read and the loop has not heard the end yet: with no meeting
// current, or with the next one started and heard. The control reads the seed
// while the meeting is still the settled one.
func TestASeedReadAfterItsMeetingEndedHoldsThatMeetingsWordsOnly(t *testing.T) {
	const (
		oldWords  = "The release moved to Friday."
		nextWords = "The next meeting starts with hiring."
	)
	const (
		control = "control: the meeting is still the settled one"
		ended   = "the meeting ended, with none current"
		next    = "the meeting ended and the next one started"
	)
	for _, mode := range []string{control, ended, next} {
		t.Run(mode, func(t *testing.T) {
			runParallel(t)
			r := newLoopRig(t, false, nil)
			r.hear(oldWords, true)
			first := r.wake("what is happening?")
			release := first.gate(func(g chan struct{}) { first.closeGate = g })
			t.Cleanup(release)
			first.say(t, "It is in review.")
			r.quiet() // its exchange ended with nothing pending: it closes, its Close held
			// The second wake's conversation is the meeting's; its open waits
			// for the first one's close.
			r.hear("Wispr, and when does it ship?", true)
			switch mode {
			case ended:
				r.setSession("")
			case next:
				r.setSession("")
				r.startSession("sess-2")
				r.hear(nextWords, true)
			}
			if n := r.voice.calls(); n != 1 {
				t.Fatalf("control: the voice opened %d conversations before the first one closed, want 1", n)
			}
			release()
			second := r.waitOpen()
			if second.start.SessionID != "sess-1" {
				t.Fatalf("control: the second conversation opened in %q, want sess-1", second.start.SessionID)
			}
			if !seedHas(second.start.Seed, oldWords) {
				t.Errorf("the meeting's conversation opened without the meeting's words in its seed: %+v", second.start.Seed.Recent)
			}
			if seedHas(second.start.Seed, nextWords) {
				t.Errorf("the meeting's conversation opened with the next meeting's words in its seed: %+v", second.start.Seed.Recent)
			}
		})
	}
}
