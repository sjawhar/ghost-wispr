package session

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/stopping"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// TestAFinishTheStopBeganWritesNothingOnceTheEndsAreCut fails if a finish
// that StopBackground began before its limit, but that takes the manager's
// lock only once the limit has cut the ends, writes anything: the store
// closes once the stop returns. The finish has a word of its session to
// store and the session's end to write; the control takes the lock before
// the cut, and does both. It runs on the real clock, as the finish waits on
// the manager's mutex, which stops a synctest bubble's clock.
func TestAFinishTheStopBeganWritesNothingOnceTheEndsAreCut(t *testing.T) {
	for _, late := range []bool{false, true} {
		name := "control: the finish takes the lock before the cut"
		if late {
			name = "the finish takes the lock after the cut"
		}
		t.Run(name, func(t *testing.T) {
			store := newStoreMock()
			manager := NewManager(store, &recorderMock{}, nil, nil, NewDetector(time.Hour), 0)
			defer manager.detector.OnSpeech()
			id, err := manager.ManualStartSession(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := manager.MessageKept(timedResult(t, true, false, time.Second, "Tail")); err != nil {
				t.Fatal(err)
			}
			limit, cutLimit := context.WithCancel(context.Background())
			defer cutLimit()
			context.AfterFunc(limit, manager.cutEnds)
			// An end of the session that failed past its deadline while
			// the words ahead of it were stored, as StopBackground finds it.
			manager.mu.Lock()
			manager.failedEnd = sessionEnd{sessionID: id, endedAt: time.Now().UTC(), audioPath: "recording.mp3", saved: true, closeStored: true, wordsWaited: true}
			if !manager.finishEndWordsWaitedLocked(limit) {
				manager.mu.Unlock()
				t.Fatal("control: the finish did not begin before the limit")
			}
			if late {
				cutLimit()
				<-manager.endsCut.Done()
			}
			manager.mu.Unlock()
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
				manager.mu.Lock()
				running := manager.backgroundRunning
				manager.mu.Unlock()
				if running == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the finish did not return within 5 s")
				}
			}
			store.mu.Lock()
			status, audio := store.status[id], store.audio[id]
			store.mu.Unlock()
			text := segmentText(t, store, id)
			if late {
				if status != "active" || text != "" {
					t.Errorf("the finish took the lock once the stop's limit had cut the ends, and the session is %q, holding %q; want it active, holding nothing: once the ends are cut, no end writes", status, text)
				}
				return
			}
			if status != "ended" || audio != "recording.mp3" || text != "Tail" {
				t.Errorf("control: the session is %q with recording %q, holding %q; want it ended with %q, holding %q", status, audio, text, "recording.mp3", "Tail")
			}
		})
	}
}

// TestAFinishCutOffWhileItsWordsAreStoredWritesNoEnd fails if a finish the
// stop began before its limit writes the session's end once the limit has
// cut the ends: the word its end sealed the session with took past the limit
// to store, and the store closes once the stop returns. The shutdown runs as
// in TestAShutdownStoresTheWordsAForcedEndLeftBehindASlowWrite: a 40 s
// write, a forced end that fails at the 30 s deadline, and the stop's limit
// 60 s in. The finish begins at 40 s; the control's word takes 10 s to
// store, and the finish ends the session within the limit.
func TestAFinishCutOffWhileItsWordsAreStoredWritesNoEnd(t *testing.T) {
	for _, tail := range []time.Duration{10 * time.Second, 25 * time.Second} {
		cut := tail > 20*time.Second
		name := "control: its word stored within the limit"
		if cut {
			name = "its word stored past the limit"
		}
		t.Run(name, func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					store := &slowStore{storeMock: newStoreMock(), delay: func(text string) time.Duration {
						switch text {
						case "Slow":
							return 40 * time.Second
						case "Tail":
							return tail
						}
						return 0
					}}
					manager, id, shutdown, flushes := beginShutdownBehindASlowWrite(t, store)
					// Finalized after the forced end failed, with no utterance
					// end: the finish's end seals the session with it.
					if _, err := manager.MessageKept(timedResult(t, true, false, 2*time.Second, "Tail")); err != nil {
						t.Fatal(err)
					}
					waitErr := manager.StopBackground(shutdown)
					time.Sleep(30 * time.Second) // past the finish's write of the word
					flushes.Wait()
					synctest.Wait()
					store.mu.Lock()
					status, audio := store.status[id], store.audio[id]
					store.mu.Unlock()
					if cut {
						if status != "active" || !errors.Is(waitErr, context.DeadlineExceeded) {
							t.Errorf("the finish's word was stored 5 s past the stop's limit, and the session is %q with recording %q, the stop = %v; want it left active, and the limit's error: once the stop's limit cut the ends, no end writes", status, audio, waitErr)
						}
						return
					}
					if text := segmentText(t, store.storeMock, id); status != "ended" || audio == "" || text != "Slow Last Tail" || waitErr != nil {
						t.Errorf("control: the session is %q with recording %q, holding %q, the stop = %v; want it ended with its recording, holding %q, and nil", status, audio, text, waitErr, "Slow Last Tail")
					}
				})
			})
		})
	}
}

