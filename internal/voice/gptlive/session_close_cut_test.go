package gptlive

import (
	"bytes"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// TestCloseCutsQueuedSpeechBeforeItReturns fails if audio of the session that
// the Output still holds can play once Close has returned: a pause or a
// consent close would then be heard after it. The server never confirms the
// close, so Close returns at its deadline (closeWait). The test holds the
// event queue's lock, so the rest of the teardown, which decides the queued
// speech's fragment, waits all the while: only what Close cuts before it
// returns is cut. The Output's stream opens once Close has returned, and its
// first writes must hold none of the speech's samples. Then, with the lock
// let go, the speech's fragment is decided unknown before Closed, and no
// SpeechStarted comes at all.
func TestCloseCutsQueuedSpeechBeforeItReturns(t *testing.T) {
	q := queueUnstartedSpeech(t)
	q.hold(&q.s.eventMu)
	q.closeWithinBound(t, "the test held the event queue")
	q.nothingPlaysAfterClose(t)
}

// TestCloseTakesNoLockOfTheSessionOrItsSpeeches fails if Close waits on a
// lock of the session's to cut its playback: whatever holds that lock (a
// teardown or a hold reporting on a slow event queue, a play loop, a
// listener) would keep Close past K1's 500 ms, as each of Sol's reviews of
// #285 found one way or another. The test holds each lock in turn while
// Close runs: the session's (mu), the queued speech's, and the event queue's.
// Close must return within 500 ms, nothing of the speech may play after it,
// and once the lock is let go the speech's fragment is decided unknown
// before Closed.
func TestCloseTakesNoLockOfTheSessionOrItsSpeeches(t *testing.T) {
	for _, lock := range []struct {
		name string
		of   func(*queuedSpeech) sync.Locker
	}{
		{"the session's lock", func(q *queuedSpeech) sync.Locker { return &q.s.mu }},
		{"the speech's lock", func(q *queuedSpeech) sync.Locker { return &q.active.mu }},
		{"the event queue's lock", func(q *queuedSpeech) sync.Locker { return &q.s.eventMu }},
	} {
		t.Run(lock.name, func(t *testing.T) {
			q := queueUnstartedSpeech(t)
			q.hold(lock.of(q))
			q.closeWithinBound(t, "the test held "+lock.name)
			q.nothingPlaysAfterClose(t)
		})
	}
}

// TestCloseKeepsItsBoundWhileTheTeardownHoldsTheSession fails if Close waits
// on the session's lock to cut its playback. The server confirms the close
// first, so the teardown (finishLocked) begins on the socket's reader and
// holds the session's lock while it decides the queued speech's fragment;
// the test holds the event queue's lock, so that report waits, the lock held
// all the while. Close must still return within K1's 500 ms, and nothing of
// the session may play once it has (TestCloseCutsQueuedSpeechBeforeItReturns'
// checks): the teardown, which waits, has cut nothing yet.
func TestCloseKeepsItsBoundWhileTheTeardownHoldsTheSession(t *testing.T) {
	q := queueUnstartedSpeech(t)
	q.hold(&q.s.eventMu)
	q.conn.SessionClosed()
	waitReporting(t, q.s, "gptlive.(*session).finishLocked(")
	q.closeWithinBound(t, "the teardown held the session's lock")
	q.nothingPlaysAfterClose(t)
}

// TestCloseKeepsItsBoundDuringAHoldNotification fails if Close waits on a
// lock that a hold cutting the speech keeps while it reports on the event
// queue (Sol's review of #285, round 3, where the report said the speech's
// words were uncertain; with delivery confirmation it is the Delivered of the
// fragment whose word the hold decides). A 100 ms speech has started on an
// open stream whose second write the test holds, and 3 s of silence follow
// it, so its word waits only on its audio to settle. The test holds the
// event queue, and HoldAudio(true), which ends the speech's playback,
// decides that word held and waits to report it, holding the session's
// lock. Close must return within 500 ms with the speech's playback ended,
// and the stream may then take no more of it than the frame it was writing.
func TestCloseKeepsItsBoundDuringAHoldNotification(t *testing.T) {
	st := startPausedSpeech(t)
	st.conn.OutputAudio(make([]int16, 3*SampleRate))
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		st.s.mu.Lock()
		waiting := len(st.s.settleWatches) != 0
		st.s.mu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("control: the speech's word never waited on its audio to settle")
		}
	}
	st.s.eventMu.Lock()
	letEventsGo := sync.OnceFunc(st.s.eventMu.Unlock)
	t.Cleanup(letEventsGo)
	held := make(chan struct{})
	go holdPlayingSpeech(st.s, held)
	waitReporting(t, st.s, "gptlive.holdPlayingSpeech(")
	closeWithinBound(t, st.s, "a hold waited to report, holding the session's lock")
	st.nothingMorePlays(t)
	letEventsGo()
	select {
	case <-held:
	case <-time.After(10 * time.Second):
		t.Fatal("the hold did not return once the event queue was let go")
	}
}

