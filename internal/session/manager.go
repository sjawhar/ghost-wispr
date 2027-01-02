package session

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/logging"
	"github.com/sjawhar/ghost-wispr/internal/stopping"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/summary"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

type Manager struct {
	store              Store
	recorder           Recorder
	summarizer         Summarizer
	hub                EventBroadcaster
	syncer             SessionSyncer
	publisher          EventPublisher
	indexer            EmbeddingIndexer
	detector           *Detector
	buffer             *UtteranceBuffer
	minSessionSegments int
	logger             *slog.Logger
	batchLogger        *slog.Logger
	batchTranscriber   transcribe.BatchTranscriber
	refinementWait     time.Duration
	refinementWarning  func(sessionID, warning string)
	sessionEnded       func(sessionID string)
	sessionStarted     func(sessionID string, seq uint64)

	mu                             sync.Mutex
	currentSessionID               string
	currentStartedAt               time.Time
	manualSession                  bool
	prevTimeout                    time.Duration
	capturePaused                  bool                    // no session may start while true
	sessionStarts                  int                     // session starts under way
	startsBegun                    uint64                  // session starts begun so far; a stop that waits for a start reads whether another began meanwhile
	storedWordsGrace               time.Duration           // how long past the shutdown's deadline StopBackground waits for the words flushes took and for its work
	sessionSeq                     uint64                  // settled session starts so far; each start's sequence number (SessionMark)
	starts                         map[uint64]settledStart // the last startIDsKept settled starts, by sequence number (SessionOfStart, StartSettledAt)
	startsDone                     *sync.Cond              // signalled (with mu) when a session start finishes
	endingSession                  bool                    // an end of the current session is under way
	endsDone                       *sync.Cond              // signalled (with mu) when an end of the session finishes, when endsRunning falls, when a flush's words are stored, when a session start finishes, and when background work or a session end's context ends (StopBackground)
	endsRunning                    int                     // session ends under way, from their claim until they return (WaitForLifecyclePublishes)
	flushQueue                     []*takenWords           // the words flushes took from the buffer, in the order taken, until stored (flushBuffer); an end waits for it to empty before it writes
	sealedSession                  string                  // a session whose end is writing it: no flush takes words for it (endSession)
	failedEnd                      sessionEnd              // how far an end of the current session that failed got
	finalizeWaiter                 chan struct{}           // closed by Deepgram's next Finalize reply; see AwaitFinalize
	lastIDTime                     time.Time               // the start second the latest session ID names
	stream                         LiveStream              // the live transcription's audio stream (SetLiveStream); nil until set
	floor                          time.Duration           // on the live stream's Captured() count, no word from before it reaches a later session (afterFloorLocked); 0 before any
	resumes                        int                     // capture resumes so far
	closings                       []*closing              // sessions ended whose last takes have not run; the words from before their close, and those finalized while capture is paused, go to them (keptLocked, givePausedLocked)
	sealedClose                    sealedClose             // the close of the last session whose last take has run: a word from before it that no closing takes is lost (keptLocked)
	resumeFloor                    time.Duration           // on the live stream's Captured() count, the floor the resumes raised, reset with the floor (SetLiveStream): a word the floor drops from under it is dropped with no line, as on main (keptLocked)
	pausedWords                    []transcribe.Word       // words finalized during a pause that its resume found while the current session ended: they go to it (takeWordsLocked)
	lifecyclePublishes             sync.WaitGroup
	lifecycleStartPublishesStopped bool

	// Test sessions (ArmTestSessions): testArmed while an arm waits for the
	// ResumeCapture that takes it; testCapture from that resume to
	// EndTestSessions, the span whose sessions are test sessions; and
	// currentTest, whether the current session is one. All under mu.
	testArmed   bool
	testCapture bool
	currentTest bool

	// background is the context of the work StopBackground cancels, with
	// stopping.ErrStopped, and waits for, so the store closes under none of
	// it: every goroutine that writes the store and that no caller waits for
	// starts through Go, or runs inside Run. That is the work a session's end
	// leaves running (its refinement and summary, and the sync, index and
	// publish a summary starts), this manager's own entry points
	// (RefineSession, SummarizeSession, the session-ended hook), and the app's
	// background work on the store. Once stopped (backgroundStopped, under mu),
	// nothing more starts. backgroundRunning, under mu, counts the work still
	// running; endsDone is signalled when it falls.
	background        context.Context
	stopBackground    context.CancelCauseFunc
	backgroundRunning int
	backgroundStopped bool

	// endsOver ends when StopBackground stops waiting, at the latest the
	// stored-words grace past its deadline, and with it every session end's
	// context (EndContext). endsCut ends when the stop's limit passes, and
	// at the latest before the stop returns past it, and ends endsOver with
	// it: from then the manager starts no store call (cutStore), as the
	// store closes once the stop returns (settleEnds). A stop that returns
	// before its limit cuts nothing: an end that goes on or begins after it,
	// as its caller's own end of a pause, still writes. endsLive,
	// under mu, counts the end contexts not yet cancelled; endsDone is
	// signalled when it falls.
	endsCut  context.Context
	cutEnds  context.CancelFunc
	endsOver context.Context
	overEnds context.CancelFunc
	endsLive int
}

// sessionEnd is how far an end of a session got. An end that fails leaves it
// behind, so retrying the end finishes it with the same end time and recording.
type sessionEnd struct {
	sessionID    string
	endedAt      time.Time // when the session's recording ended
	audioPath    string    // the saved recording, once saved
	saved        bool      // the recorder has saved the recording, or the end gave it up
	saveFailures int       // attempts to save the recording that failed
	closeStored  bool      // endedAt is in the store (SessionStore.RecordSessionClose)
	wordsWaited  bool      // the end's last attempt passed its deadline while words flushes took were stored (StopBackground finishes it)
}

// maxRecordingSaveAttempts is how many times ending a session tries to save
// its recording. One that still cannot be saved (its raw file was deleted, or
// the card stays full) is given up and the session ends without it, so a
// capture pause waiting for the end does not keep the microphone off for good.
const maxRecordingSaveAttempts = 5

// maxSessionIDAttempts is how many ids in a row a session start tries before
// it gives up: each id it finds taken moves it to the next second.
const maxSessionIDAttempts = 100

func NewManager(store Store, recorder Recorder, summarizer Summarizer, hub EventBroadcaster, detector *Detector, minSessionSegments int, logger ...*slog.Logger) *Manager {
	if detector == nil {
		detector = NewDetector(30 * time.Second)
	}
	if minSessionSegments < 0 {
		minSessionSegments = 0
	}

	l := logging.WithModule(slog.Default(), "session")
	if len(logger) > 0 && logger[0] != nil {
		l = logging.WithModule(logger[0], "session")
	}

	endsCut, cutEnds := context.WithCancel(context.Background())
	m := &Manager{
		store:              store,
		recorder:           recorder,
		summarizer:         summarizer,
		hub:                hub,
		detector:           detector,
		buffer:             NewUtteranceBuffer(),
		minSessionSegments: minSessionSegments,
		logger:             l,
		batchLogger:        logging.WithModule(l, "transcribe"),
		refinementWait:     30 * time.Second,
		storedWordsGrace:   DefaultStoredWordsGrace,
	}
	m.startsDone = sync.NewCond(&m.mu)
	m.endsDone = sync.NewCond(&m.mu)
	m.background, m.stopBackground = context.WithCancelCause(context.Background())
	m.endsCut, m.cutEnds = endsCut, cutEnds
	m.endsOver, m.overEnds = context.WithCancel(endsCut)
	detector.OnSessionEnd(func(silent string) {
		if silent == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// The silence is the session's the timer was armed for (armSilence):
		// a session started since, a manual one with its longer timeout, or
		// one that opens while this end waits for another
		// (openWaitingSession), has its own timer.
		_ = m.endSession(ctx, silent)
	})

	return m
}

// Message takes a Deepgram live result (MessageKept).
func (m *Manager) Message(mr *api.MessageResponse) error {
	_, err := m.MessageKept(mr)
	return err
}

// MessageKept is MessageKeptOn for a result of the live stream's current
// socket (SetLiveStream).
func (m *Manager) MessageKept(mr *api.MessageResponse) (*api.MessageResponse, error) {
	return m.MessageKeptOn(nil, mr)
}

// MessageKeptOn takes a Deepgram live result, timed in stream, the stream of
// the socket that heard it, into the live transcript; a nil stream is the
// live stream's (SetLiveStream). It returns the part of the result the
// transcript keeps: mr itself; a copy without its leading words from before
// the floor (afterFloorLocked), whose Transcript is rebuilt from the words
// kept, whose Words is a subslice of mr's, and whose other fields are mr's,
// to be read only; or nil when it keeps nothing. It also returns nil, and
// shows the page nothing, when capture was paused or resumed while it took
// mr: such words are from before the pause, and go at most to the session
// the pause ends, never to a later one. The voice reads the result it
// returns, so no word from before a pause, or from an ended recording, can
// wake it.
func (m *Manager) MessageKeptOn(stream LiveStream, mr *api.MessageResponse) (*api.MessageResponse, error) {
	if mr.FromFinalize {
		// After the words below are buffered or saved, so a waiter ending the
		// session on this signal saves them too.
		defer m.finalizeReplied()
	}
	if len(mr.Channel.Alternatives) == 0 || strings.TrimSpace(mr.Channel.Alternatives[0].Transcript) == "" {
		if mr.IsFinal {
			m.releasePreroll()
		}
		return nil, nil
	}
	m.mu.Lock()
	if stream == nil {
		stream = m.stream
	}
	kept, late := m.keptLocked(stream, mr)
	m.mu.Unlock()
	m.logAfterSeal(late)
	if kept == nil {
		if mr.IsFinal {
			m.releasePreroll()
		}
		return nil, m.afterMoved(mr, late)
	}
	m.holdPreroll(stream, heardFrom(kept, liveWords(kept)))

	// Take the words: place them again, as a resume or the end of a session
	// may have moved the floor since, and buffer a final's, in one step under
	// m.mu, which ResumeCapture and the end also hold.
	m.mu.Lock()
	kept, late = m.keptLocked(stream, kept)
	resumes := m.resumes
	if kept != nil && mr.IsFinal {
		words := liveWords(kept)
		if len(words) == 0 {
			// No word timings: one word for the whole sentence (Fix #7).
			words = []transcribe.Word{{PunctuatedWord: strings.TrimSpace(kept.Channel.Alternatives[0].Transcript)}}
		}
		m.timeCapturedLocked(stream, words)
		m.buffer.AddWords(words)
	}
	m.mu.Unlock()
	m.logAfterSeal(late)
	if kept == nil {
		if mr.IsFinal {
			m.releasePreroll()
		}
		return nil, m.afterMoved(mr, late)
	}
	if mr.IsFinal {
		m.detector.OnSpeech()
	}

	// Show the page the utterance so far: the words buffered, then an
	// interim's text. While paused, or once a resume has come since the words
	// were taken, nothing: they are from before the pause.
	if sessionID, capturing := m.capturingSince(resumes); m.hub != nil && capturing {
		var b strings.Builder
		speaker, startTime := -1, 0.0
		for _, w := range m.buffer.Words() {
			if b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(w.PunctuatedWord)
			if speaker == -1 && w.Speaker != nil {
				speaker, startTime = *w.Speaker, w.Start
			}
		}
		if !mr.IsFinal {
			if b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(strings.TrimSpace(kept.Channel.Alternatives[0].Transcript))
			if words := liveWords(kept); speaker == -1 && len(words) > 0 {
				if words[0].Speaker != nil {
					speaker = *words[0].Speaker
				}
				startTime = words[0].Start
			}
		}
		if b.Len() > 0 {
			m.hub.BroadcastLiveTranscriptInterim(sessionID, speaker, b.String(), startTime)
		}
	}

	var err error
	if mr.IsFinal && mr.SpeechFinal {
		err = m.flushBuffer(context.Background())
	}
	if _, capturing := m.capturingSince(resumes); !capturing {
		return nil, err
	}
	return kept, err
}

// capturingSince returns the current session, and whether capture is not
// paused and has not resumed since the resumes count was resumes.
func (m *Manager) capturingSince(resumes int) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.currentSessionID, !m.capturePaused && m.resumes == resumes
}

