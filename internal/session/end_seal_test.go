package session

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// TestAWordFinalizedAfterTheLastTakeReachesNoSessionAndIsLogged fails if a
// word captured before a session's recording closed, and finalized once the
// session's end has taken its last words (finishClosing), reaches a session,
// or is lost with no line. The end's last take seals the session: its
// short-session decision, its discard, its refinement and its summary come
// after it, and the recording's later words belong to no other session. The
// word, "Late", comes with "Post", captured after the close, which must open
// the next session, and must not count as lost. The control finalizes them
// during the segment count, before the last take: Late then reaches the
// ending session, and no loss is logged.
func TestAWordFinalizedAfterTheLastTakeReachesNoSessionAndIsLogged(t *testing.T) {
	for _, tc := range []struct {
		name    string
		minSegs int
		when    string
	}{
		{"control: the words come during the segment count, before the last take", 1, "count"},
		{"the words come during the discard of a short session", 3, "discard"},
		{"the words come during the summary of a kept session", 1, "summary"},
		{"the words come once the end has returned", 1, "returned"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					store := &endStepStore{storeMock: newStoreMock()}
					summarizer := &heldSummarizer{hold: tc.when == "summary", entered: make(chan struct{}), release: make(chan struct{})}
					logs := newHeldLogWriter(false)
					manager := NewManager(store, &closingRecorder{recorderMock: &recorderMock{}}, summarizer, nil, NewDetector(time.Hour), tc.minSegs, warningsTo(logs))
					defer manager.detector.OnSpeech()
					manager.SetLiveStream(tenSecondStream{})
					id, err := manager.ManualStartSession(context.Background(), "")
					if err != nil {
						t.Fatal(err)
					}
					say := func(speaker int, at time.Duration, word string) {
						if _, err := manager.MessageKept(spokenBy(t, speaker, at, word)); err != nil {
							t.Error(err)
						}
					}
					say(0, time.Second, "Base")
					// The stream has captured 10 s, and the recording closes at
					// its end: Late, at 5 s, is from before the close; Post, at
					// 12 s, from after it.
					words := func() {
						say(1, 5*time.Second, "Late")
						say(0, 12*time.Second, "Post")
						if err := manager.UtteranceEnd(nil); err != nil {
							t.Error(err)
						}
					}
					switch tc.when {
					case "count":
						store.afterCount = words
					case "discard":
						store.afterDiscard = words
					}
					if err := manager.ForceEndSession(context.Background()); err != nil {
						t.Fatalf("the end = %v", err)
					}
					switch tc.when {
					case "summary":
						<-summarizer.entered
						words()
					case "returned":
						synctest.Wait()
						words()
					}
					close(summarizer.release)
					synctest.Wait()
					wantEnding, wantLost := "Base", true
					why := "a word from before the close finalized once the last take has sealed the session reaches no session"
					if tc.when == "count" {
						wantEnding, wantLost = "Base Late", false
						why = "control: a word from before the close finalized during the segment count, before the last take, reaches the ending session"
					}
					if got := segmentText(t, store.storeMock, id); got != wantEnding {
						t.Errorf("the ending session holds %q, want %q: %s", got, wantEnding, why)
					}
					var next []string
					store.mu.Lock()
					for sid := range store.segments {
						if sid != id {
							next = append(next, sid)
						}
					}
					store.mu.Unlock()
					if len(next) != 1 {
						t.Fatalf("sessions other than the ending one: %v, want one, opened by Post", next)
					}
					if got := segmentText(t, store.storeMock, next[0]); got != "Post" {
						t.Errorf("the next session holds %q, want %q: a word captured after the close opens it, and no word from before the close reaches it", got, "Post")
					}
					line := "words captured before a session's recording closed were finalized after its end took its last words; they are lost"
					logged := logs.text()
					switch {
					case wantLost && (strings.Count(logged, line) != 1 || !strings.Contains(logged, "session_id="+id) || !strings.Contains(logged, "words=1")):
						t.Errorf("the log holds %q, want one line %q for session %s, with words=1: a word the last take missed is lost, and logged", logged, line, id)
					case !wantLost && strings.Contains(logged, line):
						t.Errorf("control: the log holds %q, though the word reached its session", logged)
					}
					if err := manager.StopBackground(context.Background()); err != nil {
						t.Error(err)
					}
				})
			})
		})
	}
}

