package audio

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gordonklaus/portaudio"
)

// micReadPoll is how long Stream waits before it looks again when the capture
// stream has no frame for it.
const micReadPoll = 10 * time.Millisecond

// micCloseWait is how long Close waits for a PortAudio call Stream is making
// to return before it gives up on closing the capture stream. Stream's calls
// do not wait for frames (it reads only what the stream holds), so they
// return at once unless PortAudio itself hangs.
var micCloseWait = 2 * time.Second

// ErrMicStillReading is what Close returns when a PortAudio call of the
// Stream under way did not return within micCloseWait: the capture stream, and
// the input device with it, stay open, since closing it under the call would
// free memory the call still uses. A Close once the call has returned closes
// them.
var ErrMicStillReading = errors.New("microphone still reading: its capture stream stays open")

// errMicClosed is what Stream returns when Close ends it.
var errMicClosed = errors.New("microphone closed")

// CaptureTimedWriter is a writer that takes, with each buffer, when the
// buffer's last frame was captured: Mic.Stream gives each buffer so, and a
// writer that passes buffers on passes the time on with them (WriteCaptured).
// That time is when the audio was captured, not when Stream read it: after a
// hold of the writer the capture stream holds several buffers, which Stream
// reads back to back, though each was captured a buffer's length after the
// one before. A zero time is none, as Write gives: such a writer's Write is
// WriteCaptured with a zero time.
type CaptureTimedWriter interface {
	WriteCaptured(p []byte, captured time.Time) (int, error)
}

// WriteCaptured writes p, whose last frame was captured at captured, to w:
// with that time when w takes it (CaptureTimedWriter), else plainly.
func WriteCaptured(w io.Writer, p []byte, captured time.Time) (int, error) {
	if timed, ok := w.(CaptureTimedWriter); ok {
		return timed.WriteCaptured(p, captured)
	}
	return w.Write(p)
}

// InputStream is the part of a PortAudio capture stream a Mic uses.
type InputStream interface {
	Start() error
	Stop() error
	Close() error
	AvailableToRead() (int, error)
	Read() error
}

// openInputStreamFn opens a capture stream on device, the mic_device setting
// (openInputStream), that reads into *window: each Read reads len(*window)
// frames into it.
var openInputStreamFn = openInputStream

// UseInputStreams makes each Mic that opens from now on, until the function
// it returns runs, read from the capture stream open gives it, in place of a
// device: for a test that runs a Mic, and what reads it, on a capture stream
// of its own (audiotest.Capture). Each Read reads len(*window) frames into
// *window. PortAudio's re-initialization (Reopen) does nothing meanwhile:
// such streams need no PortAudio. No other test may open a Mic meanwhile.
func UseInputStreams(open func(window *[]int16) InputStream) (restore func()) {
	original, initialize, terminate := openInputStreamFn, paInitialize, paTerminate
	openInputStreamFn = func(_ string, _, _ int, window *[]int16) (InputStream, error) { return open(window), nil }
	paInitialize = func() error { return nil }
	paTerminate = func() error { return nil }
	return func() { openInputStreamFn, paInitialize, paTerminate = original, initialize, terminate }
}

// Clock is the clock a Mic takes its times from and waits on: the system's,
// or a test's (UseClock).
type Clock interface {
	Now() time.Time
	// Wait waits d, or until stop is closed, and reports whether d passed.
	Wait(d time.Duration, stop <-chan struct{}) bool
}

// systemClock is the system's clock.
type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

func (systemClock) Wait(d time.Duration, stop <-chan struct{}) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-stop:
		return false
	case <-t.C:
		return true
	}
}

// micClock is the clock each Mic takes its times from and waits on.
var micClock Clock = systemClock{}

// UseClock makes each Mic take its times from c, and wait on it, until the
// function it returns runs: for a test that runs a Mic on a capture stream
// and a clock of its own (audiotest.VirtualCapture). No other test may run a
// Mic meanwhile.
func UseClock(c Clock) (restore func()) {
	original := micClock
	micClock = c
	return func() { micClock = original }
}

