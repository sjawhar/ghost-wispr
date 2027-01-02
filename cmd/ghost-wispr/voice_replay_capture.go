package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"
	interfaces "github.com/deepgram/deepgram-go-sdk/v3/pkg/client/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// replayLoopbackCard is the ALSA loopback's card a replay plays the room
// into and captures it from (docs/pi-setup.md, "Inject speech for
// acceptance"): snd-aloop's card.
const replayLoopbackCard = "Loopback"

// replayLoopback is the ALSA loopback as a replay drives it: the room's
// audio plays into card's device 1 (Playback), and comes out of its device
// 0, which the replay captures as the unit captures its microphone
// (Capture).
type replayLoopback interface {
	Playback(card string) (audio.PlaybackStream, int, error)
	Capture(card string, rate, frames int) (micStreamer, error)
}

// alsaLoopback is the real loopback: the speaker's ALSA playback on the
// card's device 1, and its capture PCM on device 0, through ALSA alone
// (loopbackMic).
type alsaLoopback struct{}

func (alsaLoopback) Playback(card string) (audio.PlaybackStream, int, error) {
	return audio.OpenSpeakerStream(fmt.Sprintf("plughw:CARD=%s,DEV=1", card))
}

// Capture opens the capture PCM of card as the unit opens the card mic_device
// names (audio.CaptureDevice): the loopback's device 0, through ALSA's plug
// layer, which converts to rate.
func (alsaLoopback) Capture(card string, rate, frames int) (micStreamer, error) {
	mic := &loopbackMic{device: audio.CaptureDevice(card), rate: rate, frames: frames, lock: make(chan struct{}, 1), open: openALSALoopback, now: time.Now, capture: audio.NewCaptureClock(rate)}
	if err := mic.Open(); err != nil {
		return nil, err
	}
	return mic, nil
}

// loopbackCloseWait is how long a Close waits for the read under way to
// return before it leaves the PCM open (audio.ErrMicStillReading), as the
// unit's microphone waits for its PortAudio call (audio.Mic.Close). A read
// waits for one ALSA period (audio.ALSACapturePeriod) while the loopback
// runs.
const loopbackCloseWait = 2 * time.Second

// errLoopbackClosed is what Stream returns once a Close has ended it, and
// Start once a Close has closed the PCM.
var errLoopbackClosed = errors.New("the loopback's capture is closed")

// loopbackMic is the replay's microphone, which the mic loop drives
// (micStreamer): the loopback's capture PCM, opened through ALSA alone
// (audio.OpenALSACapture), as the paused listener opens the Jabra's, and
// streamed in the unit's microphone's buffers of frames samples. It is not
// the unit's microphone (audio.Mic): PortAudio's initialization, which that
// needs, opens and closes every sound card's capture PCM, the Jabra's among
// them, and the Jabra then sends Phone Mute by itself, which the unit running
// beside the replay reads as a tap of its mute button: a closed unit resumes
// (INFRA-4592; docs/pi-setup.md, "The test instance must not open the Jabra
// at all").
type loopbackMic struct {
	device       string
	rate, frames int
	// open opens the capture PCM (openALSALoopback), and now reads the clock
	// the PCM captures by: a test's fakes, or ALSA's PCM and the system's
	// clock.
	open func(device string, rate int) (capturePCM, error)
	now  func() time.Time
	// capture times each buffer by its capture (audio.CaptureClock), from
	// the capture's start, at the PCM's first read or the first read after
	// an overrun, and the looks at what the PCM holds; started says the
	// first read came since the PCM opened. Guarded by lock.
	capture *audio.CaptureClock
	started bool

	// lock is held through each read of pcm, and while pcm opens or
	// closes, so a read and a close never run at the same time
	// (audio.ALSACapture). It is a one-slot channel, so a Close can stop
	// waiting for it.
	lock chan struct{}
	pcm  capturePCM
	// closes counts the Close calls; a Stream ends once it moves.
	closes atomic.Uint64
}

// Open closes the PCM, if it is open, and opens it again. ALSA starts the
// capture at the PCM's first read.
func (m *loopbackMic) Open() error {
	if err := m.Close(); err != nil {
		return err
	}
	m.lock <- struct{}{}
	defer func() { <-m.lock }()
	pcm, err := m.open(m.device, m.rate)
	if err != nil {
		return err
	}
	m.pcm, m.started = pcm, false
	return nil
}

// capturePCM is the part of an ALSA capture PCM the loopback reads
// (audio.ALSACapture).
type capturePCM interface {
	Read(pcm []int16) (int, error)
	Available() (int, error)
	// Restarted reports whether the last Read recovered from an overrun,
	// which starts the capture again.
	Restarted() bool
	Close() error
}