// TestTheRefinementAndTheSummaryReadTheLastTakesWords fails if the end
// starts its refinement or its summary before its last take has stored its
// words. The refinement replaces the session's words with those it
// transcribes from the recording: a word the last take stores once the
// refinement's words are in is kept twice. The summary reads the session's
// words once: a word stored after that read is missing from the summary.
// The word, "Late", captured before the recording closed, is finalized as
// the hub announces the end, before the last take; its store then waits for
// the refinement to publish its words, and the summary to read, up to a
// minute. With a refinement, which transcribes "Base Late", the session
// must hold Late once; with none, the summary must read Late. The controls
// finalize Late before the end.
func TestTheRefinementAndTheSummaryReadTheLastTakesWords(t *testing.T) {
	for _, tc := range []struct {
		late, refine bool
	}{{false, true}, {true, true}, {false, false}, {true, false}} {
		name := "the word comes as the hub announces the end"
		if !tc.late {
			name = "control: the word comes before the end"
		}
		name += map[bool]string{true: ", with a refinement", false: ", with no refinement"}[tc.refine]
		t.Run(name, func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					recording := filepath.Join(t.TempDir(), "session.mp3")
					if err := os.WriteFile(recording, []byte("audio"), 0o600); err != nil {
						t.Fatal(err)
					}
					summarizer := &heldSummarizer{entered: make(chan struct{}), release: make(chan struct{})}
					close(summarizer.release)
					store := &readOrderStore{storeMock: newStoreMock(), published: make(chan struct{}), summarized: summarizer.entered}
					if !tc.refine {
						close(store.published)
					}
					hub := &hubMock{}
					manager := NewManager(store, &closingRecorder{recorderMock: &recorderMock{recordingPath: recording}}, summarizer, hub, NewDetector(time.Hour), 1)
					defer manager.detector.OnSpeech()
					if tc.refine {
						manager.SetBatchTranscriber(batchTranscriberMock{transcript: "Base Late", model: "nova-3"})
					}
					manager.SetLiveStream(tenSecondStream{})
					id, err := manager.ManualStartSession(context.Background(), "")
					if err != nil {
						t.Fatal(err)
					}
					say := func(at time.Duration, word string) {
						if _, err := manager.MessageKept(spokenBy(t, 0, at, word)); err != nil {
							t.Error(err)
						}
					}
					say(time.Second, "Base")
					if tc.late {
						var once sync.Once
						hub.endedHook = func(string) {
							once.Do(func() {
								store.hold.Store(true)
								say(5*time.Second, "Late")
							})
						}
					} else {
						say(5*time.Second, "Late")
					}
					if err := manager.ForceEndSession(context.Background()); err != nil {
						t.Fatalf("the end = %v", err)
					}
					synctest.Wait()
					if err := manager.StopBackground(context.Background()); err != nil {
						t.Error(err)
					}
					store.mu.Lock()
					lates, refined := 0, 0
					var texts []string
					for _, segment := range store.segments[id] {
						texts = append(texts, segment.Text)
						lates += strings.Count(segment.Text, "Late")
						if segment.TranscriptRevision > 0 {
							refined++
						}
					}
					store.mu.Unlock()
					if tc.refine && refined == 0 {
						t.Fatalf("the session holds %q, and no refined segment: the refinement did not replace its words", texts)
					}
					switch {
					case lates == 0:
						t.Errorf("the session holds %q, without Late, want it once: the end dropped Late, finalized before its last take", texts)
					case lates > 1:
						t.Errorf("the session holds %q, with Late %d times, want once: the refinement replaced the session's words before the last take stored Late", texts, lates)
					}
					summarizer.mu.Lock()
					read := strings.Join(summarizer.read, " | ")
					summarizer.mu.Unlock()
					if !strings.Contains(read, "Late") {
						reason := "the summary read the session before the last take stored Late"
						if lates == 0 {
							reason = "the end dropped Late"
						}
						t.Errorf("the summary read %q, want Late in it: %s", read, reason)
					}
				})
			})
		})
	}
}