// Mic is a PortAudio capture stream that delivers buffers of framesPerBuffer
// frames. Stream never waits inside PortAudio for frames to come: it reads
// only the frames the stream already holds, and looks again every micReadPoll.
// So Close, from any goroutine, ends a Stream under way even on a device that
// stopped delivering frames, where a PortAudio read never returns and no
// PortAudio call from another thread can end it: after Pa_AbortStream, ALSA's
// blocking read polls an error, takes it for an overrun and polls again
// (PortAudio 19.6, pa_linux_alsa.c, ReadStream and PaAlsaStream_WaitForFrames),
// and Pa_CloseStream frees the stream the read still uses. Close closes the
// stream between two of Stream's PortAudio calls, also while Stream waits on
// a write of its audio, so a write that does not return keeps no device open.
type Mic struct {
	mu       sync.Mutex
	stream   InputStream   // nil while closed
	reading  chan struct{} // closed once the Stream under way returns; nil while none runs
	stopping chan struct{} // closed by Close to end the Stream under way; nil once closed
	// pa is held, as a one-slot channel, through each PortAudio call on the
	// stream: by Stream around each AvailableToRead and Read, and by Close
	// around Stop and Close. Stream takes it only while Close has not begun.
	pa chan struct{}
	// buf is one buffer of framesPerBuffer frames, which Stream fills and
	// writes. window is the part of it the next Read fills: the stream reads
	// through a pointer to window, so each Read reads len(window) frames.
	buf             []int16
	window          []int16
	device          string // the mic_device setting: the sound card it opens, or "" for the default input
	sampleRate      int
	framesPerBuffer int
	held            atomic.Bool // a capture stream is open: from the open until Close closes it
	// capture times each buffer by its capture, from the stream's start
	// (Start, Open) and Stream's looks at it.
	capture *CaptureClock
}

// NewMic opens a PortAudio capture stream on device, the mic_device setting
// ("" for the default input), with the given sample rate and buffer size (in
// frames).
func NewMic(device string, sampleRate, framesPerBuffer int) (*Mic, error) {
	m := &Mic{buf: make([]int16, framesPerBuffer), device: device, sampleRate: sampleRate, framesPerBuffer: framesPerBuffer, capture: NewCaptureClock(sampleRate)}
	stream, err := openInputStreamFn(device, sampleRate, framesPerBuffer, &m.window)
	if err != nil {
		return nil, err
	}
	m.stream = stream
	m.held.Store(true)
	return m, nil
}

func (m *Mic) current() InputStream {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stream
}

// paLock returns the one-slot channel held through each PortAudio call.
func (m *Mic) paLock() chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pa == nil {
		m.pa = make(chan struct{}, 1)
	}
	return m.pa
}

func (m *Mic) Start() error {
	if m == nil {
		return fmt.Errorf("microphone stream unavailable")
	}
	stream := m.current()
	if stream == nil {
		return fmt.Errorf("microphone stream unavailable")
	}
	// The time before the call: PortAudio can return well after the card
	// has started. The time after it bounds when the card began.
	m.captureClock().Start(micClock.Now())
	err := stream.Start()
	m.captureClock().Started(micClock.Now())
	return err
}

// Stop stops the capture stream and keeps it open. Shutdown calls it once no
// Stream runs.
func (m *Mic) Stop() error {
	if m == nil {
		return nil
	}
	stream := m.current()
	if stream == nil {
		return nil
	}
	return stream.Stop()
}

