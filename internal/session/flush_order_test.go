package session

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// holdFirstAppend makes the store's first AppendSegment wait until release
// is closed, and closes entered when it starts. Later appends do not wait: a
// flush must wait for the first only because the first is still storing.
func holdFirstAppend(store *storeMock) (entered, release chan struct{}) {
	entered, release = make(chan struct{}), make(chan struct{})
	var appends atomic.Int32
	store.appendHook = func() {
		if appends.Add(1) == 1 {
			close(entered)
			<-release
		}
	}
	return entered, release
}

// waitForManager reports whether cond, read under the manager's lock, holds
// within 5 s.
func waitForManager(m *Manager, cond func() bool) bool {
	deadline := time.Now().Add(5 * time.Second)
	for {
		m.mu.Lock()
		ok := cond()
		m.mu.Unlock()
		if ok {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
}

// receive returns what done delivers, and fails the test if it delivers
// nothing within 5 s.
func receive(t *testing.T, done <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not return", what)
		return nil
	}
}

// TestTwoFlushesAtOnceStoreTheWordsInTheOrderSpoken fails if a flush that
// took later words can store them before a flush that took earlier ones has
// stored its own. Two flushes run at once when the end of a session opens the
// next with the words spoken during the end (openWaitingSession) as Deepgram
// ends another utterance. The control is the same two flushes one after the
// other. In a testing/synctest bubble, the test lets the first flush store
// only once the second has stored its word or waits for the first
// (synctest.Wait), whatever the time that takes.
func TestTwoFlushesAtOnceStoreTheWordsInTheOrderSpoken(t *testing.T) {
	for _, atOnce := range []bool{false, true} {
		name := "control: the second flush after the first has stored its words"
		if atOnce {
			name = "the second flush while the first stores its words"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := newStoreMock()
				manager := NewManager(store, &recorderMock{}, nil, nil, NewDetector(time.Hour), 0)
				defer manager.detector.OnSpeech()
				id, err := manager.ManualStartSession(context.Background(), "")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := manager.MessageKept(liveResult(t, true, false, "Alpha", "Bravo")); err != nil {
					t.Fatal(err)
				}
				entered, release := holdFirstAppend(store)
				first := make(chan error, 1)
				go func() { first <- manager.UtteranceEnd(nil) }()
				waitClosed(t, entered, "the first flush to store its words")
				charlie := timedResult(t, true, true, 2*time.Second, "Charlie")
				if atOnce {
					second := make(chan error, 1)
					go func() {
						_, err := manager.MessageKept(charlie)
						second <- err
					}()
					synctest.Wait() // the second flush has stored its word, or waits for the first
					close(release)
					if err := <-first; err != nil {
						t.Fatal(err)
					}
					if err := <-second; err != nil {
						t.Fatal(err)
					}
				} else {
					close(release)
					if err := <-first; err != nil {
						t.Fatal(err)
					}
					if _, err := manager.MessageKept(charlie); err != nil {
						t.Fatal(err)
					}
				}
				if text := segmentText(t, store, id); text != "Alpha Bravo Charlie" {
					t.Fatalf("the session %s holds %q, want %q, the order the words were spoken", id, text, "Alpha Bravo Charlie")
				}
			})
		})
	}
}

// closingRecorder is recorderMock whose recording, once its session ends,
// says it closed with no audio taken since (SinceClose).
type closingRecorder struct {
	*recorderMock
	closed atomic.Bool
}

func (r *closingRecorder) EndSession(id string) (string, error) {
	r.closed.Store(true)
	return r.recorderMock.EndSession(id)
}

func (r *closingRecorder) SinceClose() (time.Duration, bool) { return 0, r.closed.Load() }

// tenSecondStream is a live stream that has captured 10 s, with no lag: a
// word at into the stream was captured at into the capture.
type tenSecondStream struct{}

func (tenSecondStream) CapturedSince(at time.Duration) time.Duration { return 10*time.Second - at }

func (tenSecondStream) Captured() time.Duration { return 10 * time.Second }

func (tenSecondStream) CapturedBefore(at time.Duration) time.Duration { return at }

func (tenSecondStream) MaxBehind() time.Duration { return time.Minute }