// holdPlayingSpeech holds the session's audio. Its named frame identifies
// this test's hold among the goroutines.
func holdPlayingSpeech(s *session, done chan<- struct{}) {
	defer close(done)
	s.HoldAudio(true)
}

// TestCloseCutsTheResampledTail fails if Close leaves to play the part of a
// speech the speaker's resampler still holds once the mixer has pulled its
// last queued sample (Sol's review of #285, round 4: 57 samples past the frame
// the stream was writing). 20 ms of 24 kHz speech goes to a 48 kHz stream,
// whose second 10 ms write the test holds: by then the mixer has pulled every
// sample, and the resampler's filter holds the speech's tail for the third
// frame. The test holds the session's lock, so the teardown cannot cut it.
// Close must return within 500 ms with the speech's playback ended, and the
// stream may then take no more of it than the frame it was writing.
func TestCloseCutsTheResampledTail(t *testing.T) {
	const streamRate = 48000
	stream := &pausedStream{gate: make(chan struct{}), paused: make(chan struct{}), written: make(chan struct{}, 64)}
	release := sync.OnceFunc(func() { close(stream.gate) })
	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return stream, streamRate, nil
	}})
	t.Cleanup(func() { release(); _ = output.Close() })
	s, conn := openLifecycleSession(t, output, dialClockSocket)
	pcm := make([]int16, SampleRate/50)
	for i := range pcm {
		pcm[i] = 1000
	}
	conn.OutputAudio(pcm)
	lifecycleEvent(t, s, voice.SpeechStarted)
	select {
	case <-stream.paused:
	case <-time.After(10 * time.Second):
		t.Fatal("control: the stream did not reach its second write")
	}
	s.mu.Lock()
	letGo := sync.OnceFunc(s.mu.Unlock)
	t.Cleanup(letGo)
	active := s.current
	if active == nil {
		t.Fatal("control: no speech under way")
	}
	closeWithinBound(t, s, "the test held the session's lock")
	if _, _, ended := active.playback.SpeechProgress(); !ended {
		t.Error("Close returned with the speech's playback not cancelled")
	}
	before := stream.voicedSamples()
	release()
	for range 8 {
		select {
		case <-stream.written:
		case <-time.After(10 * time.Second):
			t.Fatal("control: the stream stopped taking frames")
		}
	}
	if n, frame := stream.voicedSamples()-before, streamRate/100; n > frame {
		t.Errorf("the stream took %d samples of the speech after Close returned, more than the %d of the frame it was writing", n, frame)
	}
}