// liveWords returns the words of Deepgram live result mr.
func liveWords(mr *api.MessageResponse) []transcribe.Word {
	words := make([]transcribe.Word, 0, len(mr.Channel.Alternatives[0].Words))
	for _, word := range mr.Channel.Alternatives[0].Words {
		words = append(words, transcribe.Word{
			Speaker:        word.Speaker,
			PunctuatedWord: word.PunctuatedWord,
			Start:          word.Start,
			End:            word.End,
		})
	}
	return words
}

// timeCapturedLocked sets when each word was captured (Word.CapturedStart,
// Word.CapturedMid) from its times into stream, the stream of the socket
// that heard it, while the session takes its result, so a reconnect before
// the word is placed (splitAtCloseLocked, raiseFloorToCloseLocked) cannot
// read it against another socket's stream. It must be called with m.mu held;
// the stream never takes m.mu.
func (m *Manager) timeCapturedLocked(stream LiveStream, words []transcribe.Word) {
	if stream == nil {
		return
	}
	for i := range words {
		word := &words[i]
		word.CapturedStart = stream.CapturedBefore(time.Duration(word.Start * float64(time.Second)))
		word.CapturedMid = stream.CapturedBefore(time.Duration((word.Start + word.End) / 2 * float64(time.Second)))
	}
}

// heardFrom returns where in the live stream the words of result mr begin:
// its first word's start, else the start of the audio it covers. Deepgram
// gives both in seconds.
func heardFrom(mr *api.MessageResponse, words []transcribe.Word) time.Duration {
	start := mr.Start
	if len(words) > 0 {
		start = words[0].Start
	}
	return time.Duration(start * float64(time.Second))
}

// holdPreroll makes the next session's recording start before the words
// Deepgram heard from at into stream, the stream of the socket that heard
// them, while no session is open or the current one is ending: the words open
// a session only at the end of their speech (flushBuffer), or once the ending
// session has ended, Deepgram can hear them late, as after a reconnect, and
// the recording must hold them from the first, as the live transcript does.
// The stream says how long ago they were captured; without one, they are
// taken as captured now. The recorder holds nothing while a recording is
// open, and keeps no audio of one that closed. While capture is paused it
// holds nothing: the resume drops that audio.
func (m *Manager) holdPreroll(stream LiveStream, at time.Duration) {
	if m.recorder == nil {
		return
	}
	m.mu.Lock()
	idle := (m.currentSessionID == "" || m.endingSession) && !m.capturePaused
	m.mu.Unlock()
	if !idle {
		return
	}
	var ago time.Duration
	if stream != nil {
		ago = stream.CapturedSince(at)
	}
	m.recorder.HoldPreroll(ago)
}

// lateResultMargin is how much more audio than the live stream can fall
// behind (LiveStream.MaxBehind) the recorder keeps from before a session:
// after an outage, Deepgram's first result for the audio the live client
// buffered comes some seconds after the reconnect, and the audio queued in
// front of the client (at most 16 s, deepgramSendChunks) is captured
// meanwhile.
const lateResultMargin = 30 * time.Second

// SetLiveStream sets the stream of audio live transcription sends Deepgram,
// whose results Message takes, and makes the recorder keep as much audio as
// the stream can fall behind, so a recording can start before words Deepgram
// hears late. A nil stream unsets it: words are then taken as captured when
// their result comes, and the recorder keeps no audio besides the preroll.
func (m *Manager) SetLiveStream(stream LiveStream) {
	m.mu.Lock()
	m.stream = stream
	m.floor = 0 // a mark on the old stream's count
	m.resumeFloor = 0
	m.mu.Unlock()
	if m.recorder == nil {
		return
	}
	var lookback time.Duration
	if stream != nil {
		lookback = stream.MaxBehind() + lateResultMargin
	}
	m.recorder.SetLookback(lookback)
}

// releasePreroll ends the hold of holdPreroll once Deepgram has finalized
// audio with no words while no session is open (or the current one is
// ending) and none of its words wait to open one: words it showed only as
// interim results were taken back, and they open no session, so no more
// audio than the usual preroll leads the next.
func (m *Manager) releasePreroll() {
	if m.recorder == nil {
		return
	}
	m.mu.Lock()
	idle := (m.currentSessionID == "" || m.endingSession) && m.buffer.Len() == 0
	m.mu.Unlock()
	if idle {
		m.recorder.ReleasePreroll()
	}
}

func (m *Manager) UtteranceEnd(_ *api.UtteranceEndResponse) error {
	if err := m.flushBuffer(context.Background()); err != nil {
		return err
	}
	m.armSilence()
	return nil
}

// takenWords are the words one flush took from the buffer, for the session it
// picked for them, until they are stored. The fields the flushes share
// (sessionID and claimErr as set, abandoned) change under m.mu; the flush
// that stores the words reads them, and reads and stamps segments, without
// it.
type takenWords struct {
	segments  []transcribe.Segment
	sessionID string
	claimErr  error // the flush found no session for the words (claimSessionLocked)
	abandoned bool  // the flush that took them stopped waiting: the flush that stores the words before them stores these too
}

// flushBuffer stores the words in the buffer in their session, after the
// words earlier flushes took: the end of a session flushes the words spoken
// during it into the next session (openWaitingSession) while Deepgram can end
// another utterance, and neither holds m.mu while it stores. A flush takes
// its words and its place in that order in one hold of m.mu, and one that
// takes none returns at once. Once ctx ends, a flush whose words are not
// first stops waiting and returns nil: the flush that stores the words ahead
// of them stores them after its own, and logs a failure. A session end passes
// its deadline, which bounds none of the store's own writes; Deepgram's
// results pass none.
func (m *Manager) flushBuffer(ctx context.Context) error {
	return m.flush(ctx, "")
}

// flush is flushBuffer. With seal set, the end of session seal, it also
// seals that session (endSession) in the hold of m.mu that takes the words:
// every word the buffer holds then, captured before the recording closed,
// goes to the session, and every word after it waits in the buffer.
func (m *Manager) flush(ctx context.Context, seal string) error {
	// Take the words and pick their session in one step under m.mu, which
	// PauseCapture and ResumeCapture also hold: words taken before a pause go
	// to the session they were spoken in, or, while paused, to a session
	// whose end has not returned (givePausedLocked), or are dropped, and can
	// never open a session after the resume.
	m.mu.Lock()
	if m.sealedSession != "" && m.sealedSession == m.currentSessionID {
		// The session's end is writing it: words stored now would land in an
		// ended session. They stay in the buffer, and the end takes those
		// that are the session's once it has written it (endSession).
		m.mu.Unlock()
		return nil
	}
	if m.givePausedLocked() {
		m.mu.Unlock()
		return nil
	}
	segments := m.takeWordsLocked()
	if seal != "" {
		m.sealedSession = seal
	}
	if len(segments) == 0 {
		m.mu.Unlock()
		return nil
	}
	// The words are out of the buffer but not yet stored: an end of their
	// session waits until they are before it writes the end (endSession), so
	// the session never ends, nor its summary starts, without them.
	taken := &takenWords{segments: segments}
	m.flushQueue = append(m.flushQueue, taken)
	sessionID, err := m.claimTakenLocked(ctx, taken)
	m.mu.Lock()
	taken.sessionID, taken.claimErr = sessionID, err
	return m.storeTakenLocked(ctx, taken)
}

// takeWordsLocked takes from the buffer the words of the current session:
// all of them, unless the session is ending and capture is not paused; then
// only those captured before its recording closed, and the words spoken
// after it wait for the next session, which its end opens
// (endCurrentSession), and whose recording holds them (holdPreroll). The
// words a resume found while the session ended (ResumeCapture) come first.
// It must be called with m.mu held.
func (m *Manager) takeWordsLocked() []transcribe.Segment {
	words := m.buffer.Flush()
	if m.endingSession && !m.capturePaused {
		var later []transcribe.Word
		words, later = m.splitAtCloseLocked(words)
		m.buffer.PutBack(later)
	}
	words = append(m.pausedWords, words...)
	m.pausedWords = nil
	return transcribe.GroupWordsBySpeaker(words)
}

// storeTakenLocked stores taken, which waits in flushQueue with its session
// picked. It must be called with m.mu held and returns with it released.
func (m *Manager) storeTakenLocked(ctx context.Context, taken *takenWords) error {
	defer m.wakeEndsAtDeadline(ctx)()
	// The words at the head of the queue are stored next and leave it only
	// once stored, so one flush stores at a time, in the order taken. A flush
	// whose words are not at the head returns at its deadline and starts no
	// store of the words ahead of it.
	for m.flushQueue[0] != taken {
		if ctx.Err() != nil {
			taken.abandoned = true
			m.mu.Unlock()
			return nil
		}
		m.endsDone.Wait()
	}
	var notes []func()
	defer func() {
		notes = append(notes, m.storeAbandonedLocked()...)
		m.mu.Unlock()
		m.writeNotes(ctx, notes)
	}()
	note, err := m.storeHeadLocked()
	notes = append(notes, note)
	return err
}

// storeTakenRecovered is storeTakenLocked with a panic in the store returned
// as its error, so a session end that stores its words goes on to end the
// session. It must be called with m.mu held and returns with it released.
func (m *Manager) storeTakenRecovered(ctx context.Context, taken *takenWords) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("the store panicked: %v", p)
		}
	}()
	return m.storeTakenLocked(ctx, taken)
}

// claimTakenLocked picks the session of the words taken, which wait in
// flushQueue (claimSessionLocked). A claim that panics, as a session start's
// store write can, gives up their place there as a store that panics does:
// they leave the queue unstored, and, if they were at its head, the words
// behind them whose flush stopped waiting are stored, so the flushes behind
// go on. It must be called with m.mu held and returns with it released.
func (m *Manager) claimTakenLocked(ctx context.Context, taken *takenWords) (string, error) {
	claimed := false
	defer func() {
		if claimed {
			return
		}
		m.mu.Lock()
		head := m.flushQueue[0] == taken
		m.flushQueue = slices.DeleteFunc(m.flushQueue, func(queued *takenWords) bool { return queued == taken })
		var notes []func()
		if head {
			notes = m.storeAbandonedLocked()
		}
		m.endsDone.Broadcast()
		m.mu.Unlock()
		m.writeNotes(ctx, notes)
	}()
	sessionID, err := m.claimSessionLocked(time.Now().UTC())
	claimed = true
	return sessionID, err
}

// storeAbandonedLocked stores, with m.mu held, the words at the head of
// flushQueue whose flush stopped waiting, in order, and returns their log
// lines. Only the flush whose words were at the head calls it, also when the
// store of its words or its claim panicked: no other flush would store them.
// Those flushes have returned and get no error, so a store that panics counts
// as a failure, and the words behind it are still stored.
func (m *Manager) storeAbandonedLocked() []func() {
	var notes []func()
	for len(m.flushQueue) > 0 && m.flushQueue[0].abandoned {
		note, err := m.storeHeadRecovered()
		notes = append(notes, note, m.abandonedFailure(err))
	}
	return notes
}

// storeHeadLocked stores the words at the head of flushQueue, with m.mu
// released, then takes them off the queue and takes m.mu back, also when the
// store panics, so the flushes behind them go on. It returns a log line to
// write once no flush waits behind it (writeNotes), and why the words were
// not stored.
func (m *Manager) storeHeadLocked() (note func(), err error) {
	head := m.flushQueue[0]
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.flushQueue[0] = nil
		m.flushQueue = m.flushQueue[1:]
		m.endsDone.Broadcast()
	}()
	return m.storeWords(head)
}

// storeHeadRecovered is storeHeadLocked with a panic in the store returned
// as its error.
func (m *Manager) storeHeadRecovered() (note func(), err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("the store panicked: %v", p)
		}
	}()
	return m.storeHeadLocked()
}

// abandonedFailure is the log line of words a flush stored for another flush
// that stopped waiting, which gets no error back: nil when they were stored.
func (m *Manager) abandonedFailure(err error) func() {
	if err == nil {
		return nil
	}
	return func() {
		m.logger.Warn("could not store the words of a flush whose caller stopped waiting", "operation", "flush_buffer", "error", err)
	}
}

