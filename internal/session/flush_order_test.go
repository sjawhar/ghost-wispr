package session

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// holdFirstAppend makes the store's first AppendSegment wait until release
// is called, and closes entered when it starts. Later appends do not wait: a
// flush must wait for the first only because the first is still storing.
// release may be called more than once, so a test can defer it and still
// release the append earlier.
func holdFirstAppend(store *storeMock) (entered <-chan struct{}, release func()) {
	started, held := make(chan struct{}), make(chan struct{})
	var appends atomic.Int32
	store.appendHook = func() {
		if appends.Add(1) == 1 {
			close(started)
			<-held
		}
	}
	return started, sync.OnceFunc(func() { close(held) })
}

// waitForManager polls because no channel tells a test that the manager's
// counts moved, and reads them under the manager's lock, which guards them.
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

// receive bounds the wait, so a flush that never returns fails the test
// instead of hanging the package until its timeout.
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
			within(t, time.Minute, func() {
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
						release()
						if err := <-first; err != nil {
							t.Fatal(err)
						}
						if err := <-second; err != nil {
							t.Fatal(err)
						}
					} else {
						release()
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
			defer release()
			first := make(chan error, 1)
			go func() { first <- manager.UtteranceEnd(nil) }()
			waitClosed(t, entered, "the first flush to store its words")
			if !atOnce {
				release()
				if err := receive(t, first, "the first flush"); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := manager.MessageKept(timedResult(t, true, false, 2*time.Second, "Later")); err != nil {
				t.Fatal(err)
			}
			second := make(chan error, 1)
			go func() { second <- manager.UtteranceEnd(nil) }()
			if !waitForManager(manager, func() bool { return len(second) > 0 || len(manager.flushQueue) == 2 }) {
				t.Error("the second flush, with words to store, neither stored them nor joined the queue of words to store (flushQueue) within 5 s: an end does not wait for it")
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
				release()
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
				within(t, time.Minute, func() {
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
					defer release()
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
						release()
						t.Logf("once the other flush stored, the end returned %v", receive(t, ended, "the end"))
					}
					release()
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
			})
		}
	}
}

// errAppendRefused is the store's refusal of an append (failingAppendStore).
var errAppendRefused = errors.New("append refused")

// failingAppendStore is storeMock that refuses append number fail, counting
// from 1.
type failingAppendStore struct {
	*storeMock
	appends atomic.Int32
	fail    int32
}

//nolint:gocritic // Test double matches the production Store contract.
func (s *failingAppendStore) AppendSegment(sessionID string, seg transcribe.Segment) error {
	if s.appends.Add(1) == s.fail {
		return errAppendRefused
	}
	return s.storeMock.AppendSegment(sessionID, seg)
}

// heldLogWriter keeps what the manager logs and, when hold is set, holds the
// first write until open: a log written to a full pipe or a stopped terminal
// blocks so. It closes entered when that first write starts.
type heldLogWriter struct {
	hold    bool
	entered chan struct{}
	release chan struct{}
	first   sync.Once
	mu      sync.Mutex
	written strings.Builder
}

func newHeldLogWriter(hold bool) *heldLogWriter {
	return &heldLogWriter{hold: hold, entered: make(chan struct{}), release: make(chan struct{})}
}

func (w *heldLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.written.Write(p)
	w.mu.Unlock()
	w.first.Do(func() {
		close(w.entered)
		if w.hold {
			<-w.release
		}
	})
	return len(p), nil
}

func (w *heldLogWriter) open() {
	select {
	case <-w.release:
	default:
		close(w.release)
	}
}

func (w *heldLogWriter) text() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.written.String()
}

func warningsTo(w *heldLogWriter) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