// TestCloseCutsAudioWaitingForReplay fails if Close leaves to play the part
// of a speech the stream gave back and the speaker has yet to write again
// (Sol's review of #285, round 5: 2,937 samples after Close). 100 ms of 24 kHz
// speech and 10 ms of chime are queued before a 48 kHz stream opens. The
// stream holds its 12th write, when it has taken all the speech's frames;
// the chime's Cancel then takes back 8 frames, and the stream holds the
// replay's first write: the replay holds the speech's audio, though the
// stream took it once. The test holds the session's lock, so the teardown
// cannot cut it. Close must return within 500 ms with the speech's playback
// ended, and the stream may then take no more of the speech than the frame it
// was writing.
func TestCloseCutsAudioWaitingForReplay(t *testing.T) {
	const streamRate = 48000
	stream := &replayGateStream{normalHeld: make(chan struct{}), normalGate: make(chan struct{}), replayHeld: make(chan struct{}), replayGate: make(chan struct{}), written: make(chan struct{}, 128)}
	normalRelease := sync.OnceFunc(func() { close(stream.normalGate) })
	replayRelease := sync.OnceFunc(func() { close(stream.replayGate) })
	openGate := make(chan struct{})
	open := sync.OnceFunc(func() { close(openGate) })
	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		<-openGate
		return stream, streamRate, nil
	}})
	t.Cleanup(func() { open(); normalRelease(); replayRelease(); _ = output.Close() })
	s, conn := openLifecycleSession(t, output, dialClockSocket)
	chime := output.Begin(audio.InputChime, nil)
	chimePCM := make([]byte, streamRate/100*2)
	for i := 0; i < len(chimePCM); i += 2 {
		chimePCM[i], chimePCM[i+1] = 0xe8, 0x03
	}
	if err := chime.WriteAll(t.Context(), chimePCM, audio.AudioFormat{SampleRate: streamRate, Channels: 1, Encoding: audio.EncodingPCM16}); err != nil {
		t.Fatal(err)
	}
	speech := make([]int16, SampleRate/10)
	for i := range speech {
		speech[i] = 1000
	}
	conn.OutputAudio(speech)
	waitSpeechQueued(t, s, int64(len(speech)))
	open()
	lifecycleEvent(t, s, voice.SpeechStarted)
	reach := func(held <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-held:
		case <-time.After(10 * time.Second):
			t.Fatal("control: the stream did not reach " + what)
		}
	}
	reach(stream.normalHeld, "its 12th write")
	output.Cancel(audio.InputChime)
	normalRelease()
	reach(stream.replayHeld, "the replay's first write")
	s.mu.Lock()
	letGo := sync.OnceFunc(s.mu.Unlock)
	t.Cleanup(letGo)
	active := s.current
	if active == nil {
		t.Fatal("control: no speech under way")
	}
	closeWithinBound(t, s, "the test held the session's lock")
	if _, _, ended := active.playback.SpeechProgress(); !ended {
		t.Error("Close returned with the speech's playback not cancelled")
	}
	before := stream.voicedSamples()
	for drained := false; !drained; {
		select {
		case <-stream.written:
		default:
			drained = true
		}
	}
	replayRelease()
	for range 8 {
		reach(stream.written, "the replay's eight writes")
	}
	if n, frame := stream.voicedSamples()-before, streamRate/100; n > frame {
		t.Errorf("the stream took %d samples of the speech after Close returned, more than the %d of the frame it was writing", n, frame)
	}
}

// waitSpeechQueued waits until the session's speech has handed all its n
// samples to the speaker.
func waitSpeechQueued(t *testing.T, s *session, n int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		s.mu.Lock()
		active := s.current
		s.mu.Unlock()
		if active != nil {
			active.mu.Lock()
			done := active.writes > 0 && active.samples == n
			active.mu.Unlock()
			if done {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("control: the session did not hand all its speech to the speaker")
		}
		time.Sleep(time.Millisecond)
	}
}

// replayGateStream takes each write at once, counting the voiced samples
// written to it and signalling each write. It holds its 12th write until
// normalGate closes and its 13th, the first of a replay, until replayGate
// does, and gives back 8 frames at its first Drop.
type replayGateStream struct {
	normalHeld, normalGate, replayHeld, replayGate chan struct{}
	written                                        chan struct{}

	mu            sync.Mutex
	writes, drops int
	voiced        int
}

func (s *replayGateStream) Write(frame []int16) error {
	s.mu.Lock()
	s.writes++
	n := s.writes
	s.mu.Unlock()
	switch n {
	case 12:
		close(s.normalHeld)
		<-s.normalGate
	case 13:
		close(s.replayHeld)
		<-s.replayGate
	}
	voiced := 0
	for _, sample := range frame {
		if sample != 0 {
			voiced++
		}
	}
	s.mu.Lock()
	s.voiced += voiced
	s.mu.Unlock()
	select {
	case s.written <- struct{}{}:
	default:
	}
	return nil
}

func (s *replayGateStream) Drop() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drops++; s.drops == 1 {
		return 8 * 480, nil
	}
	return 0, nil
}