// openALSALoopback opens device's capture PCM through ALSA alone
// (audio.OpenALSACapture).
func openALSALoopback(device string, rate int) (capturePCM, error) {
	pcm, err := audio.OpenALSACapture(device, rate)
	if err != nil {
		return nil, err
	}
	return pcm, nil
}

// Reopen is Open: ALSA opens the PCM by its name, so a card plugged in again
// opens with no device list to read again.
func (m *loopbackMic) Reopen() error { return m.Open() }

// Start fails once a Close has closed the PCM, as the unit's microphone's
// does, and starts nothing: ALSA starts the capture at Stream's first read.
func (m *loopbackMic) Start() error {
	m.lock <- struct{}{}
	defer func() { <-m.lock }()
	if m.pcm == nil {
		return errLoopbackClosed
	}
	return nil
}

// Close ends a Stream under way, and closes the PCM once the read under way
// has returned. If that read has not returned within loopbackCloseWait, it
// closes nothing and returns audio.ErrMicStillReading; a Close once it has
// returned closes the PCM.
func (m *loopbackMic) Close() error {
	m.closes.Add(1)
	select {
	case m.lock <- struct{}{}:
	case <-time.After(loopbackCloseWait):
		return audio.ErrMicStillReading
	}
	defer func() { <-m.lock }()
	if m.pcm == nil {
		return nil
	}
	err := m.pcm.Close()
	m.pcm = nil
	return err
}

// Stream reads the PCM one ALSA period at a time, and writes each buffer of
// frames samples, as PCM16-LE, to w, until a read or a write fails, or a
// Close ends it (errLoopbackClosed). Each buffer goes with when its last frame
// was captured to a writer that takes that (audio.WriteCaptured), as the
// capture clock times it from the capture's start and the looks at what the
// PCM holds, before each read and once each buffer is full: by its capture,
// not by its read, whatever held the Stream up.
func (m *loopbackMic) Stream(w io.Writer) error {
	closes := m.closes.Load()
	period := max(1, m.rate*int(audio.ALSACapturePeriod/time.Millisecond)/1000)
	samples := make([]int16, m.frames)
	out := make([]byte, 2*m.frames)
	for {
		for filled := 0; filled < len(samples); {
			n, err := m.read(closes, samples[filled:min(filled+period, len(samples))])
			if err != nil {
				return err
			}
			filled += n
		}
		for i, sample := range samples {
			binary.LittleEndian.PutUint16(out[2*i:], uint16(sample))
		}
		captured, err := m.stamp(closes)
		if err != nil {
			return err
		}
		if _, err := audio.WriteCaptured(w, out, captured); err != nil {
			return err
		}
	}
}

// read reads into pcm under the lock, unless a Close has come since the
// Stream that reads began (closes). The PCM's first read since it opened
// starts the capture, and the capture clock with it; each read after looks
// at what the PCM holds first. A read that recovers from an overrun drops
// what the card held and starts the capture again, and says so (Restarted),
// whether a look found the overrun first or it came after the look: the
// capture clock starts again from the read's start.
func (m *loopbackMic) read(closes uint64, pcm []int16) (int, error) {
	m.lock <- struct{}{}
	defer func() { <-m.lock }()
	if m.closes.Load() != closes || m.pcm == nil {
		return 0, errLoopbackClosed
	}
	if m.started {
		m.lookLocked()
	} else {
		m.capture.Start(m.now())
		m.started = true
	}
	began := m.now()
	n, err := m.pcm.Read(pcm)
	if m.pcm.Restarted() {
		m.capture.Start(began)
	}
	if n > 0 {
		m.capture.Took(n)
	}
	return n, err
}

// stamp looks at what the PCM holds, under the lock, and gives when the last
// frame read was captured, unless a Close has come since the Stream that
// reads began (closes).
func (m *loopbackMic) stamp(closes uint64) (time.Time, error) {
	m.lock <- struct{}{}
	defer func() { <-m.lock }()
	if m.closes.Load() != closes || m.pcm == nil {
		return time.Time{}, errLoopbackClosed
	}
	m.lookLocked()
	return m.capture.Stamp(), nil
}

// lookLocked tells the capture clock what the PCM holds, between the times
// read on either side of the look. A look that fails (snd_pcm_avail after
// an overrun) tells it nothing: the next read recovers, and starts the
// capture clock again (read).
func (m *loopbackMic) lookLocked() {
	began := m.now()
	available, err := m.pcm.Available()
	if err != nil {
		return
	}
	m.capture.Look(began, available, m.now())
}

// replayCapture is the unit's capture, as a replay runs it on the
// loopback's device 0 in its own process: the microphone loop behind the
// capture gate, the recorder's tee (which records nothing: no session of it
// starts), the live transcription and the voice's tap, as main wires them
// (startMicPipeline). Its log lines, the live transcription's among them, go
// to the replay's redacted output: logf for the loops and the resilient
// client, live for the transcript callback and its sockets.
type replayCapture struct {
	live   *transcribe.ResilientClient
	loops  sync.WaitGroup
	cancel context.CancelFunc
	logf   func(string, ...any)
}

