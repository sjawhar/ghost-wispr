package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// within fails the test if run has not returned after bound of real time: a
// manager that deadlocks would otherwise hold the package until its timeout,
// and a testing/synctest bubble sees no deadlock on a mutex.
func within(t *testing.T, bound time.Duration, run func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		run()
	}()
	select {
	case <-done:
	case <-time.After(bound):
		t.Fatalf("still running after %v: the manager is deadlocked", bound)
	}
}

// slowStore is storeMock whose AppendSegment of a segment first takes
// delay(its text): virtual time in a testing/synctest bubble.
type slowStore struct {
	*storeMock
	delay func(text string) time.Duration
}

//nolint:gocritic // Test double matches the production Store contract.
func (s *slowStore) AppendSegment(sessionID string, seg transcribe.Segment) error {
	time.Sleep(s.delay(seg.Text))
	return s.storeMock.AppendSegment(sessionID, seg)
}

// TestAnEndWithWordsStoresNoWaitingFlushsWordsPastItsDeadline fails if a
// session end (StopSession, ForceEndSession) with words of its own, behind a
// flush that stores and flushes that wait, stores the waiting flushes' words
// before it returns: each of their writes takes 10 s here, and the end must
// return by its 200 ms deadline. Every word still reaches the session in the
// order spoken: the flush ahead of the end's words stores them after its
// own. The control has no flush waiting, and the end stores its own words.
func TestAnEndWithWordsStoresNoWaitingFlushsWordsPastItsDeadline(t *testing.T) {
	for _, how := range []string{"StopSession", "ForceEndSession"} {
		for _, waiting := range []int{0, 1, 5} {
			name := fmt.Sprintf("%s, %d flushes waiting", how, waiting)
			if waiting == 0 {
				name = how + ", control: no flush waiting"
			}
			t.Run(name, func(t *testing.T) {
				within(t, time.Minute, func() {
					synctest.Test(t, func(t *testing.T) {
						endWithWordsBehindWaitingFlushes(t, how, waiting)
					})
				})
			})
		}
	}
}