// writeNotes writes the log lines a flush's stores left. The log writes to
// stdout, which can block, so the lines wait until no flush waits behind
// them, and the flush returns once ctx ends though the writer has not taken
// them yet.
func (m *Manager) writeNotes(ctx context.Context, notes []func()) {
	notes = slices.DeleteFunc(notes, func(note func()) bool { return note == nil })
	if len(notes) == 0 {
		return
	}
	written := make(chan struct{})
	go func() {
		defer close(written)
		for _, note := range notes {
			note()
		}
	}()
	select {
	case <-written:
	case <-ctx.Done():
	}
}

// storeWords runs with the manager's lock released, so a slow database
// write holds back no end, resume or flush that only needs the lock. It
// returns a log line to write once no flush waits behind it (writeNotes).
func (m *Manager) storeWords(taken *takenWords) (func(), error) {
	if taken.claimErr != nil {
		if errors.Is(taken.claimErr, ErrCapturePaused) {
			// Late results for audio sent before the pause: no session may
			// start while paused, so they are dropped.
			segments := len(taken.segments)
			return func() {
				m.logger.Info("dropped transcript received while capture is paused", "operation", "flush_buffer", "segments", segments)
			}, nil
		}
		return nil, taken.claimErr
	}
	for i := range taken.segments {
		taken.segments[i].Timestamp = time.Now().UTC()
		if err := m.db().AppendSegment(taken.sessionID, taken.segments[i]); err != nil {
			return nil, fmt.Errorf("append segment: %w", err)
		}

		if m.hub != nil {
			m.hub.BroadcastLiveTranscript(taken.sessionID, taken.segments[i])
		}
	}
	return nil, nil
}

// splitAtCloseLocked splits words, in the order Deepgram heard them, into
// those captured before the current recording closed, which its session
// keeps (its recording holds their audio), and those captured after. A word
// was captured before the close when it was captured longer ago than the
// audio the recorder has taken since the close: the live stream's count of
// all the audio captured, less the word's own place on it, read when its
// result came (timeCapturedLocked). Without a live stream, words are taken as
// captured now. While the recording is still open, every word is before the
// close. It must be called with m.mu held; it reads the recorder and the live
// stream, which never take m.mu.
func (m *Manager) splitAtCloseLocked(words []transcribe.Word) (before, after []transcribe.Word) {
	if m.recorder == nil {
		return words, nil
	}
	since, closed := m.recorder.SinceClose()
	if !closed {
		return words, nil
	}
	var captured time.Duration
	if m.stream != nil {
		captured = m.stream.Captured()
	}
	for i, word := range words {
		var ago time.Duration
		if m.stream != nil {
			ago = max(captured-word.CapturedStart, 0)
		}
		if ago <= since {
			return words[:i], words[i:]
		}
	}
	return words, nil
}

func (m *Manager) ForceEndSession(ctx context.Context) error {
	// Flush any buffered words before ending — is_final=true words not yet persisted.
	if err := m.flushBuffer(ctx); err != nil && !errors.Is(err, ErrNoActiveSession) {
		// Log flush failure but don't block session end.
		m.logger.Warn("flush buffer failed", "error", err)
	}
	return m.endCurrentSession(ctx)
}

// newSessionIDLocked returns the ID of a session starting at now: its start
// time to the second, moved past the latest ID so two sessions started in the
// same second (a short session ended by a pause, then a resume) never share
// one. Must be called with m.mu held.
func (m *Manager) newSessionIDLocked(now time.Time) string {
	idTime := now.UTC().Truncate(time.Second)
	if !idTime.After(m.lastIDTime) {
		idTime = m.lastIDTime.Add(time.Second)
	}
	m.lastIDTime = idTime
	return idTime.Format("20060102150405")
}

// claimSessionLocked returns the current session, starting one at now when
// there is none, or ErrCapturePaused while capture is paused. It must be called
// with m.mu held and returns with it released.
func (m *Manager) claimSessionLocked(now time.Time) (string, error) {
	// A session start under way settles which session is current: it may find
	// the id it claimed taken and move past it, so words never go to that id.
	m.settleStartsLocked()
	if m.currentSessionID != "" {
		sessionID := m.currentSessionID
		m.mu.Unlock()
		return sessionID, nil
	}
	if m.capturePaused {
		m.mu.Unlock()
		return "", ErrCapturePaused
	}

	sessionID := m.newSessionIDLocked(now)
	startedAt := m.recordingStart(now.UTC())
	m.moveSessionLocked(sessionID)
	test := m.testCapture
	m.currentTest = test
	m.currentStartedAt = startedAt
	m.sessionStarts++
	m.startsBegun++
	m.mu.Unlock()
	defer m.finishSessionStart()

	sessionID, err := m.startSession(sessionID, startedAt, test)
	if err != nil {
		m.mu.Lock()
		m.moveSessionLocked("")
		m.currentStartedAt = time.Time{}
		m.mu.Unlock()
		return "", err
	}

	if m.hub != nil {
		m.hub.BroadcastSessionStarted(sessionID)
	}
	if !test {
		m.publishSessionStarted(sessionID)
	}

	return sessionID, nil
}

// startSession creates session sessionID, started at startedAt, in the store,
// a test session if test (ArmTestSessions), starts its recording, a test
// recording if test (Recorder.StartTestSession, kept as WAV), and returns
// the id it started. It never reuses an id a session has in the store
// (storage.ErrSessionExists) or a recording has on disk (os.ErrExist from the
// recorder): a clock set back, as a Pi's is before its clock is synchronized,
// can name a new session as an earlier one. It takes the next id instead
// (nextSessionID), up to maxSessionIDAttempts in a row. Any other failure
// starts no session.
func (m *Manager) startSession(sessionID string, startedAt time.Time, test bool) (string, error) {
	create := m.db().CreateSession
	if test {
		create = m.db().CreateTestSession
	}
	for attempt := 1; ; attempt++ {
		err := create(sessionID, startedAt)
		if err != nil && !errors.Is(err, storage.ErrSessionExists) {
			return "", fmt.Errorf("create session: %w", err)
		}
		if err == nil && m.recorder != nil {
			start := m.recorder.StartSession
			if test {
				start = m.recorder.StartTestSession
			}
			if err = start(sessionID); err != nil && !errors.Is(err, os.ErrExist) {
				// It never started: no session_started went out, so no
				// session_ended is queued.
				_ = m.db().EndSession(sessionID, time.Now().UTC(), "", "")
				return "", fmt.Errorf("start audio recorder session: %w", err)
			}
			if err != nil {
				// The row just made names a recording no session has:
				// retire it, so that recording stays nobody's.
				if discardErr := m.db().DiscardSession(sessionID); discardErr != nil {
					m.logger.Warn("could not retire a session whose id a recording on disk has", "operation", "start_session", "session_id", sessionID, "error", discardErr)
				}
			}
		}
		if err == nil {
			return sessionID, nil
		}
		if attempt == maxSessionIDAttempts {
			return "", fmt.Errorf("create session: %d ids in a row are taken, up to %s: %w", attempt, sessionID, err)
		}
		m.logger.Warn("session id is taken; the session starts as the next one", "operation", "start_session", "session_id", sessionID, "error", err)
		sessionID = m.nextSessionID(sessionID, startedAt)
	}
}

// nextSessionID returns the id after taken, which a session start found
// taken, and makes it the current session's in its place.
func (m *Manager) nextSessionID(taken string, startedAt time.Time) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	sessionID := m.newSessionIDLocked(startedAt)
	if m.currentSessionID == taken {
		m.moveSessionLocked(sessionID)
	}
	return sessionID
}

func (m *Manager) endCurrentSession(ctx context.Context) error {
	return m.endSession(ctx, "")
}

// endSession ends the current session, or, with want set, only session want:
// if another session is current once any end or start under way is done, it
// ends nothing and returns ErrNoActiveSession.
func (m *Manager) endSession(ctx context.Context, want string) error {
	return m.endSessionFrom(ctx, want, false)
}