// Close stops and closes the capture stream, which releases the input device.
// Start and Stream then fail until Open or Reopen opens a fresh stream. Close
// may be called from any goroutine while Stream runs: it ends that Stream and
// closes the stream as soon as no PortAudio call of Stream's runs, without
// waiting for Stream to return, which a write of its audio can keep it from.
// If a PortAudio call has not returned within micCloseWait, Close closes
// nothing and returns ErrMicStillReading.
func (m *Mic) Close() error {
	if m == nil {
		return nil
	}
	pa := m.paLock()
	m.mu.Lock()
	if m.stopping != nil {
		close(m.stopping)
		m.stopping = nil
	}
	m.mu.Unlock()
	wait := time.NewTimer(micCloseWait)
	defer wait.Stop()
	select {
	case pa <- struct{}{}:
	case <-wait.C:
		return ErrMicStillReading
	}
	defer func() { <-pa }()
	m.mu.Lock()
	// A Stream that began while Close waited for pa registered a stopping
	// channel of its own, and holds the stream taken below: end it too, or it
	// would go on calling the closed stream.
	if m.stopping != nil {
		close(m.stopping)
		m.stopping = nil
	}
	stream := m.stream
	m.stream = nil
	m.mu.Unlock()
	if stream == nil {
		m.held.Store(false)
		return nil
	}
	// IsOpen stays true until PortAudio has stopped and closed the stream:
	// the light, which follows it, must not go off while the device is open.
	defer m.held.Store(false)
	_ = stream.Stop() // a stream that never started reports it is stopped
	return stream.Close()
}

// Open closes the current capture stream, if any, then opens a fresh one with
// the same parameters and starts it, without re-initializing PortAudio. A
// stream that opens but does not start is closed again, so a failed Open holds
// no input device.
func (m *Mic) Open() error {
	if m == nil {
		return fmt.Errorf("microphone stream unavailable")
	}
	if err := m.Close(); errors.Is(err, ErrMicStillReading) {
		return err
	}
	stream, err := openInputStreamFn(m.device, m.sampleRate, m.framesPerBuffer, &m.window)
	if err != nil {
		return err
	}
	m.captureClock().Start(micClock.Now())
	if err := stream.Start(); err != nil {
		_ = stream.Close()
		return err
	}
	m.captureClock().Started(micClock.Now())
	m.mu.Lock()
	m.stream = stream
	m.mu.Unlock()
	m.held.Store(true)
	return nil
}

// Reopen closes the current PortAudio stream, re-initializes PortAudio and
// opens a fresh stream with the same parameters (Open). The re-initialization
// picks up new device nodes after a USB reconnect. The capture clock keeps
// its rate (CaptureClock), which the new stream's bounds move once they
// exclude it, as for another card.
func (m *Mic) Reopen() error {
	if err := m.Close(); errors.Is(err, ErrMicStillReading) {
		return err
	}
	if err := ReinitPortAudio(); err != nil {
		return fmt.Errorf("reinitialize portaudio: %w", err)
	}
	return m.Open()
}