func endWithWordsBehindWaitingFlushes(t *testing.T, how string, waiting int) {
	store := &slowStore{storeMock: newStoreMock(), delay: func(text string) time.Duration {
		switch text {
		case "First":
			return 100 * time.Millisecond
		case "Own":
			return 0
		}
		return 10 * time.Second
	}}
	manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
	defer manager.detector.OnSpeech()
	id, err := manager.ManualStartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	words := []string{"First"}
	for i := range waiting {
		words = append(words, fmt.Sprintf("Waiting%d", i))
	}
	var flushes sync.WaitGroup
	for i, word := range words {
		if _, err := manager.MessageKept(timedResult(t, true, false, time.Duration(i)*time.Second, word)); err != nil {
			t.Fatal(err)
		}
		flushes.Go(func() { _ = manager.UtteranceEnd(nil) })
		synctest.Wait()
	}
	if _, err := manager.MessageKept(timedResult(t, true, false, time.Duration(len(words))*time.Second, "Own")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	began := time.Now()
	if how == "StopSession" {
		err = manager.StopSession(ctx, id)
	} else {
		err = manager.ForceEndSession(ctx)
	}
	if took := time.Since(began); took > 200*time.Millisecond {
		t.Errorf("the end returned %v after %v, past its 200 ms deadline", err, took)
	}
	flushes.Wait()
	want := strings.Join(append(words, "Own"), " ")
	if text := segmentText(t, store.storeMock, id); text != want {
		t.Fatalf("the session %s holds %q, want %q", id, text, want)
	}
}

// TestAStopReturnsAtItsDeadlineThoughItsWarningWaits fails if a stop that
// stored its own words, then those of a flush that stopped waiting, which
// the store refused, stays blocked once its context ends because the log
// writer holds the warning about them: every write had returned. The control
// is a log writer that does not block.
func TestAStopReturnsAtItsDeadlineThoughItsWarningWaits(t *testing.T) {
	for _, blocks := range []bool{false, true} {
		name := "control: the log writer does not block"
		if blocks {
			name = "the log writer blocks"
		}
		t.Run(name, func(t *testing.T) {
			log := newHeldLogWriter(blocks)
			defer log.open()
			store := &failingAppendStore{storeMock: newStoreMock(), fail: 2}
			manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0, warningsTo(log))
			defer manager.detector.OnSpeech()
			id, err := manager.ManualStartSession(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			entered, release := holdFirstAppend(store.storeMock)
			defer release()
			if _, err := manager.MessageKept(liveResult(t, true, false, "Alpha")); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stopped := make(chan error, 1)
			go func() { stopped <- manager.StopSession(ctx, id) }()
			waitClosed(t, entered, "the stop to store its words")
			if _, err := manager.MessageKept(timedResult(t, true, false, time.Second, "Refused")); err != nil {
				t.Fatal(err)
			}
			gaveUp, giveUp := context.WithCancel(context.Background())
			giveUp()
			if err := manager.flushBuffer(gaveUp); err != nil {
				t.Fatal(err)
			}
			release()
			waitClosed(t, log.entered, "the warning that the refused words were not stored")
			if !waitForManager(manager, func() bool { return len(manager.flushQueue) == 0 }) {
				t.Fatal("the refused words are still in the queue of words to store, while the log writer holds the warning about them")
			}
			cancel()
			select {
			case err := <-stopped:
				t.Logf("the stop returned %v", err)
			case <-time.After(2 * time.Second):
				t.Error("the stop is still blocked 2 s after its context ended, while the log writer holds its warning")
				log.open()
				t.Logf("once the writer took the warning, the stop returned %v", receive(t, stopped, "the stop"))
			}
			if !strings.Contains(log.text(), errAppendRefused.Error()) {
				t.Errorf("control: the log holds %q, want the warning that the refused words were not stored", log.text())
			}
		})
	}
}

// takenOnceStore is storeMock whose first CreateSession takes a second and
// finds the id taken, as when the clock was set back.
type takenOnceStore struct {
	*storeMock
	creates atomic.Int32
}

func (s *takenOnceStore) CreateSession(id string, startedAt time.Time) error {
	if s.creates.Add(1) == 1 {
		time.Sleep(time.Second)
		return storage.ErrSessionExists
	}
	return s.storeMock.CreateSession(id, startedAt)
}

// TestAStopDuringItsSessionsStartEndsTheSessionItSettledOn fails if a stop
// that names a session whose start is under way, as ActiveSession names it,
// ends nothing when the start finds that id taken and moves the session to
// another: the stop must end the session under the id it settled on. The
// control is a stop that comes once the start settled, with the settled id.
func TestAStopDuringItsSessionsStartEndsTheSessionItSettledOn(t *testing.T) {
	for _, during := range []bool{false, true} {
		name := "control: the stop after the start settled"
		if during {
			name = "the stop while the start is under way"
		}
		t.Run(name, func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					store := &takenOnceStore{storeMock: newStoreMock()}
					manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
					defer manager.detector.OnSpeech()
					if _, err := manager.MessageKept(liveResult(t, true, false, "Opening")); err != nil {
						t.Fatal(err)
					}
					started := make(chan error, 1)
					go func() { started <- manager.UtteranceEnd(nil) }()
					synctest.Wait()
					named, _ := manager.ActiveSession()
					if named == "" {
						t.Fatal("control: ActiveSession names no session while the start is under way")
					}
					if !during {
						if err := <-started; err != nil {
							t.Fatal(err)
						}
						named, _ = manager.ActiveSession()
					}
					if _, err := manager.MessageKept(timedResult(t, true, false, time.Second, "Closing")); err != nil {
						t.Fatal(err)
					}
					if err := manager.StopSession(context.Background(), named); err != nil {
						t.Errorf("the stop of %s = %v, want the session ended", named, err)
					}
					if during {
						if err := <-started; err != nil {
							t.Fatal(err)
						}
					}
					if active, _ := manager.ActiveSession(); active != "" {
						t.Errorf("after the stop of %s, session %s is still open", named, active)
					}
					if err := manager.StopBackground(context.Background()); err != nil {
						t.Error(err)
					}
				})
			})
		})
	}
}

