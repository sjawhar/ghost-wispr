package session

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// countHeldStore is storeMock that holds its first CountSegments until
// release is closed, once it has closed entered.
type countHeldStore struct {
	*storeMock
	entered, release chan struct{}
	once             sync.Once
}

func (s *countHeldStore) CountSegments(id string) (int, error) {
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})
	return s.storeMock.CountSegments(id)
}

// TestTheSealedHookSeesEveryWordItsSessionKeeps fails if a word that an
// ended session keeps is stored after the sealed hook ran: the hook is told
// the session's lines are final (SetSessionSealedHook), and the roster of
// joined agents fixes each join's last range in it over the lines stored
// then, so a line stored after it lies in no range. "Late" is captured
// before the recording closed. Finalized during the end's segment count, it
// comes before the end's last take, which stores it in the session before
// the hook. Finalized while the hook runs, it comes after the last take,
// which sealed the session, and reaches no session. The control speaks both
// words before the end, whose own flush stores them before the hook.
func TestTheSealedHookSeesEveryWordItsSessionKeeps(t *testing.T) {
	cases := []struct {
		name     string
		at       string // where the end is held while Late is finalized: "", "count" or "hook"
		minSegs  int
		wantKept string
	}{
		{"control: both words come before the end", "", 0, "Early Late"},
		{"the late word comes during the segment count (the last take stores it)", "count", 1, "Early Late"},
		{"the late word comes while the hook runs (after the last take; no session keeps it)", "hook", 0, "Early"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					store := &countHeldStore{storeMock: newStoreMock(), entered: make(chan struct{}), release: make(chan struct{})}
					if c.at != "count" {
						close(store.release) // the count is not held
					}
					manager := NewManager(store, &closingRecorder{recorderMock: &recorderMock{}}, nil, nil, NewDetector(time.Hour), 0)
					manager.SetMinSessionSegments(c.minSegs)
					defer manager.detector.OnSpeech()
					manager.SetLiveStream(tenSecondStream{})
					id, err := manager.ManualStartSession(context.Background(), "")
					if err != nil {
						t.Fatal(err)
					}
					var (
						mu    sync.Mutex
						calls int
						saw   string
					)
					hookEntered := make(chan struct{})
					hookRelease := make(chan struct{})
					if c.at != "hook" {
						close(hookRelease) // the hook is not held
					}
					manager.SetSessionSealedHook(func(sessionID string) error {
						mu.Lock()
						calls++
						first := calls == 1
						mu.Unlock()
						if !first || sessionID != id {
							return nil
						}
						close(hookEntered)
						<-hookRelease
						// What the consumer fixes: the lines stored as the
						// hook reports them sealed.
						text := segmentText(t, store.storeMock, id)
						mu.Lock()
						saw = text
						mu.Unlock()
						return nil
					})
					say := func(at time.Duration, word string) {
						if _, err := manager.MessageKept(timedResult(t, true, false, at, word)); err != nil {
							t.Fatal(err)
						}
					}
					say(time.Second, "Early")
					if c.at == "" {
						say(2*time.Second, "Late")
					}
					ended := make(chan error, 1)
					go func() { ended <- manager.ForceEndSession(context.Background()) }()
					switch c.at {
					case "count":
						<-store.entered
						say(2*time.Second, "Late") // before the close: 2 s into the stream
						close(store.release)
					case "hook":
						<-hookEntered
						say(2*time.Second, "Late") // before the close: 2 s into the stream
						close(hookRelease)
					}
					if err := <-ended; err != nil {
						t.Fatalf("the end = %v", err)
					}
					synctest.Wait()
					kept := segmentText(t, store.storeMock, id)
					if kept != c.wantKept {
						t.Errorf("the ended session %s holds %q, want %q: a word captured before its recording closed reaches it when finalized before the end's last take, and no session after it", id, kept, c.wantKept)
					}
					mu.Lock()
					seen, called := saw, calls
					mu.Unlock()
					if called == 0 {
						t.Fatal("control: the sealed hook never ran")
					}
					if seen != kept {
						t.Errorf("the sealed hook saw session %s's lines as %q, and the session keeps %q: a line stored after the hook reported the lines final lies in no range the hook fixed", id, seen, kept)
					}
					if next, _ := manager.ActiveSession(); next != "" {
						t.Errorf("a session %s is open after the end, holding %q: no word after the recording closed was spoken", next, segmentText(t, store.storeMock, next))
					}
					manager.detector.OnSpeech()
					if err := manager.StopBackground(context.Background()); err != nil {
						t.Error(err)
					}
				})
			})
		})
	}
}