// endSessionFrom is endSession for a caller that may have waited for the
// session's start itself: duringStart says that the caller's request came
// while the start was under way, with no word of its own for a flush to wait
// for the start with.
func (m *Manager) endSessionFrom(ctx context.Context, want string, duringStart bool) error {
	m.mu.Lock()
	// An end that comes while the session's start is under way (closing).
	startWaited := duringStart || m.sessionStarts > 0
	// Another end of the session (silence timer, pause, stop) is under way:
	// wait for it, up to ctx's deadline, instead of reporting no session while
	// one still holds the recorder. Then this end finds the session gone, or
	// retries one that failed. A session start under way names its candidate
	// id before the store holds it, and may move to the next id
	// (startSession): the end waits for it too, as an end of a session the
	// store does not hold yet fails and leaves a failed end that names no
	// recording. Either can begin while the end waits for the other.
	if m.endingSession || m.sessionStarts > 0 {
		defer m.wakeEndsAtDeadline(ctx)()
		for m.endingSession || m.sessionStarts > 0 {
			if err := ctx.Err(); err != nil {
				m.mu.Unlock()
				return err
			}
			m.endsDone.Wait()
		}
	}
	sessionID := m.currentSessionID
	startedAt := m.currentStartedAt
	test := m.currentTest
	if sessionID == "" || (want != "" && sessionID != want) {
		m.mu.Unlock()
		return ErrNoActiveSession
	}
	// An earlier end of this session failed: finish that end, with its end
	// time and the recording it saved, instead of starting another.
	end := m.failedEnd
	if end.sessionID != sessionID {
		end = sessionEnd{sessionID: sessionID, endedAt: time.Now().UTC()}
	}
	end.wordsWaited = false
	// Claim the end, so a second caller cannot end the same session again and
	// overwrite its saved audio path. The end counts as under way until it
	// returns, past the point where it clears the session and before it
	// registers its session_ended send, so a shutdown waits for it
	// (WaitForLifecyclePublishes).
	m.endingSession = true
	m.endsRunning++
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.endsRunning--
		m.endsDone.Broadcast()
		m.mu.Unlock()
	}()
	ended := false
	defer func() {
		if !ended {
			m.mu.Lock()
			m.failedEnd = end
			m.endingSession = false
			m.sealedSession = ""
			m.endsDone.Broadcast()
			m.mu.Unlock()
		}
	}()
	endedAt := end.endedAt
	// Store when the recording closed before saving it: the save consumes the
	// raw recording whose last write would say so, and an end the stop's
	// deadline cuts off after it leaves the session active, for the next
	// start to end at this time (storage.SQLiteStore.RecoverStaleSessions).
	// A refused write fails the end before the recording closes: the
	// recording goes on, so the retry takes the time it closes it, not this
	// one (failedEnd keeps nothing of this attempt).
	if !end.closeStored {
		if err := m.db().RecordSessionClose(sessionID, endedAt); err != nil {
			end = sessionEnd{}
			return fmt.Errorf("record when the session closed: %w", err)
		}
		end.closeStored = true
	}
	if !end.saved && m.recorder != nil {
		path, err := m.recorder.EndSession(sessionID)
		if err != nil {
			end.saveFailures++
			if end.saveFailures < maxRecordingSaveAttempts {
				return fmt.Errorf("end audio recorder session: %w", err)
			}
			if rawPath := m.recorder.DiscardUnsaved(); rawPath != "" {
				m.logger.Error("recording could not be saved; ending the session without it and keeping its raw audio, which the app tries to save again after each Drive sync sweep", "operation", "end_session", "session_id", sessionID, "attempts", end.saveFailures, "raw_audio", rawPath, "error", err)
			} else {
				m.logger.Error("recording could not be saved and its raw audio is gone; ending the session without it", "operation", "end_session", "session_id", sessionID, "attempts", end.saveFailures, "error", err)
			}
		}
		end.audioPath, end.saved = path, true
	}

	// Seal the session: from here no flush takes words for it (flush). The
	// seal takes the words Deepgram finalized since the end's own flush and
	// no utterance end flushed, as while the end waited for a session start
	// under way or the recording was saved: those captured before the
	// recording closed, or all of them while capture is paused, go to this
	// session, where the floor the end raises would drop them
	// (raiseFloorToCloseLocked), and the rest wait for the next. The flushes
	// that took words before, and the seal's, store them before the session
	// ends, up to ctx's deadline, so the end is written with them; an end
	// whose deadline passes meanwhile fails, and a shutdown finishes it once
	// they are stored (StopBackground). Words finalized while the end is
	// written are taken once it is, below. With a publisher, the
	// session_ended event is queued in the same write as the end: a stop
	// that refuses its send (publishLifecycle) leaves it for the next start's
	// sweep.
	if err := m.flush(ctx, sessionID); err != nil {
		m.logger.Warn("could not store the words finalized while the session ended", "operation", "end_session", "session_id", sessionID, "error", err)
	}
	m.mu.Lock()
	if len(m.flushQueue) > 0 {
		defer m.wakeEndsAtDeadline(ctx)()
		for len(m.flushQueue) > 0 {
			if err := ctx.Err(); err != nil {
				end.wordsWaited = true
				m.mu.Unlock()
				return err
			}
			m.endsDone.Wait()
		}
	}
	queue := ""
	if m.publisher != nil && !test {
		queue = sessionEndedEvent
	}
	m.mu.Unlock()
	if err := m.db().EndSession(sessionID, endedAt, end.audioPath, queue); err != nil {
		return fmt.Errorf("end session: %w", err)
	}

	m.mu.Lock()
	// The words of this session that Deepgram finalizes while the end is
	// written, or while the end stores such words, stay in the buffer
	// (flush): the end takes them, by the seal's rule, and stores them as a
	// flush stores its words, until a take finds none. In that hold it ends
	// the session and raises the floor, which would drop the words captured
	// before the close that Deepgram finalizes later, and no session may
	// start for those it finalizes while capture is paused. Until the end's
	// last take, which seals the session, both go to the session instead
	// (closeLocked, givePausedLocked); from then the floor drops them, with
	// a line, or, when this end came while the session's start was under
	// way, they go to the next session, with a line (keptLocked). A store
	// that fails, as every store does once the stop's limit has cut the ends
	// (cutStore), ends the stores: the words it held and those taken after
	// it are lost, and logged.
	var loss lateLoss
	m.storeLateLocked(ctx, sessionID, m.takeWordsLocked, &loss)
	m.moveSessionLocked("")
	m.currentStartedAt = time.Time{}
	m.failedEnd = sessionEnd{}
	m.endManualLocked()
	// No word captured before the recording closed reaches a later session,
	// but one that comes after the seal of an end that came while the
	// session's start was under way (keptLocked).
	closing := m.closeLocked(sessionID)
	closing.startWaited = startWaited
	m.endingSession = false
	m.sealedSession = ""
	m.endsDone.Broadcast()
	ended = true
	minSegs := m.minSessionSegments
	m.mu.Unlock()
	// lastTake is the end's last take (finishClosing), which seals the
	// session; it runs once. Deferred first, so that an end cut short still
	// runs it, last.
	taken := false
	lastTake := func() (stored int) {
		if taken {
			return 0
		}
		taken = true
		return m.finishClosing(ctx, closing, &loss)
	}
	defer lastTake()
	// Words spoken after the recording closed waited in the buffer
	// (flushBuffer): they open the next session once this one has ended.
	defer m.openWaitingSession(ctx)

	// The end's steps, in order: the segment count; the session-ended
	// broadcast; the last take, which stores every word from before the close
	// finalized by then, and seals the session; then the short-session
	// decision, on a count that includes the last take's words; then the
	// discard, or the refinement and the summary, which so read every word
	// the session keeps, also those the last take left to the flush ahead of
	// it.
	count, countErr := 0, error(nil)
	if minSegs > 0 {
		count, countErr = m.db().CountSegments(sessionID)
	}
	if m.hub != nil {
		m.hub.BroadcastSessionEnded(sessionID, endedAt.Sub(startedAt))
	}
	count += lastTake()
	// Work that must see every word the session keeps, before anything can
	// replace or drop them, runs here: after the last take, and before the
	// short-session decision, the session-ended publish, the discard, the
	// refinement and the summary.
	if minSegs > 0 && countErr == nil && count < minSegs {
		m.publishSessionEnded(sessionID, test)
		if discardErr := m.db().DiscardSession(sessionID); discardErr != nil {
			m.logger.Warn("failed to discard short session", "operation", "discard_short_session", "session_id", sessionID, "error", discardErr)
		} else {
			m.logger.Info("discarded short session", "operation", "discard_short_session", "session_id", sessionID, "segments", count, "minimum_segments", minSegs)
		}
		return nil
	}

	m.publishSessionEnded(sessionID, test)
	if test {
		// A test session's words never leave the unit (ArmTestSessions): no
		// refinement, and no summary, which would also sync it to Drive and
		// announce it.
		return nil
	}

	m.mu.Lock()
	batchTranscriber := m.batchTranscriber
	m.mu.Unlock()

	// Both wait until no word the end took for the session waits in the
	// queue of words to store: a take whose deadline passed left its words
	// to the flush ahead of it (waitQueuedFor). A stop does not cut that
	// wait short: it waits for those words too. The refinement is claimed
	// before that wait, as it was claimed as soon as the end returned: a
	// stop whose limit ends the wait leaves it running, and the next start
	// runs it again once (storage.SQLiteStore.RecoverStaleRefinements).
	// Left pending, nothing would run it.
	if batchTranscriber != nil && strings.TrimSpace(end.audioPath) != "" {
		m.Go(func(ctx context.Context) {
			transcriber, generation, claimed := m.claimBatchRefinement(sessionID, end.audioPath)
			if !claimed {
				return
			}
			if !m.waitQueuedFor(sessionID) {
				m.batchLogger.Info("batch refinement cut off by the stop; the next start runs it again", "operation", "batch_refinement", "session_id", sessionID, "audio_path", end.audioPath)
				return
			}
			m.refineClaimed(ctx, transcriber, sessionID, end.audioPath, generation)
		})
	}

	m.Go(func(ctx context.Context) {
		if m.waitQueuedFor(sessionID) {
			m.generateSummary(ctx, sessionID, startedAt)
		}
	})
	return nil
}

// Go runs f in the background on the background context, as work
// StopBackground cancels and waits for, unless StopBackground has run: work
// it starts then is left to the next start. Every goroutine that writes the
// store, and that no caller waits for, starts through Go or runs inside Run.
func (m *Manager) Go(f func(ctx context.Context)) {
	if !m.beginBackground() {
		return
	}
	go func() {
		defer m.endBackground()
		f(m.background)
	}()
}

// Run runs f now, as work StopBackground waits for: f's context ends when ctx
// does, or with stopping.ErrStopped when StopBackground runs. Once
// StopBackground has run, Run runs nothing and returns stopping.ErrStopped.
// Work admitted so may itself call Run or Go, which count it again.
func (m *Manager) Run(ctx context.Context, f func(ctx context.Context) error) error {
	if !m.beginBackground() {
		return stopping.ErrStopped
	}
	defer m.endBackground()
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stop := context.AfterFunc(m.background, func() { cancel(context.Cause(m.background)) })
	defer stop()
	return f(runCtx)
}

// beginBackground counts a piece of background work that starts, unless
// StopBackground has run, and reports whether it may start.
func (m *Manager) beginBackground() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.backgroundStopped {
		return false
	}
	m.backgroundRunning++
	return true
}

// endBackground counts a piece of background work that ended.
func (m *Manager) endBackground() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.backgroundRunning--
	m.endsDone.Broadcast()
}

// DefaultStoredWordsGrace is how long past the shutdown's deadline
// StopBackground still waits for the words flushes took, and for a session
// end under way on EndContext: a forced end's words can wait behind a slow
// write past that deadline, as can a pause's end that waits for the stop's
// own end. The app's shutdown deadline (30 s) and this grace, with the
// shutdown's fixed waits, stay under systemd's stop timeout (90 s).
const DefaultStoredWordsGrace = 30 * time.Second

// SetStoredWordsGrace sets how long past its context's deadline
// StopBackground waits for the words flushes took, and for a session end
// under way on EndContext (DefaultStoredWordsGrace).
func (m *Manager) SetStoredWordsGrace(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.storedWordsGrace = d
}

// EndContext returns the context of a session end that a shutdown lets
// finish up to the stop's limit: a pause's end that begins while the stop's
// own end runs waits for it, then finishes it if it failed. The context
// carries ctx's values but does not end with ctx. It ends once
// StopBackground stops waiting, at the latest the stored-words grace past its
// context's deadline, or, made after that, shortly after it is made. Until
// cancel is called, StopBackground waits for its work past its deadline, up
// to that limit. The caller calls cancel as soon as the end has returned and
// the work it runs in (Run, Go) has ended, in that order: a stop past its
// deadline that finds the end released and its work still running gives up
// on that work, with its deadline's error, though the work was about to end.
func (m *Manager) EndContext(ctx context.Context) (context.Context, context.CancelFunc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.endContextLocked(ctx)
}

// endContextLocked is EndContext with m.mu held.
func (m *Manager) endContextLocked(ctx context.Context) (context.Context, context.CancelFunc) {
	m.endsLive++
	end, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(m.endsOver, cancel)
	release := sync.OnceFunc(m.releaseEndContext)
	return end, func() {
		stop()
		cancel()
		release()
	}
}

// releaseEndContext counts an end context cancelled (EndContext).
func (m *Manager) releaseEndContext() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.endsLive--
	m.endsDone.Broadcast()
}

// StopBackground cancels the work admitted through Go and Run, with
// stopping.ErrStopped, and waits for it, so that the store can close under
// none of it. Its limit is the stored-words grace past ctx's deadline, or
// past the call with no deadline. Up to that limit, whatever ctx does, it
// waits until the words flushes took, before or while it waits, are stored:
// an end that passed its deadline left its words to the flush ahead of it,
// and an end of the current session whose deadline passed while such words
// were stored, before the stop or while it waits, is finished once they
// are, as a session end on EndContext, if the limit has not passed: past
// it, the stop starts no work. It waits for the rest of the work
// until ctx is done, then only while a session end on EndContext is under
// way, up to the limit. It returns nil once the words are stored and all
// the work has ended; once ctx is done and no such end is under way, ctx's
// error, though other work still runs; and once the limit passes,
// context.DeadlineExceeded, also when the cut at the limit ended the work.
// Before it returns, it has ended every session end's context and, once the
// limit has passed, also on entry, cut the store (settleEnds): past the
// limit the manager starts no store call on any path, for an end the stop
// let begin before it included (cutStore): the call returns an error of
// stopping.ErrStopped, and a call under way goes on.
// Words still waiting at the limit are lost, and logged. With nothing to
// wait for it returns nil at once, even once ctx is done. No such work
// starts after it.
func (m *Manager) StopBackground(ctx context.Context) error {
	m.mu.Lock()
	m.backgroundStopped = true
	grace := m.storedWordsGrace
	m.mu.Unlock()
	m.stopBackground(stopping.ErrStopped)
	end := time.Now().Add(grace)
	if deadline, ok := ctx.Deadline(); ok {
		end = deadline.Add(grace)
	}
	limit, cancel := context.WithDeadline(context.WithoutCancel(ctx), end)
	// The limit cuts the ends as it passes, while the stop may still be
	// waking, and the stop settles them itself before it returns: the
	// caller closes the store then, and no store call may start after.
	context.AfterFunc(limit, func() { m.settleEnds(limit) })
	defer func() {
		cancel()
		m.settleEnds(limit)
	}()
	m.mu.Lock()
	m.finishEndWordsWaitedLocked(limit)
	if len(m.flushQueue) == 0 && m.backgroundRunning == 0 {
		m.mu.Unlock()
		return nil
	}
	defer m.wakeEndsAtDeadline(ctx)()
	defer m.wakeEndsAtDeadline(limit)()
	// One wait for all of it: taken words up to the limit; the work up to
	// ctx's deadline, and past it only while a session end's context is live.
	// The limit is read first, so the stop returns its error at the limit
	// also when the cut there ended the work before the stop woke.
	for {
		switch {
		case limit.Err() != nil:
			waiting := len(m.flushQueue)
			m.mu.Unlock()
			if waiting > 0 {
				// The log writes to stdout, which can block: the stop returns
				// at its limit whatever the writer does.
				go m.logger.Error("words a flush took were not stored before the shutdown's limit; they are lost", "operation", "stop_background", "flushes", waiting, "error", limit.Err())
			}
			return limit.Err()
		case m.finishEndWordsWaitedLocked(limit):
			// An end queued behind a slow write fails only once it ends,
			// which can be after the stop began.
			continue
		case len(m.flushQueue) == 0 && m.backgroundRunning == 0:
			m.mu.Unlock()
			return nil
		case len(m.flushQueue) > 0 || ctx.Err() == nil:
		case m.endsLive == 0:
			m.mu.Unlock()
			return ctx.Err()
		}
		m.endsDone.Wait()
	}
}