// heldCreateStore holds its first CreateSession until release is closed.
type heldCreateStore struct {
	*storeMock
	entered, release chan struct{}
	once             sync.Once
}

func (s *heldCreateStore) CreateSession(id string, startedAt time.Time) error {
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})
	return s.storeMock.CreateSession(id, startedAt)
}

// TestAStopThatWaitsForAStartEndsNoLaterSession fails if a stop that names a
// session whose start is under way, and waits for it, ends the next session:
// once the start settles, the goroutine that started the session ends it and
// starts the next before the woken stop takes the manager's lock. With one
// processor the stop mostly runs after that; each run counts which came
// first, and the test fails if the next session never started first. The
// control starts no next session: no session stays open.
func TestAStopThatWaitsForAStartEndsNoLaterSession(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, next := range []bool{false, true} {
		name := "control: no next session"
		if next {
			name = "the next session starts before the stop runs"
		}
		t.Run(name, func(t *testing.T) {
			nextFirst := 0
			for range 20 {
				store := &heldCreateStore{storeMock: newStoreMock(), entered: make(chan struct{}), release: make(chan struct{})}
				manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
				type started struct {
					first, second string
					endErr, err   error
				}
				starter := make(chan started, 1)
				go func() {
					var s started
					if s.first, s.err = manager.ManualStartSession(context.Background(), ""); s.err == nil {
						s.endErr = manager.endSession(context.Background(), s.first)
						if next && s.endErr == nil {
							s.second, s.err = manager.ManualStartSession(context.Background(), "")
						}
					}
					starter <- s
				}()
				waitClosed(t, store.entered, "the start")
				named, _ := manager.ActiveSession()
				stopped := make(chan error, 1)
				go func() { stopped <- manager.StopSession(context.Background(), named) }()
				time.Sleep(20 * time.Millisecond) // the stop reaches its wait for the start
				select {
				case err := <-stopped:
					t.Fatalf("precondition: the stop of %s returned %v before its start settled", named, err)
				default:
				}
				close(store.release)
				var s started
				select {
				case s = <-starter:
				case <-time.After(time.Minute):
					t.Fatal("the starter did not return")
				}
				if s.err != nil {
					t.Fatal(s.err)
				}
				err := receive(t, stopped, "the stop")
				active, _ := manager.ActiveSession()
				switch {
				case errors.Is(s.endErr, ErrNoActiveSession):
					// The stop came first and ended the session it named.
					if err != nil || active != "" {
						t.Errorf("the stop of %s came first: it returned %v, and %q is open", named, err, active)
					}
				case s.endErr != nil:
					t.Fatal(s.endErr)
				default:
					if next {
						nextFirst++
					}
					if active != s.second {
						t.Errorf("the stop of %s ended session %s, which nobody asked to stop", named, s.second)
					}
					if !errors.Is(err, ErrNoActiveSession) {
						t.Errorf("the stop of %s = %v, want ErrNoActiveSession: that session had ended", named, err)
					}
				}
				manager.detector.OnSpeech()
				if err := manager.StopBackground(context.Background()); err != nil {
					t.Error(err)
				}
			}
			if next && nextFirst == 0 {
				t.Fatal("precondition: in no run did the next session start before the stop ran")
			}
		})
	}
}

// panickingStore is storeMock whose first AppendSegment panics when panics
// is set, as a write can on a bug.
type panickingStore struct {
	*storeMock
	panics  bool
	appends atomic.Int32
}

//nolint:gocritic // Test double matches the production Store contract.
func (s *panickingStore) AppendSegment(sessionID string, seg transcribe.Segment) error {
	if s.appends.Add(1) == 1 && s.panics {
		panic("the store's write panicked")
	}
	return s.storeMock.AppendSegment(sessionID, seg)
}

