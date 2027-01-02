package session

import (
	"context"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// TestAWordFinalizedWhileAnEndWaitsForAStartIsStored fails if a word that
// Deepgram finalizes, with no utterance end, while a session end waits for
// the session's start under way is dropped: the end closes the recording,
// which holds the word's audio, and raises the floor past it, which drops
// the word from the buffer unless the end stores it first. The end seals the
// session with it, so the end is written with the word stored. The control
// speaks the word before the end, whose own flush stores it.
func TestAWordFinalizedWhileAnEndWaitsForAStartIsStored(t *testing.T) {
	for _, during := range []bool{false, true} {
		name := "control: the word comes before the end"
		if during {
			name = "the word comes while the end waits for the start"
		}
		t.Run(name, func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					store := &endWordsStore{storeMock: newStoreMock(), createEntered: make(chan struct{}), createRelease: make(chan struct{})}
					recorder := &closingRecorder{recorderMock: &recorderMock{}}
					manager := NewManager(store, recorder, nil, nil, NewDetector(time.Hour), 0)
					defer manager.detector.OnSpeech()
					manager.SetLiveStream(tenSecondStream{})
					started := make(chan string, 1)
					go func() {
						id, err := manager.ManualStartSession(context.Background(), "")
						if err != nil {
							t.Error(err)
						}
						started <- id
					}()
					<-store.createEntered
					say := func() {
						if _, err := manager.MessageKept(timedResult(t, true, false, time.Second, "Mid")); err != nil {
							t.Fatal(err)
						}
					}
					if !during {
						say()
					}
					ended := make(chan error, 1)
					go func() { ended <- manager.ForceEndSession(context.Background()) }()
					synctest.Wait() // the end waits for the start
					if during {
						say()
					}
					close(store.createRelease)
					id := <-started
					if err := <-ended; err != nil {
						t.Fatalf("the end = %v", err)
					}
					if text := segmentText(t, store.storeMock, id); text != "Mid" {
						t.Errorf("the ended session %s holds %q, want %q: the word was captured before its recording closed, and the end dropped it", id, text, "Mid")
					}
					if text := store.wordsAtEnd(id); text != "Mid" {
						t.Errorf("the end of session %s was written while it held %q, want %q: the end seals the session with the words finalized before the seal and stores them before it writes the end", id, text, "Mid")
					}
					store.mu.Lock()
					status, audio := store.status[id], store.audio[id]
					store.mu.Unlock()
					if status != "ended" || audio == "" {
						t.Errorf("control: the session is %q with recording %q, want ended with its recording", status, audio)
					}
					if err := manager.StopBackground(context.Background()); err != nil {
						t.Error(err)
					}
				})
			})
		})
	}
}

