package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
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
// card's device 1, and the unit's microphone, PortAudio through ALSA's plug
// layer, on its device 0. release ends PortAudio, once the capture closed.
type alsaLoopback struct{ portAudio bool }

func (*alsaLoopback) Playback(card string) (audio.PlaybackStream, int, error) {
	return audio.OpenSpeakerStream(fmt.Sprintf("plughw:CARD=%s,DEV=1", card))
}

func (l *alsaLoopback) Capture(card string, rate, frames int) (micStreamer, error) {
	if !l.portAudio {
		if err := audio.UsePlugCapture(card); err != nil {
			return nil, err
		}
		if err := audio.InitializePortAudio(); err != nil {
			return nil, fmt.Errorf("initialize portaudio: %w", err)
		}
		l.portAudio = true
	}
	return audio.NewMic(card, rate, frames)
}

func (l *alsaLoopback) release() {
	if l.portAudio {
		_ = audio.TerminatePortAudio()
		l.portAudio = false
	}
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