// settleEnds ends every session end's context once the stop's limit is done
// (StopBackground): the limit's deadline cuts the ends, so the store takes
// no more calls (cutStore); a return before it ends only the end contexts,
// and an end that goes on or begins after it still writes.
func (m *Manager) settleEnds(limit context.Context) {
	if errors.Is(context.Cause(limit), context.DeadlineExceeded) {
		m.cutEnds()
		return
	}
	m.overEnds()
}

// finishEndWordsWaitedLocked finishes an end of the current session whose
// last attempt passed its deadline while words flushes took were stored, as
// the shutdown's forced end does behind a slow write: once they are stored,
// the session ends with the recording that end saved. It runs as a session
// end on EndContext(limit), in its own goroutine, as work StopBackground
// waits for up to limit, and reports whether it started one. Once limit has
// passed it starts none: the store closes as the stop returns, and the next
// start's recovery ends the session. It must be called with m.mu held.
func (m *Manager) finishEndWordsWaitedLocked(limit context.Context) bool {
	sessionID := m.failedEnd.sessionID
	if limit.Err() != nil || !m.failedEnd.wordsWaited || sessionID != m.currentSessionID {
		return false
	}
	// One finish per failed attempt: the finish's own end takes the failed
	// end, and sets the mark again only if it fails so itself.
	m.failedEnd.wordsWaited = false
	m.backgroundRunning++
	end, release := m.endContextLocked(limit)
	go func() {
		// The work ends before its end context is released: a stop that
		// wakes between the two finds no end context and work still running.
		defer release()
		defer m.endBackground()
		if err := m.endSession(end, sessionID); err != nil && !errors.Is(err, ErrNoActiveSession) {
			m.logger.Warn("could not finish the session's end once its words were stored", "operation", "stop_background", "session_id", sessionID, "error", err)
		}
	}()
	return true
}

// wakeEndsAtDeadline wakes the waiters on m.endsDone once ctx is done: a
// wait on that condition with a deadline would otherwise see the deadline
// only at the next signal. The caller defers the stop it returns.
func (m *Manager) wakeEndsAtDeadline(ctx context.Context) (stop func() bool) {
	return context.AfterFunc(ctx, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.endsDone.Broadcast()
	})
}

func (m *Manager) runBatchRefinement(ctx context.Context, sessionID, audioPath string) {
	if batchTranscriber, generation, claimed := m.claimBatchRefinement(sessionID, audioPath); claimed {
		m.refineClaimed(ctx, batchTranscriber, sessionID, audioPath, generation)
	}
}

// claimBatchRefinement claims session sessionID's refinement of audioPath,
// and reports the batch transcriber to run it with and the generation it
// claimed at; claimed is false when no refinement is to run.
func (m *Manager) claimBatchRefinement(sessionID, audioPath string) (batchTranscriber transcribe.BatchTranscriber, generation int, claimed bool) {
	m.mu.Lock()
	batchTranscriber = m.batchTranscriber
	m.mu.Unlock()
	if batchTranscriber == nil {
		return nil, 0, false
	}

	// Claim the refinement only while the session still names the recording:
	// disk pressure may have removed it since the session ended, and it
	// removes nothing while the refinement runs. The result is stored only at
	// the transcript generation claimed here, so a refinement of the
	// recording from before a segment deletion cannot be stored.
	generation, claimed, err := m.db().ClaimRefinement(sessionID, audioPath)
	if err != nil {
		m.batchLogger.Error("failed to mark refinement running", "operation", "batch_refinement", "session_id", sessionID, "audio_path", audioPath, "error", err)
		return nil, 0, false
	}
	if !claimed {
		m.batchLogger.Info("batch refinement not started: the session no longer has this recording (removed to free space)", "operation", "batch_refinement", "session_id", sessionID, "audio_path", audioPath)
		return nil, 0, false
	}
	return batchTranscriber, generation, true
}

// refineClaimed runs the refinement claimBatchRefinement claimed at
// generation, and stores its result at that generation.
func (m *Manager) refineClaimed(ctx context.Context, batchTranscriber transcribe.BatchTranscriber, sessionID, audioPath string, generation int) {
	m.batchLogger.Info("starting batch refinement", "operation", "batch_refinement", "session_id", sessionID, "audio_path", audioPath)
	result, err := m.transcribeRecordings(ctx, batchTranscriber, audioPath)
	m.mu.Lock()
	warn := m.refinementWarning
	m.mu.Unlock()
	if err != nil && stopping.CutOff(ctx) {
		// The stop cut it off: it stays running, as a process that exits
		// inside it leaves it, and the next start runs it again once.
		m.batchLogger.Info("batch refinement cut off by the stop; the next start runs it again", "operation", "batch_refinement", "session_id", sessionID, "audio_path", audioPath)
		return
	}
	if err != nil {
		if updateErr := m.db().UpdateRefinementAtGeneration(sessionID, "", storage.RefinementFailed, "", generation); updateErr != nil {
			m.batchLogger.Error("failed to mark refinement failed", "operation", "batch_refinement", "session_id", sessionID, "audio_path", audioPath, "error", updateErr)
		}
		m.batchLogger.Error("batch refinement failed", "operation", "batch_refinement", "session_id", sessionID, "audio_path", audioPath, "error", err)
		if warn != nil && errors.Is(err, ErrRefinementModel) {
			warn(sessionID, err.Error())
		}
		if m.hub != nil {
			m.hub.BroadcastSessionComponentStatus(sessionID, "refinement", storage.ComponentStatusError, fmt.Sprintf("Batch refinement failed for session %s", sessionID))
		}
		return
	}
	if warn != nil {
		warn(sessionID, "")
	}

	if _, err := m.db().PublishRefinementAtGeneration(sessionID, result.Transcript, result.Model, result.Words, result.Segments, generation); err != nil {
		m.batchLogger.Error("failed to publish refined words and segments", "operation", "batch_refinement", "session_id", sessionID, "audio_path", audioPath, "error", err)
		return
	}

	m.batchLogger.Info("batch refinement completed", "operation", "batch_refinement", "session_id", sessionID, "model", result.Model)
	if m.hub != nil {
		m.hub.BroadcastSessionComponentStatus(sessionID, "refinement", storage.ComponentStatusConnected, fmt.Sprintf("Batch refinement completed for session %s", sessionID))
	}
}

// RefineSession re-runs batch refinement for an already-ended session using its
// recorded audio, then regenerates the summary from the refined transcript. It
// recovers sessions that ended without a usable live transcript (e.g. when live
// transcription was unavailable at capture time). Intended to run off the
// request path. It runs as work StopBackground waits for (Run), whoever calls
// it, and returns stopping.ErrStopped once the stop has run. A test session
// is refused with storage.ErrTestSession: its recording never leaves the unit.
func (m *Manager) RefineSession(ctx context.Context, sessionID, audioPath string, startedAt time.Time) error {
	if strings.TrimSpace(audioPath) == "" {
		return fmt.Errorf("session %s has no audio to refine", sessionID)
	}
	if test, err := m.db().TestSession(sessionID); err == nil && test {
		return fmt.Errorf("refine session %s: %w", sessionID, storage.ErrTestSession)
	}

	m.mu.Lock()
	batchTranscriber := m.batchTranscriber
	m.mu.Unlock()
	if batchTranscriber == nil {
		return fmt.Errorf("batch transcription not configured")
	}

	return m.Run(ctx, func(ctx context.Context) error {
		m.runBatchRefinement(ctx, sessionID, audioPath)
		m.generateSummary(ctx, sessionID, startedAt)
		return nil
	})
}

// SummarizeSession makes session sessionID's summary again from its
// transcript as it is, without refining it, then indexes and syncs it as a
// refinement's summary is: "Delete text" of a session whose audio is gone,
// so there is nothing to refine. It runs as work StopBackground waits for
// (Run), and returns stopping.ErrStopped once the stop has run.
func (m *Manager) SummarizeSession(ctx context.Context, sessionID string, startedAt time.Time) error {
	return m.Run(ctx, func(ctx context.Context) error {
		m.generateSummary(ctx, sessionID, startedAt)
		return nil
	})
}