// TestTheRefinementAndTheSummaryWaitForTheWordsTheLastTakeLeftBehind fails
// if the end starts its refinement or its summary while words of its session
// still wait in the queue of words to store. A take whose caller's deadline
// passes while the words ahead of it are stored leaves its words to the flush
// ahead of it (storeTakenLocked), and the end goes on. Here the word "Late",
// captured before the recording closed, is finalized as the hub announces
// the end; then the next session starts, its flush of "Next" holds the
// store, and the end's context ends, so the last take leaves Late behind
// Next. Once the end has returned, Next's store goes on. With a refinement,
// which transcribes "Base Late", the session must hold Late once; with none,
// the summary must read Late. The same holds when the stop begins while they
// wait, as it waits for those words too. When the stop's limit passes while
// Next still holds the store, the refinement must be running: claimed, so
// the next start runs it again once (RecoverStaleRefinements), where a
// refinement left pending no start runs.
func TestTheRefinementAndTheSummaryWaitForTheWordsTheLastTakeLeftBehind(t *testing.T) {
	for _, tc := range []struct {
		name   string
		refine bool
		stop   bool // the stop begins while they wait
		limit  bool // the stop's limit passes while they wait
	}{
		{"with a refinement", true, false, false},
		{"with no refinement", false, false, false},
		{"with a refinement, the stop while it waits", true, true, false},
		{"with no refinement, the stop while the summary waits", false, true, false},
		{"with a refinement, the stop's limit while it waits", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refine := tc.refine
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					recording := filepath.Join(t.TempDir(), "session.mp3")
					if err := os.WriteFile(recording, []byte("audio"), 0o600); err != nil {
						t.Fatal(err)
					}
					summarizer := &heldSummarizer{entered: make(chan struct{}), release: make(chan struct{})}
					close(summarizer.release)
					store := &nextHeldStore{storeMock: newStoreMock(), entered: make(chan struct{}), release: make(chan struct{})}
					hub := &hubMock{}
					manager := NewManager(store, &closingRecorder{recorderMock: &recorderMock{recordingPath: recording}}, summarizer, hub, NewDetector(time.Hour), 1)
					defer manager.detector.OnSpeech()
					if refine {
						manager.SetBatchTranscriber(batchTranscriberMock{transcript: "Base Late", model: "nova-3"})
					}
					manager.SetLiveStream(tenSecondStream{})
					id, err := manager.ManualStartSession(context.Background(), "")
					if err != nil {
						t.Fatal(err)
					}
					if _, err := manager.MessageKept(spokenBy(t, 0, time.Second, "Base")); err != nil {
						t.Fatal(err)
					}
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					flushed := make(chan error, 1)
					var once sync.Once
					hub.endedHook = func(string) {
						once.Do(func() {
							if _, err := manager.MessageKept(spokenBy(t, 0, 5*time.Second, "Late")); err != nil {
								t.Error(err)
							}
							if _, err := manager.ManualStartSession(context.Background(), ""); err != nil {
								t.Error(err)
							}
							go func() {
								_, err := manager.MessageKept(timedResult(t, true, true, 12*time.Second, "Next"))
								flushed <- err
							}()
							<-store.entered
							cancel()
						})
					}
					if err := manager.ForceEndSession(ctx); err != nil {
						t.Fatalf("the end = %v", err)
					}
					synctest.Wait()
					if tc.limit {
						stopCtx, cancelStop := context.WithTimeout(context.Background(), time.Second)
						defer cancelStop()
						if err := manager.StopBackground(stopCtx); !errors.Is(err, context.DeadlineExceeded) {
							t.Errorf("the stop = %v, want its limit's error: Next still holds the store", err)
						}
						store.mu.Lock()
						status := store.refinementStatus[id]
						store.mu.Unlock()
						if status != storage.RefinementRunning {
							t.Errorf("the refinement is %q once the stop's limit passed while it waited for the last take's words, want %q: claimed, the next start runs it again once; left %q, no start runs it", status, storage.RefinementRunning, status)
						}
						close(store.release)
						// Next's flush ends once the store is released; what it
						// returns past the stop's limit is not this case's question.
						if err := <-flushed; err != nil {
							t.Logf("the flush of Next past the stop's limit = %v", err)
						}
						synctest.Wait()
						return
					}
					why := "while the last take's words waited behind the next session's flush"
					stopped := make(chan error, 1)
					if tc.stop {
						why += ", once the stop had begun"
						go func() { stopped <- manager.StopBackground(context.Background()) }()
						synctest.Wait() // the stop waits for the words in the queue
					}
					close(store.release)
					if err := <-flushed; err != nil {
						t.Fatalf("the flush of Next = %v", err)
					}
					synctest.Wait()
					if !tc.stop {
						stopped <- manager.StopBackground(context.Background())
					}
					if err := <-stopped; err != nil {
						t.Error(err)
					}
					store.mu.Lock()
					lates, refined := 0, 0
					var texts []string
					for _, segment := range store.segments[id] {
						texts = append(texts, segment.Text)
						lates += strings.Count(segment.Text, "Late")
						if segment.TranscriptRevision > 0 {
							refined++
						}
					}
					store.mu.Unlock()
					if refine && refined == 0 {
						t.Fatalf("the session holds %q, and no refined segment: the refinement did not replace its words", texts)
					}
					if lates != 1 {
						t.Errorf("the session holds %q, with Late %d times, want once: the refinement started %s", texts, lates, why)
					}
					summarizer.mu.Lock()
					read := strings.Join(summarizer.read, " | ")
					summarizer.mu.Unlock()
					if !strings.Contains(read, "Late") {
						t.Errorf("the summary read %q, want Late in it: it read the session %s", read, why)
					}
				})
			})
		})
	}
}