// TestAFinishCutOffWhileItWritesTheEndWritesNothingMore fails if a finish
// the stop began before its limit, whose write of the session's end outlasts
// the limit, writes anything after it: it must neither store the word
// Deepgram finalized during that write, which the floor then drops, nor
// discard the session for having too few segments. The shutdown runs as in
// TestAFinishCutOffWhileItsWordsAreStoredWritesNoEnd, with the end's write
// held from 40 s; the control's ends at 45 s, and the finish stores the
// word, then discards the session, which has fewer than 5 segments.
func TestAFinishCutOffWhileItWritesTheEndWritesNothingMore(t *testing.T) {
	for _, write := range []time.Duration{5 * time.Second, 25 * time.Second} {
		cut := write > 20*time.Second
		name := "control: the end written within the limit"
		if cut {
			name = "the end written past the limit"
		}
		t.Run(name, func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					store := &heldEndSlowStore{slowStore: &slowStore{storeMock: newStoreMock(), delay: func(text string) time.Duration {
						if text == "Slow" {
							return 40 * time.Second
						}
						return 0
					}}, entered: make(chan struct{}), release: make(chan struct{})}
					manager, id, shutdown, flushes := beginShutdownBehindASlowWrite(t, store)
					manager.SetMinSessionSegments(5)
					stopped := make(chan error, 1)
					go func() { stopped <- manager.StopBackground(shutdown) }()
					<-store.entered // the finish writes the session's end
					if _, err := manager.MessageKept(timedResult(t, true, false, 2*time.Second, "Tail")); err != nil {
						t.Fatal(err)
					}
					time.Sleep(write)
					close(store.release)
					waitErr := <-stopped
					flushes.Wait()
					synctest.Wait()
					store.mu.Lock()
					status := store.status[id]
					store.mu.Unlock()
					text := segmentText(t, store.storeMock, id)
					if cut {
						if status != "ended" || text != "Slow Last" || !errors.Is(waitErr, context.DeadlineExceeded) {
							t.Errorf("the finish's write of the end outlasted the stop's limit, and the session is %q, holding %q, the stop = %v; want it ended, holding %q, and the limit's error: once the stop's limit cut the ends, the end stores no word and discards no session", status, text, waitErr, "Slow Last")
						}
						return
					}
					if status != "discarded" || text != "Slow Last Tail" || waitErr != nil {
						t.Errorf("control: the session is %q, holding %q, the stop = %v; want it discarded, holding %q, and nil", status, text, waitErr, "Slow Last Tail")
					}
				})
			})
		})
	}
}

// beginShutdownBehindASlowWrite starts a session on store, in which "Slow"
// is stored by a flush of its own and "Last", captured before the recording
// closed, waits behind it, then runs the shutdown's forced end, which fails
// at its 30 s deadline, as "Slow" takes longer to store, and leaves "Last"
// to that flush. It returns the manager, the session, the shutdown's
// context, and the flush to wait for. The recording closes with the forced
// end, on a live stream 10 s long.
func beginShutdownBehindASlowWrite(t *testing.T, store Store) (*Manager, string, context.Context, *sync.WaitGroup) {
	t.Helper()
	manager := NewManager(store, &closingRecorder{recorderMock: &recorderMock{}}, nil, nil, NewDetector(time.Hour), 0)
	t.Cleanup(manager.detector.OnSpeech)
	manager.SetLiveStream(tenSecondStream{})
	id, err := manager.ManualStartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.MessageKept(liveResult(t, true, false, "Slow")); err != nil {
		t.Fatal(err)
	}
	flushes := &sync.WaitGroup{}
	flushes.Go(func() { _ = manager.UtteranceEnd(nil) })
	synctest.Wait()
	if _, err := manager.MessageKept(timedResult(t, true, false, time.Second, "Last")); err != nil {
		t.Fatal(err)
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	if err := manager.ForceEndSession(shutdown); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("control: the forced end = %v, want it to fail at its deadline behind the slow write", err)
	}
	return manager, id, shutdown, flushes
}