// TestALogWriterThatBlocksHoldsBackNoFlushPauseOrEnd fails if the manager
// writes a log while it holds its lock, or while a flush with words waits
// behind it: a log written to a full pipe or a stopped terminal blocks, and
// every flush, capture pause and session end then waits behind it, past an
// end's deadline. The log here is the warning that the words of a flush
// whose caller stopped waiting (a stop's, at its deadline) could not be
// stored. The control is a log writer that does not block.
func TestALogWriterThatBlocksHoldsBackNoFlushPauseOrEnd(t *testing.T) {
	for _, blocks := range []bool{false, true} {
		name := "control: the log writer does not block"
		if blocks {
			name = "the log writer blocks"
		}
		t.Run(name, func(t *testing.T) {
			within(t, time.Minute, func() {
				log := newHeldLogWriter(blocks)
				defer log.open()
				store := &failingAppendStore{storeMock: newStoreMock(), fail: 2}
				manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0, warningsTo(log))
				defer manager.detector.OnSpeech()
				id, err := manager.ManualStartSession(context.Background(), "")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := manager.MessageKept(liveResult(t, true, false, "First")); err != nil {
					t.Fatal(err)
				}
				entered, release := holdFirstAppend(store.storeMock)
				defer release()
				flushed := make(chan error, 1)
				go func() { flushed <- manager.UtteranceEnd(nil) }()
				waitClosed(t, entered, "the first flush to store its words")
				if _, err := manager.MessageKept(timedResult(t, true, false, time.Second, "Refused")); err != nil {
					t.Fatal(err)
				}
				stopCtx, cancelStop := context.WithTimeout(context.Background(), 50*time.Millisecond)
				defer cancelStop()
				if err := manager.StopSession(stopCtx, id); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("control: the stop behind the first flush = %v, want its deadline", err)
				}
				release()
				waitClosed(t, log.entered, "the warning that the stop's words could not be stored")
				if !strings.Contains(log.text(), errAppendRefused.Error()) {
					t.Fatalf("control: the first log is %q, want the warning that the stop's words could not be stored", log.text())
				}

				waits := []struct {
					what string
					done chan error
				}{
					{"a flush with words", make(chan error, 1)},
					{"a capture pause", make(chan error, 1)},
					{"a session end", make(chan error, 1)},
				}
				go func() {
					_, err := manager.MessageKept(timedResult(t, true, true, 2*time.Second, "After"))
					waits[0].done <- err
				}()
				// The end's flush would take the words first and stop waiting
				// at its deadline, and the pause would drop them: both come
				// once the flush with words has taken its own.
				if !waitForManager(manager, func() bool {
					for _, taken := range manager.flushQueue {
						for _, segment := range taken.segments {
							if strings.Contains(segment.Text, "After") {
								return true
							}
						}
					}
					return strings.Contains(segmentText(t, store.storeMock, id), "After")
				}) {
					t.Fatal("the flush with words did not take them")
				}
				ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
				defer cancel()
				go func() { manager.PauseCapture(); waits[1].done <- nil }()
				go func() { waits[2].done <- manager.ForceEndSession(ctx) }()
				<-ctx.Done()
				graceOver := make(chan struct{})
				time.AfterFunc(2*time.Second, func() { close(graceOver) })
				held := make([]bool, len(waits))
				for i, wait := range waits {
					select {
					case err := <-wait.done:
						if err != nil && !errors.Is(err, context.DeadlineExceeded) {
							t.Errorf("%s = %v", wait.what, err)
						}
					case <-graceOver:
						// The waits are read in turn, so the grace can run out
						// while an earlier one is read: one that has returned by
						// then is not held.
						select {
						case err := <-wait.done:
							if err != nil && !errors.Is(err, context.DeadlineExceeded) {
								t.Errorf("%s = %v", wait.what, err)
							}
							continue
						default:
						}
						held[i] = true
						t.Errorf("%s is still blocked 2 s past the deadline, while the log writer blocks", wait.what)
					}
				}
				log.open()
				for i, wait := range waits {
					if !held[i] {
						continue
					}
					if err := receive(t, wait.done, wait.what); err != nil && !errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("%s = %v", wait.what, err)
					}
				}
				if err := receive(t, flushed, "the first flush"); err != nil {
					t.Fatal(err)
				}
				if err := manager.StopBackground(context.Background()); err != nil {
					t.Error(err)
				}
				if text := segmentText(t, store.storeMock, id); text != "First After" {
					t.Fatalf("the session %s holds %q; want %q, the words the store did not refuse", id, text, "First After")
				}
			})
		})
	}
}

// TestAStopEndsOnlyTheSessionItWasAskedToStop fails if a stop of one session
// (StopSession) ends another: while the stop flushes, another end (the
// silence timer) can end the session, and words spoken after it can open the
// next one, which the stop must leave open. Here the store refuses the stop's
// words and the stop's warning waits on a log writer that blocks, so the
// session changes between the stop's flush and its end. The control opens no
// next session.
func TestAStopEndsOnlyTheSessionItWasAskedToStop(t *testing.T) {
	for _, next := range []bool{false, true} {
		name := "control: no session opens after the stopped one ends"
		if next {
			name = "the next session opens before the stop ends one"
		}
		t.Run(name, func(t *testing.T) {
			log := newHeldLogWriter(true)
			defer log.open()
			store := &failingAppendStore{storeMock: newStoreMock(), fail: 1}
			manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0, warningsTo(log))
			defer manager.detector.OnSpeech()
			stopped, err := manager.ManualStartSession(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := manager.MessageKept(liveResult(t, true, false, "Refused")); err != nil {
				t.Fatal(err)
			}
			stop := make(chan error, 1)
			go func() { stop <- manager.StopSession(context.Background(), stopped) }()
			waitClosed(t, log.entered, "the stop's warning that its flush failed")
			if err := manager.endSession(context.Background(), stopped); err != nil {
				t.Fatalf("the silence end of %s = %v", stopped, err)
			}
			opened := ""
			if next {
				if _, err := manager.MessageKept(liveResult(t, true, true, "Next")); err != nil {
					t.Fatal(err)
				}
				if opened, _ = manager.ActiveSession(); opened == "" || opened == stopped {
					t.Fatalf("control: the words after the end opened session %q, want a session after %s", opened, stopped)
				}
			}
			log.open()
			if err := receive(t, stop, "the stop"); !errors.Is(err, ErrNoActiveSession) {
				t.Errorf("the stop of %s = %v, want ErrNoActiveSession: that session had already ended", stopped, err)
			}
			if active, _ := manager.ActiveSession(); active != opened {
				t.Fatalf("after the stop of %s the open session is %q, want %q", stopped, active, opened)
			}
			if err := manager.StopBackground(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
}
