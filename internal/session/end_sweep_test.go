package session

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// TestAWordFinalizedAfterAnyStoreCallOfAnEndReachesItsSession sweeps the
// store calls a session end makes, from its write of the session's end to
// its last take (finishClosing), which seals the session: it comes after the
// segment count and the hub's announcement of the end. Run k finalizes two
// words once the end's k-th call has returned: "Pre", captured before the
// recording closed, and "Post", captured after it. Pre must be stored in the
// ending session once, after the words before it, and Post in the next
// session once. Every run also finalizes "Mid", from before the close, while
// the end writes the session's end, which the end stores late, and starts
// the next session, as Record pressed as the hub announces the end, so the
// sweep covers the end's late store, its segment count and the next
// session's start. Deepgram finalizes audio in order, so no word from after
// the close comes before Pre. The runs stop at the first whose k-th call
// comes after the last take (the discard of a short session), or whose end
// makes fewer than k calls: its words come once the session is sealed, and
// it checks that the sweep reached the seal, and that Pre then reaches no
// session (TestAWordFinalizedAfterTheLastTakeReachesNoSessionAndIsLogged
// checks its line). A session needs one segment to be kept, or, in the
// short case, three: the end's decision must count Pre when Pre was
// finalized before the last take. In the paused shapes, run k pauses
// capture instead, and finalizes Pre, then "Paused" and "Held", both
// captured after the close, with an utterance end between them; no session
// may start, so all three are the ending session's, and Held, which no
// utterance end flushes, reaches it at the end's last take, or at a resume.
func TestAWordFinalizedAfterAnyStoreCallOfAnEndReachesItsSession(t *testing.T) {
	for _, shape := range []struct {
		name    string
		minSegs int
		pause   sweepPause
	}{
		{"a session kept", 1, notPaused},
		{"a session too short to keep", 3, notPaused},
		{"a session kept, capture paused", 1, paused},
		{"a session too short to keep, capture paused", 3, paused},
		{"a session kept, capture paused and resumed", 1, resumed},
		{"a session too short to keep, capture paused and resumed", 3, resumed},
	} {
		t.Run(shape.name, func(t *testing.T) {
			for k := 1; ; k++ {
				if k > 30 {
					t.Fatal("the end made more than 30 store calls")
				}
				if reached := sweepEndAt(t, shape.minSegs, shape.pause, k); reached {
					return
				}
			}
		})
	}
}

// sweepPause is what a sweep run does to capture: nothing, pause it, or
// pause it and resume it once it has finalized its words.
type sweepPause int

const (
	notPaused sweepPause = iota
	paused
	resumed
)