// heldEndSlowStore is slowStore whose first EndSession waits until release
// is closed.
type heldEndSlowStore struct {
	*slowStore
	entered, release chan struct{}
	once             sync.Once
}

func (s *heldEndSlowStore) EndSession(id string, endedAt time.Time, audioPath, queue string, opts ...storage.EndOption) error {
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})
	return s.storeMock.EndSession(id, endedAt, audioPath, queue, opts...)
}

// TestAnEndCutOffWhileItStoresItsLateWordsStartsNoStoreCall fails if an
// end whose store of a word it took late outlasts the stop's limit starts a
// store call after it: the store of the next word it took, the segment count
// or the discard of a short session. The shutdown runs as in
// TestAFinishCutOffWhileItWritesTheEndWritesNothingMore: the finish writes
// the end from 40 s to 45 s, within the limit, and takes "Tail", finalized
// during that write; "More", captured before the close too, is finalized 2 s
// into Tail's store. The control's Tail takes 5 s to store: the end stores
// More too, then discards the session, which has fewer than 5 segments.
func TestAnEndCutOffWhileItStoresItsLateWordsStartsNoStoreCall(t *testing.T) {
	for _, tail := range []time.Duration{5 * time.Second, 25 * time.Second} {
		cut := tail > 20*time.Second
		name := "control: its late word stored within the limit"
		if cut {
			name = "its late word stored past the limit"
		}
		t.Run(name, func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					inner := &heldEndSlowStore{slowStore: &slowStore{storeMock: newStoreMock(), delay: func(text string) time.Duration {
						switch text {
						case "Slow":
							return 40 * time.Second
						case "Tail":
							return tail
						}
						return 0
					}}, entered: make(chan struct{}), release: make(chan struct{})}
					store := &cutCallStore{Store: inner}
					manager, id, shutdown, flushes := beginShutdownBehindASlowWrite(t, store)
					store.watch(manager.endsCut)
					manager.SetMinSessionSegments(5)
					say := func(at time.Duration, word string) {
						if _, err := manager.MessageKept(timedResult(t, true, false, at, word)); err != nil {
							t.Fatal(err)
						}
					}
					stopped := make(chan error, 1)
					go func() { stopped <- manager.StopBackground(shutdown) }()
					<-inner.entered // the finish writes the session's end
					say(2*time.Second, "Tail")
					time.Sleep(5 * time.Second)
					close(inner.release)
					time.Sleep(2 * time.Second) // the end stores Tail
					say(3*time.Second, "More")
					waitErr := <-stopped
					time.Sleep(30 * time.Second) // past Tail's store
					flushes.Wait()
					synctest.Wait()
					inner.mu.Lock()
					status := inner.status[id]
					inner.mu.Unlock()
					text := segmentText(t, inner.storeMock, id)
					calls := store.afterCut()
					if cut {
						if len(calls) > 0 || status != "ended" || text != "Slow Last Tail" || !errors.Is(waitErr, context.DeadlineExceeded) {
							t.Errorf("the end's store of a word it took late outlasted the stop's limit, and then it started %v; the session is %q, holding %q, the stop = %v; want no store call once the limit cut the ends, the session ended, holding %q, and the limit's error", calls, status, text, waitErr, "Slow Last Tail")
						}
						return
					}
					if len(calls) > 0 || status != "discarded" || text != "Slow Last Tail More" || waitErr != nil {
						t.Errorf("control: the store calls after a cut are %v; the session is %q, holding %q, the stop = %v; want none, the session discarded, holding %q, and nil", calls, status, text, waitErr, "Slow Last Tail More")
					}
				})
			})
		})
	}
}