// Stream reads from the mic and writes each buffer of framesPerBuffer frames,
// as PCM16-LE, to w until an error, or until Close ends it. It reads only the
// frames the capture stream already holds: while it holds none, it waits
// micReadPoll and looks again, so a device that delivers no frame keeps no
// PortAudio call waiting. Each PortAudio call holds pa and runs only while
// Close has not begun, so once Close has closed the stream, Stream makes no
// call on it: it returns errMicClosed at its next step, a write of its audio
// included once that returns. Each buffer goes with when its last frame was
// captured to a writer that takes that (CaptureTimedWriter), as the Mic's
// CaptureClock times it from the stream's start and each look at how many
// frames the stream holds: by its capture, not by its read, whether the
// stream counts each frame or only whole periods, and after a write held
// Stream up, after a late first read, across Streams on one open stream, and
// on a capture clock off the system's. No buffer is timed later than its
// read.
func (m *Mic) Stream(w io.Writer) error {
	if m == nil {
		return fmt.Errorf("microphone stream unavailable")
	}
	capture := m.captureClock()
	pa := m.paLock()
	m.mu.Lock()
	stream := m.stream
	if stream == nil || m.reading != nil {
		m.mu.Unlock()
		if stream == nil {
			return fmt.Errorf("microphone stream unavailable")
		}
		return fmt.Errorf("microphone already streaming")
	}
	reading, stopping := make(chan struct{}), make(chan struct{})
	m.reading, m.stopping = reading, stopping
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.reading, m.stopping = nil, nil
		m.mu.Unlock()
		close(reading)
	}()

	// read makes one PortAudio step under pa: it reports how many frames it
	// read into the buffer from filled on, and false once Close has begun.
	// It tells the capture clock what the stream held, between the times
	// read on either side of the look, and how many frames it read.
	read := func(filled int) (int, bool, error) {
		select {
		case pa <- struct{}{}:
		case <-stopping:
			return 0, false, nil
		}
		defer func() { <-pa }()
		select {
		case <-stopping:
			return 0, false, nil
		default:
		}
		looked := micClock.Now()
		available, err := stream.AvailableToRead()
		if err != nil {
			return 0, true, err
		}
		capture.Look(looked, available, micClock.Now())
		if available == 0 {
			return 0, true, nil
		}
		n := min(available, len(m.buf)-filled)
		m.window = m.buf[filled : filled+n]
		if err := stream.Read(); err != nil {
			return 0, true, err
		}
		capture.Took(n)
		return n, true, nil
	}

	out := make([]byte, 2*len(m.buf))
	filled := 0
	for {
		n, open, err := read(filled)
		switch {
		case !open:
			return errMicClosed
		case err != nil:
			return err
		case n == 0:
			if !micClock.Wait(micReadPoll, stopping) {
				return errMicClosed
			}
			continue
		}
		filled += n
		if filled < len(m.buf) {
			continue
		}
		filled = 0
		for i, sample := range m.buf {
			binary.LittleEndian.PutUint16(out[2*i:], uint16(sample))
		}
		if _, err := WriteCaptured(w, out, capture.Stamp()); err != nil {
			return err
		}
		if report, ok := capture.Report(); ok {
			logCaptureReport(report)
		}
		if learned, ok := capture.Learned(); ok {
			logCaptureLearned(learned)
		}
		if caught, ok := capture.CaughtUp(); ok {
			logCaptureCatchUp(caught)
		}
	}
}

// captureClock is the Mic's capture clock, made on first use for a Mic made
// without NewMic.
func (m *Mic) captureClock() *CaptureClock {
	if m.capture == nil {
		m.capture = NewCaptureClock(m.sampleRate)
	}
	return m.capture
}

// logCaptureReport writes the journal line on the first 10 s of capture
// after a start of the microphone's stream (CaptureClock.Report): what the
// times of the buffers rest on, which only the unit's own card shows.
func logCaptureReport(r CaptureReport) {
	slog.Info("microphone capture after its start: the start call took start_call_ms, the count showed its frames from shown_after_ms to shown_by_ms after the start, less their length (the capture's start delay and the count's own delay), one period's end at least counted_late_ms after the others, and the count rose by least_rise_frames at least and by longest_rise_frames at most between looks no more than two looks apart; uneven_steps says it counts in steps that differ by more than 1 ms",
		"start_call_ms", float64(r.StartCall.Microseconds())/1000,
		"shown_after_ms", float64(r.ShownAfter.Microseconds())/1000,
		"shown_by_ms", float64(r.ShownBy.Microseconds())/1000,
		"counted_late_ms", float64(r.CountedLate.Microseconds())/1000,
		"least_rise_frames", r.Step,
		"longest_rise_frames", r.Longest,
		"uneven_steps", r.Uneven,
		"rises", r.Rises)
}

// logCaptureLearned writes the journal line once the capture clock first
// learns its rate after the app starts (CaptureClock.Learned): the most a
// buffer's time stepped back onto the end of the one before until then, which
// a wake word there loses (LearnedReport.Loss). Over 11 ms on the unit, the
// loss the PR's Limits accept is real there.
func logCaptureLearned(r LearnedReport) {
	slog.Info("microphone capture clock's rate learned: it runs drift_ppm from the nominal rate; before it, the reads came late for up to late_run_s in a row, and a buffer's time stepped back onto the end of the one before by up to loss_before_learning_ms, which a wake word there loses",
		"drift_ppm", r.Drift*1e6,
		"late_run_s", r.LateRun.Seconds(),
		"loss_before_learning_ms", float64(r.Loss.Microseconds())/1000)
}