// nextHeldStore is storeMock whose store of a segment holding "Next" closes
// entered and waits until release closes.
type nextHeldStore struct {
	*storeMock
	entered, release chan struct{}
}

//nolint:gocritic // Test double matches the production Store contract.
func (s *nextHeldStore) AppendSegment(id string, segment transcribe.Segment) error {
	if strings.Contains(segment.Text, "Next") {
		close(s.entered)
		<-s.release
	}
	return s.storeMock.AppendSegment(id, segment)
}

// endStepStore is storeMock that runs afterCount once, after the first
// CountSegments, and afterDiscard once, after the first DiscardSession.
type endStepStore struct {
	*storeMock
	afterCount, afterDiscard func()
}

func (s *endStepStore) CountSegments(id string) (int, error) {
	n, err := s.storeMock.CountSegments(id)
	if f := s.afterCount; f != nil {
		s.afterCount = nil
		f()
	}
	return n, err
}

func (s *endStepStore) DiscardSession(id string) error {
	err := s.storeMock.DiscardSession(id)
	if f := s.afterDiscard; f != nil {
		s.afterDiscard = nil
		f()
	}
	return err
}

// readOrderStore is storeMock whose store of a segment holding "Late", once
// hold is set, waits until the refinement's words are published and the
// summary is read (summarized closes), or a minute has passed.
type readOrderStore struct {
	*storeMock
	hold                  atomic.Bool
	published, summarized chan struct{}
	once                  sync.Once
}

//nolint:gocritic // Test double matches the production Store contract.
func (s *readOrderStore) AppendSegment(id string, segment transcribe.Segment) error {
	if strings.Contains(segment.Text, "Late") && s.hold.Load() {
		deadline := time.Now().Add(time.Minute)
		for _, c := range []chan struct{}{s.published, s.summarized} {
			select {
			case <-c:
			case <-time.After(time.Until(deadline)):
			}
		}
	}
	return s.storeMock.AppendSegment(id, segment)
}

func (s *readOrderStore) PublishRefinementAtGeneration(id, transcript, model string, words []storage.RefinedWord, segments []storage.RefinedSegment, generation int) (int, error) {
	revision, err := s.storeMock.PublishRefinementAtGeneration(id, transcript, model, words, segments, generation)
	s.once.Do(func() { close(s.published) })
	return revision, err
}

// heldSummarizer records what it reads, closes entered at its first call,
// and, when hold is set, returns only once release closes.
type heldSummarizer struct {
	hold             bool
	entered, release chan struct{}
	once             sync.Once
	mu               sync.Mutex
	read             []string
}

func (s *heldSummarizer) Summarize(_ context.Context, _, transcript string) (string, string, string, string, error) {
	s.mu.Lock()
	s.read = append(s.read, transcript)
	s.mu.Unlock()
	s.once.Do(func() { close(s.entered) })
	if s.hold {
		<-s.release
	}
	return "title", "summary", "default", "{}", nil
}

// twelveSecondStream is a second live stream, 12 s into its capture, whose
// count places a point at its own offset, as tenSecondStream does.
type twelveSecondStream struct{}

func (twelveSecondStream) CapturedSince(at time.Duration) time.Duration { return 12*time.Second - at }

func (twelveSecondStream) Captured() time.Duration { return 12 * time.Second }

func (twelveSecondStream) CapturedBefore(at time.Duration) time.Duration { return at }

func (twelveSecondStream) MaxBehind() time.Duration { return time.Minute }