// TestAStoreWriteThatPanicsHoldsBackNoLaterFlush fails if a store write that
// panics inside a stop whose caller recovers (net/http recovers a handler's
// panic) leaves the next flush unable to store its words: it must wait
// neither for words nobody stores nor for the manager's lock. The control
// is a write that does not panic.
func TestAStoreWriteThatPanicsHoldsBackNoLaterFlush(t *testing.T) {
	for _, panics := range []bool{false, true} {
		name := "control: the write does not panic"
		if panics {
			name = "the write panics"
		}
		t.Run(name, func(t *testing.T) {
			store := &panickingStore{storeMock: newStoreMock(), panics: panics}
			manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
			defer manager.detector.OnSpeech()
			id, err := manager.ManualStartSession(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := manager.MessageKept(liveResult(t, true, false, "First")); err != nil {
				t.Fatal(err)
			}
			stop := make(chan any, 1)
			go func() {
				defer func() { stop <- recover() }()
				_ = manager.StopSession(context.Background(), id)
			}()
			var recovered any
			select {
			case recovered = <-stop:
			case <-time.After(5 * time.Second):
				t.Fatal("the stop did not return")
			}
			if (recovered != nil) != panics {
				t.Fatalf("control: the stop's caller recovered %v", recovered)
			}
			next := make(chan error, 1)
			go func() {
				_, err := manager.MessageKept(timedResult(t, true, true, time.Second, "Next"))
				next <- err
			}()
			if err := receive(t, next, "the next flush"); err != nil {
				t.Fatal(err)
			}
			current, _ := manager.ActiveSession()
			if text := segmentText(t, store.storeMock, current); !strings.Contains(text, "Next") {
				t.Fatalf("the session %s holds %q, want the next flush's word", current, text)
			}
			if err := manager.StopBackground(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestAFlushOfTwoSpeakersStoresItsSegmentsTogether fails if a flush that
// took two speakers' words, two segments, lets a flush of later words store
// between them. The first flush's second segment waits here until the second
// flush has stored its word or waits for the first. The control is the second
// flush after the first has stored its words.
func TestAFlushOfTwoSpeakersStoresItsSegmentsTogether(t *testing.T) {
	for _, atOnce := range []bool{false, true} {
		name := "control: the second flush after the first has stored its words"
		if atOnce {
			name = "the second flush while the first stores its second segment"
		}
		t.Run(name, func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					store := newStoreMock()
					manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
					defer manager.detector.OnSpeech()
					id, err := manager.ManualStartSession(context.Background(), "")
					if err != nil {
						t.Fatal(err)
					}
					entered, release := make(chan struct{}), make(chan struct{})
					var appends atomic.Int32
					store.appendHook = func() {
						if appends.Add(1) == 2 {
							close(entered)
							<-release
						}
					}
					manager.buffer.AddWords(speakerWords(0, "Alpha", "Bravo"))
					first := make(chan error, 1)
					go func() { first <- manager.flushBuffer(context.Background()) }()
					<-entered
					manager.buffer.AddWords(speakerWords(2, "Charlie"))
					if !atOnce {
						close(release)
						if err := <-first; err != nil {
							t.Fatal(err)
						}
					}
					second := make(chan error, 1)
					go func() { second <- manager.flushBuffer(context.Background()) }()
					if atOnce {
						synctest.Wait() // the second flush has stored its word, or waits for the first
						close(release)
						if err := <-first; err != nil {
							t.Fatal(err)
						}
					}
					if err := <-second; err != nil {
						t.Fatal(err)
					}
					if text := segmentText(t, store, id); text != "Alpha Bravo Charlie" {
						t.Fatalf("the session %s holds %q, want %q, the order the words were spoken", id, text, "Alpha Bravo Charlie")
					}
				})
			})
		})
	}
}

// speakerWords are words one second apart from second from, the speakers
// taking turns, so each word is a segment of its own.
func speakerWords(from int, texts ...string) []transcribe.Word {
	words := make([]transcribe.Word, len(texts))
	for i, text := range texts {
		speaker := (from + i) % 2
		at := float64(from + i)
		words[i] = transcribe.Word{Speaker: &speaker, PunctuatedWord: text, Start: at, End: at + 0.5}
	}
	return words
}

// TestAShutdownKeepsTheWordsOfAForcedEndPastItsDeadline fails if the words
// of an end that returned at its own deadline, shorter than the shutdown's
// (an HTTP stop gets 5 s), wait behind a slow flush and are refused because
// the store closes first: the shutdown waits for them (StopBackground). The
// shutdown's own forced end is TestAShutdownStoresTheWordsAForcedEndLeftBehindASlowWrite.
// The control has no flush ahead of the end.
func TestAShutdownKeepsTheWordsOfAForcedEndPastItsDeadline(t *testing.T) {
	for _, behind := range []bool{false, true} {
		name := "control: no flush ahead of the forced end"
		if behind {
			name = "the forced end's words wait behind a slow flush"
		}
		t.Run(name, func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					store := &closingStore{slowStore: &slowStore{storeMock: newStoreMock(), delay: func(text string) time.Duration {
						if text == "Slow" {
							return 10 * time.Second
						}
						return 0
					}}}
					manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
					defer manager.detector.OnSpeech()
					id, err := manager.ManualStartSession(context.Background(), "")
					if err != nil {
						t.Fatal(err)
					}
					var flushes sync.WaitGroup
					if behind {
						if _, err := manager.MessageKept(liveResult(t, true, false, "Slow")); err != nil {
							t.Fatal(err)
						}
						flushes.Go(func() { _ = manager.UtteranceEnd(nil) })
						synctest.Wait()
					}
					if _, err := manager.MessageKept(timedResult(t, true, false, time.Second, "Last")); err != nil {
						t.Fatal(err)
					}
					shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer cancel()
					force, cancelForce := context.WithTimeout(shutdown, time.Second)
					defer cancelForce()
					_ = manager.ForceEndSession(force)
					if err := manager.StopBackground(shutdown); err != nil {
						t.Errorf("the shutdown's wait = %v", err)
					}
					store.close()
					flushes.Wait()
					if text := segmentText(t, store.storeMock, id); !strings.Contains(text, "Last") {
						t.Fatalf("the session %s holds %q once the store closed, want the forced end's word", id, text)
					}
				})
			})
		})
	}
}