// logCaptureCatchUp writes the journal line once the reads caught up from a
// run of late reads (CaptureClock.CaughtUp): how long they came late, and how
// far a buffer's time moved from the end of the one before through the run
// and the first second after it, later (the times were early) and back (the
// times were late, and a wake word there loses it). Once the rate is learned,
// the times drift by its error alone; a move over 11 ms on the unit there
// makes the drift the PR's Limits accept a bug to fix at once. A run shorter
// than a second that moved no time by more than 1 ms writes no line, and runs
// that end between two buffers share one. A jump of the time that the next
// rise of the count agreed with, while the reads keep up, writes one too, with
// late_s 0, or takes an open run's line on: a step in the capture, as a silent
// gap makes, or periods in a row counted late. It waits up to 5 s after the
// jump for a buffer's time to step back, and covers the first second after
// that, so it gives the move later and the step back. A look 30 ms late
// between the two ends the line, and the next run's line waits for the step
// back in its place, with late_s under 1 s; a jump in a run, as when that
// look sees the rise, makes the run's line wait the same way. So
// moved_back_ms over 11 ms on a line with late_s under 1 s says that periods
// were counted late in a row: on the unit, a bug to fix at once.
func logCaptureCatchUp(r CatchUpReport) {
	slog.Info("microphone reads caught up: they came late for late_s, up to read_late_ms after a buffer's time; from the run through the first second after it, a buffer's time moved later than the end of the one before by up to moved_later_ms (the times were early by that much), and stepped back onto it by up to moved_back_ms (the times were late, and a wake word there loses that much); rate_learned says the clock had learned its rate before the reads came late; late_s 0 says the count jumped while the reads kept up (a step in the capture, or periods in a row counted late), and then the line covers the first second after a buffer's time steps back, up to 5 s after the jump",
		"late_s", r.Late.Seconds(),
		"read_late_ms", float64(r.ReadLate.Microseconds())/1000,
		"moved_later_ms", float64(r.Later.Microseconds())/1000,
		"moved_back_ms", float64(r.Back.Microseconds())/1000,
		"rate_learned", r.Learned)
}

// IsOpen reports whether the mic holds an open capture stream, and with it the
// input device: from the open until Close closes it, also after a read error.
// It reads only an atomic flag, so HTTP handlers and the light controller may
// call it while the mic loop reopens the stream.
func (m *Mic) IsOpen() bool {
	return m != nil && m.held.Load()
}

func (m *Mic) SampleRate() int {
	if m == nil {
		return 0
	}
	return m.sampleRate
}

// Each PortAudio call openInputStream makes; tests replace them. A real open
// of an input is a microphone, so a test binary refuses it (realDevice).
var (
	paInputDevices = portaudio.Devices
	paOpenInput    = func(params portaudio.StreamParameters, window *[]int16) (InputStream, error) {
		if err := realDevice("PortAudio input " + inputName(params)); err != nil {
			return nil, err
		}
		return portaudio.OpenStream(params, window)
	}
	paOpenDefaultInput = func(sampleRate, framesPerBuffer int, window *[]int16) (InputStream, error) {
		if err := realDevice("PortAudio's default input"); err != nil {
			return nil, err
		}
		return portaudio.OpenDefaultStream(1, 0, float64(sampleRate), framesPerBuffer, window)
	}
)

// inputName is the name of the input device params open.
func inputName(params portaudio.StreamParameters) string {
	if params.Input.Device == nil {
		return "(none)"
	}
	return params.Input.Device.Name
}