// sweepEndAt runs TestAWordFinalizedAfterAnyStoreCallOfAnEndReachesItsSession's
// run k, and reports whether it was the run past the end's last call.
func sweepEndAt(t *testing.T, minSegs int, pause sweepPause, k int) (returned bool) {
	t.Helper()
	within(t, time.Minute, func() {
		synctest.Test(t, func(t *testing.T) {
			store := &sweepStore{storeMock: newStoreMock(), at: k}
			hub := &hubMock{}
			manager := NewManager(store, &closingRecorder{recorderMock: &recorderMock{}}, nil, hub, NewDetector(time.Hour), 0)
			manager.SetMinSessionSegments(minSegs)
			defer manager.detector.OnSpeech()
			manager.SetLiveStream(tenSecondStream{})
			id, err := manager.ManualStartSession(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			store.ending = id
			say := func(speaker int, at time.Duration, word string) {
				if _, err := manager.MessageKept(spokenBy(t, speaker, at, word)); err != nil {
					t.Fatal(err)
				}
			}
			say(0, 500*time.Millisecond, "Base")
			// The stream has captured 10 s, and the recording closes at its
			// end: words before 10 s are from before the close.
			store.during = func() { say(0, 800*time.Millisecond, "Mid") }
			inject := func() {
				if pause == notPaused {
					say(1, time.Second, "Pre")
					say(0, 12*time.Second, "Post")
					return
				}
				manager.PauseCapture()
				say(1, time.Second, "Pre")
				say(0, 12*time.Second, "Paused")
				if err := manager.UtteranceEnd(nil); err != nil {
					t.Error(err)
				}
				say(0, 13*time.Second, "Held")
				if pause == resumed {
					manager.ResumeCapture()
				}
			}
			store.after = inject
			var next string
			var once sync.Once
			if pause == notPaused {
				hub.endedHook = func(string) {
					once.Do(func() {
						if next, err = manager.ManualStartSession(context.Background(), ""); err != nil {
							t.Errorf("Record pressed as the session ended: %v", err)
						}
					})
				}
			}
			if err := manager.ForceEndSession(context.Background()); err != nil {
				t.Fatalf("the end = %v", err)
			}
			synctest.Wait()
			calls, fired := store.stop()
			if !fired {
				// Past the end's last call: the words come once it returned.
				inject()
			}
			if err := manager.UtteranceEnd(nil); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			ending, nextText := segmentText(t, store.storeMock, id), ""
			if next != "" {
				nextText = segmentText(t, store.storeMock, next)
			}
			store.mu.Lock()
			status := store.status[id]
			store.mu.Unlock()
			wantEnding, wantNext := "Base Mid Pre", "Post"
			// The end's calls up to its last take: the hub announces the
			// end, which starts the next session, after the segment count,
			// and the last take comes after both.
			wantCalls := []string{"end session", "append Mid", "count segments", "create next session"}
			if pause != notPaused {
				wantEnding, wantNext = "Base Mid Pre Paused Held", ""
				wantCalls = []string{"end session", "append Mid", "count segments"}
			}
			if !fired || k > len(wantCalls) {
				// Past the last take: the words come once the session is
				// sealed.
				returned = true
				if k != len(wantCalls)+1 || len(calls) < len(wantCalls) || !slices.Equal(calls[:len(wantCalls)], wantCalls) {
					t.Errorf("coverage: run %d came past the last take after the calls %v, want it to follow the calls %v, one fewer than %d", k, calls, wantCalls, k)
				}
				if ending != "Base Mid" || nextText != wantNext {
					t.Errorf("after the last take: the ending session holds %q, and the next %q, want %q and %q: a word from before the close finalized once the session is sealed reaches no session", ending, nextText, "Base Mid", wantNext)
				}
				want := "ended"
				if minSegs > 1 {
					want = "discarded"
				}
				if status != want {
					t.Errorf("after the last take: the session is %q, want %q", status, want)
				}
				return
			}
			after := calls[k-1]
			if ending != wantEnding {
				t.Errorf("after the end's call %d, %q, of %v: the ending session holds %q, want %q: a word captured before its recording closed, or finalized while capture was paused, and finalized before the end's last take must reach it, once, after the words before it", k, after, calls, ending, wantEnding)
			}
			if nextText != wantNext {
				t.Errorf("after the end's call %d, %q, of %v: the next session is %q, holding %q, want a next session holding %q: a word captured after the recording closed, with capture not paused, must reach it, once", k, after, calls, next, nextText, wantNext)
			}
			if status != "ended" {
				t.Errorf("after the end's call %d, %q, of %v: the session is %q, want %q: the end decides on the segments stored, with the words of its last take", k, after, calls, status, "ended")
			}
			manager.detector.OnSpeech()
			if err := manager.StopBackground(context.Background()); err != nil {
				t.Error(err)
			}
		})
	})
	return returned
}

// TestAWordFinalizedWhileCaptureIsPausedReachesTheEndingSession pauses
// capture while a session's end counts its segments, and then finalizes a
// word captured after the stream's 10 s, with an utterance end. No session
// may start while capture is paused, and the end's last take has not run,
// so the word is the ending session's, whether or not a recording has
// closed.
func TestAWordFinalizedWhileCaptureIsPausedReachesTheEndingSession(t *testing.T) {
	for _, recorder := range []struct {
		name string
		make func() Recorder
	}{
		{"its recording closed", func() Recorder { return &closingRecorder{recorderMock: &recorderMock{}} }},
		{"no recording closed", func() Recorder { return &recorderMock{} }},
	} {
		t.Run(recorder.name, func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					store := &countHookStore{storeMock: newStoreMock()}
					manager := NewManager(store, recorder.make(), nil, nil, NewDetector(time.Hour), 1)
					defer manager.detector.OnSpeech()
					manager.SetLiveStream(tenSecondStream{})
					id, err := manager.ManualStartSession(context.Background(), "")
					if err != nil {
						t.Fatal(err)
					}
					if _, err := manager.MessageKept(spokenBy(t, 0, time.Second, "Base")); err != nil {
						t.Fatal(err)
					}
					store.during = func() {
						manager.PauseCapture()
						if _, err := manager.MessageKept(spokenBy(t, 0, 11*time.Second, "Paused")); err != nil {
							t.Error(err)
						}
						if err := manager.UtteranceEnd(nil); err != nil {
							t.Error(err)
						}
					}
					if err := manager.ForceEndSession(context.Background()); err != nil {
						t.Fatalf("the end = %v", err)
					}
					synctest.Wait()
					if got := segmentText(t, store.storeMock, id); got != "Base Paused" {
						t.Errorf("the ending session holds %q, want %q: a word finalized while capture was paused, before the end's last take, must reach the ending session, once", got, "Base Paused")
					}
					if err := manager.StopBackground(context.Background()); err != nil {
						t.Error(err)
					}
				})
			})
		})
	}
}