func (m *Manager) generateSummary(ctx context.Context, sessionID string, startedAt time.Time) {
	// A test session is never summarized, and so never indexed, synced to
	// Drive or announced (ArmTestSessions). When the store cannot say whether
	// it is one, nothing of it is sent anywhere either.
	switch test, err := m.db().TestSession(sessionID); {
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		m.logger.Error("failed to read whether the session is a test session; it is not summarized", "operation", "generate_summary", "session_id", sessionID, "error", err)
		return
	case test:
		m.logger.Info("a test session is not summarized", "operation", "generate_summary", "session_id", sessionID)
		return
	}

	m.mu.Lock()
	summarizer := m.summarizer
	syncer := m.syncer
	publisher := m.publisher
	m.mu.Unlock()

	// The transcript generation before the run starts. A failure before the
	// run has read its text is recorded only at it, so once a segment
	// deletion has changed the text, and its own run has started, this run
	// records nothing over that one. It is read before the run starts, so a
	// deletion between the two also makes such a failure refused.
	startGeneration, err := m.db().DeletionGeneration(sessionID)
	if err != nil {
		m.logger.Error("failed to read the transcript generation", "operation", "generate_summary", "session_id", sessionID, "error", err)
		return
	}

	// stored is set once the run's summary is stored: endSummaryAttempt then
	// has nothing to release, and runs no statement.
	stored := false
	if summarizer == nil {
		// Without a summarizer the summary completes empty, which keeps the
		// session's summary as it is and leaves it owed, so the first backlog
		// with a summarizer makes it. StartEmptySummary binds it to the
		// current deletion generation, so that completion passes the
		// generation fence after a segment deletion, and leaves the summary
		// version and Envoy delivery state alone, so a summary Envoy already
		// has is not sent again.
		if attempt, err := m.db().StartEmptySummary(sessionID); err != nil {
			m.logger.Error("failed to start empty summary", "operation", "generate_summary", "session_id", sessionID, "error", err)
		} else {
			defer func() {
				if !stored {
					m.endSummaryAttempt(ctx, sessionID, attempt)
				}
			}()
		}
		transcript, generation, err := m.db().Canonicalize(sessionID)
		if err != nil {
			// Terminal, so a Drive replacement waiting for this session's
			// summary stops waiting; the sync still runs, with the canonical
			// transcript the session already has.
			m.failSummary(sessionID, fmt.Sprintf("failed to canonicalize transcript: %v", err), startGeneration)
			m.logger.Error("failed to canonicalize transcript", "operation", "generate_summary", "session_id", sessionID, "error", err)
			m.triggerDriveSync(syncer, sessionID)
			return
		}
		if err := m.db().CompleteWithoutSummarizerAtGeneration(sessionID, generation); err != nil {
			m.logger.Error("failed to mark empty summary complete", "operation", "generate_summary", "session_id", sessionID, "error", err)
		} else {
			stored = true
		}
		m.triggerEmbeddingIndexAtGeneration(sessionID, transcript, generation)
		m.triggerDriveSync(syncer, sessionID)
		return
	}

	if attempt, err := m.db().StartSummary(sessionID); err == nil {
		defer func() {
			if !stored {
				m.endSummaryAttempt(ctx, sessionID, attempt)
			}
		}()
	}

	// Wait for batch refinement if configured, then canonicalize.
	m.mu.Lock()
	batchConfigured := m.batchTranscriber != nil
	m.mu.Unlock()
	if batchConfigured {
		_ = m.waitForRefinedTranscript(ctx, sessionID)
	}

	// Canonicalize the transcript (picks refined if available, else assembles
	// streaming). The summarizer reads it with each segment's speaker label;
	// the title fallback and search read it without.
	transcript, labeled, read, err := m.db().CanonicalizeForSummaryAt(sessionID)
	if err != nil {
		m.failSummary(sessionID, fmt.Sprintf("failed to canonicalize transcript: %v", err), startGeneration)
		m.logger.Error("failed to canonicalize transcript", "operation", "generate_summary", "session_id", sessionID, "error", err)
		return
	}
	generation := read.Generation

	// For title fallback, still need segments.
	segments, err := m.db().GetSegments(sessionID)
	if err != nil {
		m.logger.Warn("failed to get segments for title fallback", "operation", "generate_summary", "session_id", sessionID, "error", err)
	}

	var title, summaryText, preset, speakerNames, summaryModel string
	if reporter, ok := summarizer.(ReportedSummarizer); ok {
		title, summaryText, preset, speakerNames, summaryModel, err = reporter.SummarizeReported(ctx, sessionID, labeled)
	} else {
		title, summaryText, preset, speakerNames, err = summarizer.Summarize(ctx, sessionID, labeled)
	}
	// Safety net: ensure title is never empty using fallback chain.
	if strings.TrimSpace(title) == "" {
		title = summary.GenerateTitle("", transcript, segments, startedAt)
	}
	if err != nil && stopping.CutOff(ctx) {
		// The stop cut it off: it stays running, the next start makes it
		// pending again (storage.SQLiteStore.RecoverInterruptedSummaries),
		// and that start's backfill makes it.
		m.logger.Info("summary cut off by the stop; the next start makes it", "operation", "generate_summary", "session_id", sessionID)
		return
	}
	if err != nil {
		m.logger.Error("summarization failed", "operation", "generate_summary", "session_id", sessionID, "error", err)
		m.failSummary(sessionID, fmt.Sprintf("summarization failed: %v", err), generation)
		m.triggerEmbeddingIndexAtGeneration(sessionID, transcript, generation)
		if m.hub != nil {
			m.hub.BroadcastSessionComponentStatus(sessionID, "summary", storage.ComponentStatusError, fmt.Sprintf("Summarization failed for session %s", sessionID))
		}
		return
	}

	storeErr := m.db().UpdateSummaryAtRead(sessionID, title, summaryText, storage.SummaryCompleted, preset, speakerNames, summaryModel, read)
	if errors.Is(storeErr, sql.ErrNoRows) {
		// The text changed since it was read (a segment deletion): this run
		// records no failure. A newer attempt owns the summary, or, with
		// none, endSummaryAttempt puts it back to pending.
		m.logger.Warn("discarded a stale summary: the session's transcript changed since it was read", "operation", "generate_summary", "session_id", sessionID)
		return
	}
	if storeErr != nil {
		m.logger.Error("failed to store summary", "operation", "generate_summary", "session_id", sessionID, "error", storeErr)
		m.failSummary(sessionID, fmt.Sprintf("failed to store summary: %v", storeErr), generation)
		if m.hub != nil {
			m.hub.BroadcastSessionComponentStatus(sessionID, "summary", storage.ComponentStatusError, fmt.Sprintf("Failed to store summary for session %s", sessionID))
		}
		return
	}
	stored = true

	m.broadcastSummaryStatus(sessionID, title, summaryText, storage.SummaryCompleted, preset)
	m.triggerEmbeddingIndexAtGeneration(sessionID, transcript, generation)

	m.triggerDriveSync(syncer, sessionID)

	if publisher != nil {
		m.Go(func(ctx context.Context) {
			if err := publisher.PublishSummaryReady(ctx, sessionID); err != nil {
				m.logger.Error("envoy publish failed", "operation", "publish_summary_ready", "session_id", sessionID, "error", err)
			}
		})
	}
}

// endSummaryAttempt ends summary attempt attempt, which generateSummary
// started on session sessionID, when it returns or panics. A running summary
// is one a worker makes now, which no backfill takes, so a run that stored
// neither its summary nor its failure (the store refused the write, or it
// panicked) puts it back to pending (SessionStore.ReleaseSummary), and a
// backlog of this run makes it. One the stop cut off stays running, for the
// next start. A summary or failure stored, or a newer attempt, is left as it
// is.
func (m *Manager) endSummaryAttempt(ctx context.Context, sessionID string, attempt int) {
	if stopping.CutOff(ctx) {
		return
	}
	released, err := m.db().ReleaseSummary(sessionID, attempt)
	switch {
	case err != nil:
		m.logger.Error("a summary ended with nothing stored, and could not be put back to pending; the next start takes it", "operation", "generate_summary", "session_id", sessionID, "error", err)
	case released:
		m.logger.Warn("a summary ended with nothing stored; it is pending again, for a backlog", "operation", "generate_summary", "session_id", sessionID)
	}
}

func (m *Manager) triggerDriveSync(syncer SessionSyncer, sessionID string) {
	if syncer == nil {
		return
	}
	m.Go(func(ctx context.Context) {
		if err := syncer.SyncSession(ctx, sessionID); err != nil {
			m.logger.Error("gdrive sync failed", "operation", "sync_session", "session_id", sessionID, "error", err)
			if m.hub != nil {
				m.hub.BroadcastSessionComponentStatus(sessionID, "sync", storage.ComponentStatusError, fmt.Sprintf("Google Drive sync failed for session %s", sessionID))
			}
		} else if m.hub != nil {
			m.hub.BroadcastSessionComponentStatus(sessionID, "sync", storage.ComponentStatusConnected, fmt.Sprintf("Google Drive synced for session %s", sessionID))
		}
	})
}

func (m *Manager) broadcastSummaryStatus(sessionID, title, summary, status, preset string) {
	if m.hub != nil {
		m.hub.BroadcastSummaryReady(sessionID, title, summary, status, preset)
	}
}

// failSummary records that making session sessionID's summary from the text
// of transcript generation generation failed, and why (reason), and announces
// the title and summary the session keeps, its last good ones if it has
// them, with the reason. Once the text has changed since (a segment
// deletion), it records nothing: the newer run's status stays.
func (m *Manager) failSummary(sessionID, reason string, generation int) {
	kept, err := m.db().FailSummaryAtGeneration(sessionID, reason, generation)
	if errors.Is(err, sql.ErrNoRows) {
		m.logger.Warn("discarded a stale failed summary: the session's transcript changed since it was read", "operation", "generate_summary", "session_id", sessionID, "reason", reason)
		return
	}
	if err != nil {
		m.logger.Error("failed to record the failed summary", "operation", "generate_summary", "session_id", sessionID, "reason", reason, "error", err)
		return
	}
	if m.hub != nil {
		m.hub.BroadcastSummaryFailed(sessionID, kept.Title, kept.Summary, kept.SummaryPreset, kept.SummaryError)
	}
}

func (m *Manager) ActiveSession() (string, time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.currentSessionID, m.currentStartedAt
}

// moveSessionLocked makes id ("" for none) the current session. With none
// current, none is a test session (currentTest). m.mu is held.
func (m *Manager) moveSessionLocked(id string) {
	m.currentSessionID = id
	if id == "" {
		m.currentTest = false
	}
}

// SettledSession is the current session once its start is done, or "" while
// none is current or a start is under way: a start may find the id it claimed
// taken and move to the next (startSession), and ActiveSession names the
// candidate meanwhile.
func (m *Manager) SettledSession() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessionStarts > 0 {
		return ""
	}
	return m.currentSessionID
}

// SetSummarizer replaces the summarizer used for new sessions.
// Safe to call concurrently.
func (m *Manager) SetSummarizer(s Summarizer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.summarizer = s
}

func (m *Manager) SetSyncer(s SessionSyncer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.syncer = s
}

func (m *Manager) SetEventPublisher(p EventPublisher) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.publisher = p
}

func (m *Manager) SetIndexer(indexer EmbeddingIndexer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.indexer = indexer
}

func (m *Manager) SetMinSessionSegments(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n < 0 {
		n = 0
	}
	m.minSessionSegments = n
}

// SetRefinementWarningHook sets what a refinement reports for /api/status: a
// warning when it refused to publish because the deleted text's model cannot
// be used, and an empty warning once a refinement of the session completes.
func (m *Manager) SetRefinementWarningHook(hook func(sessionID, warning string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refinementWarning = hook
}

// SetSessionEndedHook sets what runs, in its own goroutine and as work
// StopBackground waits for (Go), each time a session ends, kept or discarded:
// the meeting voice drops the ended meeting's held results.
func (m *Manager) SetSessionEndedHook(hook func(sessionID string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessionEnded = hook
}

// SetSessionStartedHook sets what runs, in its own goroutine, each time a
// session starts, with the id its start settled on and the start's sequence
// number, which counts settled starts from 1 with no gaps: the meeting voice
// binds a session to the exchange that opened just before it (seq = the
// exchange's open sequence plus one) and writes the lines it held for it.
func (m *Manager) SetSessionStartedHook(hook func(sessionID string, seq uint64)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessionStarted = hook
}

// settledStart is a session start that is done: the id it settled on, and when.
type settledStart struct {
	id string
	at time.Time
}

// startIDsKept is how many settled starts' ids SessionOfStart can still name:
// far more than can start during one exchange, which lasts minutes at most.
const startIDsKept = 64

// SessionMark is the settled session now (SettledSession) and the count of
// settled session starts, read together: an exchange that opens with no
// settled session reads them at its open, and its session is the start after
// that count (SessionOfStart), the one under way or the next to begin.
func (m *Manager) SessionMark() (sessionID string, starts uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessionStarts > 0 {
		return "", m.sessionSeq
	}
	return m.currentSessionID, m.sessionSeq
}

// SessionOfStart is the id of the settled session start with sequence number
// seq, counted from 1 with no gaps, whether or not that session has ended
// since; "" while that start has not settled, or is older than startIDsKept.
func (m *Manager) SessionOfStart(seq uint64) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.starts[seq].id
}

// StartSettledAt is when that start settled, on this process's own clock (its
// monotonic reading); zero where SessionOfStart names no session.
func (m *Manager) StartSettledAt(seq uint64) time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.starts[seq].at
}

func (m *Manager) SetBatchTranscriber(t transcribe.BatchTranscriber) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.batchTranscriber = t
}

func (m *Manager) SetRefinementWaitTimeout(timeout time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if timeout <= 0 {
		m.refinementWait = 30 * time.Second
		return
	}
	m.refinementWait = timeout
}

func (m *Manager) waitForRefinedTranscript(ctx context.Context, sessionID string) string {
	m.mu.Lock()
	waitTimeout := m.refinementWait
	m.mu.Unlock()

	if waitTimeout <= 0 {
		waitTimeout = 30 * time.Second
	}

	deadline := time.Now().Add(waitTimeout)
	for {
		transcript, status, err := m.db().GetRefinement(sessionID)
		if err != nil {
			m.batchLogger.Warn("failed to read refinement state", "operation", "wait_refinement", "session_id", sessionID, "error", err)
			return ""
		}

		switch status {
		case storage.RefinementCompleted:
			return strings.TrimSpace(transcript)
		case storage.RefinementFailed:
			return ""
		case storage.RefinementPending, storage.RefinementRunning:
			if time.Now().After(deadline) {
				return ""
			}
			select {
			case <-ctx.Done():
				return ""
			case <-time.After(100 * time.Millisecond):
			}
		default:
			return ""
		}
	}
}

func (m *Manager) triggerEmbeddingIndexAtGeneration(sessionID, transcript string, generation int) {
	m.mu.Lock()
	indexer := m.indexer
	m.mu.Unlock()

	if indexer == nil || strings.TrimSpace(transcript) == "" {
		return
	}

	m.Go(func(background context.Context) {
		ctx, cancel := context.WithTimeout(background, 45*time.Second)
		defer cancel()
		if err := indexer.IndexSessionAtGeneration(ctx, sessionID, transcript, generation); err != nil {
			m.logger.Error("embedding index failed", "operation", "generate_summary", "session_id", sessionID, "error", err)
		}
	})
}