func (*replayGateStream) Close() error { return nil }

func (s *replayGateStream) voicedSamples() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.voiced
}

// TestCloseCutsWhatTheTeardownHasNotYetCancelled fails if the teardown stops
// listing a speech whose audio the Output still holds before it cancels that
// audio: a Close in between finds nothing to cut, and the audio plays after it
// returns (Sol's review of #285, round 2). A speech of 100 ms has started on
// an open stream, whose second write the test holds. The server confirms the
// close, and the teardown waits, holding the session's lock, to report the
// speech's still-undecided fragment as unknown on the event queue the test
// holds, before it has cut anything. Close must return within 500 ms with the
// speech's playback ended, and once the stream goes on it may take no more
// of the speech than the frame it was writing.
func TestCloseCutsWhatTheTeardownHasNotYetCancelled(t *testing.T) {
	st := startPausedSpeech(t)
	st.s.eventMu.Lock()
	t.Cleanup(sync.OnceFunc(st.s.eventMu.Unlock))
	st.conn.SessionClosed()
	waitReporting(t, st.s, "gptlive.(*session).finishLocked(")
	closeWithinBound(t, st.s, "the teardown held the session's lock")
	st.nothingMorePlays(t)
}

// pausedSpeech is a session whose 100 ms speech, active, has started on an
// open stream whose second write is held until release; its words' fragment
// is timed, and still to decide.
type pausedSpeech struct {
	s    *session
	conn interface {
		SessionClosed()
		OutputAudio([]int16)
	}
	active  *speech
	stream  *pausedStream
	release func()
}

func startPausedSpeech(t *testing.T) *pausedSpeech {
	t.Helper()
	stream := &pausedStream{gate: make(chan struct{}), paused: make(chan struct{}), written: make(chan struct{}, 64)}
	release := sync.OnceFunc(func() { close(stream.gate) })
	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return stream, SampleRate, nil
	}})
	t.Cleanup(func() { release(); _ = output.Close() })
	s, conn := openLifecycleSession(t, output, dialClockSocket)
	conn.OutputTranscriptAt("The answer under way.", 0, 100, "under-way")
	pcm := make([]int16, SampleRate/10)
	for i := range pcm {
		pcm[i] = 1000
	}
	conn.OutputAudio(pcm)
	lifecycleEvent(t, s, voice.Said)
	lifecycleEvent(t, s, voice.SpeechStarted)
	select {
	case <-stream.paused:
	case <-time.After(10 * time.Second):
		t.Fatal("control: the stream did not reach its second write")
	}
	s.mu.Lock()
	active := s.current
	s.mu.Unlock()
	if active == nil {
		t.Fatal("control: no speech under way")
	}
	return &pausedSpeech{s: s, conn: conn, active: active, stream: stream, release: release}
}

// nothingMorePlays, once Close has returned, checks that the speech's
// playback ended, lets the stream go on, and checks that it took no more of
// the speech than the frame it was writing when Close began.
func (st *pausedSpeech) nothingMorePlays(t *testing.T) {
	t.Helper()
	if _, _, ended := st.active.playback.SpeechProgress(); !ended {
		t.Error("Close returned with the speech's playback not cancelled")
	}
	before := st.stream.voicedSamples()
	st.release()
	for range 8 {
		select {
		case <-st.stream.written:
		case <-time.After(10 * time.Second):
			t.Fatal("control: the stream stopped taking frames")
		}
	}
	if n, frame := st.stream.voicedSamples()-before, SampleRate/100; n > frame {
		t.Errorf("the stream took %d samples of the speech after Close returned, more than the %d of the frame it was writing", n, frame)
	}
}

// pausedStream holds its second write until gate closes, signalling paused
// when that write begins, counts the voiced samples written to it, and
// signals each write.
type pausedStream struct {
	gate, paused chan struct{}
	pause        sync.Once
	written      chan struct{}

	mu     sync.Mutex
	writes int
	voiced int
}

