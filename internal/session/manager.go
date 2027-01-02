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
	"github.com/sjawhar/ghost-wispr/internal/meeting"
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
	sessionSealed      func(sessionID string) error // SetSessionSealedHook; called concurrently, also for one session
	meetingSink        func(Fact)                   // SetMeetingSink; called under mu, in the hold where the manager does what the fact reports
	clock              func() time.Time             // SetClock; nil reads time.Now

	mu               sync.Mutex
	currentSessionID string
	currentStartedAt time.Time
	manualSession    bool
	prevTimeout      time.Duration
	capturePaused    bool          // no session may start while true
	sessionStarts    int           // session starts under way
	startsBegun      uint64        // session starts begun so far; a stop that waits for a start reads whether another began meanwhile
	storedWordsGrace time.Duration // how long past the shutdown's deadline StopBackground waits for the words flushes took and for its work
	sessionSeq       uint64        // settled session starts so far; each start's sequence number (meeting.Started.Seq)
	startsDone       *sync.Cond    // signalled (with mu) when a session start finishes
	endingSession    bool          // an end of the current session is under way
	endsDone         *sync.Cond    // signalled (with mu) when an end of the session finishes, when endsRunning falls, when a flush's words are stored, when a session start finishes, and when background work or a session end's context ends (StopBackground)
	endsRunning      int           // session ends under way, from their claim until they return (WaitForLifecyclePublishes)
	flushQueue       []*takenWords // the words flushes took from the buffer, in the order taken, until stored (flushBuffer); an end waits for it to empty before it writes
	sealedSession    string        // a session whose end is writing it: no flush takes words for it (endSession)
	failedEnd        sessionEnd    // how far an end of the current session that failed got
	phaseOverride    *Phase        // set only by tests: the phase phaseLocked reports in place of the meeting's own, to reach a phase no state gives
	finalizeWaiter   chan struct{} // closed by Deepgram's next Finalize reply; see AwaitFinalize
	lastIDTime       time.Time     // the start second the latest session ID names
	stream           LiveStream    // the live transcription's audio stream (SetLiveStream); nil until set
	floor            time.Duration // on the live stream's Captured() count, no word from before it reaches a later session (afterFloorLocked); 0 before any
	resumes          int           // capture resumes so far
	closings         []*closing    // sessions ended whose last takes have not run; the words from before their close, and those finalized while capture is paused, go to them (keptLocked, givePausedLocked)
	sealedClose      sealedClose   // the close of the last session whose last take has run: a word from before it that no closing takes is lost, or placed anew after an end that came during its start (keptLocked)
	resumeFloor      time.Duration // on the live stream's Captured() count, the floor the resumes raised, reset with the floor (SetLiveStream): a word the floor drops from under it is dropped with no line, as on main (keptLocked)
	pausedWords      []heldWord    // words finalized during a pause that its resume gave to the current session, or to the one ending: the next take takes them (takeWordsLocked)

	// The owner of a word the manager takes (placeLocked, meeting.Owner).
	// Words whose meeting is not fixed yet are Undecided in epoch, and the
	// one fact for that epoch decides them where they leave the buffer
	// (decideEpochLocked): epochUsed says an Undecided owner was placed in
	// it. A flush whose take begins a claim seals the epoch into its words
	// (sealEpochLocked), and its claim decides it: sealed holds those
	// epochs until then. split is the one close an end attempt splits the
	// words at, on the live stream's count (splitLocked), once splitSet.
	epoch                          uint64
	epochUsed                      bool
	sealed                         []uint64
	split                          time.Duration
	splitSet                       bool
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

	// background is the context of the work StopBackground cancels, with
	// stopping.ErrStopped, and waits for, so the store closes under none of
	// it: every goroutine that writes the store and that no caller waits for
	// starts through Go, or runs inside Run. That is the work a session's end
	// leaves running (its refinement and summary, and the sync, index and
	// publish a summary starts), this manager's own entry points
	// (RefineSession, SummarizeSession), the pump that hands the meeting
	// voice its facts (FactPump.Run), and the app's background work on the
	// store. Once stopped (backgroundStopped, under mu), nothing more
	// starts. backgroundRunning, under mu, counts the work still running;
	// endsDone is signalled when it falls.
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
		epoch:              1,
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
// socket (SetLiveStream), with no carry.
func (m *Manager) MessageKept(mr *api.MessageResponse) (*api.MessageResponse, error) {
	return m.MessageKeptOn(nil, mr, nil)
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
// the pause ends, never to a later one. The meeting voice reads the result
// through the meeting sink (SetMeetingSink): the hold that takes the words
// places them (placeLocked) and appends the result's slot, with carry, which
// the manager keeps, and hands the voice back with the result; the slot is
// filled with the result this returns, or withdrawn when it returns nil, before
// it returns, also when it panics. So no word from before a pause, or from an
// ended recording, can wake it.
func (m *Manager) MessageKeptOn(stream LiveStream, mr *api.MessageResponse, carry any) (*api.MessageResponse, error) {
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
	// may have moved the floor since, decide whose they are, and buffer a
	// final's, in one step under m.mu, which ResumeCapture and the end also
	// hold. The same hold puts the result in the meeting voice's stream, in
	// its place among the facts the manager appends.
	m.mu.Lock()
	kept, late = m.keptLocked(stream, kept)
	resumes := m.resumes
	var slot *ResultFact
	if kept != nil {
		words := liveWords(kept)
		if len(words) == 0 {
			// No word timings: one word for the whole sentence (Fix #7).
			words = []transcribe.Word{{PunctuatedWord: strings.TrimSpace(kept.Channel.Alternatives[0].Transcript)}}
		}
		m.timeCapturedLocked(stream, words)
		placement := m.placeLocked(words)
		if mr.IsFinal {
			m.buffer.Add(placedWords(words, placement, carry))
		}
		slot = newResultFact(placement, carry)
		m.appendFactLocked(slot)
	}
	m.mu.Unlock()
	m.logAfterSeal(late)
	if kept == nil {
		if mr.IsFinal {
			m.releasePreroll()
		}
		return nil, m.afterMoved(mr, late)
	}
	// Every exit but the last hold's withdraws the result: an unfilled slot
	// would hold up the stream for good. A claim's store write can panic.
	defer slot.settle(nil)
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
	// The last hold: the result goes to the voice, unless capture paused or
	// resumed since the take.
	m.mu.Lock()
	capturing := !m.capturePaused && m.resumes == resumes
	if capturing {
		slot.settle(kept)
	}
	m.mu.Unlock()
	if !capturing {
		return nil, err
	}
	return kept, err
}

// placedWords returns words, placed by placement, as the buffer holds them,
// each with the carry of the result it came in.
func placedWords(words []transcribe.Word, placement meeting.Placement, carry any) []heldWord { //nolint:gocritic // hugeParam: the buffer's words keep the placement by value, fixed when their hold took them
	held := make([]heldWord, len(words))
	for i, word := range words {
		owner := placement.After
		if i < placement.Split {
			owner = placement.Before
		}
		held[i] = heldWord{Word: word, owner: owner, carry: carry}
	}
	return held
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
// the word is placed (placeLocked, raiseFloorToCloseLocked) cannot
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
	idle := m.noSessionTakesWordsLocked() && m.buffer.Len() == 0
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
	words     [][]heldWord // the words of each segment, with their owners and carries (LostFact)
	sessionID string
	claimErr  error       // the flush found no session for the words (claimSessionLocked)
	abandoned bool        // the flush that took them stopped waiting: the flush that stores the words before them stores these too
	epoch     sealedEpoch // the epoch the take sealed, which the claim decides
	stored    int         // how many of segments the store has stored (storeWords)
}

// newTakenWords returns words, taken for session sessionID ("" while a claim
// picks it), grouped by speaker as segments; nil for no words.
func newTakenWords(words []heldWord, sessionID string) *takenWords {
	if len(words) == 0 {
		return nil
	}
	taken := &takenWords{sessionID: sessionID}
	// One run of a speaker is one segment (transcribe.GroupWordsBySpeaker).
	speaker := func(w heldWord) int {
		if w.Speaker == nil {
			return -1
		}
		return *w.Speaker
	}
	from := 0
	for i := 1; i <= len(words); i++ {
		if i < len(words) && speaker(words[i]) == speaker(words[from]) {
			continue
		}
		run := words[from:i:i]
		taken.segments = append(taken.segments, transcribe.GroupWordsBySpeaker(plainWords(run))...)
		taken.words = append(taken.words, run)
		from = i
	}
	return taken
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
// results pass none. The meeting's phase (phase.go), read in the same hold of
// m.mu, decides whether the flush takes the words at all.
func (m *Manager) flushBuffer(ctx context.Context) error {
	// Take the words and pick their session in one step under m.mu, which
	// PauseCapture and ResumeCapture also hold: words taken before a pause go
	// to the session they were spoken in, or, while paused, to a session
	// whose end has not returned (givePausedLocked), or are dropped, and can
	// never open a session after the resume.
	m.mu.Lock()
	phase := m.phaseLocked()
	// What this phase does with the words heard now: a switch over every
	// phase, with no default, so a phase added later is decided here
	// (phase.go). Each case says whether the session takes the words: a
	// phase no case names takes none, and panics below.
	takesWords := false
	switch phase {
	case PhaseNone, PhaseStarting, PhaseRecording, PhaseEndFailedRecording:
		// The words are the current session's, or they open one, or, while
		// capture is paused, they go to a session whose end has not returned
		// (givePausedLocked).
		takesWords = true
	case PhaseEnding:
		// Once the end has sealed the session (its write is under way),
		// words stored now would land in an ended session. They stay in the
		// buffer, and the end takes those that are the session's once it
		// has written it (endSession). Before the seal, the session's
		// recording may be closed already: the flush takes only the words
		// captured before it, unless capture is paused, and the words
		// captured after it wait for the next session, which this end opens
		// (takeWordsLocked).
		if m.sealedSession == m.currentSessionID {
			m.mu.Unlock()
			return nil
		}
		takesWords = true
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
	return m.flushLocked(ctx, "")
}

// flushLocked takes the words of a flush that may take them (flushBuffer),
// queues them behind the words earlier flushes took, and stores them. With
// seal set, the end of session seal, it also seals that session (endSession)
// in the hold of m.mu that takes the words: every word the buffer holds then,
// captured before the recording closed, goes to the session, and every word
// after it waits in the buffer. It must be called with m.mu held and returns
// with it released.
func (m *Manager) flushLocked(ctx context.Context, seal string) error {
	if m.givePausedLocked() {
		m.mu.Unlock()
		return nil
	}
	ending := m.endingSession
	taken := newTakenWords(m.takeWordsLocked(), "")
	if seal != "" {
		m.sealedSession = seal
	}
	if taken == nil {
		m.mu.Unlock()
		return nil
	}
	if !ending {
		// The claim picks the words' session: it decides their epoch.
		taken.epoch = m.sealEpochLocked()
	}
	// The words are out of the buffer but not yet stored: an end of their
	// session waits until they are before it writes the end (endSession), so
	// the session never ends, nor its summary starts, without them.
	m.flushQueue = append(m.flushQueue, taken)
	sessionID, err := m.claimTakenLocked(ctx, taken)
	m.mu.Lock()
	taken.sessionID, taken.claimErr = sessionID, err
	return m.storeTakenLocked(ctx, taken)
}

// takeWordsLocked takes from the buffer the words of the current session:
// all of them, unless the session is ending and capture is not paused; then
// only those the placement gave it (placeLocked: those captured before its
// recording closed), and the words spoken after it wait for the next
// session, which its end opens (endCurrentSession), and whose recording
// holds them (holdPreroll), unless the end fails and takes them. While
// paused, an ending session takes every word, which decides the epoch of
// those that waited. The words a resume gave the current session
// (ResumeCapture) come first. It must be called with m.mu held.
func (m *Manager) takeWordsLocked() []heldWord {
	words := m.buffer.Flush()
	switch {
	case m.endingSession && !m.capturePaused:
		var later []heldWord
		words, later = ownedBy(words, m.currentSessionID)
		m.buffer.PutBack(later)
	case m.endingSession:
		m.decideEpochLocked(meeting.Settled{Session: m.currentSessionID, Why: meeting.SettlePaused})
	}
	words = append(m.pausedWords, words...)
	m.pausedWords = nil
	return words
}

// ownedBy splits words, in order, into those session owns and the rest.
func ownedBy(words []heldWord, session string) (owned, rest []heldWord) {
	for _, word := range words {
		if owns(word.owner, session) {
			owned = append(owned, word)
		} else {
			rest = append(rest, word)
		}
	}
	return owned, rest
}

// owns reports whether owner is session's: a word still Undecided is no
// session's yet.
func owns(owner meeting.Owner, session string) bool {
	switch owner.Kind {
	case meeting.Decided:
		return owner.Session == session
	case meeting.Undecided:
		return false
	}
	panic(fmt.Sprintf("session: a word in the buffer has no owner: %+v", owner))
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
// go on; no meeting has the words, which decides the epoch their take
// sealed. It must be called with m.mu held and returns with it released.
func (m *Manager) claimTakenLocked(ctx context.Context, taken *takenWords) (string, error) {
	claimed := false
	defer func() {
		if claimed {
			return
		}
		m.mu.Lock()
		m.dropSealedLocked(taken.epoch)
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
	sessionID, err := m.claimSessionLocked(time.Now().UTC(), taken.epoch)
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
// not stored. The words of a session that a store failed to store are in no
// meeting: the hold that takes m.mu back tells the meeting voice (LostFact).
func (m *Manager) storeHeadLocked() (note func(), err error) {
	head := m.flushQueue[0]
	m.mu.Unlock()
	returned := false
	defer func() {
		m.mu.Lock()
		if !returned || err != nil {
			m.appendLostLocked(head.sessionID, head.claimErr, head.words[min(head.stored, len(head.words)):])
		}
		m.flushQueue[0] = nil
		m.flushQueue = m.flushQueue[1:]
		m.endsDone.Broadcast()
	}()
	note, err = m.storeWords(head)
	returned = true
	return note, err
}

// appendLostLocked tells the meeting voice that the words of segments, which
// a store took for session sessionID and did not store, are in no meeting.
// Words no session claimed (claimErr) are no loss: the fact that decided
// their epoch dropped them already. m.mu is held.
func (m *Manager) appendLostLocked(sessionID string, claimErr error, segments [][]heldWord) {
	if claimErr != nil {
		return
	}
	var words []LostWord
	for _, segment := range segments {
		for _, word := range segment {
			words = append(words, LostWord{Start: word.Start, End: word.End, Carry: word.carry})
		}
	}
	if len(words) == 0 {
		return
	}
	m.appendFactLocked(LostFact{Session: sessionID, Words: words})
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
		if err := m.appendStamped(taken.sessionID, &taken.segments[i]); err != nil {
			return nil, fmt.Errorf("append segment: %w", err)
		}
		taken.stored = i + 1

		if m.hub != nil {
			m.hub.BroadcastLiveTranscript(taken.sessionID, taken.segments[i])
		}
	}
	return nil, nil
}

// appendStamped stamps segment and stores it in session sessionID. The stamp
// counts as pending from the moment it is taken until the store has it: a
// reader that caps its range below the oldest pending stamp cannot leave
// this line behind, however long the insert takes (EarliestPendingAppend).
// It stops being pending also when the store panics, which a flush recovers
// (storeHeadRecovered, storeTakenRecovered): a stamp left pending would cap
// every reader's range for the rest of the run.
func (m *Manager) appendStamped(sessionID string, segment *transcribe.Segment) error {
	segment.Timestamp = m.beginAppend()
	defer m.endAppend(segment.Timestamp)
	return m.db().AppendSegment(sessionID, *segment)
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
// there is none, or ErrCapturePaused while capture is paused. began is the
// epoch the take of the words it claims for sealed: a start's Started
// decides it (finishSessionStart), and a claim while paused drops it. It must
// be called with m.mu held and returns with it released.
func (m *Manager) claimSessionLocked(now time.Time, began sealedEpoch) (string, error) {
	// A session start under way settles which session is current: it may find
	// the id it claimed taken and move past it, so words never go to that id.
	m.settleStartsLocked()
	if m.currentSessionID != "" {
		sessionID := m.currentSessionID
		if began.ok && slices.Contains(m.sealed, began.epoch) {
			// Only a claim that waited for a start reaches here with
			// Undecided words, and that start's Started decided them.
			epochFault(m, fmt.Sprintf("epoch %d is stored in %s with no fact that decides it", began.epoch, sessionID))
		}
		m.mu.Unlock()
		return sessionID, nil
	}
	if m.capturePaused {
		m.dropSealedLocked(began)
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
	returned := false
	defer func() { m.finishSessionStart(began, returned) }()

	sessionID, err := m.startSession(sessionID, startedAt, test)
	returned = true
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
	create := m.db().CreateSession
	if test {
		create = m.db().CreateTestSession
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
				if discardErr := m.db().DiscardSession(sessionID); discardErr != nil {
					m.logger.Warn("could not retire a session whose recording never started", "operation", "start_session", "session_id", sessionID, "error", discardErr)
				}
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
			if markErr := m.db().RecordingStarted(sessionID); markErr != nil {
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
	// recordingClosed is where the recording of a retried end closed, at
	// its first attempt, when retried.
	recordingClosed, retried := time.Duration(0), false
	if end.sessionID == sessionID && end.closeStored {
		// A retry of an end whose recording closed already: a word
		// captured before this claim is the session's, and a word captured
		// after it waits for the next one (placeLocked, takeWordsLocked).
		// The recording closed at the first attempt, read in the same hold:
		// a word said between that close and this claim that Deepgram
		// finalizes only once this end has returned is in no recording of
		// the session, which can no longer take it, and opens the next one
		// (raiseFloorToCloseLocked).
		m.split, m.splitSet = 0, true
		if m.stream != nil {
			m.split = m.stream.Captured()
		}
		if since, closed := m.sinceCloseLocked(); closed {
			recordingClosed, retried = m.split-since, true
		}
	}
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
		if ended {
			return
		}
		// The end failed, and the session goes on: every word the buffer
		// holds, the words captured after the close included, is its
		// (S4), decided in this hold and queued for it, so a retry before
		// a flush, or the next start, cannot take them from it.
		m.mu.Lock()
		m.failedEnd = end
		m.endingSession = false
		m.sealedSession = ""
		m.splitSet = false
		words := slices.Concat(m.pausedWords, m.buffer.Flush())
		m.pausedWords = nil
		m.decideEpochLocked(meeting.Settled{Session: sessionID, Why: meeting.SettleFailed})
		m.endsDone.Broadcast()
		taken := newTakenWords(words, sessionID)
		if taken == nil {
			m.mu.Unlock()
			return
		}
		m.flushQueue = append(m.flushQueue, taken)
		if err := m.storeTakenRecovered(ctx, taken); err != nil {
			m.logger.Warn("could not store the words the session holds after its end failed", "operation", "end_session", "session_id", sessionID, "error", err)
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

	// Seal the session: from here no flush takes words for it (flushBuffer).
	// The seal takes the words Deepgram finalized since the end's own flush
	// and no utterance end flushed, as while the end waited for a session
	// start under way or the recording was saved: those captured before the
	// recording closed, or all of them while capture is paused, go to this
	// session, where the floor the end raises would drop them
	// (raiseFloorToCloseLocked), and the rest wait for the next. The flushes
	// that took words before, and the seal's, store them before the session
	// ends, up to ctx's deadline, so the end is written with them; an end
	// whose deadline passes meanwhile fails, and a shutdown finishes it once
	// they are stored (StopBackground). Words finalized while the end is
	// written are taken once it is, below. The seal reads no phase: this end
	// holds the session (PhaseEnding), and a failed end before it left the
	// session unsealed. With a publisher, the session_ended event is queued
	// in the same write as the end: a stop that refuses its send
	// (publishLifecycle) leaves it for the next start's sweep.
	m.mu.Lock()
	if err := m.flushLocked(ctx, sessionID); err != nil {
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
	// Whether this end owes the session a refinement: a recording to refine,
	// batch transcription on, and no test session (ArmTestSessions). The
	// end's own write then marks it (storage.OwesRefinement), so no exit and
	// no stop between that write and the refinement's claim, which alone
	// clears the mark while the session is still refined, leaves it pending
	// with nothing to run it.
	owesRefinement := m.batchTranscriber != nil && !test && strings.TrimSpace(end.audioPath) != ""
	m.mu.Unlock()
	if err := m.db().EndSession(sessionID, endedAt, end.audioPath, queue, storage.RefinementOwed(owesRefinement)...); err != nil {
		return fmt.Errorf("end session: %w", err)
	}

	m.mu.Lock()
	// The words of this session that Deepgram finalizes while the end is
	// written, or while the end stores such words, stay in the buffer
	// (flushBuffer): the end takes them, by the seal's rule, and stores them
	// as a flush stores its words, until a take finds none. In that hold it ends
	// the session and raises the floor, which would drop the words captured
	// before the close that Deepgram finalizes later, and no session may
	// start for those it finalizes while capture is paused. Until the end
	// seals the session both go to the session instead (closeLocked,
	// givePausedLocked): the end stores them at its last take, after its
	// segment count's read, so that its short-session decision counts them,
	// and only then do they stop going to it (finishClosing). From then the
	// floor drops them, with a line, or, when this end came while the
	// session's start was under way, they are placed as words heard then
	// and go to the next session, with a line (keptLocked). A store that
	// fails, as every store does once the stop's limit has cut the ends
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
	closing := m.closeLocked(sessionID, recordingClosed, retried)
	closing.startWaited = startWaited
	m.endingSession = false
	m.sealedSession = ""
	m.splitSet = false
	// The meeting voice reads the end in its place among the words: every
	// result taken before this hold is read before it.
	m.appendFactLocked(meeting.Ended{Session: sessionID})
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

	// From here the end runs, in this order: the segment count's read, the
	// session-ended broadcast, the last take (the seal), the sealed hook, the
	// short-session decision, then the discard, the refinement and the
	// summary. No step that removes or replaces the session's lines, and no
	// decision on their count, precedes the hook, and the hook follows the
	// last word stored in the session. The refinement and the summary read
	// every word the session keeps, also those the last take left to the
	// flush ahead of it (waitQueuedFor).
	//
	// The minimum segment threshold counts the segments stored, with those
	// the last take stores once the count has returned.
	count, countErr := 0, error(nil)
	if minSegs > 0 {
		count, countErr = m.db().CountSegments(sessionID)
	}
	if m.hub != nil {
		m.hub.BroadcastSessionEnded(sessionID, endedAt.Sub(startedAt))
	}
	// The last take seals the session: every word from before the recording
	// closed that Deepgram finalized by now is stored in it, and from here
	// the floor drops them.
	count += lastTake()
	// The session's lines are final here: its end is in the store, the
	// flushes that took words for it stored them before that write (the
	// sealed wait above), and the end stored those it took since, up to its
	// last take. Nothing that replaces them has begun: the hook runs before
	// a short session is discarded and before the refinement this end
	// starts, which waits for the hook to report the lines sealed
	// (awaitSessionSealed). The roster of joined agents fixes each join's
	// last range in it, over the lines the unit stored.
	sealErr := m.runSessionSealedHook(sessionID)
	// warnUnsealed logs, when the hook reported the lines unsealed, what
	// follows on this end's path: only a refinement that waits calls the
	// hook again (awaitSessionSealed).
	warnUnsealed := func(follows string) {
		if sealErr != nil {
			m.logger.Warn("the session's lines are not sealed for everything that counts them; "+follows, "operation", "end_session", "session_id", sessionID, "error", sealErr)
		}
	}

	// Check if session meets minimum segment threshold, on the count read
	// before the hook.
	if minSegs > 0 && countErr == nil && count < minSegs {
		warnUnsealed("the session is too short to keep, so the end starts no refinement and does not call the hook again")
		m.publishSessionEnded(sessionID, test)
		if discardErr := m.db().DiscardSession(sessionID); discardErr != nil {
			m.logger.Warn("failed to discard short session", "operation", "discard_short_session", "session_id", sessionID, "error", discardErr)
		} else {
			m.mu.Lock()
			m.appendFactLocked(meeting.Deleted{Session: sessionID})
			m.mu.Unlock()
			m.logger.Info("discarded short session", "operation", "discard_short_session", "session_id", sessionID, "segments", count, "minimum_segments", minSegs)
		}
		return nil
	}

	m.publishSessionEnded(sessionID, test)
	if test {
		// A test session's words never leave the unit (ArmTestSessions): no
		// refinement, and no summary, which would also sync it to Drive and
		// announce it.
		warnUnsealed("a test session is not refined, and the end does not call the hook again")
		return nil
	}

	// The end's refinement is an attempt at the session's refinement, which
	// owns its outcome through the number its start takes on the session's
	// row (storage's StartRefinement), taken here, before its goroutine and
	// the summary's: the refinement's commit makes the summary, and the
	// end's summary is a fallback for a refinement that outlasts the wait
	// for it (endSummary). A newer attempt (a person's Retry) holds the
	// refinement from its own start on, and this one then writes nothing.
	//
	// Both wait until no word the end took for the session waits in the
	// queue of words to store: a take whose deadline passed left its words
	// to the flush ahead of it (waitQueuedFor). A stop does not cut that
	// wait short: it waits for those words too.
	var endClaim *storage.RefinementClaim
	if owesRefinement {
		claim, err := m.db().StartRefinement(sessionID, storage.OwesRefinement)
		if err != nil {
			// The end's write marked the refinement owed, so the next
			// start's recovery owes it one automatic retry.
			warnUnsealed("the end could not start its refinement, which the next start owes, and does not call the hook again")
			m.batchLogger.Error("batch refinement not started: the end could not start it; the next start runs it", "operation", "end_session", "session_id", sessionID, "error", err)
		} else {
			endClaim = &claim
			warnUnsealed("its refinement waits until they are")
			started := m.goUnlessStopped(func(ctx context.Context) {
				if m.waitQueuedFor(sessionID) {
					_ = m.commitRefinement(ctx, sessionID, "end_session", startedAt, claim, m.attemptRefinement(ctx, sessionID, end.audioPath, "end_session", claim, sealErr == nil))
				}
			})
			if !started {
				// The stop has run and refused the refinement, which never
				// starts: its start marked it, so the next start owes it
				// one automatic retry, as a stop during the wait for the
				// sealed lines leaves it.
				m.batchLogger.Info("batch refinement not started: the stop came before the end started it; the next start runs it", "operation", "end_session", "session_id", sessionID)
			}
		}
	} else {
		warnUnsealed("the end starts no refinement (no batch transcription, or no recording) and does not call the hook again; a later refinement calls it first")
	}

	m.Go(func(ctx context.Context) {
		if m.waitQueuedFor(sessionID) {
			m.endSummary(ctx, sessionID, startedAt, endClaim)
		}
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

// attemptOutcome is how an attempt at a session's refinement ended
// (attemptRefinement), which its one commit writes (commitRefinement).
type attemptOutcome int

const (
	// refinementPublished: the attempt transcribed the recording; the commit
	// publishes the result (storage's PublishRefinement).
	refinementPublished attemptOutcome = iota
	// refinementFailed: the attempt held the refinement and could not refine
	// it; the commit records the failure and its reason (FailRefinement).
	refinementFailed
	// refinementSuperseded: a newer attempt holds the refinement, or a
	// segment deletion changed the text: the commit writes nothing.
	refinementSuperseded
	// refinementWaitEnded: the stop, or the caller's context, ended the wait
	// for the session's sealed lines: the commit writes nothing, and the
	// refinement stays owed (its mark).
	refinementWaitEnded
	// refinementCutOff: the stop cut the transcription off: the commit
	// writes nothing; the refinement stays running, and the next start owes
	// it one automatic retry.
	refinementCutOff
)

// attemptResult is an attempt's outcome, with what its commit writes.
type attemptResult struct {
	outcome attemptOutcome
	result  batchRefinementResult // refinementPublished
	reason  string                // refinementFailed: why, for the session's row
	err     error                 // the error behind reason, for the log
	// running is the claim once the attempt claimed the refinement
	// (storage's ClaimRefinement), at the transcript generation it claimed
	// at; the commit writes under it.
	running *storage.RefinementClaim
}

// attemptRefinement runs the attempt at session sessionID's refinement that
// claim holds (storage's StartRefinement, or the claim its caller started and
// passed in ctx, WithRefinementClaim): it waits for the session's sealed lines
// unless sealed, claims the refinement while the session still names
// audioPath, transcribes it, and returns the outcome. It writes no outcome
// itself; commitRefinement does. operation names the path, in its logs.
func (m *Manager) attemptRefinement(ctx context.Context, sessionID, audioPath, operation string, claim storage.RefinementClaim, sealed bool) attemptResult {
	m.mu.Lock()
	batchTranscriber := m.batchTranscriber
	m.mu.Unlock()
	if batchTranscriber == nil {
		return attemptResult{outcome: refinementFailed, reason: "batch transcription is not configured", err: errors.New("batch transcription not configured")}
	}
	if !sealed {
		switch m.awaitSessionSealed(ctx, sessionID, operation, claim) {
		case linesSealed:
		case sealWaitEnded:
			return attemptResult{outcome: refinementWaitEnded, err: context.Cause(ctx)}
		case sealWaitGaveWay:
			return attemptResult{outcome: refinementSuperseded}
		}
	}

	// Claim the refinement only while the session still names the recording:
	// disk pressure may have removed it since the session ended. A refusal
	// while this attempt still holds the row, or a store error, is a failure
	// the commit records; a refusal because a newer attempt holds the row is
	// that attempt's.
	running, claimed, err := m.db().ClaimRefinement(claim, audioPath)
	switch {
	case errors.Is(err, storage.ErrSuperseded):
		m.batchLogger.Info("batch refinement not started: a newer attempt at the session's refinement holds it, or a segment deletion changed its text", "operation", operation, "session_id", sessionID, "audio_path", audioPath)
		return attemptResult{outcome: refinementSuperseded}
	case err != nil:
		return attemptResult{outcome: refinementFailed, reason: "its refinement could not be started: " + err.Error(), err: fmt.Errorf("mark refinement running: %w", err)}
	case !claimed:
		m.batchLogger.Info("batch refinement not started: the session no longer has this recording (removed to free space)", "operation", operation, "session_id", sessionID, "audio_path", audioPath)
		return attemptResult{outcome: refinementFailed, reason: "its recording was removed before it could be refined", err: errors.New("the session no longer names the recording")}
	}

	m.batchLogger.Info("starting batch refinement", "operation", operation, "session_id", sessionID, "audio_path", audioPath)
	result, err := m.transcribeRecordings(ctx, batchTranscriber, audioPath)
	if err != nil && stopping.CutOff(ctx) {
		// The stop cut it off: it stays running, as a process that exits
		// inside it leaves it, and the next start runs it again once.
		m.batchLogger.Info("batch refinement cut off by the stop; the next start runs it again", "operation", operation, "session_id", sessionID, "audio_path", audioPath)
		return attemptResult{outcome: refinementCutOff}
	}
	if err != nil {
		return attemptResult{outcome: refinementFailed, reason: err.Error(), err: err, running: &running}
	}
	return attemptResult{outcome: refinementPublished, result: result, running: &running}
}

// commitRefinement writes the outcome of the attempt claim holds, as its one
// write: the published result (storage's PublishRefinement) or the failure
// and its reason (FailRefinement). Each write starts the summary in its own
// transaction, and the commit then makes that summary (summarizeUnder). A
// superseded attempt, one whose wait for the sealed lines ended, and one the
// stop cut off write nothing; the first two put back to pending a summary
// their start took from a run that can no longer store it
// (ReleaseRefinementSummary), and the stop's leaves it to the next start.
// It returns RefineSession's error: nil for a published result,
// ErrRefinementFailed for a recorded failure, ErrRefinementSuperseded,
// ErrRefinementWaitEnded, or stopping.ErrStopped.
func (m *Manager) commitRefinement(ctx context.Context, sessionID, operation string, startedAt time.Time, claim storage.RefinementClaim, r attemptResult) error { //nolint:gocritic // hugeParam: the commit takes the attempt's result as a value it may replace (a publication the store refuses becomes a failure)
	if r.running != nil {
		claim = *r.running
	}
	switch r.outcome {
	case refinementCutOff:
		return fmt.Errorf("refine session %s: %w", sessionID, stopping.ErrStopped)
	case refinementWaitEnded:
		// A stop's end of the wait releases nothing: the next start makes a
		// running summary pending again (RecoverInterruptedSummaries).
		if !stopping.CutOff(ctx) {
			m.releaseRefinementSummary(sessionID, claim)
		}
		return fmt.Errorf("refine session %s: %w: %w", sessionID, ErrRefinementWaitEnded, r.err)
	case refinementSuperseded:
		m.releaseRefinementSummary(sessionID, claim)
		return fmt.Errorf("refine session %s: %w", sessionID, ErrRefinementSuperseded)
	case refinementPublished:
		_, summaryClaim, err := m.db().PublishRefinement(claim, r.result.Transcript, r.result.Model, r.result.Words, r.result.Segments)
		switch {
		case errors.Is(err, storage.ErrSuperseded):
			m.batchLogger.Warn("batch refinement finished after a newer attempt at the session's refinement began, or a segment deletion changed its text; that outcome stands, and this transcript is neither published nor announced", "operation", operation, "session_id", sessionID)
			m.releaseRefinementSummary(sessionID, claim)
			return fmt.Errorf("refine session %s: %w", sessionID, ErrRefinementSuperseded)
		case err != nil:
			m.batchLogger.Error("failed to publish refined words and segments", "operation", operation, "session_id", sessionID, "error", err)
			r = attemptResult{outcome: refinementFailed, reason: "its refined transcript could not be stored: " + err.Error(), err: err}
		default:
			if m.hub != nil {
				m.hub.BroadcastSessionComponentStatus(sessionID, "refinement", storage.ComponentStatusConnected, fmt.Sprintf("Batch refinement completed for session %s", sessionID))
			}
			m.batchLogger.Info("batch refinement completed", "operation", operation, "session_id", sessionID, "model", r.result.Model)
			m.summarizeUnder(ctx, sessionID, startedAt, summaryClaim)
			return nil
		}
	}

	// refinementFailed.
	summaryClaim, summarize, err := m.db().FailRefinement(claim, r.reason)
	switch {
	case errors.Is(err, storage.ErrSuperseded):
		m.batchLogger.Warn("batch refinement failed after a newer attempt at the session's refinement began, or a segment deletion changed its text; that outcome stands, and this failure is neither recorded nor announced", "operation", operation, "session_id", sessionID, "error", r.err)
		m.releaseRefinementSummary(sessionID, claim)
		return fmt.Errorf("refine session %s: %w", sessionID, ErrRefinementSuperseded)
	case err != nil:
		m.batchLogger.Error("batch refinement failed, and the store refused to record it; the next start's recovery fails it", "operation", operation, "session_id", sessionID, "reason", r.reason, "error", errors.Join(r.err, err))
		return fmt.Errorf("refine session %s: %w: %w", sessionID, ErrRefinementFailed, errors.Join(r.err, err))
	}
	m.batchLogger.Error("batch refinement failed", "operation", operation, "session_id", sessionID, "reason", r.reason, "error", r.err)
	if m.hub != nil {
		m.hub.BroadcastSessionComponentStatus(sessionID, "refinement", storage.ComponentStatusError, fmt.Sprintf("Batch refinement failed for session %s", sessionID))
	}
	if summarize {
		m.summarizeUnder(ctx, sessionID, startedAt, summaryClaim)
	}
	return &refinementFailure{sessionID: sessionID, reason: r.reason, cause: r.err}
}

// refinementFailure is RefineSession's error for a failure its commit
// recorded: its text holds the reason the session's row stores
// (refinement_error), and it wraps ErrRefinementFailed and the failure's
// cause.
type refinementFailure struct {
	sessionID, reason string
	cause             error
}

func (e *refinementFailure) Error() string {
	return fmt.Sprintf("refine session %s: %s: %s", e.sessionID, ErrRefinementFailed, e.reason)
}

func (e *refinementFailure) Unwrap() []error {
	if e.cause == nil {
		return []error{ErrRefinementFailed}
	}
	return []error{ErrRefinementFailed, e.cause}
}

// releaseSummary puts session sessionID's summary back to pending while claim
// is still its own and running (storage's ReleaseSummary): a summary an
// attempt took and does not make, for a backlog of this run.
func (m *Manager) releaseSummary(sessionID string, claim storage.SummaryClaim) {
	released, err := m.db().ReleaseSummary(claim)
	m.logRelease(sessionID, released, err)
}

// releaseRefinementSummary puts back to pending a summary that was running
// when claim's refinement start took its number, for an attempt that ends
// with no commit (storage's ReleaseRefinementSummary).
func (m *Manager) releaseRefinementSummary(sessionID string, claim storage.RefinementClaim) {
	released, err := m.db().ReleaseRefinementSummary(claim)
	m.logRelease(sessionID, released, err)
}

func (m *Manager) logRelease(sessionID string, released bool, err error) {
	switch {
	case err != nil:
		m.logger.Error("a summary ended with nothing stored, and could not be put back to pending; the next start takes it", "operation", "generate_summary", "session_id", sessionID, "error", err)
	case released:
		m.logger.Warn("a summary ended with nothing stored; it is pending again, for a backlog", "operation", "generate_summary", "session_id", sessionID)
	}
}

// RefineSession re-runs batch refinement for an already-ended session using its
// recorded audio, then makes the summary from the refined transcript. It
// recovers sessions that ended without a usable live transcript (e.g. when live
// transcription was unavailable at capture time). Intended to run off the
// request path. It runs as work StopBackground waits for (Run), whoever calls
// it, and returns stopping.ErrStopped once the stop has run. A test session
// is refused with storage.ErrTestSession: its recording never leaves the unit.
//
// Each call is one attempt at the session's refinement, which owns its
// outcome through the number its start took on the session's row: the
// claim ctx carries (WithRefinementClaim), which its caller started, or else
// the start this call makes (storage's StartRefinement). The start is refused
// while the refinement runs (storage.ErrRefinementRunning, in the error
// returned): that attempt's outcome stands. The start marks the refinement
// owed, so a stop, a process exit, or a failed write before the attempt's
// commit leaves it the next start's automatic retry. A ctx that carries the
// claim of another session's refinement is refused (ErrClaimForAnotherSession).
//
// The refinement replaces the session's lines, so it first calls the sealed
// hook, and waits while the hook reports an error, as an end's refinement
// does (sealedForRefinement). The attempt then returns one outcome, which one
// commit writes (commitRefinement): the published result, or the failure and
// its reason, each of which starts the summary in the same write, which the
// commit then makes. RefineSession returns nil for a published result, and
// an error that wraps ErrRefinementFailed for a recorded failure,
// ErrRefinementSuperseded when a newer attempt holds the refinement (or a
// segment deletion changed the text), ErrRefinementWaitEnded when the stop or
// ctx ended the wait for the sealed lines, or stopping.ErrStopped when the
// stop cut it off; for none of the last three does it write an outcome.
func (m *Manager) RefineSession(ctx context.Context, sessionID, audioPath string, startedAt time.Time) error {
	if strings.TrimSpace(audioPath) == "" {
		return fmt.Errorf("session %s has no audio to refine", sessionID)
	}
	if test, err := m.db().TestSession(sessionID); err == nil && test {
		return fmt.Errorf("refine session %s: %w", sessionID, storage.ErrTestSession)
	}

	if !m.RefinesRecordings() {
		return fmt.Errorf("batch transcription not configured")
	}

	return m.Run(ctx, func(ctx context.Context) error {
		claim, carried, err := RefinementClaimOf(ctx, sessionID)
		if err != nil {
			return err
		}
		if !carried {
			if claim, err = m.db().StartRefinement(sessionID, storage.OwesRefinement); err != nil {
				return fmt.Errorf("refine session %s: start its refinement: %w", sessionID, err)
			}
		}
		sealed := m.sealedForRefinement(sessionID)
		return m.commitRefinement(ctx, sessionID, "refine_session", startedAt, claim, m.attemptRefinement(ctx, sessionID, audioPath, "refine_session", claim, sealed))
	})
}

// sealedForRefinement calls the sealed hook for sessionID and reports whether
// it reported the session's lines sealed. When not, the attempt waits for
// them (awaitSessionSealed). The attempt's start marked the refinement owed
// before, so the wait leaves no mark to clear: only the refinement's claim
// clears it while the session is still refined, and the next start's
// recovery replaces it with the automatic retry it then owes
// (storage.SQLiteStore.RecoverStaleRefinements).
func (m *Manager) sealedForRefinement(sessionID string) bool {
	err := m.runSessionSealedHook(sessionID)
	if err == nil {
		return true
	}
	m.logger.Warn("the session's lines are not sealed for everything that counts them; its refinement waits until they are", "operation", "refine_session", "session_id", sessionID, "error", err)
	return false
}

// SummarizeSession makes session sessionID's summary again from its
// transcript as it is, without refining it, then indexes and syncs it as a
// refinement's summary is: "Delete text" of a session whose audio is gone,
// so there is nothing to refine, or a merge whose refinement could not run.
// It runs as work StopBackground waits for (Run), and returns
// stopping.ErrStopped once the stop has run. It starts the summary before it
// reads the text (storage's StartSummary) and returns the error of a start
// the store refused, with no summarizer call (D5).
func (m *Manager) SummarizeSession(ctx context.Context, sessionID string, startedAt time.Time) error {
	return m.Run(ctx, func(ctx context.Context) error {
		return m.generateSummary(ctx, sessionID, startedAt)
	})
}

// generateSummary starts session sessionID's summary (storage's StartSummary)
// and makes it (summarizeUnder). A test session is never summarized. It
// returns the error of a start the store refused, and makes no summary then.
func (m *Manager) generateSummary(ctx context.Context, sessionID string, startedAt time.Time) error {
	if m.testSessionNotSummarized(sessionID) {
		return nil
	}
	claim, err := m.db().StartSummary(sessionID, nil)
	if err != nil {
		m.logger.Error("failed to start the summary; no summary is made", "operation", "generate_summary", "session_id", sessionID, "error", err)
		return fmt.Errorf("summarize session %s: start its summary: %w", sessionID, err)
	}
	m.summarizeUnder(ctx, sessionID, startedAt, claim)
	return nil
}

// testSessionNotSummarized reports whether session sessionID is a test session,
// which is never summarized, and so never indexed, synced to Drive or
// announced (ArmTestSessions), or one the store cannot say it is not: nothing
// of it is sent anywhere then either.
func (m *Manager) testSessionNotSummarized(sessionID string) bool {
	switch test, err := m.db().TestSession(sessionID); {
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		m.logger.Error("failed to read whether the session is a test session; it is not summarized", "operation", "generate_summary", "session_id", sessionID, "error", err)
		return true
	case test:
		m.logger.Info("a test session is not summarized", "operation", "generate_summary", "session_id", sessionID)
		return true
	}
	return false
}

// summarizeUnder makes session sessionID's summary under claim, a summary its
// caller started (storage's StartSummary, or the start a refinement's commit
// made in its own write): it reads the canonical transcript after the start,
// summarizes it, and stores, announces, indexes, syncs and publishes the
// summary. A transcript with no words gets an empty completed summary and no
// summarizer call (completeEmptySummary), as a backlog gives it.
// Every write names claim (UpdateSummary, FailSummary), so once a
// newer start took the summary, or a segment deletion changed the text, it
// writes nothing. A run that stored neither its summary nor its failure puts
// the summary back to pending (ReleaseSummary), except one the stop cut off,
// which the next start recovers. The search index is updated only after a
// write the store took (D8).
func (m *Manager) summarizeUnder(ctx context.Context, sessionID string, startedAt time.Time, claim storage.SummaryClaim) {
	m.mu.Lock()
	summarizer := m.summarizer
	syncer := m.syncer
	publisher := m.publisher
	m.mu.Unlock()

	// stored is set once the run's summary or failure is stored: the release
	// then has nothing to do, and runs no statement.
	stored := false
	defer func() {
		if !stored && !stopping.CutOff(ctx) {
			m.releaseSummary(sessionID, claim)
		}
	}()

	// Canonicalize the transcript (picks refined if available, else assembles
	// streaming). The summarizer reads it with each segment's speaker label;
	// the title fallback and search read it without.
	transcript, labeled, read, err := m.db().CanonicalizeForSummaryAt(sessionID)
	if err != nil {
		m.logger.Error("failed to canonicalize transcript", "operation", "generate_summary", "session_id", sessionID, "error", err)
		// Terminal, so a Drive replacement waiting for this session's
		// summary stops waiting; the sync still runs, with the canonical
		// transcript the session already has.
		if m.failSummary(sessionID, claim, fmt.Sprintf("failed to canonicalize transcript: %v", err)) {
			stored = true
			m.triggerDriveSync(syncer, sessionID)
		}
		return
	}

	switch {
	case summarizer == nil:
		// Without a summarizer the summary completes empty, which keeps the
		// session's summary as it is and leaves it owed, so the first backlog
		// with a summarizer makes it: it is stored as a read of no transcript
		// revision (storage.SummaryReadAt), which owedEmptySummary takes.
		stored = m.completeEmptySummary(sessionID, claim, storage.SummaryReadAt(read.Generation), transcript, syncer, publisher)
		return
	case strings.TrimSpace(transcript) == "":
		// A session with no words gets an empty completed summary, as a
		// backlog gives it: no model is sent an empty transcript, and no
		// summary is made up for it. It is the summary of the revision read,
		// so it is owed again (owedEmptySummary) only once a refinement
		// replaces that text.
		stored = m.completeEmptySummary(sessionID, claim, read, transcript, syncer, publisher)
		return
	}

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
		if m.failSummary(sessionID, claim, fmt.Sprintf("summarization failed: %v", err)) {
			stored = true
			if m.hub != nil {
				m.hub.BroadcastSessionComponentStatus(sessionID, "summary", storage.ComponentStatusError, fmt.Sprintf("Summarization failed for session %s", sessionID))
			}
			m.triggerEmbeddingIndexAtGeneration(sessionID, transcript, read.Generation)
		}
		return
	}

	storeErr := m.db().UpdateSummary(claim, read, storage.SummaryFields{
		Title: title, Summary: summaryText, Preset: preset, SpeakerNames: speakerNames, Model: summaryModel,
	})
	switch {
	case errors.Is(storeErr, sql.ErrNoRows):
		// A newer start took the summary, or the text changed since it was
		// read (a segment deletion): this run records nothing. The release
		// is refused once a newer start took it.
		m.logger.Warn("discarded a summary: a newer attempt took the session's summary, or its transcript changed since it was read", "operation", "generate_summary", "session_id", sessionID)
		return
	case storeErr != nil:
		m.logger.Error("failed to store summary", "operation", "generate_summary", "session_id", sessionID, "error", storeErr)
		if m.failSummary(sessionID, claim, fmt.Sprintf("failed to store summary: %v", storeErr)) {
			stored = true
			if m.hub != nil {
				m.hub.BroadcastSessionComponentStatus(sessionID, "summary", storage.ComponentStatusError, fmt.Sprintf("Failed to store summary for session %s", sessionID))
			}
		}
		return
	}
	stored = true
	m.broadcastSummaryStatus(sessionID, title, summaryText, storage.SummaryCompleted, preset)
	m.triggerEmbeddingIndexAtGeneration(sessionID, transcript, read.Generation)
	m.triggerDriveSync(syncer, sessionID)
	if publisher != nil {
		m.Go(func(ctx context.Context) {
			if err := publisher.PublishSummaryReady(ctx, sessionID); err != nil {
				m.logger.Error("envoy publish failed", "operation", "publish_summary_ready", "session_id", sessionID, "error", err)
			}
		})
	}
}

// completeEmptySummary completes, empty, the summary claim started, as the
// summary of the text read with read (storage's UpdateSummary), announces it
// as a completed summary is announced, with publisher (announceEmptySummary),
// then indexes and syncs the session, and reports whether the store took it.
// An empty write leaves the summary version and Envoy delivery state alone,
// so a summary Envoy already has is not sent again. Once a newer start took the
// summary, or the text changed since it was read, it stores nothing: that
// run completes and syncs it. A write the store refused otherwise still runs
// the Drive sync this path owes, with what the session has; nothing was
// stored, so nothing is indexed (D8).
func (m *Manager) completeEmptySummary(sessionID string, claim storage.SummaryClaim, read storage.SummaryRead, transcript string, syncer SessionSyncer, publisher EventPublisher) bool {
	if err := m.db().UpdateSummary(claim, read, storage.SummaryFields{SpeakerNames: "{}"}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			m.logger.Warn("discarded an empty summary: a newer attempt took the session's summary, or its transcript changed since it was read", "operation", "generate_summary", "session_id", sessionID)
			return false
		}
		m.logger.Error("failed to mark empty summary complete", "operation", "generate_summary", "session_id", sessionID, "error", err)
		m.triggerDriveSync(syncer, sessionID)
		return false
	}
	m.announceEmptySummary(sessionID, publisher)
	m.triggerEmbeddingIndexAtGeneration(sessionID, transcript, read.Generation)
	m.triggerDriveSync(syncer, sessionID)
	return true
}

// sessionReader is a store that reads a session's row
// (storage.SQLiteStore.GetSession).
type sessionReader interface {
	GetSession(id string) (storage.Session, error)
}

// announceEmptySummary announces session sessionID's summary, which an
// empty write just completed, as a completed summary is announced: with the
// title, summary and preset the session keeps, which an empty write does not
// change, so an open page shows it completed with no reload. Then it hands
// it to publisher (PublishSummaryReady, which sends only a summary Envoy does
// not have). A store that reads no row announces no title, and so does a
// read the stop's limit refused once it cut the ends (cutStore.ReadSession).
func (m *Manager) announceEmptySummary(sessionID string, publisher EventPublisher) {
	var title, summaryText, preset string
	if sess, ok, err := m.db().ReadSession(sessionID); ok {
		if err == nil {
			title, summaryText, preset = sess.Title, sess.Summary, sess.SummaryPreset
		} else {
			m.logger.Warn("failed to read the session to announce its empty summary; it is announced with no title", "operation", "generate_summary", "session_id", sessionID, "error", err)
		}
	}
	m.broadcastSummaryStatus(sessionID, title, summaryText, storage.SummaryCompleted, preset)
	if publisher != nil {
		m.Go(func(ctx context.Context) {
			if err := publisher.PublishSummaryReady(ctx, sessionID); err != nil {
				m.logger.Error("envoy publish failed", "operation", "publish_summary_ready", "session_id", sessionID, "error", err)
			}
		})
	}
}

// failSummary records, under claim, that making session sessionID's summary
// failed, and why (reason), and announces the title and summary the session
// keeps, its last good ones if it has them, with the reason. Then it sends
// the kept summary to Envoy (PublishSummaryReady, which sends only a summary
// Envoy does not have): a repair that rewrote it while this summary ran
// queued it, and a running summary is not sent. It reports whether the store
// took it: once a newer start took the summary, or the text changed since
// (a segment deletion), it records nothing.
func (m *Manager) failSummary(sessionID string, claim storage.SummaryClaim, reason string) bool {
	kept, err := m.db().FailSummary(claim, reason)
	if errors.Is(err, sql.ErrNoRows) {
		m.logger.Warn("discarded a stale failed summary: a newer attempt took the session's summary, or its transcript changed since it was read", "operation", "generate_summary", "session_id", sessionID, "reason", reason)
		return false
	}
	if err != nil {
		m.logger.Error("failed to record the failed summary", "operation", "generate_summary", "session_id", sessionID, "reason", reason, "error", err)
		return false
	}
	if m.hub != nil {
		m.hub.BroadcastSummaryFailed(sessionID, kept.Title, kept.Summary, kept.SummaryPreset, kept.SummaryError)
	}
	m.mu.Lock()
	publisher := m.publisher
	m.mu.Unlock()
	if publisher != nil {
		m.Go(func(ctx context.Context) {
			if err := publisher.PublishSummaryReady(ctx, sessionID); err != nil {
				m.logger.Error("envoy publish failed", "operation", "publish_summary_ready", "session_id", sessionID, "error", err)
			}
		})
	}
	return true
}

// endSummary makes the summary of session sessionID, which an end just ended.
// When the end started the session's refinement (claim), that refinement's
// commit makes the summary (D4): this waits up to refinementWait for the
// commit and, if the refinement is still pending or running then and claim's
// attempt still holds it, starts a summary of the text as it is under that
// attempt (storage's StartSummary with the claim) and makes it, so a seal or
// a transcription that outlasts the wait does not leave the session without
// one; the commit's summary replaces it later. With no refinement started,
// it starts the summary at once.
func (m *Manager) endSummary(ctx context.Context, sessionID string, startedAt time.Time, claim *storage.RefinementClaim) {
	if claim == nil {
		_ = m.generateSummary(ctx, sessionID, startedAt)
		return
	}
	if m.testSessionNotSummarized(sessionID) {
		return
	}
	m.mu.Lock()
	wait := m.refinementWait
	m.mu.Unlock()
	if wait <= 0 {
		wait = 30 * time.Second
	}
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		_, status, err := m.db().GetRefinement(sessionID)
		if err != nil {
			m.batchLogger.Warn("failed to read refinement state", "operation", "wait_refinement", "session_id", sessionID, "error", err)
			break
		}
		if status != storage.RefinementPending && status != storage.RefinementRunning {
			// The refinement's commit made the summary, or a newer
			// attempt's will.
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
	summaryClaim, err := m.db().StartSummary(sessionID, claim)
	if errors.Is(err, sql.ErrNoRows) {
		// The attempt committed, or a newer one holds the refinement: that
		// commit makes the summary.
		return
	}
	if err != nil {
		m.logger.Error("failed to start the summary of the session's live text while its refinement runs", "operation", "generate_summary", "session_id", sessionID, "error", err)
		return
	}
	m.logger.Info("the session's refinement outlasted the wait for it; summarizing its live text, which its refinement's summary replaces", "operation", "generate_summary", "session_id", sessionID)
	m.summarizeUnder(ctx, sessionID, startedAt, summaryClaim)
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

// SetSummarizer replaces the summarizer used for new sessions.
// Safe to call concurrently.
func (m *Manager) SetSummarizer(s Summarizer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.summarizer = s
}

// Summarizes reports whether the manager has a summarizer now: summaries
// are on (SetSummarizer).
func (m *Manager) Summarizes() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.summarizer != nil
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

// SetSessionSealedHook runs f on the manager's own end path, after the
// session's last flush has committed and the end's last take has stored
// every word the session keeps (finishClosing), and BEFORE anything that
// replaces or removes its lines can start. f must not touch the network.
//
// The end calls f itself, with no lock of the manager held, and waits for it,
// as does a stop that waits for the ends under way
// (WaitForLifecyclePublishes): f must write the store and nothing else. A
// send in it holds the meeting's end for as long as the far side takes: the
// ended session's short-session decision, its discard, and the starts of its
// refinement and summary wait for it, and so do the words of the next
// session in the buffer, which open it once the end returns. So what f
// learns is sent by the work that follows it.
//
// f reports whether what it must do with the session's lines before they
// are replaced is done. The end calls f once. While f reports an error, a
// refinement the end owes does not start: it waits, and calls f again until
// f reports nil or the stop comes (awaitSessionSealed). An end that owes
// none (no batch transcription, no recording, a test session, or a short
// session it discards) calls f once and not again, whatever f reports, and
// its warning says so. A refinement the stop finds waiting does not start;
// it was marked owed before the wait began (the end's own write,
// storage.OwesRefinement, and the attempt's start, storage's
// StartRefinement), and only its claim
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
// hook still counts. It reports sealWaitGaveWay once claim's attempt no
// longer holds the session's refinement (storage's RefinementHeld: a newer
// start took the number on the session's row): the newer one waits for the
// hook itself and refines the session, so this one gives way before its next
// call. The check reads the row before each call and does not hold during
// it, and the newer attempt's
// first call checks nothing, so the two can still call the hook at the same
// time, which the hook must allow (SetSessionSealedHook).
// operation names the path that waits, an end or RefineSession, in its log.
func (m *Manager) awaitSessionSealed(ctx context.Context, sessionID, operation string, claim storage.RefinementClaim) sealWait {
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
		held, err := m.db().RefinementHeld(claim)
		if err != nil {
			// Not known to hold the refinement: no call of the hook on this
			// step, and the next step reads the row again.
			m.logger.Warn("could not read whether this attempt still holds the session's refinement; its wait asks again later", "operation", operation, "session_id", sessionID, "error", err)
			wait = min(2*wait, sealRetryMost)
			continue
		}
		if !held {
			m.batchLogger.Info("batch refinement not started: a newer attempt at the session's refinement began while this one waited for the session's lines to be sealed, and waits in its place", "operation", operation, "session_id", sessionID)
			return sealWaitGaveWay
		}
		err = m.runSessionSealedHook(sessionID)
		if err == nil {
			return linesSealed
		}
		m.logger.Warn("the session's lines are still not sealed; its refinement waits", "operation", operation, "session_id", sessionID, "error", err)
		wait = min(2*wait, sealRetryMost)
	}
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
	returned := false
	defer func() { m.finishSessionStart(sealedEpoch{}, returned) }()

	sessionID, err := m.startSession(sessionID, startedAt, test)
	returned = true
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
// its id, tells the meeting voice of it (meeting.Started), in the same hold:
// a failed start left currentSessionID empty, and no start is told. The
// voice hears of the start only once it settled, so it sees the settled
// session, not a candidate a taken id moved past, with the start's sequence
// number, which counts settled starts from 1 with no gaps, and the time it
// settled on the manager's clock (SetClock). The start decides every epoch
// still undecided: began, the epoch of the words whose claim began the start
// (none for a manual start), those of the claims that waited for it, which
// return its id, and the current one; the buffer's words are its. A start
// that failed decides began as no meeting's. A start that panicked (returned
// false) after it named its candidate leaves began to its claim's panic
// (claimTakenLocked).
func (m *Manager) finishSessionStart(began sealedEpoch, returned bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessionStarts--
	m.startsDone.Broadcast()
	m.endsDone.Broadcast() // an end waits for the start (endSession)
	id := m.currentSessionID
	if id != "" {
		m.sessionSeq++
		epochs := m.sealed
		m.sealed = nil
		if began.ok && !returned {
			epochs = slices.DeleteFunc(epochs, func(epoch uint64) bool { return epoch == began.epoch })
			m.sealed = []uint64{began.epoch}
		}
		if m.epochUsed {
			epochs = append(epochs, m.epoch)
		}
		m.buffer.Decide(id)
		m.appendFactLocked(meeting.Started{Session: id, Seq: m.sessionSeq, SettledAt: m.nowLocked(), Epochs: epochs})
		m.epoch++
		m.epochUsed = false
	} else {
		m.dropSealedLocked(began)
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

// ResumeCapture lets sessions start again after PauseCapture. The words
// Deepgram finalized during the pause that no utterance end flushed go where
// the meeting's phase says: to the current session, which its end or the
// next flush stores, or to a session end under way, which takes them as it
// takes every word finalized during a pause until it returns
// (takeWordsLocked, givePausedLocked). Otherwise they are dropped: they are
// from audio before the pause and must not open the first session after it.
// It raises the floor to where the pause falls in the live stream's audio,
// so the words Deepgram finalizes after the resume for audio from before the
// pause are dropped too (afterFloorLocked). It must run before audio flows
// again. It takes an arm (ArmTestSessions): the capture it opens is then a
// test span. Without one, the capture is what it was before the closing: a
// hold's release opens the same span again.
func (m *Manager) ResumeCapture() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.capturePaused {
		// A switch over every phase, with no default
		// (TestEveryPhaseSwitchNamesEveryPhase): each case says where the
		// buffer's words go, and a phase no case names panics below.
		phase := m.phaseLocked()
		named := false
		switch phase {
		case PhaseNone:
			// To the session whose end has not returned, if any.
			m.givePausedLocked()
			named = true
		case PhaseStarting, PhaseEndFailedSealed:
			// A start may fail, and a sealed session stores no word: the
			// words are dropped below.
			named = true
		case PhaseRecording, PhaseEndFailedRecording:
			// The current session's, as the pause's end would have stored
			// them: the next take takes them.
			m.pausedWords = append(m.pausedWords, m.buffer.Flush()...)
			named = true
		case PhaseEnding:
			// The ending session's, which its end takes.
			m.buffer.Decide(m.currentSessionID)
			m.pausedWords = append(m.pausedWords, m.buffer.Flush()...)
			m.decideEpochLocked(meeting.Settled{Session: m.currentSessionID, Why: meeting.SettlePaused})
			named = true
		}
		if !named {
			panic(fmt.Sprintf("session: no rule for the words a resume finds in %s", phase))
		}
	}
	m.buffer.Flush()
	m.decideEpochLocked(meeting.Settled{Session: "", Why: meeting.SettleDropped})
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
// deliver them, or keep them buffered, past the end. The close is the end's
// split point (splitLocked), which placed and took the words: the stream's
// count less the audio the recorder has taken since, read once; it is never
// early, as live transcription gets each chunk before the recorder. A
// retried end splits at its claim instead, past where its recording closed
// at the first attempt (recordingClosed, when retried): the floor stands at
// that close, and the words between the two, which the end took, go to the
// session only while its end has not returned (closing). A buffered word is
// placed by its middle, read when its result came (timeCapturedLocked). It
// returns the split, and the words it dropped, or false when no recording
// has closed. It must be called with m.mu held; the recorder and the live
// stream never take m.mu.
func (m *Manager) raiseFloorToCloseLocked(recordingClosed time.Duration, retried bool) (closedAt time.Duration, dropped []heldWord, ok bool) {
	if m.stream == nil {
		return 0, nil, false
	}
	closedAt, closed := m.splitLocked()
	if !closed {
		return 0, nil, false
	}
	if !retried {
		recordingClosed = closedAt
	}
	m.floor = max(m.floor, recordingClosed)
	words := m.buffer.Flush()
	var kept []heldWord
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
// words Deepgram finalizes meanwhile that were captured before its split,
// from from to at on stream's count, fall under the floor the end raised;
// they wait in words for the end to store instead (keptLocked,
// finishClosing), as do those it finalizes while capture is paused
// (givePausedLocked). For a retried end, the floor stands at its
// recording's close, before at (raiseFloorToCloseLocked): aboveFloor says
// the closing holds the words from the floor to at as the floor would, until
// the end returns (beforeFloorLocked). startWaited is set when the end came
// while the session's start was still under way.
type closing struct {
	id          string
	stream      LiveStream
	from, at    time.Duration
	aboveFloor  bool
	words       []heldWord
	startWaited bool
}

// take returns the words waiting for c and empties it. It must be called
// with m.mu held.
func (c *closing) take() []heldWord {
	words := c.words
	c.words = nil
	return words
}

// takeFor returns the take of c's end: the words waiting for c, once
// givePausedLocked has given the latest closing those in the buffer. It
// must be called with m.mu held.
func (m *Manager) takeFor(c *closing) func() []heldWord {
	return func() []heldWord {
		m.givePausedLocked()
		return c.take()
	}
}

// givePausedLocked gives the words in the buffer to the session whose end
// ended it last and has not returned, while capture is paused and no
// session is current or starting: they are from before the pause, no
// session may start to take them, and by the seal's rule they go to the
// session that ends (takeWordsLocked). The same hold tells the meeting voice
// they are that session's. It reports whether there was such a session. It
// must be called with m.mu held.
func (m *Manager) givePausedLocked() bool {
	if !m.capturePaused || m.currentSessionID != "" || m.sessionStarts > 0 || len(m.closings) == 0 {
		return false
	}
	c := m.closings[len(m.closings)-1]
	m.buffer.Decide(c.id)
	c.words = append(c.words, m.buffer.Flush()...)
	m.decideEpochLocked(meeting.Settled{Session: c.id, Why: meeting.SettlePaused})
	return true
}

// keepLocked gives word, timed on stream, with the carry of its result, to
// the closing session whose recording holds it, and reports whether one
// does. It must be called with m.mu held.
func (m *Manager) keepLocked(stream LiveStream, word transcribe.Word, carry any) bool {
	for _, c := range m.closings {
		if c.stream == stream && c.from <= word.CapturedMid && word.CapturedMid < c.at {
			c.words = append(c.words, heldWord{Word: word, owner: decidedOwner(c.id), carry: carry})
			return true
		}
	}
	return false
}

// closeLocked raises the floor to the close of session id's recording
// (raiseFloorToCloseLocked; recordingClosed, when its end is retried) as its
// end ends it, and returns the session's closing: until the end's last take
// (finishClosing), the words from before the end's split, and from after the
// floor it found, go to it, as do those finalized while capture is paused.
// It must be called with m.mu held.
func (m *Manager) closeLocked(id string, recordingClosed time.Duration, retried bool) *closing {
	c := &closing{id: id, stream: m.stream, from: m.floor}
	m.closings = append(m.closings, c)
	closedAt, dropped, ok := m.raiseFloorToCloseLocked(recordingClosed, retried)
	if !ok || closedAt <= c.from {
		return c
	}
	c.at = closedAt
	c.aboveFloor = closedAt > m.floor
	for _, word := range dropped {
		m.keepLocked(c.stream, word.Word, word.carry)
	}
	return c
}

// finishClosing is the last take of the end of c's session, which seals it:
// it stores the words from before the split that Deepgram finalized since
// the end ended the session, and those finalized while capture is paused,
// until a take finds none, and in that hold stops them going to it: from
// then the floor drops those from before the recording's close (keptLocked),
// and those of a retried end from after it open the next session. It logs
// the words the end's stores lost (loss), and returns how many segments it
// stored or left to the flush ahead of it (storeLateLocked).
func (m *Manager) finishClosing(ctx context.Context, c *closing, loss *lateLoss) (stored int) {
	m.mu.Lock()
	stored = m.storeLateLocked(ctx, c.id, m.takeFor(c), loss)
	m.closings = slices.DeleteFunc(m.closings, func(o *closing) bool { return o == c })
	if c.at > 0 && (m.sealedClose.stream != c.stream || m.sealedClose.at < c.at) {
		m.sealedClose = sealedClose{id: c.id, stream: c.stream, at: c.at, startWaited: c.startWaited}
	}
	// No word goes to the session from here (givePausedLocked).
	m.appendFactLocked(meeting.Closed{Session: c.id})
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
// failed (loss), it stores none, and what it takes counts as lost: the same
// hold tells the meeting voice (LostFact). It must be called with m.mu held,
// and returns with it held.
func (m *Manager) storeLateLocked(ctx context.Context, id string, take func() []heldWord, loss *lateLoss) (stored int) {
	for {
		late := newTakenWords(take(), id)
		if late == nil {
			return stored
		}
		if loss.err != nil {
			loss.segments += len(late.segments)
			m.appendLostLocked(id, nil, late.words)
			continue
		}
		m.flushQueue = append(m.flushQueue, late)
		err := m.storeTakenRecovered(ctx, late)
		m.mu.Lock()
		if err != nil {
			loss.segments += len(late.segments)
			loss.err = err
			continue
		}
		stored += len(late.segments)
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
// captured before the floor, or before the split of a retried end on stream
// that has not returned, which holds the words from its floor to its split
// (closing). It must be called with m.mu held.
func (m *Manager) beforeFloorLocked(stream LiveStream, at float64) bool {
	if stream == nil {
		return false
	}
	floor := m.floor
	for _, c := range m.closings {
		if c.aboveFloor && c.stream == stream {
			floor = max(floor, c.at)
		}
	}
	if floor <= 0 {
		return false
	}
	return stream.CapturedBefore(time.Duration(at*float64(time.Second))) < floor
}

// afterFloorLocked returns result mr, timed in stream, without its words
// captured before the floor: mr itself when it has none, nil when it has
// nothing else, and else a copy that keeps only the later words, with its
// Transcript rebuilt from them (MessageKeptOn). The floor is the latest
// capture resume, or the close of the last recording whose session has
// ended, whichever is later, or, until a retried end returns, its split
// (beforeFloorLocked). Deepgram lags the microphone after an outage, so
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
// that found the session's start done, and places those of an end that came
// while the start was under way as words heard now (placeLocked), in the
// buffer: such an end, without its wait for the start, found no row to end
// and left the recording open, and the words went on to the next session,
// where they still go. A word captured before a resume's floor
// (resumeFloor) is dropped with no line either way, as main drops it. It
// must be called with m.mu held.
func (m *Manager) keptLocked(stream LiveStream, mr *api.MessageResponse) (kept *api.MessageResponse, late afterSeal) {
	late.id = m.sealedClose.id
	kept = m.afterFloorLocked(stream, mr)
	if kept == mr || !mr.IsFinal {
		return kept, late
	}
	keep := func(word transcribe.Word) {
		switch {
		case m.keepLocked(stream, word, nil):
		case stream != m.sealedClose.stream || word.CapturedMid >= m.sealedClose.at:
		case word.CapturedMid < m.resumeFloor:
			// Under a resume's floor: dropped with no line, as on main,
			// which compares it with the floor whatever its stream.
		case m.sealedClose.startWaited:
			// The hold that takes the word decides its owner, as it decides
			// the owner of every word it takes.
			moved := []transcribe.Word{word}
			m.buffer.Add(placedWords(moved, m.placeLocked(moved), nil))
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