// spokenBy is a final result of one word, by speaker, at into the stream.
func spokenBy(t *testing.T, speaker int, at time.Duration, word string) *api.MessageResponse {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"type":         "Results",
		"is_final":     true,
		"speech_final": false,
		"channel": map[string]any{"alternatives": []map[string]any{{
			"transcript": word,
			"words": []map[string]any{{
				"speaker": speaker, "word": word, "punctuated_word": word,
				"start": at.Seconds(), "end": at.Seconds() + 0.5,
			}},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return buildMsg(t, string(raw))
}

// sweepStore is storeMock that numbers the calls the manager makes to end,
// append to, count or discard a session, or to create one, from the first
// EndSession on. It runs during inside that EndSession, and after once the
// call numbered at has returned.
type sweepStore struct {
	*storeMock
	ending        string
	at            int
	during, after func()
	mu            sync.Mutex
	calls         []string
	fired, done   bool
}

// note counts call, from the first EndSession until stop, and reports
// whether it is the one numbered at.
func (s *sweepStore) note(call string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done || len(s.calls) == 0 && call != "end session" {
		return false
	}
	s.calls = append(s.calls, call)
	if len(s.calls) != s.at {
		return false
	}
	s.fired = true
	return true
}

// stop ends the numbering, and returns the calls numbered and whether after
// ran.
func (s *sweepStore) stop() ([]string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done = true
	return slices.Clone(s.calls), s.fired
}

// role names session id for a call: the ending session's, or the next's.
func (s *sweepStore) role(id, call string) string {
	if id == s.ending {
		return call
	}
	return call + " to the next session"
}

func (s *sweepStore) EndSession(id string, endedAt time.Time, audioPath, queue string, opts ...storage.EndOption) error {
	s.mu.Lock()
	first := len(s.calls) == 0
	s.mu.Unlock()
	if first && id == s.ending {
		s.during()
	}
	err := s.storeMock.EndSession(id, endedAt, audioPath, queue, opts...)
	if s.note(s.role(id, "end session")) {
		s.after()
	}
	return err
}

//nolint:gocritic // Test double matches the production Store contract.
func (s *sweepStore) AppendSegment(id string, segment transcribe.Segment) error {
	err := s.storeMock.AppendSegment(id, segment)
	if s.note(s.role(id, "append "+segment.Text)) {
		s.after()
	}
	return err
}

func (s *sweepStore) CountSegments(id string) (int, error) {
	n, err := s.storeMock.CountSegments(id)
	if s.note(s.role(id, "count segments")) {
		s.after()
	}
	return n, err
}

func (s *sweepStore) DiscardSession(id string) error {
	err := s.storeMock.DiscardSession(id)
	if s.note(s.role(id, "discard session")) {
		s.after()
	}
	return err
}

func (s *sweepStore) CreateSession(id string, startedAt time.Time, opts ...storage.CreateOption) error {
	err := s.storeMock.CreateSession(id, startedAt, opts...)
	call := "create session"
	if id != s.ending {
		call = "create next session"
	}
	if s.note(call) {
		s.after()
	}
	return err
}

// countHookStore is storeMock that runs during once, inside the first
// CountSegments, once the count is read.
type countHookStore struct {
	*storeMock
	during func()
}

func (s *countHookStore) CountSegments(id string) (int, error) {
	n, err := s.storeMock.CountSegments(id)
	if during := s.during; during != nil {
		s.during = nil
		during()
	}
	return n, err
}