// lockedBuffer is a bytes.Buffer that the manager's goroutines can log to.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestAShutdownStoresTheWordsAForcedEndLeftBehindASlowWrite fails if the
// shutdown, run as the app runs it (stop_recovery.go: the forced end, the
// lifecycle wait and StopBackground with the one 30 s context), closes the
// store before the words its forced end left behind a slow write are
// stored: they can wait past the shutdown's deadline. A write that outlasts
// the shutdown's deadline and its grace loses the forced end's words, and
// the loss is logged.
func TestAShutdownStoresTheWordsAForcedEndLeftBehindASlowWrite(t *testing.T) {
	for _, write := range []time.Duration{40 * time.Second, 70 * time.Second} {
		lost := write > 30*time.Second+defaultStoredWordsGrace
		t.Run(fmt.Sprintf("a write of %v", write), func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					store := &closingStore{slowStore: &slowStore{storeMock: newStoreMock(), delay: func(text string) time.Duration {
						if text == "Slow" {
							return write
						}
						return 0
					}}}
					var log lockedBuffer
					manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0, slog.New(slog.NewTextHandler(&log, nil)))
					defer manager.detector.OnSpeech()
					id, err := manager.ManualStartSession(context.Background(), "")
					if err != nil {
						t.Fatal(err)
					}
					if _, err := manager.MessageKept(liveResult(t, true, false, "Slow")); err != nil {
						t.Fatal(err)
					}
					var flushes sync.WaitGroup
					flushes.Go(func() { _ = manager.UtteranceEnd(nil) })
					synctest.Wait()
					if _, err := manager.MessageKept(timedResult(t, true, false, time.Second, "Last")); err != nil {
						t.Fatal(err)
					}
					shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer cancel()
					_ = manager.ForceEndSession(shutdown)
					lifecycle, cancelLifecycle := context.WithTimeout(shutdown, 5*time.Second)
					_ = manager.WaitForLifecyclePublishes(lifecycle)
					cancelLifecycle()
					waitErr := manager.StopBackground(shutdown)
					store.close()
					flushes.Wait()
					text := segmentText(t, store.storeMock, id)
					logged := strings.Contains(log.String(), "they are lost")
					if lost {
						if strings.Contains(text, "Last") || waitErr == nil || !logged {
							t.Errorf("past the limit: the session holds %q, the wait = %v, the loss logged %v; want the word lost, an error and the loss logged", text, waitErr, logged)
						}
						return
					}
					if !strings.Contains(text, "Last") || waitErr != nil || logged {
						t.Errorf("the session holds %q once the store closed, the wait = %v, a loss logged %v; want the forced end's word %q stored", text, waitErr, logged, "Last")
					}
				})
			})
		})
	}
}

