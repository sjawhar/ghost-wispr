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

func (s *takenOnceStore) CreateSession(id string, startedAt time.Time, opts ...storage.CreateOption) error {
	if s.creates.Add(1) == 1 {
		time.Sleep(time.Second)
		return storage.ErrSessionExists
	}
	return s.storeMock.CreateSession(id, startedAt, opts...)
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

func (s *heldCreateStore) CreateSession(id string, startedAt time.Time, opts ...storage.CreateOption) error {
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})
	return s.storeMock.CreateSession(id, startedAt, opts...)
}

// TestAStopThatWaitsForAStartEndsNoLaterSession fails if a stop that names a
// session whose start is under way, and waits for it, ends the next session:
// once the start settles, the goroutine that started the session ends it and
// starts the next before the woken stop takes the manager's lock. With one
// processor the stop mostly runs after that; each run counts which came
// first, and the test fails if the next session never started first. The
// sessions start as a person starts one (ManualStartSession), or as Deepgram
// opens them, through a flush of their words. The control starts no next
// session: no session stays open.
func TestAStopThatWaitsForAStartEndsNoLaterSession(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, c := range []struct {
		name          string
		next, byFlush bool
	}{
		{"control: no next session", false, false},
		{"the next session starts before the stop runs", true, false},
		{"a flush opens each session, the next before the stop runs", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			nextFirst := 0
			for range 20 {
				store := &heldCreateStore{storeMock: newStoreMock(), entered: make(chan struct{}), release: make(chan struct{})}
				manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
				open := func(word string, at time.Duration) (string, error) {
					if !c.byFlush {
						return manager.ManualStartSession(context.Background(), "")
					}
					_, err := manager.MessageKept(timedResult(t, true, true, at, word))
					id, _ := manager.ActiveSession()
					return id, err
				}
				type started struct {
					first, second string
					endErr, err   error
				}
				starter := make(chan started, 1)
				go func() {
					var s started
					if s.first, s.err = open("Opening", 0); s.err == nil {
						s.endErr = manager.endSession(context.Background(), s.first)
						if c.next && s.endErr == nil {
							s.second, s.err = open("Next", time.Second)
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
					if c.next {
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
			if c.next && nextFirst == 0 {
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
// stored, or leaves the session active with no recording named once they
// are: they can wait past the shutdown's deadline, and the forced end then
// fails there. The limits are literal: a write done within 60 s of the
// shutdown's start keeps the words and ends the session with its recording,
// as main's late end did; one past 60 s loses the words, with an error and
// the loss logged, so the shutdown ends within 60 s plus its fixed waits,
// under systemd's 90 s stop timeout. In one case the write ends while the
// shutdown's steps before StopBackground still run, so nothing is left to
// store when it begins, and the end that failed must still be finished. In
// another, StopBackground begins only past its limit, 60 s in: it must
// start no end then, as the store closes once it returns, and the session
// is left active for the next start's recovery.
func TestAShutdownStoresTheWordsAForcedEndLeftBehindASlowWrite(t *testing.T) {
	for _, c := range []struct {
		write, before time.Duration // before: from the forced end's return, 30 s in, to StopBackground
	}{{40 * time.Second, 0}, {59 * time.Second, 0}, {61 * time.Second, 0}, {70 * time.Second, 0}, {32 * time.Second, 5 * time.Second}, {40 * time.Second, 31 * time.Second}} {
		write := c.write
		lost := write > 60*time.Second
		late := 30*time.Second+c.before > 60*time.Second
		name := fmt.Sprintf("a write of %v", write)
		switch {
		case late:
			name += ", the stop beginning past its limit"
		case c.before > 0:
			name += ", stored before the stop begins"
		}
		t.Run(name, func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					store := &closingStore{slowStore: &slowStore{storeMock: newStoreMock(), delay: func(text string) time.Duration {
						if text == "Slow" {
							return write
						}
						return 0
					}}}
					var log lockedBuffer
					manager := NewManager(store, &recorderMock{}, nil, nil, NewDetector(time.Hour), 0, slog.New(slog.NewTextHandler(&log, nil)))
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
					time.Sleep(c.before)
					waitErr := manager.StopBackground(shutdown)
					store.close()
					flushes.Wait()
					synctest.Wait() // the loss line is written in a goroutine of its own
					text := segmentText(t, store.storeMock, id)
					logged := strings.Contains(log.String(), "they are lost")
					store.mu.Lock()
					status, audio := store.status[id], store.audio[id]
					store.mu.Unlock()
					if lost {
						if strings.Contains(text, "Last") || waitErr == nil || !logged {
							t.Errorf("past 60 s: the session holds %q, the wait = %v, the loss logged %v; want the word lost, an error and the loss logged", text, waitErr, logged)
						}
						return
					}
					if !strings.Contains(text, "Last") || waitErr != nil || logged {
						t.Errorf("the session holds %q once the store closed, the wait = %v, a loss logged %v; want the forced end's word %q stored", text, waitErr, logged, "Last")
					}
					if late {
						if status != "active" || audio != "" {
							t.Errorf("the stop began past its limit, and the session is %q with recording %q once the store closed; want it left active for the next start's recovery: past its limit the stop starts no work", status, audio)
						}
						return
					}
					if status != "ended" || audio == "" {
						t.Errorf("the session is %q with recording %q once the store closed; want it ended with its recording, as its words were stored within 60 s", status, audio)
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

// oneConnStore is closingStore whose writes take turns on one connection,
// as SQLite's do: a write waits while another is under way.
type oneConnStore struct {
	*closingStore
	conn chan struct{}
}

// hold takes the connection and returns its release.
func (s *oneConnStore) hold() func() {
	s.conn <- struct{}{}
	return func() { <-s.conn }
}

//nolint:gocritic // Test double matches the production Store contract.
func (s *oneConnStore) AppendSegment(sessionID string, seg transcribe.Segment) error {
	defer s.hold()()
	return s.closingStore.AppendSegment(sessionID, seg)
}

func (s *oneConnStore) RecordSessionClose(id string, at time.Time) error {
	defer s.hold()()
	return s.closingStore.RecordSessionClose(id, at)
}

func (s *oneConnStore) EndSession(id string, at time.Time, audioPath, queue string, opts ...storage.EndOption) error {
	defer s.hold()()
	return s.closingStore.EndSession(id, at, audioPath, queue, opts...)
}

// TestAShutdownEndsTheSessionOfAnEndQueuedBehindASlowWrite fails if an end
// queued behind a slow write, which fails past its deadline only while the
// shutdown waits, leaves the session active with no recording named once
// the store closed, though the words were stored within 60 s: the end's
// close write waits for the slow write on the store's one connection, as on
// SQLite, and only the shutdown can finish that end once the words are
// stored, as it finishes the one its own forced end left. The ends queued
// come over HTTP, each with a word and a 5 s deadline. The control queues
// none: the shutdown's own end then fails before the shutdown waits.
func TestAShutdownEndsTheSessionOfAnEndQueuedBehindASlowWrite(t *testing.T) {
	for _, queued := range []int{0, 1, 4} {
		name := fmt.Sprintf("%d ends queued behind the write", queued)
		if queued == 0 {
			name = "control: " + name
		}
		t.Run(name, func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					store := &oneConnStore{closingStore: &closingStore{slowStore: &slowStore{storeMock: newStoreMock(), delay: func(text string) time.Duration {
						if text == "Slow" {
							return 50 * time.Second
						}
						return 100 * time.Millisecond
					}}}, conn: make(chan struct{}, 1)}
					manager := NewManager(store, &recorderMock{}, nil, nil, NewDetector(time.Hour), 0)
					defer manager.detector.OnSpeech()
					id, err := manager.ManualStartSession(context.Background(), "")
					if err != nil {
						t.Fatal(err)
					}
					if _, err := manager.MessageKept(liveResult(t, true, false, "Slow")); err != nil {
						t.Fatal(err)
					}
					var work sync.WaitGroup
					work.Go(func() { _ = manager.UtteranceEnd(nil) })
					synctest.Wait()
					for i := range queued {
						if _, err := manager.MessageKept(timedResult(t, true, false, time.Duration(i+1)*time.Second, fmt.Sprintf("Queued%d", i))); err != nil {
							t.Fatal(err)
						}
						work.Go(func() {
							ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
							defer cancel()
							_ = manager.ForceEndSession(ctx)
						})
						synctest.Wait()
					}
					if _, err := manager.MessageKept(timedResult(t, true, false, 10*time.Second, "Last")); err != nil {
						t.Fatal(err)
					}
					shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer cancel()
					_ = manager.ForceEndSession(shutdown)
					waitErr := manager.StopBackground(shutdown)
					store.close()
					work.Wait()
					text := segmentText(t, store.storeMock, id)
					store.mu.Lock()
					status, audio := store.status[id], store.audio[id]
					store.mu.Unlock()
					if !strings.Contains(text, "Last") || waitErr != nil {
						t.Errorf("the session holds %q once the store closed, the wait = %v; want the shutdown's word %q stored", text, waitErr, "Last")
					}
					if status != "ended" || audio == "" {
						t.Errorf("the session is %q with recording %q once the store closed; want it ended with its recording: its words were stored within 60 s, and the end that saved the recording failed past its deadline", status, audio)
					}
				})
			})
		})
	}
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
// waiting sit behind it, those words are not stored, or the next flush does
// not store its own and return: no other flush stores them, and the next
// flush would wait behind them forever.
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

// claimPanicStore is storeMock whose first CreateSession, when panics is
// set, puts behind the claiming flush's words those of a flush that stopped
// waiting (Left), then panics. A flush behind reaches that state when it
// wakes as the start ends and gives up before the flush whose start panicked
// has given up its place; the store makes it so every time.
type claimPanicStore struct {
	*storeMock
	manager *Manager
	panics  bool
	creates atomic.Int32
}

func (s *claimPanicStore) CreateSession(id string, startedAt time.Time, opts ...storage.CreateOption) error {
	if s.creates.Add(1) == 1 && s.panics {
		s.manager.mu.Lock()
		s.manager.flushQueue = append(s.manager.flushQueue, &takenWords{segments: []transcribe.Segment{{Text: "Left"}}, sessionID: id, abandoned: true})
		s.manager.mu.Unlock()
		panic("the session start's write panicked")
	}
	return s.storeMock.CreateSession(id, startedAt, opts...)
}

// TestAClaimThatPanicsStoresTheWordsThatStoppedWaitingBehindIt fails if a
// flush whose session start panics, at the head of the queue of words to
// store, gives up its place there but leaves the words behind it whose flush
// stopped waiting: no flush stores them then, and the next flush waits
// behind them forever. The control is a start that does not panic.
func TestAClaimThatPanicsStoresTheWordsThatStoppedWaitingBehindIt(t *testing.T) {
	for _, panics := range []bool{false, true} {
		name := "control: the start does not panic"
		if panics {
			name = "the start panics"
		}
		t.Run(name, func(t *testing.T) {
			store := &claimPanicStore{storeMock: newStoreMock(), panics: panics}
			manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
			store.manager = manager
			defer manager.detector.OnSpeech()
			if _, err := manager.MessageKept(liveResult(t, true, false, "First")); err != nil {
				t.Fatal(err)
			}
			flushed := make(chan any, 1)
			go func() {
				defer func() { flushed <- recover() }()
				_ = manager.UtteranceEnd(nil)
			}()
			select {
			case p := <-flushed:
				if (p != nil) != panics {
					t.Fatalf("control: the flush's caller recovered %v", p)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the flush whose start panicked did not return")
			}
			next := make(chan error, 1)
			go func() {
				_, err := manager.MessageKept(timedResult(t, true, true, 2*time.Second, "Next"))
				next <- err
			}()
			select {
			case err := <-next:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the next flush did not return within 5 s: the words left behind the flush whose start panicked wait at the head of the queue, and no flush stores them")
			}
			current, _ := manager.ActiveSession()
			want := "First Next"
			if panics {
				want = "Left Next"
			}
			if text := segmentText(t, store.storeMock, current); text != want {
				t.Fatalf("the session %s holds %q, want %q", current, text, want)
			}
		})
	}
}

// wordPanicStore is storeMock whose write of the segment boom panics, once.
type wordPanicStore struct {
	*storeMock
	boom     string
	panicked atomic.Bool
}

//nolint:gocritic // Test double matches the production Store contract.
func (s *wordPanicStore) AppendSegment(sessionID string, seg transcribe.Segment) error {
	if seg.Text == s.boom && s.panicked.CompareAndSwap(false, true) {
		panic("the store's write panicked")
	}
	return s.storeMock.AppendSegment(sessionID, seg)
}

// TestAWritePanicOnWordsLeftBehindFailsOnlyThoseWords fails if a store write
// that panics on the words of a flush that stopped waiting, which the flush
// ahead stores after its own, reaches that flush's caller, holds the
// manager's lock, or keeps the words behind them from being stored: their
// own flush has returned, so the panic counts as their failure, and is
// logged. The control is a write that does not panic.
func TestAWritePanicOnWordsLeftBehindFailsOnlyThoseWords(t *testing.T) {
	for _, panics := range []bool{false, true} {
		name := "control: the write does not panic"
		if panics {
			name = "the write of the first words left behind panics"
		}
		t.Run(name, func(t *testing.T) {
			log := newHeldLogWriter(false)
			store := &wordPanicStore{storeMock: newStoreMock()}
			if panics {
				store.boom = "Boom"
			}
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
			first := make(chan any, 1)
			go func() {
				defer func() { first <- recover() }()
				if err := manager.UtteranceEnd(nil); err != nil {
					t.Errorf("the first flush = %v", err)
				}
			}()
			waitClosed(t, entered, "the first flush to store its words")
			gaveUp, giveUp := context.WithCancel(context.Background())
			giveUp()
			for i, word := range []string{"Boom", "Left"} {
				if _, err := manager.MessageKept(timedResult(t, true, false, time.Duration(1+i)*time.Second, word)); err != nil {
					t.Fatal(err)
				}
				p, err := func() (p any, err error) {
					defer func() { p = recover() }()
					return nil, manager.flushBuffer(gaveUp)
				}()
				if p != nil {
					t.Fatalf("the flush of %q, whose caller gave up, panicked (%v): it must leave its words to the flush at the head of the queue, and store none itself", word, p)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			release()
			select {
			case p := <-first:
				if p != nil {
					t.Errorf("the flush that stored the words left behind it panicked (%v): the panic was theirs, and their flush had returned", p)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the flush that stored the words left behind it did not return")
			}
			want := "First Boom Left"
			if panics {
				want = "First Left"
			}
			if text := segmentText(t, store.storeMock, id); text != want {
				t.Errorf("the session %s holds %q, want %q: the words behind the write that panicked were not stored", id, text, want)
			}
			if panics && !strings.Contains(log.text(), "the store panicked") {
				t.Errorf("the log holds %q, want the failure of the words whose write panicked", log.text())
			}
			next := make(chan error, 1)
			go func() {
				_, err := manager.MessageKept(timedResult(t, true, true, 3*time.Second, "Next"))
				next <- err
			}()
			if err := receive(t, next, "the next flush"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestAForcedEndPastItsDeadlineAtTheHeadStoresItsWords fails if a forced end
// whose context has ended (a shutdown's past its deadline, or a pause's end
// context made after the stop's cut), and whose words are first in the
// queue of words to store, leaves them unstored: no flush is ahead of them
// to store them later, so they would wait in the queue until the store
// closes. The control is a context that has not ended.
func TestAForcedEndPastItsDeadlineAtTheHeadStoresItsWords(t *testing.T) {
	for _, expired := range []bool{false, true} {
		name := "control: the context has not ended"
		if expired {
			name = "the context has ended"
		}
		t.Run(name, func(t *testing.T) {
			store := newStoreMock()
			manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
			defer manager.detector.OnSpeech()
			id, err := manager.ManualStartSession(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := manager.MessageKept(liveResult(t, true, false, "Last")); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if expired {
				cancel()
			}
			ended := make(chan error, 1)
			go func() { ended <- manager.ForceEndSession(ctx) }()
			err = receive(t, ended, "the forced end")
			manager.mu.Lock()
			queued := len(manager.flushQueue)
			manager.mu.Unlock()
			if text := segmentText(t, store, id); text != "Last" || queued != 0 {
				t.Errorf("the forced end returned %v; the session holds %q, and %d flushes' words wait unstored in the queue; want %q stored", err, text, queued, "Last")
			}
		})
	}
}

// TestAStopReturnsAtItsLimitThoughItsLossLineWaits fails if the shutdown's
// wait (StopBackground) stays blocked past its limit because the log writer
// holds the line that says the words still waiting are lost: the log writes
// to stdout, which can block, and systemd's stop timeout must not depend on
// it. The control is a log writer that does not block.
func TestAStopReturnsAtItsLimitThoughItsLossLineWaits(t *testing.T) {
	for _, blocks := range []bool{false, true} {
		name := "control: the log writer does not block"
		if blocks {
			name = "the log writer blocks"
		}
		t.Run(name, func(t *testing.T) {
			log := newHeldLogWriter(blocks)
			defer log.open()
			store := newStoreMock()
			manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0, warningsTo(log))
			defer manager.detector.OnSpeech()
			if _, err := manager.ManualStartSession(context.Background(), ""); err != nil {
				t.Fatal(err)
			}
			if _, err := manager.MessageKept(liveResult(t, true, false, "Held")); err != nil {
				t.Fatal(err)
			}
			entered, release := holdFirstAppend(store)
			defer release()
			flushed := make(chan error, 1)
			go func() { flushed <- manager.UtteranceEnd(nil) }()
			waitClosed(t, entered, "the flush's write")
			manager.SetStoredWordsGrace(20 * time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			stopped := make(chan error, 1)
			go func() { stopped <- manager.StopBackground(ctx) }()
			waitClosed(t, log.entered, "the line that the flush's words are lost")
			select {
			case err := <-stopped:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("the stop = %v, want its limit's error", err)
				}
			case <-time.After(2 * time.Second):
				t.Error("the stop is still blocked 2 s past its limit, while the log writer holds the line that the words are lost")
			}
			if !strings.Contains(log.text(), "they are lost") {
				t.Errorf("control: the log holds %q, want the line that the words are lost", log.text())
			}
			log.open()
			release()
			if err := receive(t, flushed, "the flush"); err != nil {
				t.Error(err)
			}
		})
	}
}