func (s *pausedStream) Write(frame []int16) error {
	s.mu.Lock()
	index := s.writes
	s.writes++
	s.mu.Unlock()
	if index == 1 {
		s.pause.Do(func() { close(s.paused) })
		<-s.gate
	}
	n := 0
	for _, sample := range frame {
		if sample != 0 {
			n++
		}
	}
	s.mu.Lock()
	s.voiced += n
	s.mu.Unlock()
	select {
	case s.written <- struct{}{}:
	default:
	}
	return nil
}

func (s *pausedStream) voicedSamples() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.voiced
}

func (*pausedStream) Close() error       { return nil }
func (*pausedStream) Drop() (int, error) { return 0, nil }

// queuedSpeech is a session whose one speech, active, has its words' fragment
// still to decide (pending) and its audio queued on an Output that has not
// yet opened its stream: the speech has not started. release lets the stream
// open; letGo lets go of the lock hold took.
type queuedSpeech struct {
	s       *session
	conn    interface{ SessionClosed() }
	active  *speech
	id      uint64
	stream  *closeCutStream
	release func()
	letGo   func()
}

func queueUnstartedSpeech(t *testing.T) *queuedSpeech {
	t.Helper()
	gate, entered := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	enter := sync.OnceFunc(func() { close(entered) })
	stream := &closeCutStream{written: make(chan struct{}, 64)}
	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		enter()
		<-gate
		return stream, SampleRate, nil
	}})
	t.Cleanup(func() { release(); _ = output.Close() })
	s, conn := openLifecycleSession(t, output, dialClockSocket)
	conn.OutputTranscriptAt("The queued answer.", 0, 1000, "queued")
	conn.OutputAudio([]int16{1000, 1000})
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("control: the Output did not start opening a stream for the queued speech")
	}
	conn.InputTranscript("barrier")
	lifecycleEvent(t, s, voice.Heard)
	s.mu.Lock()
	active := s.current
	var id uint64
	var started bool
	pending := len(s.pendingDelivery)
	if active != nil {
		active.mu.Lock()
		id, started = active.id, active.started
		active.mu.Unlock()
	}
	s.mu.Unlock()
	if active == nil || started || pending != 1 {
		t.Fatalf("control: speech %v started=%t with %d fragments pending; want an unstarted speech whose words' fragment is pending", active != nil, started, pending)
	}
	q := &queuedSpeech{s: s, conn: conn, active: active, id: id, stream: stream, release: release, letGo: func() {}}
	t.Cleanup(func() { q.letGo() })
	return q
}

// hold takes lock on the test's goroutine until letGo: the event queue's, so
// that the teardown's decision of the queued speech's fragment waits, or
// another lock of the session's.
func (q *queuedSpeech) hold(lock sync.Locker) {
	lock.Lock()
	q.letGo = sync.OnceFunc(lock.Unlock)
}

// closeWithinBound is closeWithinBound for q's session.
func (q *queuedSpeech) closeWithinBound(t *testing.T, holding string) {
	t.Helper()
	closeWithinBound(t, q.s, holding)
}

// closeWithinBound closes s, whose socket dialClockSocket dialed, on a fake
// clock, and fails unless Close returns once that clock reaches closeBudget
// after Close began, while what holding names is held. How late a loaded
// host then runs Close is the scheduler's, not Close's budget.
func closeWithinBound(t *testing.T, s *session, holding string) {
	t.Helper()
	clock, _ := closeOnClock(t, s, 0)
	began := clock.Now()
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	waitCloseParked(t, s, holding)
	clock.Advance(began.Add(closeBudget).Sub(clock.Now()))
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("Close did not return once its clock reached %v after it began, while %s; K1 gives it 500ms", closeBudget, holding)
	}
}

// waitCloseParked waits until s's Close waits in its select, for its teardown
// or its budget. A clock moved after that ends Close by its budget, whatever
// the close write and the teardown then do: moved before it, the close write
// is refused at its deadline, the teardown can end with that error, and a
// Close the host runs late then returns it as often as not.
func waitCloseParked(t *testing.T, s *session, holding string) {
	t.Helper()
	frame := []byte(fmt.Sprintf("gptlive.(*session).Close(%p", s))
	deadline := time.Now().Add(10 * time.Second)
	for {
		stacks := goroutineStacks()
		for _, stack := range stacks {
			header, frames, _ := bytes.Cut(stack, []byte("\n"))
			if bytes.Contains(header, []byte("[select")) && bytes.Contains(frames, frame) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("Close did not reach its select while %s; K1 gives it 500ms\n%s", holding, bytes.Join(stacks, []byte("\n\n")))
		}
		time.Sleep(time.Millisecond)
	}
}