// startReplayCapture opens card's device 0 at the first of the config's
// sample rates it opens at, as main opens the microphone, and starts its
// capture behind gate into the live transcription, whose results reach
// keeper (the session's transcript) and listener (the loop), and into tap.
// It refuses a config with no key for live transcription: the voice wakes
// only on what it transcribes.
func startReplayCapture(ctx context.Context, store interface{ Get() config.Config }, gate *captureGate, loopback replayLoopback, card string, tap *voice.Tap, keeper *transcriptKeeper, listener voiceListener, projects []string, scratch string, logf func(string, ...any), live *slog.Logger) (*replayCapture, error) {
	cfg := store.Get()
	if cfg.LiveTranscriptionKey() == "" {
		return nil, errors.New("the voice wakes on the live transcription: transcription.model's provider has no key")
	}
	var (
		mic     micStreamer
		rate    int
		openErr error
	)
	for _, candidate := range cfg.SampleRateCandidates() {
		opened, err := loopback.Capture(card, candidate, candidate/4) // 250 ms buffers
		if err != nil {
			openErr = err
			continue
		}
		mic, rate = opened, candidate
		break
	}
	if mic == nil {
		return nil, fmt.Errorf("open the loopback %s's capture: %w", card, openErr)
	}
	tap.SetRate(rate)
	gate.SetSampleRate(rate)
	recorder := audio.NewRecorder(scratch)
	if err := recorder.SetSampleRate(rate); err != nil {
		_ = mic.Close()
		return nil, err
	}
	if err := startOpenedMic(gate, mic, func() {}); err != nil {
		return nil, fmt.Errorf("start the loopback %s's capture: %w", card, err)
	}
	captureCtx, cancel := context.WithCancel(ctx)
	c := &replayCapture{cancel: cancel, logf: logf}
	optsFor := func() *interfaces.LiveTranscriptionOptions {
		current := store.Get()
		return liveTranscriptionOptions(&current, rate, projects)
	}
	callback := transcriptCallback{manager: keeper, voice: listener, stamp: gate.voiceStamp, logger: live}
	c.live = newLiveTranscription(captureCtx, liveTranscriptionCredential(store), liveTranscriptionClientOptions(&cfg), optsFor, liveTranscriptionConfig(&cfg, rate), callback, newWarningsRegistry(), nil, logf)
	wait := func(d time.Duration) { gate.sleepUnlessPaused(captureCtx, d) }
	startMicMonitoring(captureCtx, &c.loops, gate, mic, recorder, c.live, tap, wait, logf, nil)
	return c, nil
}

// close stops the capture: the microphone loop closes the device, then the
// live transcription's socket closes.
func (c *replayCapture) close() {
	c.cancel()
	c.loops.Wait()
	if err := c.live.Close(); err != nil {
		c.logf("close the live transcription: %v", err)
	}
}

// transcriptKeeper is the session manager as a replay keeps the session that
// plays (session.LifecycleManager): each final the live transcription gives
// while a session plays goes into the scratch ledger as a segment of it, as
// the session manager stores it, so the voice's transcript read sees what was
// said so far and nothing later; and into the replay's log, for the report.
// Its warnings go to logf, the replay's redacted output.
type transcriptKeeper struct {
	store   *storage.SQLiteStore
	log     *replayLog
	session func() string // the recorder session that plays, "" between sessions
	logf    func(string, ...any)
}

func (k *transcriptKeeper) Message(mr *api.MessageResponse) error {
	if !mr.IsFinal || len(mr.Channel.Alternatives) == 0 {
		return nil
	}
	alt := &mr.Channel.Alternatives[0]
	text := strings.TrimSpace(alt.Transcript)
	id := k.session()
	if text == "" || id == "" {
		return nil
	}
	speaker := 0
	if len(alt.Words) > 0 && alt.Words[0].Speaker != nil {
		speaker = *alt.Words[0].Speaker
	}
	seg := transcribe.Segment{Speaker: speaker, Text: text, StartTime: mr.Start, EndTime: mr.Start + mr.Duration, Timestamp: time.Now()}
	if err := k.store.AppendSegment(id, seg); err != nil {
		k.logf("the scratch ledger did not keep a segment of session %s: %v", id, err)
	}
	k.log.heard(&heardSegment{At: seg.Timestamp, Session: id, Speaker: speaker, Text: text})
	return nil
}

func (*transcriptKeeper) UtteranceEnd(*api.UtteranceEndResponse) error { return nil }
func (*transcriptKeeper) ForceEndSession(context.Context) error        { return nil }