// closingStore is slowStore that refuses every append once closed, as the
// database does once the shutdown closes it.
type closingStore struct {
	*slowStore
	closed atomic.Bool
}

func (s *closingStore) close() { s.closed.Store(true) }

//nolint:gocritic // Test double matches the production Store contract.
func (s *closingStore) AppendSegment(sessionID string, seg transcribe.Segment) error {
	time.Sleep(s.delay(seg.Text))
	if s.closed.Load() {
		return errors.New("sql: database is closed")
	}
	return s.storeMock.AppendSegment(sessionID, seg)
}

// heldPanicStore holds its first AppendSegment until release, then
// panics in it.
type heldPanicStore struct {
	*storeMock
	entered, release chan struct{}
	appends          atomic.Int32
}

//nolint:gocritic // Test double matches the production Store contract.
func (s *heldPanicStore) AppendSegment(sessionID string, seg transcribe.Segment) error {
	if s.appends.Add(1) == 1 {
		close(s.entered)
		<-s.release
		panic("the store's write panicked")
	}
	return s.storeMock.AppendSegment(sessionID, seg)
}

// TestAFlushAfterAPanicStoresTheWordsLeftBehindIt fails if, once a stop's
// own write panics (its caller recovers) while words whose flush stopped
// waiting sit behind it, the next flush does not store those words, then its
// own, and return: nothing else stores them, and the next flush would wait
// forever.
func TestAFlushAfterAPanicStoresTheWordsLeftBehindIt(t *testing.T) {
	store := &heldPanicStore{storeMock: newStoreMock(), entered: make(chan struct{}), release: make(chan struct{})}
	manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
	defer manager.detector.OnSpeech()
	id, err := manager.ManualStartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.MessageKept(liveResult(t, true, false, "First")); err != nil {
		t.Fatal(err)
	}
	stop := make(chan any, 1)
	go func() {
		defer func() { stop <- recover() }()
		_ = manager.StopSession(context.Background(), id)
	}()
	waitClosed(t, store.entered, "the stop's write")
	if _, err := manager.MessageKept(timedResult(t, true, false, time.Second, "Left")); err != nil {
		t.Fatal(err)
	}
	gaveUp, giveUp := context.WithCancel(context.Background())
	giveUp()
	gaveUpFlush := make(chan error, 1)
	go func() { gaveUpFlush <- manager.flushBuffer(gaveUp) }()
	if err := receive(t, gaveUpFlush, "the flush that gave up"); err != nil {
		t.Fatal(err)
	}
	close(store.release)
	select {
	case p := <-stop:
		if p == nil {
			t.Fatal("precondition: the stop's write did not panic")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stop did not return")
	}
	next := make(chan error, 1)
	go func() {
		_, err := manager.MessageKept(timedResult(t, true, true, 2*time.Second, "Next"))
		next <- err
	}()
	if err := receive(t, next, "the next flush"); err != nil {
		t.Fatal(err)
	}
	if text := segmentText(t, store.storeMock, id); !strings.Contains(text, "Left") || !strings.Contains(text, "Next") {
		t.Fatalf("the session %s holds %q, want the words left behind (Left) and the next flush's (Next)", id, text)
	}
	if err := manager.StopBackground(context.Background()); err != nil {
		t.Error(err)
	}
}