// goroutineStacks is every goroutine's stack, one to an element.
func goroutineStacks() [][]byte {
	buf := make([]byte, 64*1024)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return bytes.Split(buf[:n], []byte("\n\n"))
		}
		buf = make([]byte, 2*len(buf))
	}
}

// nothingPlaysAfterClose, once Close has returned, lets the stream open and
// checks that its first writes hold none of the speech's samples; then lets
// go of the held lock and checks that the fragment of the speech's words is
// decided once, unknown, under the speech, before Closed, that no Said comes
// again (its words came as Said as they arrived), and that no SpeechStarted
// comes, before the events close.
func (q *queuedSpeech) nothingPlaysAfterClose(t *testing.T) {
	t.Helper()
	q.release()
	// Once its stream is open the mixer writes a frame every period: silence,
	// or what the Output still holds.
	for range 5 {
		select {
		case <-q.stream.written:
		case <-time.After(10 * time.Second):
			t.Fatal("control: the Output wrote no frame to its opened stream")
		}
	}
	if n := q.stream.voicedSamples(); n != 0 {
		t.Errorf("%d samples of the session's speech played after Close returned", n)
	}

	q.letGo()
	var delivered []voice.TalkEvent
	closedSeen := false
	deadline := time.After(10 * time.Second)
	for {
		select {
		case event, ok := <-q.s.Events():
			if !ok {
				if len(delivered) != 1 || len(delivered[0].Fragments) != 1 || delivered[0].Fragments[0] != "queued" ||
					delivered[0].Outcome != voice.OutcomeUnknown || !delivered[0].AtClose || delivered[0].Speech != q.id {
					t.Errorf("Delivered = %+v before the events closed, want the queued fragment once, unknown by the close, under speech %d", delivered, q.id)
				}
				if !closedSeen {
					t.Error("the events closed with no Closed")
				}
				return
			}
			switch event.Kind {
			case voice.Delivered:
				if closedSeen {
					t.Errorf("Delivered %v came after Closed", event.Fragments)
				}
				delivered = append(delivered, event)
			case voice.Said:
				t.Errorf("Said %q came again after Close", event.Text)
			case voice.Closed:
				closedSeen = true
			case voice.SpeechStarted:
				t.Errorf("speech %d started after Close returned", event.Speech)
			case voice.Err:
				t.Errorf("Close emitted an error: %v", event.Err)
			}
		case <-deadline:
			t.Fatal("the events did not end after Close")
		}
	}
}

// waitReporting waits until a goroutine whose stack holds frame waits to
// report on the event queue (emit) while the session's lock is held: the
// teardown (finishLocked) or a hold (holdPlayingSpeech).
func waitReporting(t *testing.T, s *session, frame string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		stacks := goroutineStacks()
		for _, stack := range stacks {
			if !bytes.Contains(stack, []byte(frame)) || !bytes.Contains(stack, []byte("gptlive.(*session).emit(")) {
				continue
			}
			if s.mu.TryLock() {
				s.mu.Unlock()
				break
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no goroutine in %s waited, holding the session's lock, to report on the event queue\n%s", frame, bytes.Join(stacks, []byte("\n\n")))
		}
		time.Sleep(time.Millisecond)
	}
}

// closeCutStream counts the voiced samples written to it and signals each
// write. It takes each frame at once; the Output's pacer keeps it to real
// time.
type closeCutStream struct {
	mu      sync.Mutex
	voiced  int
	written chan struct{}
}

func (s *closeCutStream) Write(frame []int16) error {
	n := 0
	for _, sample := range frame {
		if sample != 0 {
			n++
		}
	}
	s.mu.Lock()
	s.voiced += n
	s.mu.Unlock()
	select {
	case s.written <- struct{}{}:
	default:
	}
	return nil
}

func (s *closeCutStream) voicedSamples() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.voiced
}

func (*closeCutStream) Close() error       { return nil }
func (*closeCutStream) Drop() (int, error) { return 0, nil }
