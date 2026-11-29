package main

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

const callClickUsage = "usage: ghost-wispr call-click"

const (
	// callClickLead is the silence call-click plays before its click: past
	// the speaker's buffer, 80 ms, so the PCM runs (it starts only once full)
	// and its delay is when the click plays; and past the 100 ms of quiet
	// tools/callprobe's click finder needs before a click.
	callClickLead = 300 * time.Millisecond
	// callClickTail is the silence after the click beyond the speaker's delay
	// at it: the click has left the speaker before the close, which drops
	// what the device holds.
	callClickTail = 100 * time.Millisecond
	// callClickLength and callClickLevel are the click's: 1 ms at 0.8 of full
	// scale, the click of tools/callprobe's README (click.wav).
	callClickLength = time.Millisecond
	callClickLevel  = 26214
	// callClickFrame is each write: 10 ms, the speaker's period.
	callClickFrame = 10 * time.Millisecond
)

// delayStream is a speaker stream that tells how long a frame written now
// waits before it plays: the ALSA stream's delay (audio.OpenSpeakerStream).
type delayStream interface {
	audio.PlaybackStream
	Delay() (time.Duration, error)
}

// runCallClickCommand is ghost-wispr call-click: one click on the speaker
// device the config names, and one line on stdout, CALL-CLICK
// played_at_us=<Unix µs>, the time the click plays: the time of its write
// plus the speaker's delay then. A laptop's microphone records the click,
// and the line maps that recording onto the Pi's clock (the live checks'
// Pi-to-laptop clock offset). The click goes straight to the stream at the
// device's own rate, so no resampler spreads it before its time, as the
// Output's would; its first sample is the first of its write.
//
// It opens the speaker beside the unit: run it with no call, whose call
// input keeps the unit's stream open, and while the unit changes no capture
// state, as play-sound. open and now are the stream and the clock, for
// tests; main passes nil, the speaker device, and time.Now. An argument
// exits 2; speaker_enabled false, a stream that cannot tell its delay, or a
// failure, 1 with why on stderr.
func runCallClickCommand(args []string, configPath string, open func(device string) (audio.PlaybackStream, int, error), now func() time.Time, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		_, _ = fmt.Fprintln(stderr, callClickUsage)
		return 2
	}
	fail := func(err error) int {
		_, _ = fmt.Fprintf(stderr, "call-click: %v\n", err)
		return 1
	}
	cfgStore, _, err := loadRuntimeConfig(configPath)
	if err != nil {
		return fail(fmt.Errorf("config: %w", err))
	}
	cfg := cfgStore.Get()
	if !cfg.SpeakerEnabled {
		return fail(errors.New("speaker_enabled is false: the unit has no speaker to play it on"))
	}
	if open == nil {
		open = audio.OpenSpeakerStream
	}
	stream, rate, err := open(cfg.SpeakerDevice)
	if err != nil {
		return fail(fmt.Errorf("open the speaker: %w", err))
	}
	playedAt, err := playClick(stream, rate, now)
	if closeErr := stream.Close(); err == nil && closeErr != nil {
		err = fmt.Errorf("close the speaker: %w", closeErr)
	}
	if err != nil {
		return fail(err)
	}
	if _, err := fmt.Fprintf(stdout, "CALL-CLICK played_at_us=%d\n", playedAt.UnixMicro()); err != nil {
		return fail(err)
	}
	return 0
}

// playClick plays callClickLead of silence on stream, then the click, then
// silence until it has played, and gives the time the click plays: now at
// its write plus the stream's delay read with it.
func playClick(stream audio.PlaybackStream, rate int, now func() time.Time) (time.Time, error) {
	ds, ok := stream.(delayStream)
	if !ok {
		return time.Time{}, errors.New("the speaker's stream cannot tell its delay, so the click's time is not known")
	}
	samples := func(d time.Duration) int { return int(d * time.Duration(rate) / time.Second) }
	frame := make([]int16, samples(callClickFrame))
	write := func(d time.Duration) error {
		for range (d + callClickFrame - 1) / callClickFrame {
			if err := ds.Write(frame); err != nil {
				return fmt.Errorf("write to the speaker: %w", err)
			}
		}
		return nil
	}
	if err := write(callClickLead); err != nil {
		return time.Time{}, err
	}
	click := make([]int16, len(frame))
	for i := range max(1, samples(callClickLength)) {
		click[i] = callClickLevel
	}
	writtenAt := now()
	delay, err := ds.Delay()
	if err != nil {
		return time.Time{}, fmt.Errorf("the speaker's delay: %w", err)
	}
	if err := ds.Write(click); err != nil {
		return time.Time{}, fmt.Errorf("write the click: %w", err)
	}
	if err := write(delay + callClickTail); err != nil {
		return time.Time{}, err
	}
	return writtenAt.Add(delay), nil
}