// TestAWordAfterTheSealOfAnEndThatCameDuringItsStartGoesToTheNextSession
// fails if a word captured before a session's recording closed, and
// finalized after the last take of an end that came while the session's
// start was still writing its row, is lost, or reaches the ended session.
// Such an end, without its wait for the start, found no row to end, left
// the recording open, and the word went on to the next session: it must
// still go there, with a line that it came after the session's seal. The
// end is a forced end or a stop, with no word to flush. The word, "Late", at
// 5 s into a stream whose recording closes at 10 s, comes while the end is
// held in a step after its last take, or once it has returned. The controls
// get the loss line, and no session holds the word: a forced end that came
// once the start had settled, and a stop during the start with a word to
// flush, "Base", whose flush waits for the start before the end begins
// (TestAWordFinalizedAfterTheLastTakeReachesNoSessionAndIsLogged). A word
// captured before a resume that comes once the end has returned is under
// the resume's floor, which main drops it by: it gets neither line, and no
// session holds it, also when a second live stream starts and capture
// resumes on it before the word comes on the first (main compares the word
// with the floor whatever its stream).
func TestAWordAfterTheSealOfAnEndThatCameDuringItsStartGoesToTheNextSession(t *testing.T) {
	for _, tc := range []struct {
		name     string
		hold     string // "discard", "claim", "summary" or "returned"
		minSegs  int
		stop     bool // a stop of the session, in place of a forced end
		during   bool // the end comes while the start writes its row
		buffered bool // a word waits in the buffer for the end to flush
		moved    bool // the word goes to the next session, not lost
		resume   bool // capture pauses and resumes once the end has returned
		second   bool // then a second live stream starts, and capture pauses and resumes on it; the word comes on the first
	}{
		{"control: the start settled before the end, the word during the summary", "summary", 0, false, false, false, false, false, false},
		{"the word during the discard of a short session", "discard", 3, false, true, false, true, false, false},
		{"the word during the refinement's claim", "claim", 0, false, true, false, true, false, false},
		{"the word during the summary", "summary", 0, false, true, false, true, false, false},
		{"the word once the end has returned", "returned", 0, false, true, false, true, false, false},
		{"a stop during the start, the word during the summary", "summary", 0, true, true, false, true, false, false},
		{"a stop during the start, the word once the stop has returned", "returned", 0, true, true, false, true, false, false},
		{"control: a stop during the start with a word to flush, the word during the summary", "summary", 0, true, true, true, false, false, false},
		{"a resume once the end has returned, the word under its floor", "returned", 0, false, true, false, false, true, false},
		{"a stop during the start, a resume once it has returned, the word under its floor", "returned", 0, true, true, false, false, true, false},
		{"the start settled before the end, a resume once it has returned, the word under its floor", "returned", 0, false, false, false, false, true, false},
		{"a resume once the end has returned, then one on a second stream, the word under their floors from the first", "returned", 0, false, true, false, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					store := &heldStartStore{storeMock: newStoreMock(), startRelease: make(chan struct{}), hold: tc.hold, entered: make(chan struct{}), release: make(chan struct{})}
					summarizer := &heldSummarizer{hold: tc.hold == "summary", entered: make(chan struct{}), release: make(chan struct{})}
					logs := newHeldLogWriter(false)
					recorder := &closingRecorder{recorderMock: &recorderMock{recordingPath: filepath.Join(t.TempDir(), "session.mp3")}}
					manager := NewManager(store, recorder, summarizer, nil, NewDetector(time.Hour), tc.minSegs, warningsTo(logs))
					defer manager.detector.OnSpeech()
					defer func() {
						if err := manager.StopBackground(context.Background()); err != nil {
							t.Error(err)
						}
					}()
					manager.SetBatchTranscriber(batchTranscriberMock{err: errors.New("no batch transcription in this test")})
					manager.SetLiveStream(tenSecondStream{})
					ids := make(chan string, 1)
					go func() {
						id, err := manager.ManualStartSession(context.Background(), "")
						if err != nil {
							t.Error(err)
						}
						ids <- id
					}()
					synctest.Wait() // the start writes its row
					if tc.buffered {
						if _, err := manager.MessageKept(spokenBy(t, 0, time.Second, "Base")); err != nil {
							t.Error(err)
						}
					}
					end := func() error { return manager.ForceEndSession(context.Background()) }
					if tc.stop {
						manager.mu.Lock()
						current := manager.currentSessionID
						manager.mu.Unlock()
						end = func() error { return manager.StopSession(context.Background(), current) }
					}
					ended := make(chan error, 1)
					if tc.during {
						go func() { ended <- end() }()
						synctest.Wait() // the end waits for the start
						close(store.startRelease)
					} else {
						close(store.startRelease)
						synctest.Wait()
						go func() { ended <- end() }()
					}
					id := <-ids
					entered := store.entered
					switch tc.hold {
					case "summary":
						entered = summarizer.entered
					case "returned":
						if err := <-ended; err != nil {
							t.Fatalf("the end = %v", err)
						}
						synctest.Wait()
						entered = nil
						if tc.resume {
							manager.PauseCapture()
							manager.ResumeCapture()
						}
						if tc.second {
							manager.SetLiveStream(twelveSecondStream{})
							manager.PauseCapture()
							manager.ResumeCapture()
						}
					}
					if entered != nil {
						<-entered
					}
					late := spokenBy(t, 1, 5*time.Second, "Late")
					if tc.second {
						_, err := manager.MessageKeptOn(tenSecondStream{}, late)
						if err != nil {
							t.Error(err)
						}
					} else if _, err := manager.MessageKept(late); err != nil {
						t.Error(err)
					}
					close(store.release)
					close(summarizer.release)
					if tc.hold != "returned" {
						if err := <-ended; err != nil {
							t.Fatalf("the end = %v", err)
						}
					}
					if err := manager.UtteranceEnd(nil); err != nil {
						t.Error(err)
					}
					synctest.Wait()
					if got := segmentText(t, store.storeMock, id); strings.Contains(got, "Late") {
						t.Errorf("the ended session holds %q: a word finalized after its last take reaches no ended session", got)
					}
					var next []string
					store.mu.Lock()
					for sid := range store.segments {
						if sid != id {
							next = append(next, sid)
						}
					}
					store.mu.Unlock()
					lost := "words captured before a session's recording closed were finalized after its end took its last words; they are lost"
					moved := "words captured before a session's recording closed came after its seal, and its end came while its start was under way; they go to the next session"
					logged := logs.text()
					if tc.resume {
						if len(next) != 0 || strings.Contains(logged, lost) || strings.Contains(logged, moved) {
							t.Errorf("sessions other than the ended one %v, log %q; want none, and neither line: the word was captured before the resume, whose floor drops it with no line, as on main", next, logged)
						}
						return
					}
					if !tc.moved {
						if len(next) != 0 || strings.Count(logged, lost) != 1 || strings.Contains(logged, moved) {
							t.Errorf("control: sessions other than the ended one %v, log %q; want none, and the loss line once: the end began once the start had settled, so a word after its last take is lost", next, logged)
						}
						return
					}
					if len(next) != 1 {
						t.Fatalf("sessions other than the ended one: %v, log %q; want one, holding Late: the end came while the session's start was under way, so a word finalized after its last take goes to the next session", next, logged)
					}
					if got := segmentText(t, store.storeMock, next[0]); got != "Late" {
						t.Errorf("the next session holds %q, want %q", got, "Late")
					}
					if strings.Count(logged, moved) != 1 || !strings.Contains(logged, "session_id="+id) || !strings.Contains(logged, "words=1") || strings.Contains(logged, lost) {
						t.Errorf("the log holds %q, want one line %q for session %s, with words=1, and no loss line", logged, moved, id)
					}
				})
			})
		})
	}
}

// heldStartStore is storeMock whose first CreateSession waits for
// startRelease, and which holds one call of an end once, after the call has
// done its work, until release: "discard" (DiscardSession) or "claim"
// (ClaimRefinement).
type heldStartStore struct {
	*storeMock
	startRelease     chan struct{}
	startOnce        sync.Once
	hold             string
	entered, release chan struct{}
	once             sync.Once
}

func (s *heldStartStore) held(call string) {
	if call == s.hold {
		s.once.Do(func() { close(s.entered); <-s.release })
	}
}

func (s *heldStartStore) CreateSession(id string, startedAt time.Time) error {
	s.startOnce.Do(func() { <-s.startRelease })
	return s.storeMock.CreateSession(id, startedAt)
}

func (s *heldStartStore) DiscardSession(id string) error {
	err := s.storeMock.DiscardSession(id)
	s.held("discard")
	return err
}

func (s *heldStartStore) ClaimRefinement(id, audioPath string) (int, bool, error) {
	generation, claimed, err := s.storeMock.ClaimRefinement(id, audioPath)
	s.held("claim")
	return generation, claimed, err
}