// openInputStream opens a capture stream. With device set, the mic_device
// setting, it opens the input of the sound card device names, and no other
// (openNamedInput). Empty, it opens PortAudio's default input, else the
// first input device that opens.
func openInputStream(device string, sampleRate, framesPerBuffer int, window *[]int16) (InputStream, error) {
	if device != "" {
		return openNamedInput(device, sampleRate, framesPerBuffer, window)
	}
	stream, err := paOpenDefaultInput(sampleRate, framesPerBuffer, window)
	if err == nil {
		return stream, nil
	}

	devices, devErr := paInputDevices()
	if devErr != nil {
		return nil, err
	}

	var firstErr error
	for _, dev := range devices {
		if dev == nil || dev.MaxInputChannels < 1 {
			continue
		}
		params := portaudio.HighLatencyParameters(dev, nil)
		params.Input.Channels = 1
		params.SampleRate = float64(sampleRate)
		params.FramesPerBuffer = framesPerBuffer

		candidate, openErr := paOpenInput(params, window)
		if openErr == nil {
			return candidate, nil
		}
		if firstErr == nil {
			firstErr = openErr
		}
	}

	if firstErr != nil {
		return nil, fmt.Errorf("default input failed: %w; fallback device open failed: %w", err, firstErr)
	}
	return nil, err
}

// openNamedInput opens the first capture PCM of the sound card device names
// (findCard), through the plug device PortAudio lists for it, "...
// (plughw:N,M)" (UsePlugCapture), at sampleRate, which ALSA's plug layer
// converts from the rate the card takes. It fails when PortAudio lists no plug
// device for the card, as when it lists only the raw "(hw:N,M)", which opens
// only at the card's own rate (32000 Hz on the Jabra Speak2 75), where every
// 16000 Hz assumption downstream would be wrong. It falls back to no other
// input, which could record from a card nobody chose, such as an ALSA
// loopback, with the light red.
func openNamedInput(device string, sampleRate, framesPerBuffer int, window *[]int16) (InputStream, error) {
	card, _, dev, cards, found := findCard(device, "c")
	if !found {
		return nil, fmt.Errorf("mic_device %q: no sound card with a capture device matches it (cards: %s)", device, strings.Join(cards, ", "))
	}
	devices, err := paInputDevices()
	if err != nil {
		return nil, fmt.Errorf("mic_device %q: list PortAudio devices: %w", device, err)
	}
	info := plugInputFor(devices, card, dev)
	if info == nil {
		return nil, fmt.Errorf("mic_device %q: PortAudio lists no plug input (plughw:%s,%s) for card %s, device %s", device, card, dev, card, dev)
	}
	return openPlugInput(info, sampleRate, framesPerBuffer, window)
}

// openPlugInput opens info, a PortAudio input, as the microphone reads it:
// one channel at sampleRate, buffers of framesPerBuffer frames, and ALSA
// holding at least two of them.
func openPlugInput(info *portaudio.DeviceInfo, sampleRate, framesPerBuffer int, window *[]int16) (InputStream, error) {
	params := portaudio.HighLatencyParameters(info, nil)
	params.Input.Channels = 1
	params.SampleRate = float64(sampleRate)
	params.FramesPerBuffer = framesPerBuffer
	// Stream polls the stream every micReadPoll and takes a buffer of
	// framesPerBuffer frames at a time: let ALSA hold two of them.
	params.Input.Latency = max(params.Input.Latency, 2*time.Duration(framesPerBuffer)*time.Second/time.Duration(sampleRate))
	return paOpenInput(params, window)
}

// plugInputFor returns the PortAudio input device for ALSA card card, device
// dev, through ALSA's plug layer, or nil when PortAudio lists none.
func plugInputFor(devices []*portaudio.DeviceInfo, card, dev string) *portaudio.DeviceInfo {
	for _, info := range devices {
		if info != nil && info.MaxInputChannels > 0 && strings.HasSuffix(info.Name, "(plughw:"+card+","+dev+")") {
			return info
		}
	}
	return nil
}