// TestNoFlushStartsAStoreCallOnceTheStopsLimitHasCutTheEnds fails if a
// flush of a session end starts a store call once the stop's limit has cut
// the ends: the store closes once the stop returns. The forced end's own
// flush runs after a stop whose limit passed while a 70 s write was under
// way; its control follows a stop that returned once a 40 s write was done,
// and a session end then still writes, as on main. The flush before the
// seal runs once a 65 s recording save, which a session end on EndContext
// began before the stop, returns past the stop's limit; its control's save
// takes 50 s.
func TestNoFlushStartsAStoreCallOnceTheStopsLimitHasCutTheEnds(t *testing.T) {
	for _, cut := range []bool{false, true} {
		t.Run(map[bool]string{false: "control: the forced end after a stop within its limit", true: "the forced end after the stop's limit"}[cut], func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					slow := 40 * time.Second
					if cut {
						slow = 70 * time.Second
					}
					inner := &slowStore{storeMock: newStoreMock(), delay: func(text string) time.Duration {
						if text == "Slow" {
							return slow
						}
						return 0
					}}
					store := &cutCallStore{Store: inner}
					manager, id, shutdown, flushes := beginShutdownBehindASlowWrite(t, store)
					store.watch(manager.endsCut)
					waitErr := manager.StopBackground(shutdown)
					if !cut {
						var err error
						if id, err = manager.ManualStartSession(context.Background(), ""); err != nil {
							t.Fatal(err)
						}
					}
					// Captured after the first recording closed, past the stream's
					// 10 s: the floor that end raised keeps it.
					if _, err := manager.MessageKept(timedResult(t, true, false, 11*time.Second, "Tail")); err != nil {
						t.Fatal(err)
					}
					ended := make(chan error, 1)
					go func() { ended <- manager.ForceEndSession(context.Background()) }()
					time.Sleep(20 * time.Second) // past the slow write
					endErr := <-ended
					flushes.Wait()
					synctest.Wait()
					inner.mu.Lock()
					status := inner.status[id]
					inner.mu.Unlock()
					text := segmentText(t, inner.storeMock, id)
					calls := store.afterCut()
					if cut {
						if len(calls) > 0 || !errors.Is(endErr, stopping.ErrStopped) || status != "active" || text != "Slow" || !errors.Is(waitErr, context.DeadlineExceeded) {
							t.Errorf("a forced end after the stop's limit started %v and returned %v; the session is %q, holding %q, the stop = %v; want no store call once the limit cut the ends, an error of stopping.ErrStopped, the session active, holding %q, and the limit's error", calls, endErr, status, text, waitErr, "Slow")
						}
						return
					}
					if len(calls) > 0 || endErr != nil || status != "ended" || text != "Tail" || waitErr != nil {
						t.Errorf("control: the store calls after a cut are %v; the forced end = %v; the next session is %q, holding %q, the stop = %v; want none, nil, the session ended, holding %q, and nil", calls, endErr, status, text, waitErr, "Tail")
					}
				})
			})
		})
	}
	for _, save := range []time.Duration{50 * time.Second, 65 * time.Second} {
		cut := save > 60*time.Second
		t.Run(map[bool]string{false: "control: the flush before the seal after a save within the limit", true: "the flush before the seal after a save past the limit"}[cut], func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					inner := newStoreMock()
					store := &cutCallStore{Store: inner}
					recorder := &closingRecorder{recorderMock: &recorderMock{}}
					manager := NewManager(store, recorder, nil, nil, NewDetector(time.Hour), 0)
					defer manager.detector.OnSpeech()
					manager.SetLiveStream(tenSecondStream{})
					store.watch(manager.endsCut)
					id, err := manager.ManualStartSession(context.Background(), "")
					if err != nil {
						t.Fatal(err)
					}
					saving := make(chan struct{})
					recorder.endHook = func() {
						close(saving)
						time.Sleep(save)
					}
					end, release := manager.EndContext(context.Background())
					defer release()
					ended := make(chan error, 1)
					go func() {
						err := manager.Run(context.Background(), func(context.Context) error {
							return manager.ForceEndSession(end)
						})
						// Released once the work has ended, as every end on
						// EndContext is (EndContext).
						release()
						ended <- err
					}()
					<-saving
					go func() {
						time.Sleep(35 * time.Second)
						if _, err := manager.MessageKept(timedResult(t, true, false, time.Second, "Tail")); err != nil {
							t.Error(err)
						}
					}()
					shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer cancel()
					waitErr := manager.StopBackground(shutdown)
					time.Sleep(10 * time.Second) // past the save
					endErr := <-ended
					synctest.Wait()
					inner.mu.Lock()
					status := inner.status[id]
					inner.mu.Unlock()
					text := segmentText(t, inner, id)
					calls := store.afterCut()
					if cut {
						if len(calls) > 0 || !errors.Is(endErr, stopping.ErrStopped) || status != "active" || text != "" || !errors.Is(waitErr, context.DeadlineExceeded) {
							t.Errorf("a session end whose recording save returned past the stop's limit started %v and returned %v; the session is %q, holding %q, the stop = %v; want no store call once the limit cut the ends, an error of stopping.ErrStopped, the session active, holding nothing, and the limit's error", calls, endErr, status, text, waitErr)
						}
						return
					}
					if len(calls) > 0 || endErr != nil || status != "ended" || text != "Tail" || waitErr != nil {
						t.Errorf("control: the store calls after a cut are %v; the end = %v; the session is %q, holding %q, the stop = %v; want none, nil, the session ended, holding %q, and nil", calls, endErr, status, text, waitErr, "Tail")
					}
				})
			})
		})
	}
}