func (m *Manager) OnTranscriptionDisconnect() {
	m.mu.Lock()
	if m.buffer == nil {
		m.mu.Unlock()
		return
	}
	detector := m.detector
	m.mu.Unlock()

	// Persist buffered words — flushBuffer takes m.mu itself, so it must NOT
	// be held here.
	if err := m.flushBuffer(context.Background()); err != nil {
		m.logger.Error("failed to persist buffered words on disconnect", "operation", "flush_buffer", "error", err)
	}

	if detector != nil {
		detector.OnSpeech()
	}
}

// ManualStartSession starts a new session manually. Returns the session ID.
// If a session is already active, returns ErrSessionAlreadyActive; while
// capture is paused, returns ErrCapturePaused.
// Manual sessions use a 5-minute silence timeout instead of the default 30s.
func (m *Manager) ManualStartSession(ctx context.Context, titleHint string) (string, error) {
	now := time.Now().UTC()

	m.mu.Lock()
	if m.currentSessionID != "" {
		m.mu.Unlock()
		return "", ErrSessionAlreadyActive
	}
	if m.capturePaused {
		m.mu.Unlock()
		return "", ErrCapturePaused
	}

	sessionID := m.newSessionIDLocked(now)
	m.moveSessionLocked(sessionID)
	test := m.testCapture
	m.currentTest = test
	startedAt := m.recordingStart(now)
	m.currentStartedAt = startedAt
	m.manualSession = true
	// Manual sessions use a 5-minute silence timeout instead of the default,
	// set in the same hold that claims the session, so no end of an earlier
	// session can restore over it.
	if m.detector != nil {
		m.prevTimeout = m.detector.Timeout()
		m.detector.SetTimeout(5 * time.Minute)
	}
	m.sessionStarts++
	m.startsBegun++
	m.mu.Unlock()
	defer m.finishSessionStart()

	sessionID, err := m.startSession(sessionID, startedAt, test)
	if err != nil {
		m.mu.Lock()
		m.moveSessionLocked("")
		m.currentStartedAt = time.Time{}
		m.endManualLocked()
		m.mu.Unlock()
		return "", err
	}

	// Set title hint if provided.
	if titleHint != "" {
		if err := m.db().UpdateTitle(sessionID, titleHint); err != nil {
			m.logger.Warn("failed to set title hint on manual session", "operation", "manual_start", "session_id", sessionID, "error", err)
		}
	}

	if m.hub != nil {
		m.hub.BroadcastSessionStarted(sessionID)
	}
	if !test {
		m.publishSessionStarted(sessionID)
	}

	// The title hint is the session's title, which names its topic: the log
	// keeps the session's id, never its words.
	m.logger.Info("manual session started", "operation", "manual_start", "session_id", sessionID, "title_hint_set", titleHint != "")
	return sessionID, nil
}

// recordingStart returns when the recording of a session starting at now
// begins: now minus the audio the recorder would open it with
// (Recorder.Pending). A session starts when its recording does, so a refined
// segment's time, the session's start plus the segment's offset into the
// recording, is the time it was spoken.
func (m *Manager) recordingStart(now time.Time) time.Time {
	if m.recorder == nil {
		return now
	}
	return now.Add(-m.recorder.Pending())
}

// openWaitingSession opens the next session with the words spoken while the
// last one was ending, which flushBuffer left in the buffer, and starts its
// silence timer: their utterance end came during the end, so the timer it
// started may have run out before this session existed.
func (m *Manager) openWaitingSession(ctx context.Context) {
	if m.buffer.Len() == 0 {
		return
	}
	if err := m.flushBuffer(ctx); err != nil {
		m.logger.Warn("could not save the words spoken while the last session ended", "operation", "end_session", "error", err)
	}
	m.armSilence()
}

// armSilence starts the silence timer for the current session, or for none,
// once any session start under way has settled which session that is
// (startSession may move it to the next id): the timer ends only that session.
// It takes the detector's lock inside m.mu, so no session starts or ends
// between the read and the arm.
func (m *Manager) armSilence() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.settleStartsLocked()
	m.detector.OnUtteranceEnd(m.currentSessionID)
}

// StopSession ends a specific session by ID. If the given sessionID does not
// match the currently active session, returns ErrNoActiveSession. Like
// ForceEndSession, it first saves the words Deepgram finalized that wait for
// the end of their speech to the session: their audio is in its recording,
// and the end drops them from the buffer. A stop that comes while the
// session's start is under way waits for the start to settle, without a
// deadline, as the start writes to the store.
func (m *Manager) StopSession(ctx context.Context, sessionID string) error {
	m.mu.Lock()
	if m.currentSessionID != sessionID {
		m.mu.Unlock()
		return ErrNoActiveSession
	}
	// The start can find sessionID taken and move the session to another id
	// (nextSessionID): the stop ends it under the id it settles on. If another
	// start began meanwhile, the session asked for has ended and the current
	// one is another, which the stop must not end.
	begun := m.startsBegun
	// A stop with no word to flush that waits here for the start is an end
	// that came while the start was under way (endSessionFrom).
	duringStart := m.sessionStarts > 0 && m.buffer.Len() == 0
	m.settleStartsLocked()
	sessionID = m.currentSessionID
	again := m.startsBegun != begun
	m.mu.Unlock()
	if sessionID == "" || again {
		return ErrNoActiveSession
	}

	if err := m.flushBuffer(ctx); err != nil && !errors.Is(err, ErrNoActiveSession) {
		m.logger.Warn("flush buffer failed", "operation", "stop_session", "session_id", sessionID, "error", err)
	}
	// Another end (the silence timer) can end this session while the flush
	// runs, and the flushed words can then open the next one: the stop ends
	// only the session it was asked to stop.
	return m.endSessionFrom(ctx, sessionID, duringStart)
}

// endManualLocked ends a manual session's longer silence timeout, restoring
// the one it replaced. It runs with m.mu held, in the same hold that ends the
// session or undoes its start, so a manual session started right after keeps
// its own timeout, and a session whose end failed (still current) keeps its
// timeout. It takes the detector's lock inside m.mu; the detector never takes
// m.mu.
func (m *Manager) endManualLocked() {
	if m.manualSession && m.prevTimeout > 0 && m.detector != nil {
		m.detector.SetTimeout(m.prevTimeout)
	}
	m.manualSession = false
	m.prevTimeout = 0
}

// PauseCapture stops new sessions from starting until ResumeCapture. It only
// sets a flag and waits for nothing, so the capture gate can close at once; a
// session start already under way still finishes, and WaitForSessionStarts
// waits for it. It does not end the active session; the capture pause does
// that once Deepgram's last words are in. It leaves a test span as it is
// (ArmTestSessions): a hold for the light or the call's link closes the gate
// with the switch on, and the capture its release opens again is the same
// span.
func (m *Manager) PauseCapture() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.capturePaused = true
}

// ArmTestSessions makes the capture the next ResumeCapture opens a test span,
// until EndTestSessions: every session that starts in it is a test session
// (Store.CreateTestSession), whose words never leave the unit. No
// session_started or session_ended goes to Envoy, and its end starts no
// refinement and no summary, so no Drive sync and no summary_ready either.
// Only a paused capture can be armed (ErrCaptureNotPaused): the sessions of a
// capture under way stay as they are. The span lasts through every closing
// and opening of the gate after it, holds included, until EndTestSessions,
// which every resume that does not ask for a test span runs first: a span
// never reaches a capture a person opened.
func (m *Manager) ArmTestSessions() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.capturePaused {
		return ErrCaptureNotPaused
	}
	m.testArmed = true
	m.testCapture = false
	return nil
}

// EndTestSessions ends a test span (ArmTestSessions), and drops an arm no
// ResumeCapture took: the sessions that start from then on are ordinary
// ones. The current session stays what it is.
func (m *Manager) EndTestSessions() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.testArmed = false
	m.testCapture = false
}

// WaitForSessionStarts waits until no session start is under way, so a session
// end that follows a pause never runs on a half-created session. A start
// writes to the database, so this waits as long as the database does.
func (m *Manager) WaitForSessionStarts() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.settleStartsLocked()
}

// settleStartsLocked waits, with m.mu held, until no session start is under
// way: a start names its candidate id before the store holds it, and may
// move to the next id (nextSessionID), so only then is currentSessionID the
// session's.
func (m *Manager) settleStartsLocked() {
	for m.sessionStarts > 0 {
		m.startsDone.Wait()
	}
}

// finishSessionStart ends a session start and, once the start has settled on
// its id, runs the session-started hook with it, in its own goroutine: a
// failed start left currentSessionID empty, and runs no hook. The hook runs
// after the start settled, so a reader (the meeting voice) sees the settled
// session, not a candidate a taken id moved past.
func (m *Manager) finishSessionStart() {
	m.mu.Lock()
	m.sessionStarts--
	m.startsDone.Broadcast()
	m.endsDone.Broadcast() // an end waits for the start (endSession)
	id, hook := m.currentSessionID, m.sessionStarted
	var seq uint64
	if id != "" {
		m.sessionSeq++
		seq = m.sessionSeq
		if m.starts == nil {
			m.starts = map[uint64]settledStart{}
		}
		m.starts[seq] = settledStart{id: id, at: time.Now()}
		// The start startIDsKept back, in the counter's own wrapping
		// arithmetic: before that many starts it names none, and across the
		// counter's wrap it names the start the record must drop.
		delete(m.starts, seq-startIDsKept)
	}
	m.mu.Unlock()
	if hook != nil && id != "" {
		go hook(id, seq)
	}
}

// AwaitFinalize returns a channel that is closed once Deepgram's reply to a
// Finalize request (a result marked from_finalize) has been handled. Call it
// before sending Finalize. A later call replaces the earlier wait.
func (m *Manager) AwaitFinalize() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.finalizeWaiter = make(chan struct{})
	return m.finalizeWaiter
}

func (m *Manager) finalizeReplied() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.finalizeWaiter != nil {
		close(m.finalizeWaiter)
		m.finalizeWaiter = nil
	}
}

// ResumeCapture lets sessions start again after PauseCapture. It drops words
// Deepgram finalized during the pause that no utterance end flushed: they are
// from audio before the pause and must not open the first session after it.
// A session end under way takes them instead, as it takes every word
// finalized during a pause until it returns (takeWordsLocked,
// givePausedLocked). It raises the floor to where the pause falls in the
// live stream's audio, so the words Deepgram finalizes after the resume for
// audio from before the pause are dropped too (afterFloorLocked). It must
// run before audio flows again. It takes an arm (ArmTestSessions): the
// capture it opens is then a test span. Without one, the capture is what it
// was before the closing: a hold's release opens the same span again.
func (m *Manager) ResumeCapture() {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case !m.capturePaused:
	case m.endingSession && m.currentSessionID != "":
		m.pausedWords = append(m.pausedWords, m.buffer.Flush()...)
	default:
		m.givePausedLocked()
	}
	m.buffer.Flush()
	if m.stream != nil {
		m.floor = max(m.floor, m.stream.Captured())
		m.resumeFloor = max(m.resumeFloor, m.stream.Captured())
	}
	m.resumes++
	m.capturePaused = false
	if m.testArmed {
		m.testCapture = true
		m.testArmed = false
	}
}

// raiseFloorToCloseLocked raises the floor to where the recording that
// closed last closed, on the live stream's count, once its session's end is
// done, and drops the words captured before it from the buffer: their audio
// is in that recording, so no later session may hold them, and Deepgram can
// deliver them, or keep them buffered, past the end. The close is the
// stream's count less the audio the recorder has taken since, read first; it
// is never early, as live transcription gets each chunk before the recorder.
// A buffered word is placed by its middle, read when its result came
// (timeCapturedLocked). It returns the close, and the words it dropped, or
// false when no recording has closed. It must be called with m.mu held; the
// recorder and the live stream never take m.mu.
func (m *Manager) raiseFloorToCloseLocked() (closedAt time.Duration, dropped []transcribe.Word, ok bool) {
	if m.stream == nil || m.recorder == nil {
		return 0, nil, false
	}
	since, closed := m.recorder.SinceClose()
	if !closed {
		return 0, nil, false
	}
	closedAt = m.stream.Captured() - since
	m.floor = max(m.floor, closedAt)
	words := m.buffer.Flush()
	var kept []transcribe.Word
	for _, word := range words {
		if word.CapturedMid >= m.floor {
			kept = append(kept, word)
		} else {
			dropped = append(dropped, word)
		}
	}
	m.buffer.PutBack(kept)
	return closedAt, dropped, true
}

