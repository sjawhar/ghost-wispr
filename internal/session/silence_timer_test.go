package session

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// startHeldStore holds a session start's write (CreateSession), once hold is
// set, until release closes.
type startHeldStore struct {
	*storeMock
	hold             atomic.Bool
	entered, release chan struct{}
}

func (s *startHeldStore) CreateSession(id string, startedAt time.Time, opts ...storage.CreateOption) error {
	if s.hold.CompareAndSwap(true, false) {
		close(s.entered)
		<-s.release
	}
	return s.storeMock.CreateSession(id, startedAt, opts...)
}

// TestASilenceTimerEndsOnlyTheSessionItWasArmedFor fails if the silence timer
// that session A's utterance end armed ends another session: a person stops
// A, then starts manual session B, which has its own, longer, timeout, before
// A's timer runs out. In the third case B's start is under way when the timer
// runs out, and settles while the timer's end waits for it. The control lets
// A run into its timer, which ends it.
func TestASilenceTimerEndsOnlyTheSessionItWasArmedFor(t *testing.T) {
	const silence = 30 * time.Second
	for _, name := range []string{"control: A runs into its timer", "B has started", "B's start is under way"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := &startHeldStore{storeMock: newStoreMock(), entered: make(chan struct{}), release: make(chan struct{})}
				manager := NewManager(store, nil, nil, nil, NewDetector(silence), 0)
				defer manager.detector.OnSpeech()
				if _, err := manager.MessageKept(liveResult(t, true, false, "Opening")); err != nil {
					t.Fatal(err)
				}
				if err := manager.UtteranceEnd(nil); err != nil {
					t.Fatal(err)
				}
				armed := time.Now()
				a, _ := manager.ActiveSession()
				if a == "" {
					t.Fatal("control: the speech opened no session")
				}
				if name == "control: A runs into its timer" {
					time.Sleep(silence + time.Second)
					synctest.Wait()
					if active, _ := manager.ActiveSession(); active != "" {
						t.Errorf("control: the silence timer left session %s open", active)
					}
					return
				}
				time.Sleep(10 * time.Second)
				if err := manager.StopSession(context.Background(), a); err != nil {
					t.Fatalf("the stop of A: %v", err)
				}
				held := name == "B's start is under way"
				store.hold.Store(held)
				type started struct {
					id  string
					err error
				}
				starter := make(chan started, 1)
				go func() {
					id, err := manager.ManualStartSession(context.Background(), "")
					starter <- started{id, err}
				}()
				if held {
					<-store.entered
				}
				// A second past A's timer: within the 5 s its end waits for a
				// start under way.
				time.Sleep(time.Until(armed.Add(silence + time.Second)))
				synctest.Wait()
				if held {
					close(store.release)
				}
				b := <-starter
				if b.err != nil {
					t.Fatalf("the start of B: %v", b.err)
				}
				synctest.Wait()
				if active, _ := manager.ActiveSession(); active != b.id {
					t.Errorf("the silence timer armed for session A ended manual session B (%s): the current session is %q", b.id, active)
				}
				if err := manager.StopBackground(context.Background()); err != nil {
					t.Error(err)
				}
			})
		})
	}
}

// TestASilenceTimerArmedDuringAStartEndsTheSessionItSettledOn fails if an
// utterance end during a session start arms the silence timer for the start's
// candidate id: the start finds that id taken and moves the session to the
// next (startSession), and a timer armed for the candidate ends nothing, so
// the session outlives its silence timeout (5 minutes, a manual session's).
func TestASilenceTimerArmedDuringAStartEndsTheSessionItSettledOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &takenOnceStore{storeMock: newStoreMock()}
		manager := NewManager(store, nil, nil, nil, NewDetector(30*time.Second), 0)
		defer manager.detector.OnSpeech()
		type started struct {
			id  string
			err error
		}
		starter := make(chan started, 1)
		go func() {
			id, err := manager.ManualStartSession(context.Background(), "")
			starter <- started{id, err}
		}()
		synctest.Wait()
		candidate, _ := manager.ActiveSession()
		if candidate == "" {
			t.Fatal("control: no session start under way")
		}
		armed := make(chan error, 1)
		go func() { armed <- manager.UtteranceEnd(nil) }()
		s := <-starter
		if s.err != nil {
			t.Fatal(s.err)
		}
		if s.id == candidate {
			t.Fatal("control: the start did not move past the id it found taken")
		}
		if err := <-armed; err != nil {
			t.Fatal(err)
		}
		time.Sleep(5*time.Minute + 2*time.Second)
		synctest.Wait()
		if active, _ := manager.ActiveSession(); active != "" {
			t.Errorf("session %s is still open past its silence timeout: its timer was armed for %s", active, candidate)
		}
		if err := manager.StopBackground(context.Background()); err != nil {
			t.Error(err)
		}
	})
}