// TestAStopThatReturnsPastItsLimitHasCutTheStore fails if StopBackground
// returns past its limit before the cut of the ends has run: its caller
// closes the store then, and an end that begins at once must start no store
// call. The test holds every cut of the ends until it has seen whether the
// stop returned. The limit is the 30 s grace past the stop's deadline. It
// has passed when the stop begins, once with nothing to wait for and once
// with work to wait for, or it passes 1 s into the stop's wait for work and
// a session end. The control's stop returns before its limit, and cuts
// nothing: an end after it still writes.
func TestAStopThatReturnsPastItsLimitHasCutTheStore(t *testing.T) {
	for _, c := range []struct {
		name          string
		deadline      time.Duration // before the stop begins; 0 for none
		work, waiting bool
	}{
		{"control: the stop returns before its limit", 0, false, false},
		{"the limit passed before the stop, with nothing to wait for", 31 * time.Second, false, false},
		{"the limit passed before the stop, with work to wait for", 31 * time.Second, true, false},
		{"the limit passes while the stop waits", 29 * time.Second, true, true},
	} {
		expired := c.deadline > 0
		t.Run(c.name, func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					store := &cutCallStore{Store: newStoreMock()}
					manager := NewManager(store, &recorderMock{}, nil, nil, NewDetector(time.Hour), 0)
					defer manager.detector.OnSpeech()
					gate := make(chan struct{})
					cut := manager.cutEnds
					manager.cutEnds = func() {
						<-gate
						cut()
					}
					if _, err := manager.ManualStartSession(context.Background(), ""); err != nil {
						t.Fatal(err)
					}
					release := make(chan struct{})
					defer close(release)
					if c.work {
						manager.Go(func(context.Context) { <-release })
						// A live session end holds the stop to its limit once its
						// deadline has passed.
						_, releaseEnd := manager.EndContext(context.Background())
						defer releaseEnd()
					}
					ctx := context.Background()
					if expired {
						var cancel context.CancelFunc
						ctx, cancel = context.WithDeadline(ctx, time.Now().Add(-c.deadline))
						defer cancel()
					}
					stopped := make(chan error, 1)
					go func() { stopped <- manager.StopBackground(ctx) }()
					if c.waiting {
						time.Sleep(2 * time.Second)
					}
					synctest.Wait()
					var stopErr error
					returnedUncut := false
					select {
					case stopErr = <-stopped:
						returnedUncut = true
					default:
					}
					close(gate)
					if !returnedUncut {
						stopErr = <-stopped
					}
					if expired && returnedUncut {
						t.Errorf("the stop returned %v past its limit before the cut of the ends had run; want it to return once the cut has run", stopErr)
					}
					if !expired && !returnedUncut {
						t.Errorf("control: the stop, which returns %v before its limit, waited for a cut of the ends; want it to cut nothing", stopErr)
					}
					returned, markReturned := context.WithCancel(context.Background())
					store.watch(returned)
					markReturned()
					if _, err := manager.MessageKept(liveResult(t, true, false, "Tail")); err != nil {
						t.Fatal(err)
					}
					endErr := manager.ForceEndSession(context.Background())
					synctest.Wait()
					calls := store.afterCut()
					if expired && (len(calls) > 0 || !errors.Is(endErr, stopping.ErrStopped)) {
						t.Errorf("the stop returned %v past its limit, and an end begun at once started %v and returned %v; want no store call once the stop has returned past its limit, and an error of stopping.ErrStopped", stopErr, calls, endErr)
					}
					if !expired && (endErr != nil || len(calls) == 0 || calls[len(calls)-1] != "end session") {
						t.Errorf("control: after a stop that returned %v before its limit, an end started %v and returned %v; want the session ended, and nil", stopErr, calls, endErr)
					}
				})
			})
		})
	}
}