// TestAnEndKeepsTheWordsOfAFlushThatWaitsForAnother fails if a session end
// leaves out words captured before its recording closed because their flush
// began while another flush still stored earlier words: the end must wait for
// that flush too, or it drops the words with the rest of the buffer
// (raiseFloorToCloseLocked). The control is the same flush once the first has
// stored its words. The words may be stored in either order; the order is
// TestTwoFlushesAtOnceStoreTheWordsInTheOrderSpoken's to check.
func TestAnEndKeepsTheWordsOfAFlushThatWaitsForAnother(t *testing.T) {
	for _, atOnce := range []bool{false, true} {
		name := "control: the second flush after the first has stored its words"
		if atOnce {
			name = "the second flush while the first stores its words"
		}
		t.Run(name, func(t *testing.T) {
			store := newStoreMock()
			recorder := &closingRecorder{recorderMock: &recorderMock{}}
			manager := NewManager(store, recorder, nil, nil, NewDetector(time.Hour), 0)
			defer manager.detector.OnSpeech()
			manager.SetLiveStream(tenSecondStream{})
			id, err := manager.ManualStartSession(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := manager.MessageKept(timedResult(t, true, false, time.Second, "First")); err != nil {
				t.Fatal(err)
			}
			entered, release := holdFirstAppend(store)
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			first := make(chan error, 1)
			go func() { first <- manager.UtteranceEnd(nil) }()
			waitClosed(t, entered, "the first flush to store its words")
			if !atOnce {
				close(release)
				if err := receive(t, first, "the first flush"); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := manager.MessageKept(timedResult(t, true, false, 2*time.Second, "Later")); err != nil {
				t.Fatal(err)
			}
			second := make(chan error, 1)
			go func() { second <- manager.UtteranceEnd(nil) }()
			if !waitForManager(manager, func() bool { return len(second) > 0 || manager.flushesRunning == 2 }) {
				t.Error("the second flush, with words to store, neither stored them nor counted as running (flushesRunning) within 5 s: an end does not wait for it")
			}
			ended := make(chan error, 1)
			go func() { ended <- manager.endCurrentSession(context.Background()) }()
			if atOnce {
				if !waitForManager(manager, func() bool { return manager.sealedSession == id }) {
					t.Fatal("the end did not seal the session within 5 s")
				}
				if !recorder.closed.Load() {
					t.Fatal("the end sealed the session before it closed the recording")
				}
				close(release)
				if err := receive(t, first, "the first flush"); err != nil {
					t.Fatal(err)
				}
			}
			if err := receive(t, second, "the second flush"); err != nil {
				t.Fatal(err)
			}
			if err := receive(t, ended, "the end"); err != nil {
				t.Fatal(err)
			}
			if err := manager.StopBackground(context.Background()); err != nil {
				t.Error(err)
			}
			if text := segmentText(t, store, id); text != "First Later" && text != "Later First" {
				t.Fatalf("the ended session %s holds %q; want both First and Later, captured before its recording closed", id, text)
			}
		})
	}
}

// TestAnEndsDeadlineBoundsItsWaitForAnotherFlush fails if a session end
// (ForceEndSession, StopSession) that flushes words waits past its deadline
// for another flush still storing earlier words: a stop's end must return by
// its deadline, so the shutdown goes on. The words still reach the session,
// which an end with time to wait then ends. The control is the same end with
// no words to flush.
func TestAnEndsDeadlineBoundsItsWaitForAnotherFlush(t *testing.T) {
	for _, how := range []string{"ForceEndSession", "StopSession"} {
		for _, words := range []bool{false, true} {
			name := how + ", control: no words to flush"
			if words {
				name = how + ", words to flush"
			}
			t.Run(name, func(t *testing.T) {
				store := newStoreMock()
				manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
				defer manager.detector.OnSpeech()
				id, err := manager.ManualStartSession(context.Background(), "")
				if err != nil {
					t.Fatal(err)
				}
				end := func(ctx context.Context) error {
					if how == "StopSession" {
						return manager.StopSession(ctx, id)
					}
					return manager.ForceEndSession(ctx)
				}
				if _, err := manager.MessageKept(liveResult(t, true, false, "First")); err != nil {
					t.Fatal(err)
				}
				entered, release := holdFirstAppend(store)
				defer func() {
					select {
					case <-release:
					default:
						close(release)
					}
				}()
				flushed := make(chan error, 1)
				go func() { flushed <- manager.UtteranceEnd(nil) }()
				waitClosed(t, entered, "the first flush to store its words")
				if words {
					if _, err := manager.MessageKept(timedResult(t, true, false, time.Second, "Later")); err != nil {
						t.Fatal(err)
					}
				}
				ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
				defer cancel()
				ended := make(chan error, 1)
				go func() { ended <- end(ctx) }()
				<-ctx.Done()
				select {
				case err := <-ended:
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("the end = %v, want its deadline", err)
					}
				case <-time.After(2 * time.Second):
					t.Error("the end is still blocked 2 s past its deadline, while another flush stores")
					close(release)
					t.Logf("once the other flush stored, the end returned %v", receive(t, ended, "the end"))
				}
				select {
				case <-release:
				default:
					close(release)
				}
				if err := receive(t, flushed, "the first flush"); err != nil {
					t.Fatal(err)
				}
				retry, cancelRetry := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancelRetry()
				if err := end(retry); err != nil && !errors.Is(err, ErrNoActiveSession) {
					t.Fatalf("an end with time to wait = %v", err)
				}
				if err := manager.StopBackground(context.Background()); err != nil {
					t.Error(err)
				}
				text := segmentText(t, store, id)
				if words && text != "First Later" && text != "Later First" {
					t.Fatalf("the session %s holds %q; want both First and Later", id, text)
				}
				if !words && text != "First" {
					t.Fatalf("the session %s holds %q; want %q", id, text, "First")
				}
			})
		}
	}
}