// TestAWordFinalizedWhileAnEndIsWrittenIsStored fails if a word that
// Deepgram finalizes while a session end writes the session's end, captured
// before its recording closed, is dropped: no flush takes words for a session
// whose end is being written, and the floor the end raises once it is
// written drops the words captured before the close from the buffer, unless
// the end takes them first. It also fails if a flush stores such a word in
// the session itself while the end is written, or if the end stores it only
// after it counts the session's segments, and so after its summary starts:
// the word must not land behind the count or the summary. A word captured
// after the close, finalized then too, must still open the next session.
// The control speaks the first word before the end.
func TestAWordFinalizedWhileAnEndIsWrittenIsStored(t *testing.T) {
	for _, during := range []bool{false, true} {
		name := "control: the word comes before the end"
		if during {
			name = "the words come while the end is written"
		}
		t.Run(name, func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					store := &endWordsStore{storeMock: newStoreMock(), endEntered: make(chan struct{}), endRelease: make(chan struct{})}
					recorder := &closingRecorder{recorderMock: &recorderMock{}}
					manager := NewManager(store, recorder, nil, nil, NewDetector(time.Hour), 0)
					manager.SetMinSessionSegments(1)
					defer manager.detector.OnSpeech()
					manager.SetLiveStream(tenSecondStream{})
					id, err := manager.ManualStartSession(context.Background(), "")
					if err != nil {
						t.Fatal(err)
					}
					say := func(at time.Duration, word string) {
						if _, err := manager.MessageKept(timedResult(t, true, false, at, word)); err != nil {
							t.Fatal(err)
						}
					}
					if !during {
						say(time.Second, "Mid")
					}
					ended := make(chan error, 1)
					go func() { ended <- manager.ForceEndSession(context.Background()) }()
					<-store.endEntered
					if during {
						say(time.Second, "Mid")      // before the close: 1 s into the stream
						say(11*time.Second, "After") // after it: past the stream's 10 s
						if err := manager.UtteranceEnd(nil); err != nil {
							t.Fatal(err)
						}
					}
					close(store.endRelease)
					if err := <-ended; err != nil {
						t.Fatalf("the end = %v", err)
					}
					synctest.Wait()
					if text := segmentText(t, store.storeMock, id); text != "Mid" {
						t.Errorf("the ended session %s holds %q, want %q: the word was captured before its recording closed and finalized before its end was done, and the end dropped it", id, text, "Mid")
					}
					store.mu.Lock()
					status, audio := store.status[id], store.audio[id]
					store.mu.Unlock()
					if status != "ended" || audio == "" {
						t.Errorf("control: the session is %q with recording %q, want ended with its recording", status, audio)
					}
					if text := store.storedWhileEnding(id); text != "" {
						t.Errorf("a flush stored %q in session %s while its end was written: a flush that starts once the end has sealed the session stores none of its words, and the end stores those captured before the close once it has written the end", text, id)
					}
					if text := store.wordsAtCount(id); text != "Mid" {
						t.Errorf("session %s held %q when its end counted its segments, want %q: the end stores the words finalized while it wrote the end before it counts them, and so before its summary starts", id, text, "Mid")
					}
					if next, _ := manager.ActiveSession(); during && (next == "" || next == id || segmentText(t, store.storeMock, next) != "After") {
						t.Errorf("control: the open session is %q, want a next session holding %q, the word captured after the recording closed", next, "After")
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

// TestAWordFinalizedWhileAnEndStoresItsLateWordsIsStored fails if a word
// captured before the recording closed, which Deepgram finalizes while the
// end stores the words finalized during its write, is dropped: the end must
// take words again once it has stored those, and raise the floor only once
// a take finds none. The control finalizes both words during the end's
// write, so the end takes them together.
func TestAWordFinalizedWhileAnEndStoresItsLateWordsIsStored(t *testing.T) {
	for _, during := range []bool{false, true} {
		name := "control: both words come while the end is written"
		if during {
			name = "the second word comes while the end stores the first"
		}
		t.Run(name, func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					store := &endWordsStore{storeMock: newStoreMock(), endEntered: make(chan struct{}), endRelease: make(chan struct{}), holdText: "Mid", appendEntered: make(chan struct{}), appendRelease: make(chan struct{})}
					manager := NewManager(store, &closingRecorder{recorderMock: &recorderMock{}}, nil, nil, NewDetector(time.Hour), 0)
					manager.SetMinSessionSegments(1)
					defer manager.detector.OnSpeech()
					manager.SetLiveStream(tenSecondStream{})
					id, err := manager.ManualStartSession(context.Background(), "")
					if err != nil {
						t.Fatal(err)
					}
					say := func(at time.Duration, word string) {
						if _, err := manager.MessageKept(timedResult(t, true, false, at, word)); err != nil {
							t.Fatal(err)
						}
					}
					ended := make(chan error, 1)
					go func() { ended <- manager.ForceEndSession(context.Background()) }()
					<-store.endEntered
					say(time.Second, "Mid") // before the close: 1 s into the stream
					if !during {
						say(2*time.Second, "More")
					}
					close(store.endRelease)
					select {
					case <-store.appendEntered: // the end stores what it took
					case <-time.After(time.Minute):
						t.Fatal("control: the end stored none of the words finalized while it wrote the session's end")
					}
					if during {
						say(2*time.Second, "More") // before the close too
					}
					close(store.appendRelease)
					if err := <-ended; err != nil {
						t.Fatalf("the end = %v", err)
					}
					synctest.Wait()
					if text := segmentText(t, store.storeMock, id); text != "Mid More" {
						t.Errorf("the ended session %s holds %q, want %q: both words were captured before its recording closed and finalized before its end's last take, and the end dropped one", id, text, "Mid More")
					}
					if text := store.wordsAtCount(id); text != "Mid More" {
						t.Errorf("session %s held %q when its end counted its segments, want %q: the end stores every word it takes before it counts them", id, text, "Mid More")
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

// TestAnEndWhoseLateStorePanicsStillEndsTheSession fails if a panic in the
// store of the words an end takes once it has written the session's end
// escapes the end, as a store write can panic on a bug: the end would leave
// the session current and ending, and its caller would get the panic.
// "Late" is finalized while the end is written, and its store panics. The
// end must return nil with the session ended and none current, and lose
// the word. The control's store does not panic, and stores it.
func TestAnEndWhoseLateStorePanicsStillEndsTheSession(t *testing.T) {
	for _, panics := range []bool{false, true} {
		name := "control: the late store does not panic"
		if panics {
			name = "the late store panics"
		}
		t.Run(name, func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					store := &endWordsStore{storeMock: newStoreMock(), endEntered: make(chan struct{}), endRelease: make(chan struct{})}
					manager := NewManager(store, &closingRecorder{recorderMock: &recorderMock{}}, nil, nil, NewDetector(time.Hour), 0)
					defer manager.detector.OnSpeech()
					manager.SetLiveStream(tenSecondStream{})
					id, err := manager.ManualStartSession(context.Background(), "")
					if err != nil {
						t.Fatal(err)
					}
					type result struct {
						err      error
						panicked any
					}
					done := make(chan result, 1)
					go func() {
						var got result
						defer func() {
							got.panicked = recover()
							done <- got
						}()
						got.err = manager.ForceEndSession(context.Background())
					}()
					<-store.endEntered
					if _, err := manager.MessageKept(timedResult(t, true, false, time.Second, "Late")); err != nil {
						t.Fatal(err)
					}
					if panics {
						store.appendHook = func() { panic("the late store panicked") }
					}
					close(store.endRelease)
					got := <-done
					if got.panicked != nil {
						t.Fatalf("the end panicked from its store of the words it took after it wrote the session's end: %v", got.panicked)
					}
					if got.err != nil {
						t.Errorf("the end = %v, want nil: the session's end was written", got.err)
					}
					manager.mu.Lock()
					current, ending := manager.currentSessionID, manager.endingSession
					manager.mu.Unlock()
					store.mu.Lock()
					status := store.status[id]
					store.mu.Unlock()
					if current != "" || ending || status != "ended" {
						t.Errorf("after the end: current session %q, ending %t, the session %q; want no session current, none ending, and the session ended", current, ending, status)
					}
					want := "Late"
					if panics {
						want = ""
					}
					if words := store.words(id); words != want {
						t.Errorf("the session holds %q, want %q", words, want)
					}
					if err := manager.StopBackground(context.Background()); err != nil {
						t.Error(err)
					}
				})
			})
		})
	}
}

// endWordsStore is storeMock that holds its first CreateSession until
// createRelease is closed, when createEntered is set, its first EndSession
// until endRelease is closed, when endEntered is set, and its first append
// of a segment whose text starts with holdText until appendRelease is
// closed, when appendEntered is set. It notes the words each session held
// as its end was written and as its segments were counted, and the words
// written to it while its end was written.
type endWordsStore struct {
	*storeMock
	createEntered, createRelease chan struct{}
	endEntered, endRelease       chan struct{}
	holdText                     string
	appendEntered, appendRelease chan struct{}
	createOnce, endOnce          sync.Once
	appendOnce                   sync.Once
	atEnd, atCount               sync.Map // session id: its words as its end was written, as its segments were counted
	ending                       sync.Map // session id: set while its end is written
	duringEnd                    sync.Map // session id: the words written to it while its end was written
}

// words is the text session id holds.
func (s *endWordsStore) words(id string) string {
	segments, _ := s.GetSegments(id)
	text := make([]string, len(segments))
	for i := range segments {
		text[i] = segments[i].Text
	}
	return strings.Join(text, " ")
}

func (s *endWordsStore) CreateSession(id string, startedAt time.Time, opts ...storage.CreateOption) error {
	if s.createEntered != nil {
		s.createOnce.Do(func() {
			close(s.createEntered)
			<-s.createRelease
		})
	}
	return s.storeMock.CreateSession(id, startedAt, opts...)
}

func (s *endWordsStore) EndSession(id string, endedAt time.Time, audioPath, queue string, opts ...storage.EndOption) error {
	s.atEnd.Store(id, s.words(id))
	s.ending.Store(id, true)
	defer s.ending.Delete(id)
	if s.endEntered != nil {
		s.endOnce.Do(func() {
			close(s.endEntered)
			<-s.endRelease
		})
	}
	return s.storeMock.EndSession(id, endedAt, audioPath, queue, opts...)
}

//nolint:gocritic // Test double matches the production Store contract.
func (s *endWordsStore) AppendSegment(id string, segment transcribe.Segment) error {
	if s.holdText != "" && strings.HasPrefix(segment.Text, s.holdText) {
		s.appendOnce.Do(func() {
			close(s.appendEntered)
			<-s.appendRelease
		})
	}
	if _, ending := s.ending.Load(id); ending {
		text, _ := s.duringEnd.Load(id)
		before, _ := text.(string)
		s.duringEnd.Store(id, strings.TrimSpace(before+" "+segment.Text))
	}
	return s.storeMock.AppendSegment(id, segment)
}

func (s *endWordsStore) CountSegments(id string) (int, error) {
	s.atCount.Store(id, s.words(id))
	return s.storeMock.CountSegments(id)
}

// wordsAtEnd is the words session id held as its end was written.
func (s *endWordsStore) wordsAtEnd(id string) string {
	text, _ := s.atEnd.Load(id)
	words, _ := text.(string)
	return words
}

// wordsAtCount is the words session id held as its segments were counted.
func (s *endWordsStore) wordsAtCount(id string) string {
	text, _ := s.atCount.Load(id)
	words, _ := text.(string)
	return words
}

// storedWhileEnding is the words written to session id while its end was
// written.
func (s *endWordsStore) storedWhileEnding(id string) string {
	text, _ := s.duringEnd.Load(id)
	words, _ := text.(string)
	return words
}

// TestWordsSaidWhileAStopSavesTheRecordingAreStoredThoughAPauseComes fails
// if the words said while a stop saves the session's recording, after it
// closed, are dropped when capture pauses before the save ends: their
// utterance ends leave them for the next session, which no session may be
// while paused, so the stop's end must store them in the session it ends, as
// an end stores a pause's words. The control has no pause: the words open
// the next session.
func TestWordsSaidWhileAStopSavesTheRecordingAreStoredThoughAPauseComes(t *testing.T) {
	for _, pause := range []bool{false, true} {
		name := "control: no pause; the words open the next session"
		if pause {
			name = "a pause comes before the save ends"
		}
		t.Run(name, func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					store := newStoreMock()
					saving, saved := make(chan struct{}), make(chan struct{})
					recorder := &closingRecorder{recorderMock: &recorderMock{}}
					recorder.endHook = func() {
						close(saving)
						<-saved
					}
					manager := NewManager(store, recorder, nil, nil, NewDetector(time.Hour), 0)
					defer manager.detector.OnSpeech()
					manager.SetLiveStream(tenSecondStream{})
					id, err := manager.ManualStartSession(context.Background(), "")
					if err != nil {
						t.Fatal(err)
					}
					stopped := make(chan error, 1)
					go func() { stopped <- manager.StopSession(context.Background(), id) }()
					<-saving
					// Captured after the recording closed: past the stream's 10 s.
					for i, word := range []string{"After0", "After1", "After2"} {
						if _, err := manager.MessageKept(timedResult(t, true, true, time.Duration(11+i)*time.Second, word)); err != nil {
							t.Fatal(err)
						}
						if err := manager.UtteranceEnd(nil); err != nil {
							t.Fatal(err)
						}
					}
					if pause {
						manager.PauseCapture()
					}
					close(saved)
					if err := <-stopped; err != nil {
						t.Fatalf("the stop = %v", err)
					}
					next, _ := manager.ActiveSession()
					want, where := id, "the stopped session"
					if !pause {
						want, where = next, "the next session"
					}
					if text := segmentText(t, store, want); want == "" || text != "After0 After1 After2" {
						t.Errorf("%s %q holds %q, want %q; the stopped session %s holds %q, and the open session is %q", where, want, text, "After0 After1 After2", id, segmentText(t, store, id), next)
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