// cutCallStore is a Store that notes each call it gets once cut has ended:
// a call the manager started after the stop's limit cut the ends.
type cutCallStore struct {
	Store
	mu    sync.Mutex
	cut   context.Context
	calls []string
}

// watch makes cut the context whose end marks the calls to note.
func (s *cutCallStore) watch(cut context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cut = cut
}

func (s *cutCallStore) note(call string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cut != nil && s.cut.Err() != nil {
		s.calls = append(s.calls, call)
	}
}

// afterCut is the calls started once cut ended.
func (s *cutCallStore) afterCut() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

func (s *cutCallStore) CreateSession(id string, startedAt time.Time, opts ...storage.CreateOption) error {
	s.note("create session")
	return s.Store.CreateSession(id, startedAt, opts...)
}

func (s *cutCallStore) RecordSessionClose(id string, closedAt time.Time) error {
	s.note("record the close")
	return s.Store.RecordSessionClose(id, closedAt)
}

func (s *cutCallStore) EndSession(id string, endedAt time.Time, audioPath, queue string, opts ...storage.EndOption) error {
	s.note("end session")
	return s.Store.EndSession(id, endedAt, audioPath, queue, opts...)
}

//nolint:gocritic // Test double matches the production Store contract.
func (s *cutCallStore) AppendSegment(id string, segment transcribe.Segment) error {
	s.note("append " + segment.Text)
	return s.Store.AppendSegment(id, segment)
}

func (s *cutCallStore) CountSegments(id string) (int, error) {
	s.note("count segments")
	return s.Store.CountSegments(id)
}

func (s *cutCallStore) DiscardSession(id string) error {
	s.note("discard session")
	return s.Store.DiscardSession(id)
}

// TestAnEmptySummaryAnnouncedOnceTheEndsAreCutReadsNoSession fails if the
// announcement of an empty summary (announceEmptySummary) starts a read of
// the session's row once the stop's limit has cut the ends: from then the
// manager starts no store call (cutStore), as the store closes once the stop
// returns. The summary is still announced completed, with no title. The
// control announces it on a manager whose ends are not cut: it reads the row
// once, and announces the title the session keeps.
func TestAnEmptySummaryAnnouncedOnceTheEndsAreCutReadsNoSession(t *testing.T) {
	const id = "20270102050000"
	for _, cut := range []bool{false, true} {
		name := "control: the ends are not cut"
		if cut {
			name = "the ends are cut"
		}
		t.Run(name, func(t *testing.T) {
			store := &rowReadStore{storeMock: newStoreMock()}
			hub := &hubMock{}
			manager := NewManager(store, nil, nil, hub, NewDetector(time.Hour), 0)
			defer manager.detector.OnSpeech()
			if cut {
				manager.cutEnds()
			}
			manager.announceEmptySummary(id, nil)
			store.mu.Lock()
			reads := store.reads
			store.mu.Unlock()
			hub.mu.Lock()
			title, status := hub.latestTitle, hub.latestStatus
			hub.mu.Unlock()
			if status != storage.SummaryCompleted {
				t.Errorf("the summary was announced %q; want %q", status, storage.SummaryCompleted)
			}
			if cut {
				if reads != 0 {
					t.Errorf("the announcement read the session's row %d times once the ends were cut; want none: no store call starts once the stop's limit has cut the ends", reads)
				}
				return
			}
			if reads != 1 || title != "Kept title" {
				t.Errorf("control: the announcement read the session's row %d times, and announced the title %q; want one read, and %q", reads, title, "Kept title")
			}
		})
	}
}

// rowReadStore is storeMock that reads a session's row (sessionReader), with
// the title "Kept title", and counts the reads.
type rowReadStore struct {
	*storeMock
	reads int
}

func (s *rowReadStore) GetSession(id string) (storage.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	return storage.Session{ID: id, Title: "Kept title"}, nil
}
