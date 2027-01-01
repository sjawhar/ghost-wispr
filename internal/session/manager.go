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
	sessionSealed      func(sessionID string) error // SetSessionSealedHook; called concurrently, also for one session
	sessionEnded       func(sessionID string)
	sessionStarted     func(sessionID string, seq uint64)
	linesStored        func(sessionID string) // SetLinesStoredHook; read under mu

	mu                             sync.Mutex
	currentSessionID               string
	currentStartedAt               time.Time
	manualSession                  bool
	prevTimeout                    time.Duration
	capturePaused                  bool                    // no session may start while true
	sessionStarts                  int                     // session starts under way
	sessionSeq                     uint64                  // settled session starts so far; each start's sequence number (SessionMark)
	starts                         map[uint64]settledStart // the last startIDsKept settled starts, by sequence number (SessionOfStart, StartSettledAt)
	startsDone                     *sync.Cond              // signalled (with mu) when a session start finishes
	endingSession                  bool                    // an end of the current session is under way
	endingAt                       time.Time               // the time the end under way ends the session at (MeetingPhase); zero while none runs
	endsDone                       *sync.Cond              // signalled (with mu) when an end of the session finishes, when endsRunning falls, and when a flush ends
	endsRunning                    int                     // session ends under way, from their claim until they return (WaitForLifecyclePublishes)
	flushesRunning                 int                     // flushes storing the words they took from the buffer (flushBuffer); an end waits for them before it writes
	sealedSession                  string                  // a session whose end is writing it: no flush takes words for it (endSession)
	failedEnd                      sessionEnd              // how far an end of the current session that failed got
	phaseOverride                  *Phase                  // set only by tests: the phase phaseLocked reports in place of the meeting's own, to reach a phase no state gives
	finalizeWaiter                 chan struct{}           // closed by Deepgram's next Finalize reply; see AwaitFinalize
	lastIDTime                     time.Time               // the start second the latest session ID names
	stream                         LiveStream              // the live transcription's audio stream (SetLiveStream); nil until set
	floor                          time.Duration           // on the live stream's Captured() count, no word from before it reaches a later session (afterFloorLocked); 0 before any
	resumes                        int                     // capture resumes so far
	lifecyclePublishes             sync.WaitGroup
	lifecycleStartPublishesStopped bool

	// Test sessions (ArmTestSessions): testArmed while an arm waits for the
	// ResumeCapture that takes it; testCapture from that resume to
	// EndTestSessions, the span whose sessions are test sessions; and
	// currentTest, whether the current session is one. All under mu.
	testArmed   bool
	testCapture bool
	currentTest bool

	// pendingAppends are the times flushBuffer has stamped on segments it has
	// not stored yet, oldest first (EarliestPendingAppend). pendingMu alone
	// holds them: a stamp is taken and entered under it in one step, so no
	// reader sees a stamp that is neither pending nor stored, and the stamp
	// never waits on the work mu holds.
	pendingMu      sync.Mutex
	pendingAppends []time.Time

	// Refinement attempts (beginRefinement): refineLatest names, for each
	// session, the token of the newest attempt at its refinement that this
	// manager has begun, which owns the refinement, under way or ended,
	// until a newer one begins; refineRunning names the newest attempt that
	// is still under way (begun and not ended); refineSeq is the last token
	// given. refineMu alone holds them, and is held across each write of an
	// attempt's outcome, which is made only while the attempt owns the
	// refinement (asNewestRefinement, RefinementAttempt.Owns), so no newer
	// attempt begins between the check and the write. refineLatest keeps
	// one token for each session this process refined, so the outcome of an
	// attempt that ended, applied later (the start's recovery of segment
	// deletions), is still checked against the newest.
	refineMu      sync.Mutex
	refineSeq     uint64
	refineLatest  map[string]uint64
	refineRunning map[string]uint64

	// background is the context of the work StopBackground cancels, with
	// stopping.ErrStopped, and waits for, so the store closes under none of
	// it: every goroutine that writes the store and that no caller waits for
	// starts through Go, or runs inside Run. That is the work a session's end
	// leaves running (its refinement and summary, and the sync, index and
	// publish a summary starts), this manager's own entry points
	// (RefineSession, SummarizeSession, the session-ended hook), and the app's
	// background work on the store. Once stopped (backgroundStopped, under mu),
	// nothing more starts. backgroundRunning, under mu, counts the work still
	// running.
	background        context.Context
	stopBackground    context.CancelCauseFunc
	backgroundWork    sync.WaitGroup
	backgroundRunning int
	backgroundStopped bool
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
	}
	m.startsDone = sync.NewCond(&m.mu)
	m.endsDone = sync.NewCond(&m.mu)
	m.background, m.stopBackground = context.WithCancelCause(context.Background())
	detector.OnSessionEnd(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// The silence is the current session's: a session that opens while
		// this end waits for another (openWaitingSession) has its own timer.
		m.mu.Lock()
		silent := m.currentSessionID
		m.mu.Unlock()
		if silent != "" {
			_ = m.endSession(ctx, silent)
		}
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
	kept := m.afterFloorLocked(stream, mr)
	m.mu.Unlock()
	if kept == nil {
		if mr.IsFinal {
			m.releasePreroll()
		}
		return nil, nil
	}
	m.holdPreroll(stream, heardFrom(kept, liveWords(kept)))

	// Take the words: place them again, as a resume or the end of a session
	// may have moved the floor since, and buffer a final's, in one step under
	// m.mu, which ResumeCapture and the end also hold.
	m.mu.Lock()
	kept = m.afterFloorLocked(stream, kept)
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
	if kept == nil {
		if mr.IsFinal {
			m.releasePreroll()
		}
		return nil, nil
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
		err = m.flushBuffer()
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
	idle := m.noSessionTakesWordsLocked() && !m.capturePaused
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

// noSessionTakesWordsLocked reports whether no session takes the words heard
// now, so the recorder holds them for the next one (holdPreroll,
// releasePreroll): none is current, the current one is ending, or a failed
// end keeps it sealed. It is a switch over every phase, with no default: a
// phase added later must be decided here (phase.go). m.mu is held.
func (m *Manager) noSessionTakesWordsLocked() bool {
	phase := m.phaseLocked()
	switch phase {
	case PhaseNone, PhaseEnding, PhaseEndFailedSealed:
		return true
	case PhaseStarting, PhaseRecording, PhaseEndFailedRecording:
		return false
	}
	panic(fmt.Sprintf("session: no rule for the words heard in %s", phase))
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
	idle := m.noSessionTakesWordsLocked() && m.buffer.Len() == 0
	m.mu.Unlock()
	if idle {
		m.recorder.ReleasePreroll()
	}
}

func (m *Manager) UtteranceEnd(_ *api.UtteranceEndResponse) error {
	if err := m.flushBuffer(); err != nil {
		return err
	}
	m.detector.OnUtteranceEnd()
	return nil
}

func (m *Manager) flushBuffer() error {
	// Take the words and pick their session in one step under m.mu, which
	// PauseCapture and ResumeCapture also hold: words taken before a pause go
	// to the session they were spoken in, or are dropped while paused, and can
	// never open a session after the resume.
	m.mu.Lock()
	phase := m.phaseLocked()
	// What this phase does with the words heard now: a switch over every
	// phase, with no default, so a phase added later is decided here
	// (phase.go). Each case says whether the session takes the words: a
	// phase no case names takes none, and panics below.
	takesWords, splitAtClose := false, false
	switch phase {
	case PhaseNone, PhaseStarting, PhaseRecording, PhaseEndFailedRecording:
		// The words are the current session's, or they open one.
		takesWords = true
	case PhaseEnding:
		// Once the end has sealed the session, words stored now would land
		// in an ended session. They stay in the buffer, and the end sorts
		// them as it sorts the words that come after it
		// (raiseFloorToCloseLocked, openWaitingSession). Before the seal,
		// the session's recording may be closed already: the words captured
		// after it wait for the next session, which this end opens
		// (endCurrentSession), and whose recording holds them (holdPreroll).
		if m.sealedSession == m.currentSessionID {
			m.mu.Unlock()
			return nil
		}
		takesWords, splitAtClose = true, !m.capturePaused
	case PhaseEndFailedSealed:
		// A failed end keeps the session sealed (ResumeCapture, pull
		// request #347): the words heard since are the next session's, and
		// wait in the buffer for an end of this one.
		m.mu.Unlock()
		return nil
	}
	if !takesWords {
		// No case named this phase. It is a phase added without deciding
		// what the words heard in it are, which
		// TestEveryPhaseSwitchNamesEveryPhase fails on: this panics, as the
		// other readers of the phase do (MeetingPhase,
		// noSessionTakesWordsLocked), rather than store a meeting's words
		// in whichever session is current, which is the mistake the phase
		// type was made to stop.
		panic(fmt.Sprintf("session: no rule for the words heard in %s", phase))
	}
	words := m.buffer.Flush()
	if splitAtClose {
		var later []transcribe.Word
		words, later = m.splitAtCloseLocked(words)
		m.buffer.PutBack(later)
	}
	segments := transcribe.GroupWordsBySpeaker(words)
	if len(segments) == 0 {
		m.mu.Unlock()
		return nil
	}
	// The words are out of the buffer but not yet stored: an end of their
	// session waits until they are before it writes the end (endSession), so
	// the session never ends, nor its summary starts, without them.
	m.flushesRunning++
	defer func() {
		m.mu.Lock()
		m.flushesRunning--
		m.endsDone.Broadcast()
		m.mu.Unlock()
	}()
	linesStored := m.linesStored
	sessionID, err := m.claimSessionLocked(time.Now().UTC())
	if err != nil {
		if errors.Is(err, ErrCapturePaused) {
			// Late results for audio sent before the pause: no session may
			// start while paused, so they are dropped.
			m.logger.Info("dropped transcript received while capture is paused", "operation", "flush_buffer", "segments", len(segments))
			return nil
		}
		return err
	}

	// Each flush that stamped a line tells the lines-stored hook once, after
	// its last store, whether the store took each line or refused one: a
	// stamp is pending until its store ends, and a reader of the lines names
	// none past the oldest pending one (EarliestPendingAppend), so the end of
	// a refused line's store is what lets a line stored behind it be named.
	stamped := false
	defer func() {
		if stamped && linesStored != nil {
			linesStored(sessionID)
		}
	}()
	for i := range segments {
		// The stamp counts as pending from the moment it is taken until the
		// store has it: a reader that caps its range below the oldest pending
		// stamp cannot leave this line behind, however long the insert takes
		// (EarliestPendingAppend).
		segments[i].Timestamp = m.beginAppend()
		stamped = true
		err := m.store.AppendSegment(sessionID, segments[i])
		m.endAppend(segments[i].Timestamp)
		if err != nil {
			return fmt.Errorf("append segment: %w", err)
		}

		if m.hub != nil {
			m.hub.BroadcastLiveTranscript(sessionID, segments[i])
		}
	}
	return nil
}

// beginAppend stamps a segment flushBuffer is about to store and counts the
// stamp as pending until endAppend. The stamp is taken under pendingMu, with
// the entry, so EarliestPendingAppend never runs between the two.
func (m *Manager) beginAppend() time.Time {
	m.pendingMu.Lock()
	defer m.pendingMu.Unlock()
	at := time.Now().UTC()
	i, _ := slices.BinarySearchFunc(m.pendingAppends, at, time.Time.Compare)
	m.pendingAppends = slices.Insert(m.pendingAppends, i, at)
	return at
}

// endAppend drops the pending stamp at: the store has the segment, or
// refused it, and a segment it never stored names no line. Two segments can
// carry one stamp, and either entry stands for either of them.
func (m *Manager) endAppend(at time.Time) {
	m.pendingMu.Lock()
	defer m.pendingMu.Unlock()
	if i, found := slices.BinarySearchFunc(m.pendingAppends, at, time.Time.Compare); found {
		m.pendingAppends = slices.Delete(m.pendingAppends, i, i+1)
	}
}

// EarliestPendingAppend is the timestamp of the oldest segment this manager
// has stamped but not yet committed, or the zero time when it has none.
// flushBuffer stamps a segment before AppendSegment returns, so a segment
// with an older stamp can commit after a newer one; a reader that caps its
// range below this cannot issue a cursor a later commit would fall under.
func (m *Manager) EarliestPendingAppend() time.Time {
	m.pendingMu.Lock()
	defer m.pendingMu.Unlock()
	if len(m.pendingAppends) == 0 {
		return time.Time{}
	}
	return m.pendingAppends[0]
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
	if err := m.flushBuffer(); err != nil && !errors.Is(err, ErrNoActiveSession) {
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
	for m.sessionStarts > 0 {
		m.startsDone.Wait()
	}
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
// starts no session. It creates the session as one whose recording is still
// to start (storage.RecordingToStart), and records that it started once it
// has (RecordingStarted): a failed start whose discard the store refused
// leaves a row the next start discards whatever files are on disk
// (storage.SQLiteStore.RecoverStaleSessions), so no join is bound to it.
func (m *Manager) startSession(sessionID string, startedAt time.Time, test bool) (string, error) {
	create := m.store.CreateSession
	if test {
		create = m.store.CreateTestSession
	}
	for attempt := 1; ; attempt++ {
		err := create(sessionID, startedAt, storage.RecordingToStart)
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
				// session_ended is queued. A session whose recording never
				// started is no meeting: it is discarded, not ended.
				if discardErr := m.store.DiscardSession(sessionID); discardErr != nil {
					m.logger.Warn("could not retire a session whose recording never started", "operation", "start_session", "session_id", sessionID, "error", discardErr)
				}
				return "", fmt.Errorf("start audio recorder session: %w", err)
			}
			if err != nil {
				// The row just made names a recording no session has:
				// retire it, so that recording stays nobody's.
				if discardErr := m.store.DiscardSession(sessionID); discardErr != nil {
					m.logger.Warn("could not retire a session whose id a recording on disk has", "operation", "start_session", "session_id", sessionID, "error", discardErr)
				}
			}
		}
		if err == nil {
			if markErr := m.store.RecordingStarted(sessionID); markErr != nil {
				m.logger.Warn("could not record that the session's recording started; its end records it", "operation", "start_session", "session_id", sessionID, "error", markErr)
			}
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
// if another session is current once any end under way is done, it ends
// nothing and returns ErrNoActiveSession.
func (m *Manager) endSession(ctx context.Context, want string) error {
	m.mu.Lock()
	// Another end of the session (silence timer, pause, stop) is under way: wait
	// for it, up to ctx's deadline, instead of reporting no session while one
	// still holds the recorder. Then this end finds the session gone, or
	// retries one that failed.
	if m.endingSession {
		stop := context.AfterFunc(ctx, func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.endsDone.Broadcast()
		})
		defer stop()
		for m.endingSession {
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
	// Claim the end, so a second caller cannot end the same session again and
	// overwrite its saved audio path. The end counts as under way until it
	// returns, past the point where it clears the session and before it
	// registers its session_ended send, so a shutdown waits for it
	// (WaitForLifecyclePublishes).
	m.endingSession, m.endingAt = true, end.endedAt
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
			m.endingSession, m.endingAt = false, time.Time{}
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
		if err := m.store.RecordSessionClose(sessionID, endedAt); err != nil {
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

	// Seal the session: from here no flush takes words for it (flushBuffer).
	// The flushes that took words before, a pause's or those of results that
	// came while the recording was saved, store them before the session ends,
	// up to ctx's deadline, so its summary has them and none lands in it
	// after. With a publisher, the session_ended event is queued in the same
	// write as the end: a stop that refuses its send (publishLifecycle) leaves
	// it for the next start's sweep.
	m.mu.Lock()
	m.sealedSession = sessionID
	if m.flushesRunning > 0 {
		stop := context.AfterFunc(ctx, func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.endsDone.Broadcast()
		})
		defer stop()
		for m.flushesRunning > 0 {
			if err := ctx.Err(); err != nil {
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
	// Whether this end owes the session a refinement: a recording to refine,
	// batch transcription on, and no test session (ArmTestSessions). The
	// end's own write then marks it (storage.OwesRefinement), so no exit and
	// no stop between that write and the refinement's claim, which alone
	// clears the mark while the session is still refined, leaves it pending
	// with nothing to run it.
	owesRefinement := m.batchTranscriber != nil && !test && strings.TrimSpace(end.audioPath) != ""
	m.mu.Unlock()
	if err := m.store.EndSession(sessionID, endedAt, end.audioPath, queue, storage.RefinementOwed(owesRefinement)...); err != nil {
		return fmt.Errorf("end session: %w", err)
	}

	m.mu.Lock()
	m.moveSessionLocked("")
	m.currentStartedAt = time.Time{}
	m.failedEnd = sessionEnd{}
	m.endManualLocked()
	// No word captured before the recording closed reaches a later session.
	m.raiseFloorToCloseLocked()
	m.endingSession = false
	m.sealedSession = ""
	m.endsDone.Broadcast()
	ended = true
	minSegs := m.minSessionSegments
	m.mu.Unlock()
	// The session's lines are final here: its end is in the store, and the
	// flushes that took words for it stored them before that write (the
	// sealed wait above). Nothing that replaces them has begun: the hook runs
	// before the session-ended hook, before a short session is discarded and
	// before the refinement this end starts, which waits for the hook to
	// report the lines sealed (awaitSessionSealed). The roster of joined
	// agents fixes each join's last range in it, over the lines the unit
	// stored.
	sealErr := m.runSessionSealedHook(sessionID)
	// warnUnsealed logs, when the hook reported the lines unsealed, what
	// follows on this end's path: only a refinement that waits calls the
	// hook again (awaitSessionSealed).
	warnUnsealed := func(follows string) {
		if sealErr != nil {
			m.logger.Warn("the session's lines are not sealed for everything that counts them; "+follows, "operation", "end_session", "session_id", sessionID, "error", sealErr)
		}
	}
	// Words spoken after the recording closed waited in the buffer
	// (flushBuffer): they open the next session once this one has ended.
	defer m.openWaitingSession()

	// Check if session meets minimum segment threshold.
	if minSegs > 0 {
		count, err := m.store.CountSegments(sessionID)
		if err == nil && count < minSegs {
			warnUnsealed("the session is too short to keep, so the end starts no refinement and does not call the hook again")
			if m.hub != nil {
				m.hub.BroadcastSessionEnded(sessionID, endedAt.Sub(startedAt))
			}
			m.publishSessionEnded(sessionID, test)
			if discardErr := m.store.DiscardSession(sessionID); discardErr != nil {
				m.logger.Warn("failed to discard short session", "operation", "discard_short_session", "session_id", sessionID, "error", discardErr)
			} else {
				m.logger.Info("discarded short session", "operation", "discard_short_session", "session_id", sessionID, "segments", count, "minimum_segments", minSegs)
			}
			return nil
		}
	}

	if m.hub != nil {
		m.hub.BroadcastSessionEnded(sessionID, endedAt.Sub(startedAt))
	}
	m.publishSessionEnded(sessionID, test)
	if test {
		// A test session's words never leave the unit (ArmTestSessions): no
		// refinement, and no summary, which would also sync it to Drive and
		// announce it.
		warnUnsealed("a test session is not refined, and the end does not call the hook again")
		return nil
	}

	// The end's refinement is an attempt at the session's refinement
	// (beginRefinement), begun here, before its goroutine and the
	// summary's: the summary is that attempt's outcome too, and a newer
	// attempt (a person's Retry) that begins while either runs makes its
	// own, so this one's stores nothing.
	var attempt uint64
	if owesRefinement {
		warnUnsealed("its refinement waits until they are")
		attempt = m.beginRefinement(sessionID)
		started := m.goUnlessStopped(func(ctx context.Context) {
			defer m.endRefinement(sessionID, attempt)
			if sealErr != nil && m.awaitSessionSealed(ctx, sessionID, "end_session", attempt) != linesSealed {
				return
			}
			m.runBatchRefinement(ctx, sessionID, end.audioPath, attempt)
		})
		if !started {
			m.endRefinement(sessionID, attempt)
			// The stop has run and refused the refinement, which never
			// starts: the end's write marked it, so the next start owes it
			// one automatic retry, as a stop during the wait for the sealed
			// lines leaves it.
			m.batchLogger.Info("batch refinement not started: the stop came before the end started it; the next start runs it", "operation", "end_session", "session_id", sessionID)
		}
	} else {
		warnUnsealed("the end starts no refinement (no batch transcription, or no recording) and does not call the hook again; a later refinement calls it first")
	}

	m.Go(func(ctx context.Context) {
		m.generateSummaryAs(ctx, sessionID, startedAt, m.ownsRefinement(ctx, sessionID, attempt))
	})
	return nil
}

// Go runs f in the background on the background context, as work
// StopBackground cancels and waits for, unless StopBackground has run: work
// it starts then is left to the next start. Every goroutine that writes the
// store, and that no caller waits for, starts through Go or runs inside Run.
func (m *Manager) Go(f func(ctx context.Context)) {
	m.goUnlessStopped(f)
}

// goUnlessStopped is Go, and reports whether it started f: once
// StopBackground has run it starts nothing and reports false.
func (m *Manager) goUnlessStopped(f func(ctx context.Context)) bool {
	if !m.beginBackground() {
		return false
	}
	go func() {
		defer m.endBackground()
		f(m.background)
	}()
	return true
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
	m.backgroundWork.Add(1)
	m.backgroundRunning++
	return true
}

// endBackground counts a piece of background work that ended.
func (m *Manager) endBackground() {
	m.mu.Lock()
	m.backgroundRunning--
	m.mu.Unlock()
	m.backgroundWork.Done()
}

// StopBackground cancels the work admitted through Go and Run, with
// stopping.ErrStopped, and waits until it has ended or ctx is done, so that
// the store can close under none of it. With none running it returns nil at
// once, even once ctx is done. No such work starts after it.
func (m *Manager) StopBackground(ctx context.Context) error {
	m.mu.Lock()
	m.backgroundStopped = true
	running := m.backgroundRunning
	m.mu.Unlock()
	m.stopBackground(stopping.ErrStopped)
	if running == 0 {
		return nil
	}
	done := make(chan struct{})
	go func() {
		m.backgroundWork.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// beginRefinement begins an attempt at session sessionID's refinement and
// returns its token, which endRefinement ends. Every attempt this manager
// makes begins here: an end's, and each RefineSession (a person's Retry, a
// recording kept for the session, a merge, the start's recovery of a
// segment deletion, the next start's automatic retry).
//
// The newest attempt owns the refinement, and every write of an attempt's
// outcome is made only while it owns it (asNewestRefinement): its owed
// mark, its claim, its failure, its transcript, its summary, and their
// announcements. An older one that has not claimed the refinement when a
// newer one begins never claims it (runBatchRefinement), and calls the
// sealed hook no more if it waits for it (awaitSessionSealed); one that
// already claimed it writes nothing more. Two attempts share the
// transcript generation, which only a deletion moves, so the store's fence
// cannot tell them apart: only this fence does.
func (m *Manager) beginRefinement(sessionID string) uint64 {
	return m.beginRefinementAs(sessionID, nil)
}

// beginRefinementAs is beginRefinement for the caller's attempt op, which
// is the attempt begun from then on when it is one of this manager's at
// session sessionID's refinement (StartRefinementAttempt).
func (m *Manager) beginRefinementAs(sessionID string, op *RefinementAttempt) uint64 {
	m.refineMu.Lock()
	defer m.refineMu.Unlock()
	if m.refineLatest == nil {
		m.refineLatest = map[string]uint64{}
		m.refineRunning = map[string]uint64{}
	}
	m.refineSeq++
	m.refineLatest[sessionID] = m.refineSeq
	m.refineRunning[sessionID] = m.refineSeq
	if op != nil && op.m == m && op.sessionID == sessionID {
		op.attempt = m.refineSeq
	}
	return m.refineSeq
}

// endRefinement ends attempt, which beginRefinement began at session
// sessionID's refinement. It still owns the refinement until a newer one
// begins (asNewestRefinement).
func (m *Manager) endRefinement(sessionID string, attempt uint64) {
	m.refineMu.Lock()
	defer m.refineMu.Unlock()
	if m.refineRunning[sessionID] == attempt {
		delete(m.refineRunning, sessionID)
	}
}

// asNewestRefinement runs write, which writes an outcome of attempt at
// session sessionID's refinement and announces it, only while attempt is
// the newest attempt at that refinement (beginRefinement), under way or
// ended, and reports whether it ran. refineMu is held across write, so no
// newer attempt begins between the check and the write; write must not
// begin one, and must not wait on anything slow: every session's attempts
// wait for it.
func (m *Manager) asNewestRefinement(sessionID string, attempt uint64, write func()) bool {
	m.refineMu.Lock()
	defer m.refineMu.Unlock()
	if m.refineLatest[sessionID] != attempt {
		return false
	}
	write()
	return true
}

// runBatchRefinement claims session sessionID's refinement, transcribes
// audioPath and publishes the result, as attempt (beginRefinement), and
// reports whether it gave way to a newer attempt. Each of its writes is
// made only while attempt is the newest at the refinement
// (asNewestRefinement): an attempt that a newer one overtook while it
// waited (two Retry presses during the wait for the sealed lines) claims
// nothing and runs nothing, and the newer one refines the session once;
// one overtaken while it transcribed records neither its failure nor its
// transcript, and announces neither, since a newer attempt claimed the
// refinement after it, at the same generation, and its outcome stands.
// Each is a give-way: the newer attempt makes the summary, so the caller
// makes none.
func (m *Manager) runBatchRefinement(ctx context.Context, sessionID, audioPath string, attempt uint64) (gaveWay bool) {
	m.mu.Lock()
	batchTranscriber := m.batchTranscriber
	m.mu.Unlock()
	if batchTranscriber == nil {
		return false
	}

	// Claim the refinement only while the session still names the recording:
	// disk pressure may have removed it since the session ended, and it
	// removes nothing while the refinement runs. The result is stored only at
	// the transcript generation claimed here, so a refinement of the
	// recording from before a segment deletion cannot be stored.
	var (
		generation int
		claimed    bool
		err        error
	)
	if !m.asNewestRefinement(sessionID, attempt, func() {
		generation, claimed, err = m.store.ClaimRefinement(sessionID, audioPath)
	}) {
		m.batchLogger.Info("batch refinement not started: a newer attempt at the session's refinement began while this one waited, and runs it", "operation", "batch_refinement", "session_id", sessionID, "audio_path", audioPath)
		return true
	}
	if err != nil {
		m.batchLogger.Error("failed to mark refinement running", "operation", "batch_refinement", "session_id", sessionID, "audio_path", audioPath, "error", err)
		return false
	}
	if !claimed {
		m.batchLogger.Info("batch refinement not started: the session no longer has this recording (removed to free space)", "operation", "batch_refinement", "session_id", sessionID, "audio_path", audioPath)
		return false
	}

	m.batchLogger.Info("starting batch refinement", "operation", "batch_refinement", "session_id", sessionID, "audio_path", audioPath)
	result, err := m.transcribeRecordings(ctx, batchTranscriber, audioPath)
	m.mu.Lock()
	warn := m.refinementWarning
	m.mu.Unlock()
	if err != nil && stopping.CutOff(ctx) {
		// The stop cut it off: it stays running, as a process that exits
		// inside it leaves it, and the next start runs it again once.
		m.batchLogger.Info("batch refinement cut off by the stop; the next start runs it again", "operation", "batch_refinement", "session_id", sessionID, "audio_path", audioPath)
		return false
	}
	if err != nil {
		newest := m.asNewestRefinement(sessionID, attempt, func() {
			if updateErr := m.store.UpdateRefinementAtGeneration(sessionID, "", storage.RefinementFailed, "", generation); updateErr != nil {
				m.batchLogger.Error("failed to mark refinement failed", "operation", "batch_refinement", "session_id", sessionID, "audio_path", audioPath, "error", updateErr)
			}
			if warn != nil && errors.Is(err, ErrRefinementModel) {
				warn(sessionID, err.Error())
			}
			if m.hub != nil {
				m.hub.BroadcastSessionComponentStatus(sessionID, "refinement", storage.ComponentStatusError, fmt.Sprintf("Batch refinement failed for session %s", sessionID))
			}
		})
		if !newest {
			m.batchLogger.Warn("batch refinement failed after a newer attempt at the session's refinement began; that attempt's outcome stands, and this failure is neither recorded nor announced", "operation", "batch_refinement", "session_id", sessionID, "audio_path", audioPath, "error", err)
			return true
		}
		m.batchLogger.Error("batch refinement failed", "operation", "batch_refinement", "session_id", sessionID, "audio_path", audioPath, "error", err)
		return false
	}
	var published bool
	if !m.asNewestRefinement(sessionID, attempt, func() {
		if _, err = m.store.PublishRefinementAtGeneration(sessionID, result.Transcript, result.Model, result.Words, result.Segments, generation); err != nil {
			return
		}
		published = true
		// The session refined: the warnings of failures before this attempt
		// go, whichever path made them (SetRefinementWarningHook).
		if warn != nil {
			warn(sessionID, "")
		}
		if m.hub != nil {
			m.hub.BroadcastSessionComponentStatus(sessionID, "refinement", storage.ComponentStatusConnected, fmt.Sprintf("Batch refinement completed for session %s", sessionID))
		}
	}) {
		m.batchLogger.Warn("batch refinement finished after a newer attempt at the session's refinement began; that attempt's outcome stands, and this transcript is neither published nor announced", "operation", "batch_refinement", "session_id", sessionID, "audio_path", audioPath)
		return true
	}
	if !published {
		m.batchLogger.Error("failed to publish refined words and segments", "operation", "batch_refinement", "session_id", sessionID, "audio_path", audioPath, "error", err)
		return false
	}
	m.batchLogger.Info("batch refinement completed", "operation", "batch_refinement", "session_id", sessionID, "model", result.Model)
	return false
}

// RefineSession re-runs batch refinement for an already-ended session using its
// recorded audio, then regenerates the summary from the refined transcript. It
// recovers sessions that ended without a usable live transcript (e.g. when live
// transcription was unavailable at capture time). Intended to run off the
// request path. It runs as work StopBackground waits for (Run), whoever calls
// it, and returns stopping.ErrStopped once the stop has run. A test session
// is refused with storage.ErrTestSession: its recording never leaves the unit.
//
// The refinement replaces the session's lines, so it first calls the sealed
// hook, and waits while the hook reports an error, as an end's refinement
// does (sealedForRefinement). If the stop, or ctx, ends the wait first,
// neither the refinement nor the summary runs, and it returns an error
// that wraps ErrRefinementWaitEnded (or stopping.ErrStopped, from Run, when
// the stop came before it began). Before the hook, it marks the refinement
// owed (Store.MarkRefinementSealWait), which only the refinement's claim
// clears while the session is still refined: a stop during the wait, a
// process exit, or a claim that fails leaves it owed the next start's
// automatic retry, which that start's recovery writes in the mark's place
// (storage.SQLiteStore.RecoverStaleRefinements). When that mark cannot be
// written, it records the refinement failed, which the page offers Retry
// for, and returns the error (failUnmarkedRefinement): it never waits, nor
// runs, unmarked.
//
// Each call is an attempt at the session's refinement (beginRefinement),
// as an end's refinement is, and the newest attempt owns it: every write
// of this one's outcome, its owed mark, its claim, its failure, its
// transcript, its summary and their announcements, is made only while it
// owns it (asNewestRefinement). One that a newer attempt overtook writes
// nothing more, calls the hook no more, and returns an error that wraps
// ErrRefinementSuperseded, for which the caller records nothing and sets
// or clears no warning either. So two Retry presses during the wait for
// the sealed lines refine and summarize the session once, as the newer
// press. The two can still call the hook at the same time until the older
// one sees the newer one (SetSessionSealedHook). When ctx carries a
// caller's attempt at the session's refinement (StartRefinementAttempt),
// this call is that attempt from its beginning on.
func (m *Manager) RefineSession(ctx context.Context, sessionID, audioPath string, startedAt time.Time) error {
	if strings.TrimSpace(audioPath) == "" {
		return fmt.Errorf("session %s has no audio to refine", sessionID)
	}
	if test, err := m.store.TestSession(sessionID); err == nil && test {
		return fmt.Errorf("refine session %s: %w", sessionID, storage.ErrTestSession)
	}

	if !m.RefinesRecordings() {
		return fmt.Errorf("batch transcription not configured")
	}

	return m.Run(ctx, func(ctx context.Context) error {
		attempt := m.beginRefinementAs(sessionID, RefinementAttemptOf(ctx, sessionID))
		defer m.endRefinement(sessionID, attempt)
		superseded := fmt.Errorf("refine session %s: %w", sessionID, ErrRefinementSuperseded)
		var markErr error
		if !m.asNewestRefinement(sessionID, attempt, func() { markErr = m.store.MarkRefinementSealWait(sessionID) }) {
			m.batchLogger.Info("batch refinement not started: a newer attempt at the session's refinement began before this one recorded it owed, and runs it", "operation", "refine_session", "session_id", sessionID)
			return superseded
		}
		if markErr != nil {
			return m.failUnmarkedRefinement(sessionID, attempt, markErr)
		}
		switch m.sealedForRefinement(ctx, sessionID, attempt) {
		case linesSealed:
		case sealWaitEnded:
			if !m.asNewestRefinement(sessionID, attempt, func() {}) {
				return superseded
			}
			return fmt.Errorf("refine session %s: %w: %w", sessionID, ErrRefinementWaitEnded, context.Cause(ctx))
		case sealWaitGaveWay:
			return superseded
		}
		if m.runBatchRefinement(ctx, sessionID, audioPath, attempt) {
			// The newer attempt refines the session, then summarizes it.
			return superseded
		}
		if !m.generateSummaryAs(ctx, sessionID, startedAt, m.ownsRefinement(ctx, sessionID, attempt)) {
			// A newer attempt began while this one summarized: it makes
			// the summary.
			return superseded
		}
		return nil
	})
}

// failUnmarkedRefinement records session sessionID's refinement failed when
// RefineSession's attempt (beginRefinement) could not mark it owed
// (markErr), as the merge's hook records a merged refinement that could not
// run (cmd/ghost-wispr, newMergedRefinementFailureRecorder), and returns the
// error RefineSession returns. Left pending, no start would run it, and the
// page offers no Retry for a pending refinement; failed, it offers one. The
// write is fenced by the session's transcript generation, which a deletion
// moves together with the refinement's
// (storage.SQLiteStore.UpdateRefinementAtGeneration). A newer attempt at the
// same generation passes that fence, so the write, and its announcement,
// are made only while attempt is still the newest (asNewestRefinement):
// once a newer one has begun, it owns the refinement, and this records
// nothing over its outcome.
//
// The limit: when the store refuses that write too, the refinement is left
// pending, not running and not marked. The next start's recovery owes it
// nothing, and the page offers it no Retry, so nothing runs it again. The
// store keeps no sign of it, since the row reads as one on a unit with no
// batch transcriber: the error this returns and the record it logs are all
// that name it.
func (m *Manager) failUnmarkedRefinement(sessionID string, attempt uint64, markErr error) error {
	err := fmt.Errorf("refine session %s: record that its refinement is owed: %w", sessionID, markErr)
	var failErr error
	newest := m.asNewestRefinement(sessionID, attempt, func() {
		var generation int
		generation, failErr = m.store.DeletionGeneration(sessionID)
		if failErr == nil {
			failErr = m.store.UpdateRefinementAtGeneration(sessionID, "", storage.RefinementFailed, "", generation)
		}
		if m.hub != nil {
			m.hub.BroadcastSessionComponentStatus(sessionID, "refinement", storage.ComponentStatusError, fmt.Sprintf("Batch refinement failed for session %s", sessionID))
		}
	})
	if !newest {
		m.batchLogger.Warn("batch refinement not started: it could not be recorded as owed, and a newer attempt at the session's refinement began meanwhile, which owns it; nothing is recorded or announced over that attempt", "operation", "refine_session", "session_id", sessionID, "error", markErr)
		return fmt.Errorf("%w: %w", err, ErrRefinementSuperseded)
	}
	if failErr != nil {
		err = errors.Join(err, fmt.Errorf("record its refinement failed: %w", failErr))
		m.batchLogger.Error("batch refinement not started, and the store refused to record it failed: it stays pending, which no start retries and the page offers no Retry for; only this record names it", "operation", "refine_session", "session_id", sessionID, "error", err)
		return err
	}
	m.batchLogger.Error("batch refinement not started: it could not be recorded as owed, so it is failed, for a person's Retry", "operation", "refine_session", "session_id", sessionID, "error", markErr)
	return err
}

// sealedForRefinement calls the sealed hook for sessionID and, while it reports
// an error, waits for it as an end's refinement does (awaitSessionSealed), as
// attempt, and reports how the wait ended: linesSealed, sealWaitEnded when
// the stop or ctx ended it, or sealWaitGaveWay when a newer attempt began.
// The refinement is marked owed before it is called (RefineSession), so the
// wait leaves no mark to clear: only the refinement's claim clears it while
// the session is still refined, and the next start's recovery replaces it
// with the automatic retry it then owes
// (storage.SQLiteStore.RecoverStaleRefinements).
func (m *Manager) sealedForRefinement(ctx context.Context, sessionID string, attempt uint64) sealWait {
	err := m.runSessionSealedHook(sessionID)
	if err == nil {
		return linesSealed
	}
	m.logger.Warn("the session's lines are not sealed for everything that counts them; its refinement waits until they are", "operation", "refine_session", "session_id", sessionID, "error", err)
	return m.awaitSessionSealed(ctx, sessionID, "refine_session", attempt)
}

// SummarizeSession makes session sessionID's summary again from its
// transcript as it is, without refining it, then indexes and syncs it as a
// refinement's summary is: "Delete text" of a session whose audio is gone,
// so there is nothing to refine, or a merge whose refinement could not run.
// It runs as work StopBackground waits for (Run), and returns
// stopping.ErrStopped once the stop has run. When ctx carries an attempt
// at the session's refinement (StartRefinementAttempt), the summary is that
// attempt's outcome: it is stored and announced only while the attempt
// owns the refinement, and one a newer attempt overtook returns an error
// that wraps ErrRefinementSuperseded.
func (m *Manager) SummarizeSession(ctx context.Context, sessionID string, startedAt time.Time) error {
	return m.Run(ctx, func(ctx context.Context) error {
		if !m.generateSummaryAs(ctx, sessionID, startedAt, m.ownsRefinement(ctx, sessionID, 0)) {
			return fmt.Errorf("summarize session %s: %w", sessionID, ErrRefinementSuperseded)
		}
		return nil
	})
}

// generateSummary is generateSummaryAs for a summary no attempt at the
// session's refinement makes: each of its writes is made.
func (m *Manager) generateSummary(ctx context.Context, sessionID string, startedAt time.Time) {
	m.generateSummaryAs(ctx, sessionID, startedAt, m.ownsRefinement(ctx, sessionID, 0))
}

// generateSummaryAs makes session sessionID's summary from its canonical
// transcript, and stores, announces, indexes, syncs and publishes it. Each
// write of its outcome, the summary's start, the summary or its failure,
// and their announcements, is made through owns (ownsRefinement), which
// runs it only while the attempt at the session's refinement that the
// summary belongs to owns that refinement. Once owns refuses one, a newer
// attempt makes the summary: this one writes nothing more and reports
// false. It reports true otherwise, whatever else ended it.
func (m *Manager) generateSummaryAs(ctx context.Context, sessionID string, startedAt time.Time, owns func(write func()) bool) bool {
	// A test session is never summarized, and so never indexed, synced to
	// Drive or announced (ArmTestSessions). When the store cannot say whether
	// it is one, nothing of it is sent anywhere either.
	switch test, err := m.store.TestSession(sessionID); {
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		m.logger.Error("failed to read whether the session is a test session; it is not summarized", "operation", "generate_summary", "session_id", sessionID, "error", err)
		return true
	case test:
		m.logger.Info("a test session is not summarized", "operation", "generate_summary", "session_id", sessionID)
		return true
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
	startGeneration, err := m.store.DeletionGeneration(sessionID)
	if err != nil {
		m.logger.Error("failed to read the transcript generation", "operation", "generate_summary", "session_id", sessionID, "error", err)
		return true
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
		var (
			attempt  int
			startErr error
		)
		if !owns(func() { attempt, startErr = m.store.StartEmptySummary(sessionID) }) {
			return false
		}
		if startErr != nil {
			m.logger.Error("failed to start empty summary", "operation", "generate_summary", "session_id", sessionID, "error", startErr)
		} else {
			defer func() {
				if !stored {
					m.endSummaryAttempt(ctx, sessionID, attempt)
				}
			}()
		}
		transcript, generation, err := m.store.Canonicalize(sessionID)
		if err != nil {
			// Terminal, so a Drive replacement waiting for this session's
			// summary stops waiting; the sync still runs, with the canonical
			// transcript the session already has.
			if !owns(func() {
				m.failSummary(sessionID, fmt.Sprintf("failed to canonicalize transcript: %v", err), startGeneration)
			}) {
				return false
			}
			m.logger.Error("failed to canonicalize transcript", "operation", "generate_summary", "session_id", sessionID, "error", err)
			m.triggerDriveSync(syncer, sessionID)
			return true
		}
		var completeErr error
		if !owns(func() { completeErr = m.store.CompleteWithoutSummarizerAtGeneration(sessionID, generation) }) {
			return false
		}
		if completeErr != nil {
			m.logger.Error("failed to mark empty summary complete", "operation", "generate_summary", "session_id", sessionID, "error", completeErr)
		} else {
			stored = true
		}
		m.triggerEmbeddingIndexAtGeneration(sessionID, transcript, generation)
		m.triggerDriveSync(syncer, sessionID)
		return true
	}

	var (
		attempt  int
		startErr error
	)
	if !owns(func() { attempt, startErr = m.store.StartSummary(sessionID) }) {
		return false
	}
	if startErr == nil {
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
	transcript, labeled, read, err := m.store.CanonicalizeForSummaryAt(sessionID)
	if err != nil {
		if !owns(func() {
			m.failSummary(sessionID, fmt.Sprintf("failed to canonicalize transcript: %v", err), startGeneration)
		}) {
			return false
		}
		m.logger.Error("failed to canonicalize transcript", "operation", "generate_summary", "session_id", sessionID, "error", err)
		return true
	}
	generation := read.Generation

	// For title fallback, still need segments.
	segments, err := m.store.GetSegments(sessionID)
	if err != nil {
		m.logger.Warn("failed to get segments for title fallback", "operation", "generate_summary", "session_id", sessionID, "error", err)
	}

	// An attempt that lost the refinement while it waited for the refined
	// transcript calls no summarizer: the attempt that owns the refinement
	// now (a person's Retry, pressed while the end waited for the sealed
	// lines) makes its own summary, and this one's would be a second model
	// call whose result is never stored. A call already under way when the
	// attempt loses the refinement runs on; its result is not written.
	if !owns(func() {}) {
		return false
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
		return true
	}
	if err != nil {
		if !owns(func() {
			m.failSummary(sessionID, fmt.Sprintf("summarization failed: %v", err), generation)
			if m.hub != nil {
				m.hub.BroadcastSessionComponentStatus(sessionID, "summary", storage.ComponentStatusError, fmt.Sprintf("Summarization failed for session %s", sessionID))
			}
		}) {
			m.logger.Warn("summarization failed after a newer attempt at the session's refinement began; that attempt makes the summary, and this failure is neither recorded nor announced", "operation", "generate_summary", "session_id", sessionID, "error", err)
			return false
		}
		m.logger.Error("summarization failed", "operation", "generate_summary", "session_id", sessionID, "error", err)
		m.triggerEmbeddingIndexAtGeneration(sessionID, transcript, generation)
		return true
	}

	var storeErr error
	if !owns(func() {
		storeErr = m.store.UpdateSummaryAtRead(sessionID, title, summaryText, storage.SummaryCompleted, preset, speakerNames, summaryModel, read)
		switch {
		case errors.Is(storeErr, sql.ErrNoRows):
		case storeErr != nil:
			m.failSummary(sessionID, fmt.Sprintf("failed to store summary: %v", storeErr), generation)
			if m.hub != nil {
				m.hub.BroadcastSessionComponentStatus(sessionID, "summary", storage.ComponentStatusError, fmt.Sprintf("Failed to store summary for session %s", sessionID))
			}
		default:
			m.broadcastSummaryStatus(sessionID, title, summaryText, storage.SummaryCompleted, preset)
		}
	}) {
		m.logger.Warn("discarded a summary: a newer attempt at the session's refinement began while it was made, and makes the summary", "operation", "generate_summary", "session_id", sessionID)
		return false
	}
	if errors.Is(storeErr, sql.ErrNoRows) {
		// The text changed since it was read (a segment deletion, or a
		// refinement published since): this run records no failure. A
		// newer attempt owns the summary, or, with none, endSummaryAttempt
		// puts it back to pending.
		m.logger.Warn("discarded a stale summary: the session's transcript changed since it was read", "operation", "generate_summary", "session_id", sessionID)
		return true
	}
	if storeErr != nil {
		m.logger.Error("failed to store summary", "operation", "generate_summary", "session_id", sessionID, "error", storeErr)
		return true
	}
	stored = true

	m.triggerEmbeddingIndexAtGeneration(sessionID, transcript, generation)

	m.triggerDriveSync(syncer, sessionID)

	if publisher != nil {
		m.Go(func(ctx context.Context) {
			if err := publisher.PublishSummaryReady(ctx, sessionID); err != nil {
				m.logger.Error("envoy publish failed", "operation", "publish_summary_ready", "session_id", sessionID, "error", err)
			}
		})
	}
	return true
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
	released, err := m.store.ReleaseSummary(sessionID, attempt)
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
	kept, err := m.store.FailSummaryAtGeneration(sessionID, reason, generation)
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
// be used, and an empty warning once a refinement of the session publishes,
// whatever path made it. Each is an outcome of the attempt that reports it,
// made only while that attempt owns the session's refinement, under the
// manager's refineMu (asNewestRefinement): hook must not call the manager.
func (m *Manager) SetRefinementWarningHook(hook func(sessionID, warning string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refinementWarning = hook
}

// SetSessionSealedHook runs f on the manager's own end path, after the
// session's last flush has committed and BEFORE anything that replaces its
// lines can start. f must not touch the network.
//
// The end calls f itself, with no lock of the manager held, and waits for it,
// as does a stop that waits for the ends under way
// (WaitForLifecyclePublishes): f must write the store and nothing else. A
// send in it holds the meeting's end for as long as the far side takes, with
// the recording already closed and the next session's words waiting in the
// buffer, so what f learns is sent by the work that follows it.
//
// f reports whether what it must do with the session's lines before they
// are replaced is done. The end calls f once. While f reports an error, a
// refinement the end owes does not start: it waits, and calls f again until
// f reports nil or the stop comes (awaitSessionSealed). An end that owes
// none (no batch transcription, no recording, a test session, or a short
// session it discards) calls f once and not again, whatever f reports, and
// its warning says so. A refinement the stop finds waiting does not start;
// it was marked owed before the wait began (the end's own write,
// storage.OwesRefinement, or RefineSession's mark), and only its claim
// clears that mark while the session is still refined, so the next start
// owes that refinement one automatic retry, which calls f first again. A
// later refinement of the session (RefineSession) calls f first, and waits
// the same way.
//
// f runs for a test session's end as well, which the meeting voice drops
// itself. The roster of joined agents fixes each join's last range in f,
// which the refinement of the meeting would otherwise move.
//
// f must be safe for concurrent calls, for one session as for two. Two
// attempts at one session's refinement can call f at the same time: the
// end's own call and an attempt's first call (sealedForRefinement) do not
// look for a newer attempt, and an attempt that waits looks only before each
// call, not during it (awaitSessionSealed). An attempt that a newer one
// overtook makes no call after it sees the newer one.
func (m *Manager) SetSessionSealedHook(f func(sessionID string) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessionSealed = f
}

func (m *Manager) runSessionSealedHook(sessionID string) error {
	m.mu.Lock()
	hook := m.sessionSealed
	m.mu.Unlock()
	if hook == nil {
		return nil
	}
	return hook(sessionID)
}

// sealRetryFirst and sealRetryMost are how long a refinement that waits for
// the sealed hook waits before it calls the hook again: the first wait, which
// doubles each time up to the most.
const (
	sealRetryFirst = 250 * time.Millisecond
	sealRetryMost  = 30 * time.Second
)

// sealWait is how a wait for a session's sealed lines ended
// (awaitSessionSealed, sealedForRefinement).
type sealWait int

const (
	// linesSealed: the sealed hook reported the session's lines sealed, so
	// the refinement may start.
	linesSealed sealWait = iota
	// sealWaitEnded: ctx ended first, with the stop or with the caller's
	// context. The refinement stays owed (RefineSession).
	sealWaitEnded
	// sealWaitGaveWay: a newer attempt at the session's refinement began,
	// and waits and refines in this one's place.
	sealWaitGaveWay
)

// awaitSessionSealed calls the sealed hook again until it reports
// sessionID's lines sealed (linesSealed), and reports sealWaitEnded when ctx
// ended first: a refinement started before then would replace lines the
// hook still counts. It reports sealWaitGaveWay once an attempt at the
// session's refinement newer than attempt, its own, has begun
// (beginRefinement): the newer one waits for the hook itself and refines the
// session, so this one gives way before its next call. The check comes
// before each call and does not hold during it, and the newer attempt's
// first call checks nothing, so the two can still call the hook at the same
// time, which the hook must allow (SetSessionSealedHook).
// operation names the path that waits, an end or RefineSession, in its log.
func (m *Manager) awaitSessionSealed(ctx context.Context, sessionID, operation string, attempt uint64) sealWait {
	wait := sealRetryFirst
	for {
		select {
		case <-ctx.Done():
			// An end's wait runs on the background context, which only the
			// stop ends; RefineSession's also ends with its caller's (Run).
			if stopping.CutOff(ctx) {
				m.batchLogger.Info("batch refinement not started: the stop came while it waited for the session's lines to be sealed", "operation", operation, "session_id", sessionID)
			} else {
				m.batchLogger.Info("batch refinement not started: its caller's context ended while it waited for the session's lines to be sealed", "operation", operation, "session_id", sessionID, "error", context.Cause(ctx))
			}
			return sealWaitEnded
		case <-time.After(wait):
		}
		if !m.asNewestRefinement(sessionID, attempt, func() {}) {
			m.batchLogger.Info("batch refinement not started: a newer attempt at the session's refinement began while this one waited for the session's lines to be sealed, and waits in its place", "operation", operation, "session_id", sessionID)
			return sealWaitGaveWay
		}
		err := m.runSessionSealedHook(sessionID)
		if err == nil {
			return linesSealed
		}
		m.logger.Warn("the session's lines are still not sealed; its refinement waits", "operation", operation, "session_id", sessionID, "error", err)
		wait = min(2*wait, sealRetryMost)
	}
}

// SetSessionEndedHook sets what runs, in its own goroutine and as work
// StopBackground waits for (Go), each time a session ends, kept or discarded:
// the meeting voice drops the ended meeting's held results.
func (m *Manager) SetSessionEndedHook(hook func(sessionID string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessionEnded = hook
}

// SetLinesStoredHook sets what runs each time a flush has stamped lines of a
// session, with that session's id, once for the flush and after its last
// store, also when the store refused a line: that store's end is what lets
// a line stored behind its stamp be named (flushBuffer). The roster of
// joined agents sends each agent of that meeting its pointer
// (voice.JoinedAgents.LinesStored). It runs on the flush's own
// goroutine, as work a session's end waits for, so it must return at once
// and take no lock of the manager's.
func (m *Manager) SetLinesStoredHook(hook func(sessionID string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.linesStored = hook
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

// RefinesRecordings reports whether this unit refines a recording it keeps:
// whether a batch transcriber is configured, which a reload of the config
// turns on and off while the app runs. A write that leaves a session's
// refinement pending reads it to say whether that refinement is owed to the
// next start (storage.OwesRefinement): where nothing refines the recording,
// nothing is owed, and the refinement reads pending with no retry.
func (m *Manager) RefinesRecordings() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.batchTranscriber != nil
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
		transcript, status, err := m.store.GetRefinement(sessionID)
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
	if err := m.flushBuffer(); err != nil {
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
		if err := m.store.UpdateTitle(sessionID, titleHint); err != nil {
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
func (m *Manager) openWaitingSession() {
	if m.buffer.Len() == 0 {
		return
	}
	if err := m.flushBuffer(); err != nil {
		m.logger.Warn("could not save the words spoken while the last session ended", "operation", "end_session", "error", err)
	}
	if id, _ := m.ActiveSession(); id != "" {
		m.detector.OnUtteranceEnd()
	}
}

// StopSession ends a specific session by ID. If the given sessionID does not
// match the currently active session, returns ErrNoActiveSession. Like
// ForceEndSession, it first saves the words Deepgram finalized that wait for
// the end of their speech to the session: their audio is in its recording,
// and the end drops them from the buffer.
func (m *Manager) StopSession(ctx context.Context, sessionID string) error {
	m.mu.Lock()
	if m.currentSessionID != sessionID {
		m.mu.Unlock()
		return ErrNoActiveSession
	}
	m.mu.Unlock()

	if err := m.flushBuffer(); err != nil && !errors.Is(err, ErrNoActiveSession) {
		m.logger.Warn("flush buffer failed", "operation", "stop_session", "session_id", sessionID, "error", err)
	}
	return m.endCurrentSession(ctx)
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
// It raises the floor to where the pause falls in the live stream's audio, so
// the words Deepgram finalizes after the resume for audio from before the
// pause are dropped too (afterFloorLocked). It must run before audio flows
// again. It takes an arm (ArmTestSessions): the capture it opens is then a
// test span. Without one, the capture is what it was before the closing: a
// hold's release opens the same span again.
func (m *Manager) ResumeCapture() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.buffer.Flush()
	if m.stream != nil {
		m.floor = max(m.floor, m.stream.Captured())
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
// (timeCapturedLocked). It must be called with m.mu held; the recorder and
// the live stream never take m.mu.
func (m *Manager) raiseFloorToCloseLocked() {
	if m.stream == nil || m.recorder == nil {
		return
	}
	since, closed := m.recorder.SinceClose()
	if !closed {
		return
	}
	m.floor = max(m.floor, m.stream.Captured()-since)
	words := m.buffer.Flush()
	kept := words[:0]
	for _, word := range words {
		if word.CapturedMid >= m.floor {
			kept = append(kept, word)
		}
	}
	m.buffer.PutBack(kept)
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