// closing is a session whose end has ended it and not yet returned. The
// words Deepgram finalizes meanwhile that were captured before its
// recording closed, from from to at on stream's count, fall under the floor
// the end raised; they wait in words for the end to store instead
// (keptLocked, finishClosing), as do those it finalizes while capture is
// paused (givePausedLocked). startWaited is set when the end came while the
// session's start was still under way.
type closing struct {
	id          string
	stream      LiveStream
	from, at    time.Duration
	words       []transcribe.Word
	startWaited bool
}

// take returns the words waiting for c, by speaker, and empties it. It must
// be called with m.mu held.
func (c *closing) take() []transcribe.Segment {
	words := c.words
	c.words = nil
	return transcribe.GroupWordsBySpeaker(words)
}

// takeFor returns the take of c's end: the words waiting for c, once
// givePausedLocked has given the latest closing those in the buffer. It
// must be called with m.mu held.
func (m *Manager) takeFor(c *closing) func() []transcribe.Segment {
	return func() []transcribe.Segment {
		m.givePausedLocked()
		return c.take()
	}
}

// givePausedLocked gives the words in the buffer to the session whose end
// ended it last and has not returned, while capture is paused and no
// session is current or starting: they are from before the pause, no
// session may start to take them, and by the seal's rule they go to the
// session that ends (takeWordsLocked). It reports whether there was such a
// session. It must be called with m.mu held.
func (m *Manager) givePausedLocked() bool {
	if !m.capturePaused || m.currentSessionID != "" || m.sessionStarts > 0 || len(m.closings) == 0 {
		return false
	}
	c := m.closings[len(m.closings)-1]
	c.words = append(c.words, m.buffer.Flush()...)
	return true
}

// keepLocked gives word, timed on stream, to the closing session whose
// recording holds it, and reports whether one does. It must be called with
// m.mu held.
func (m *Manager) keepLocked(stream LiveStream, word transcribe.Word) bool {
	for _, c := range m.closings {
		if c.stream == stream && c.from <= word.CapturedMid && word.CapturedMid < c.at {
			c.words = append(c.words, word)
			return true
		}
	}
	return false
}

// closeLocked raises the floor to the close of session id's recording
// (raiseFloorToCloseLocked) as its end ends it, and returns the session's
// closing: until the end's last take (finishClosing), the words from before
// that close, and from after the floor it found, go to it, as do those
// finalized while capture is paused. It must be called with m.mu held.
func (m *Manager) closeLocked(id string) *closing {
	c := &closing{id: id, stream: m.stream, from: m.floor}
	m.closings = append(m.closings, c)
	closedAt, dropped, ok := m.raiseFloorToCloseLocked()
	if !ok || closedAt <= c.from {
		return c
	}
	c.at = closedAt
	for _, word := range dropped {
		m.keepLocked(c.stream, word)
	}
	return c
}

// finishClosing is the last take of the end of c's session, which seals it:
// it stores the words from before the close that Deepgram finalized since
// the end ended the session, and those finalized while capture is paused,
// until a take finds none, and in that hold stops them going to it: from
// then the floor drops them (keptLocked). It returns how many segments it
// stored or left to the flush ahead of it, and logs the words the end's
// stores lost (loss).
func (m *Manager) finishClosing(ctx context.Context, c *closing, loss *lateLoss) (stored int) {
	m.mu.Lock()
	stored = m.storeLateLocked(ctx, c.id, m.takeFor(c), loss)
	m.closings = slices.DeleteFunc(m.closings, func(o *closing) bool { return o == c })
	if c.at > 0 && (m.sealedClose.stream != c.stream || m.sealedClose.at < c.at) {
		m.sealedClose = sealedClose{id: c.id, stream: c.stream, at: c.at, startWaited: c.startWaited}
	}
	m.mu.Unlock()
	if loss.segments > 0 {
		m.logger.Warn("could not store the words of the session finalized while it ended; they are lost", "operation", "end_session", "session_id", c.id, "segments", loss.segments, "error", loss.err)
	}
	return stored
}

// sealedClose is where the recording of a sealed session closed, on its live
// stream's count, and whether the session's end came while its start was
// under way (closing).
type sealedClose struct {
	id          string
	stream      LiveStream
	at          time.Duration
	startWaited bool
}

// afterSeal counts the words of a final result captured before the close of
// session id, whose last take has run: lost ones, which no session holds,
// and moved ones, which wait in the buffer for the session a flush stores
// the buffer's words in.
type afterSeal struct {
	id          string
	lost, moved int
}

// lateLoss counts the segments whose store an end began and that failed,
// with the first error.
type lateLoss struct {
	segments int
	err      error
}

// storeLateLocked stores what take returns in session id, as a flush stores
// its words, takes again until a take finds none, and returns how many
// segments it stored or left to the flush ahead of it. Once a store has
// failed (loss), it stores none, and what it takes counts as lost. It must
// be called with m.mu held, and returns with it held.
func (m *Manager) storeLateLocked(ctx context.Context, id string, take func() []transcribe.Segment, loss *lateLoss) (stored int) {
	for {
		segments := take()
		if len(segments) == 0 {
			return stored
		}
		if loss.err != nil {
			loss.segments += len(segments)
			continue
		}
		late := &takenWords{segments: segments, sessionID: id}
		m.flushQueue = append(m.flushQueue, late)
		err := m.storeTakenRecovered(ctx, late)
		m.mu.Lock()
		if err != nil {
			loss.segments += len(segments)
			loss.err = err
			continue
		}
		stored += len(segments)
	}
}

// waitQueuedFor waits until no words taken for session id wait in
// flushQueue, and reports whether none do; it gives up, and reports false,
// once endsOver ends. A take whose caller's deadline passed while the words
// ahead of it were stored left its words there, to the flush ahead of it
// (storeTakenLocked), and its end went on: the end's refinement and its
// summary wait here for them, so they read every word the session keeps. The
// refinement would otherwise replace the session's words before such a word
// is stored, and keep it twice; the summary would read the session without
// it. A stop cancels the background context but waits for those words too,
// up to its limit, so the wait ends with endsOver, not with the stop's start.
func (m *Manager) waitQueuedFor(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	over := m.endsOver
	defer m.wakeEndsAtDeadline(over)()
	for slices.ContainsFunc(m.flushQueue, func(queued *takenWords) bool { return queued.sessionID == id }) {
		if over.Err() != nil {
			return false
		}
		m.endsDone.Wait()
	}
	return true
}

// beforeFloorLocked reports whether the point at seconds into stream was
// captured before the floor. It must be called with m.mu held.
func (m *Manager) beforeFloorLocked(stream LiveStream, at float64) bool {
	if stream == nil || m.floor <= 0 {
		return false
	}
	return stream.CapturedBefore(time.Duration(at*float64(time.Second))) < m.floor
}

// afterFloorLocked returns result mr, timed in stream, without its words
// captured before the floor: mr itself when it has none, nil when it has
// nothing else, and else a copy that keeps only the later words, with its
// Transcript rebuilt from them (MessageKeptOn). The floor is the latest
// capture resume, or the close of the last recording whose session has
// ended, whichever is later. Deepgram lags the microphone after an outage, so
// a pause's Finalize finalizes only what it has reached, and its results for
// the last words before a pause or a close can come after it, even in one
// result with the first words after it. A word is placed by its middle. A
// result without word times cannot be split, so it is dropped whole when its
// audio starts before the floor; that can drop a few words spoken after it.
// With no stream, or no floor yet, it keeps every word. mr must have an
// alternative. It must be called with m.mu held; the stream never takes m.mu.
// The words it drops are lost, unless keptLocked gives them to a session.
func (m *Manager) afterFloorLocked(stream LiveStream, mr *api.MessageResponse) *api.MessageResponse {
	words := mr.Channel.Alternatives[0].Words
	if len(words) == 0 {
		if m.beforeFloorLocked(stream, mr.Start) {
			return nil
		}
		return mr
	}
	// Deepgram gives a result's words in the order they were spoken.
	dropped := 0
	for dropped < len(words) && m.beforeFloorLocked(stream, (words[dropped].Start+words[dropped].End)/2) {
		dropped++
	}
	if dropped == 0 {
		return mr
	}
	alternative := mr.Channel.Alternatives[0]
	alternative.Words = words[dropped:]
	text := make([]string, len(alternative.Words))
	for i, word := range alternative.Words {
		text[i] = word.PunctuatedWord
	}
	alternative.Transcript = strings.TrimSpace(strings.Join(text, " "))
	if alternative.Transcript == "" {
		return nil
	}
	kept := *mr
	kept.Channel.Alternatives = append([]api.Alternative{alternative}, mr.Channel.Alternatives[1:]...)
	return &kept
}

// keptLocked is afterFloorLocked, and gives the words of a final result
// that it drops, and that a session's end still waits for, to that session
// (closing): words captured before its recording closed, finalized before
// its last take. Of the dropped words captured before the close of a session
// whose last take has run (sealedClose), it counts as lost those of an end
// that found the session's start done, and puts in the buffer those of an
// end that came while the start was under way: such an end, without its wait
// for the start, found no row to end and left the recording open, and the
// words went on to the next session, where they still go. A word captured
// before a resume's floor (resumeFloor) is dropped with no line either way,
// as main drops it. It must be called with m.mu held.
func (m *Manager) keptLocked(stream LiveStream, mr *api.MessageResponse) (kept *api.MessageResponse, late afterSeal) {
	late.id = m.sealedClose.id
	kept = m.afterFloorLocked(stream, mr)
	if kept == mr || !mr.IsFinal {
		return kept, late
	}
	keep := func(word transcribe.Word) {
		switch {
		case m.keepLocked(stream, word):
		case stream != m.sealedClose.stream || word.CapturedMid >= m.sealedClose.at:
		case word.CapturedMid < m.resumeFloor:
			// Under a resume's floor: dropped with no line, as on main,
			// which compares it with the floor whatever its stream.
		case m.sealedClose.startWaited:
			m.buffer.AddWords([]transcribe.Word{word})
			late.moved++
		default:
			late.lost++
		}
	}
	alternative := mr.Channel.Alternatives[0]
	if len(alternative.Words) == 0 {
		// No word timings: one word for the whole result, placed by its
		// start, as afterFloorLocked places it.
		at := stream.CapturedBefore(time.Duration(mr.Start * float64(time.Second)))
		keep(transcribe.Word{PunctuatedWord: strings.TrimSpace(alternative.Transcript), CapturedStart: at, CapturedMid: at})
		return kept, late
	}
	dropped := len(alternative.Words)
	if kept != nil {
		dropped -= len(kept.Channel.Alternatives[0].Words)
	}
	words := make([]transcribe.Word, 0, dropped)
	for _, word := range alternative.Words[:dropped] {
		words = append(words, transcribe.Word{Speaker: word.Speaker, PunctuatedWord: word.PunctuatedWord, Start: word.Start, End: word.End})
	}
	m.timeCapturedLocked(stream, words)
	for _, word := range words {
		keep(word)
	}
	return kept, late
}

// afterMoved finishes a final result whose only words keptLocked put in the
// buffer (afterSeal.moved): they are speech, and a speech final flushes them,
// as it flushes the words a result keeps.
func (m *Manager) afterMoved(mr *api.MessageResponse, late afterSeal) error {
	if late.moved == 0 {
		return nil
	}
	m.detector.OnSpeech()
	if mr.SpeechFinal {
		return m.flushBuffer(context.Background())
	}
	return nil
}

// logAfterSeal logs the words keptLocked found after the last take of
// session id, the session whose recording holds them. It runs without m.mu,
// so a log writer that blocks holds back no flush, pause or end.
func (m *Manager) logAfterSeal(late afterSeal) {
	if late.lost > 0 {
		m.logger.Warn("words captured before a session's recording closed were finalized after its end took its last words; they are lost", "operation", "end_session", "session_id", late.id, "words", late.lost)
	}
	if late.moved > 0 {
		m.logger.Warn("words captured before a session's recording closed came after its seal, and its end came while its start was under way; they go to the next session", "operation", "end_session", "session_id", late.id, "words", late.moved)
	}
}
