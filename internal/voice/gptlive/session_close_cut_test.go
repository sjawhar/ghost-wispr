package gptlive

import (
	"bytes"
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
// event queue's lock, so the rest of the teardown, which reports the queued
// speech's words, waits all the while: only what Close cuts before it
// returns is cut. The Output's stream opens once Close has returned, and its
// first writes must hold none of the speech's samples. Then, with the lock
// let go, the speech's words come as Said before Closed, and no SpeechStarted
// comes at all.
func TestCloseCutsQueuedSpeechBeforeItReturns(t *testing.T) {
	q := queueUnstartedSpeech(t)
	q.holdEvents()
	closed := make(chan error, 1)
	go func() { closed <- q.s.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return")
	}
	q.nothingPlaysAfterClose(t)
}

// TestCloseKeepsItsBoundWhileTheTeardownHoldsTheSession fails if Close waits
// on the session's lock to cut its playback. The server confirms the close
// first, so the teardown (finishLocked) begins on the socket's reader and
// holds the session's lock while it reports the queued speech's words; the
// test holds the event queue's lock, so that report waits, the lock held all
// the while. Close must still return within K1's 500 ms, and nothing of the
// session may play once it has (TestCloseCutsQueuedSpeechBeforeItReturns'
// checks): the teardown, which waits, has cut nothing yet.
func TestCloseKeepsItsBoundWhileTheTeardownHoldsTheSession(t *testing.T) {
	q := queueUnstartedSpeech(t)
	q.holdEvents()
	q.conn.SessionClosed()
	waitTeardownReporting(t, q.s)
	started := time.Now()
	closed := make(chan error, 1)
	go func() { closed <- q.s.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
		if took := time.Since(started); took > 500*time.Millisecond {
			t.Fatalf("Close took %v while the teardown held the session's lock; K1 gives it 500ms", took)
		}
	case <-time.After(time.Second):
		t.Fatal("Close exceeded its 500ms bound while the teardown held the session's lock")
	}
	q.nothingPlaysAfterClose(t)
}

// TestCloseCutsWhatTheTeardownHasNotYetCancelled fails if the teardown stops
// listing a speech whose audio the Output still holds before it cancels that
// audio: a Close in between finds nothing to cut, and the audio plays after it
// returns (Sol's review of #285, round 2). A speech of 100 ms has started on
// an open stream, whose second write the test holds. The server confirms the
// close, and the teardown waits, holding the session's lock, to report the
// speech's end on the event queue the test holds. Close must return within
// 500 ms with the speech's playback ended, and once the stream goes on it
// may take no more of the speech than the frame it was writing.
func TestCloseCutsWhatTheTeardownHasNotYetCancelled(t *testing.T) {
	stream := &pausedStream{gate: make(chan struct{}), paused: make(chan struct{}), written: make(chan struct{}, 64)}
	release := sync.OnceFunc(func() { close(stream.gate) })
	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return stream, SampleRate, nil
	}})
	t.Cleanup(func() { release(); _ = output.Close() })
	s, conn := openLifecycleSession(t, output, nil)
	conn.OutputTranscript("The answer under way.")
	pcm := make([]int16, SampleRate/10)
	for i := range pcm {
		pcm[i] = 1000
	}
	conn.OutputAudio(pcm)
	lifecycleEvent(t, s, voice.SpeechStarted)
	lifecycleEvent(t, s, voice.Said)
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

	s.eventMu.Lock()
	letEventsGo := sync.OnceFunc(s.eventMu.Unlock)
	t.Cleanup(letEventsGo)
	conn.SessionClosed()
	waitTeardownReporting(t, s)
	started := time.Now()
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
		if took := time.Since(started); took > 500*time.Millisecond {
			t.Fatalf("Close took %v while the teardown held the session's lock; K1 gives it 500ms", took)
		}
	case <-time.After(time.Second):
		t.Fatal("Close exceeded its 500ms bound while the teardown held the session's lock")
	}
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
	// The write the stream held was under way when Close began: one frame.
	if n, frame := stream.voicedSamples()-before, SampleRate/100; n > frame {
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

// queuedSpeech is a session whose one speech holds its words and has its
// audio queued on an Output that has not yet opened its stream: the speech
// has not started. release lets the stream open; letEventsGo lets go of the
// event queue's lock, once holdEvents took it.
type queuedSpeech struct {
	s           *session
	conn        interface{ SessionClosed() }
	id          uint64
	stream      *closeCutStream
	release     func()
	letEventsGo func()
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
	s, conn := openLifecycleSession(t, output, nil)
	conn.OutputTranscript("The queued answer.")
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
	var queued int
	if active != nil {
		active.mu.Lock()
		id, started, queued = active.id, active.started, len(active.texts)
		active.mu.Unlock()
	}
	s.mu.Unlock()
	if active == nil || started || queued != 1 {
		t.Fatalf("control: speech %v started=%t with %d words held; want an unstarted speech holding its words", active != nil, started, queued)
	}
	q := &queuedSpeech{s: s, conn: conn, id: id, stream: stream, release: release, letEventsGo: func() {}}
	t.Cleanup(func() { q.letEventsGo() })
	return q
}

// holdEvents takes the event queue's lock, so that the teardown's report of
// the queued speech's words waits until letEventsGo.
func (q *queuedSpeech) holdEvents() {
	q.s.eventMu.Lock()
	q.letEventsGo = sync.OnceFunc(q.s.eventMu.Unlock)
}

// nothingPlaysAfterClose, once Close has returned, lets the stream open and
// checks that its first writes hold none of the speech's samples; then lets
// the events go and checks that the speech's words come once as Said, and no
// SpeechStarted comes, before the events close.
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

	q.letEventsGo()
	var said []voice.TalkEvent
	deadline := time.After(10 * time.Second)
	for {
		select {
		case event, ok := <-q.s.Events():
			if !ok {
				if len(said) != 1 || said[0].Text != "The queued answer." || said[0].Speech != q.id {
					t.Errorf("Said = %+v before the events closed, want the queued speech's words once, under speech %d", said, q.id)
				}
				return
			}
			switch event.Kind {
			case voice.Said:
				said = append(said, event)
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

// waitTeardownReporting waits until the session's teardown waits, holding
// the session's lock, to report the queued speech's words: a goroutine is in
// finishLocked's emit, and the session's lock is held.
func waitTeardownReporting(t *testing.T, s *session) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	stacks := make([]byte, 64*1024)
	for {
		n := runtime.Stack(stacks, true)
		if n == len(stacks) {
			stacks = make([]byte, 2*len(stacks))
			continue
		}
		for _, stack := range bytes.Split(stacks[:n], []byte("\n\n")) {
			if !bytes.Contains(stack, []byte("gptlive.(*session).finishLocked(")) || !bytes.Contains(stack, []byte("gptlive.(*session).emit(")) {
				continue
			}
			if s.mu.TryLock() {
				s.mu.Unlock()
				break
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the teardown never waited, holding the session's lock, to report the queued speech's words\n%s", stacks[:n])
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
