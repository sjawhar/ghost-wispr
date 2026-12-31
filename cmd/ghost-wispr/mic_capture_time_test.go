package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	interfaces "github.com/deepgram/deepgram-go-sdk/v3/pkg/client/interfaces"
	"github.com/dvonthenen/websocket"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/audio/audiotest"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

const (
	// heldUpFrames is a buffer of the unit's microphone: 250 ms at 16 kHz.
	heldUpFrames = 16000 / 4
	heldUpBuffer = 250 * time.Millisecond
	// heldUpHold is how long the light's read holds the mic loop's write of
	// the first buffer up: the device captures three more meanwhile.
	heldUpHold = 3*heldUpBuffer + 50*time.Millisecond
)

// errHeldUpMicClosed is what heldUpMic's Stream returns once Close ends it.
var errHeldUpMicClosed = errors.New("held-up microphone closed")

// heldUpMic is a capture device for the mic loop whose buffer i is captured
// in full i buffers' length after Stream starts. A buffer captured while the
// loop's write of the one before still runs waits in the device, as a
// microphone holds what the loop has not read, and goes as soon as that write
// returns: after a hold, the buffers held up come back to back. Each goes, as
// audio.Mic.Stream gives it, with when its last frame was captured, to a
// writer that takes that (WriteCaptured), else plainly. Sample k of the
// stream is k+1, so a test can tell which audio a listener got.
type heldUpMic struct {
	buffers int

	mu       sync.Mutex
	captured []time.Time // when each buffer handed on was captured
	came     []time.Time // when each was handed to the loop

	written     chan struct{} // closed once every buffer was written
	writtenOnce sync.Once
	closed      chan struct{}
	closeOnce   sync.Once
}

func newHeldUpMic(buffers int) *heldUpMic {
	return &heldUpMic{buffers: buffers, written: make(chan struct{}), closed: make(chan struct{})}
}

// heldUpPCM is buffer i of a heldUpMic.
func heldUpPCM(i int) []byte {
	pcm := make([]byte, 2*heldUpFrames)
	for k := range heldUpFrames {
		binary.LittleEndian.PutUint16(pcm[2*k:], uint16(i*heldUpFrames+k+1))
	}
	return pcm
}

func (m *heldUpMic) Stream(w io.Writer) error {
	start := time.Now()
	for i := range m.buffers {
		at := start.Add(time.Duration(i) * heldUpBuffer)
		if wait := time.Until(at); wait > 0 {
			select {
			case <-time.After(wait):
			case <-m.closed:
				return errHeldUpMicClosed
			}
		}
		m.mu.Lock()
		m.captured, m.came = append(m.captured, at), append(m.came, time.Now())
		m.mu.Unlock()
		var err error
		if stamped, ok := w.(interface {
			WriteCaptured(p []byte, captured time.Time) (int, error)
		}); ok {
			_, err = stamped.WriteCaptured(heldUpPCM(i), at)
		} else {
			_, err = w.Write(heldUpPCM(i))
		}
		if err != nil {
			return err
		}
	}
	m.writtenOnce.Do(func() { close(m.written) })
	<-m.closed
	return errHeldUpMicClosed
}

func (m *heldUpMic) Start() error  { return nil }
func (m *heldUpMic) Open() error   { return nil }
func (m *heldUpMic) Reopen() error { return nil }

func (m *heldUpMic) Close() error {
	m.closeOnce.Do(func() { close(m.closed) })
	return nil
}

// times is when each buffer was captured and when it was handed on.
func (m *heldUpMic) times() (captured, came []time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.captured), slices.Clone(m.came)
}

// holdTheFirstWrite makes the light's read hold the mic loop's write of its
// first buffer up for heldUpHold, while the device captures three more.
func holdTheFirstWrite(capture *captureGate) {
	var hold sync.Once
	capture.checkLight = func() { hold.Do(func() { time.Sleep(heldUpHold) }) }
}

// startHeldUpMicLoop runs the mic loop as main does (startMicMonitoring,
// through the capture device) behind capture on mic, with downstream as its
// live transcription and tap as the voice's room audio. It waits until the
// loop has written every buffer of mic, and checks that the hold of the first
// write (holdTheFirstWrite) held the others up: they came back to back, the
// last less than a buffer's length after its capture.
func startHeldUpMicLoop(t *testing.T, capture *captureGate, mic *heldUpMic, downstream interface {
	io.Writer
	Finalize() error
}, tap io.Writer) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	var loops sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		if !joinMicLoops(&loops, testWait) {
			t.Error("mic loop not joined after the test")
		}
	})
	streamer := orderedMic{micStreamer: mic, device: newCaptureDevice(capture.IsPaused)}
	startMicMonitoring(ctx, &loops, capture, streamer, audio.NewRecorder(t.TempDir()), downstream, tap, func(time.Duration) {}, nopLogf, nil)
	select {
	case <-mic.written:
	case <-time.After(testWait):
		t.Fatal("the mic loop did not write every buffer of the microphone")
	}
	captured, came := mic.times()
	last := len(came) - 1
	if spread := came[last].Sub(came[1]); spread > heldUpBuffer/2 {
		t.Fatalf("control: the buffers held up came %v apart, not back to back", spread)
	}
	if late := came[last].Sub(captured[last]); late < 0 || late >= heldUpBuffer {
		t.Fatalf("control: the last buffer held up came %v after its capture, want under a buffer's length", late)
	}
}

// TestTheLiveTranscriptionTimesEachBufferHeldUpByItsCapture fails if the mic
// loop gives the live transcription, which times each word by it
// (transcribe.ResilientClient.CapturedAt), anything but each buffer's capture
// time: after a hold, the buffers that waited in the device are read back to
// back, and stamped by their reads they all seemed captured at about the
// same time, so a word in an earlier one was timed late by up to a buffer for
// each one read after it.
func TestTheLiveTranscriptionTimesEachBufferHeldUpByItsCapture(t *testing.T) {
	runParallel(t)
	rc := transcribe.NewResilientClient(t.Context(), nil, transcribe.ResilientConfig{SampleRate: 16000}, nil, nil)
	capture := newCaptureGate(nil, nil, nil)
	holdTheFirstWrite(capture)
	mic := newHeldUpMic(4)
	startHeldUpMicLoop(t, capture, mic, rc, nil)
	captured, came := mic.times()
	var got, want, read []string
	for i := range captured {
		// The middle of buffer i: half a buffer before its last frame.
		mid := time.Duration(i)*heldUpBuffer + heldUpBuffer/2
		at, _, ok := rc.CapturedAt(mid)
		if !ok {
			t.Fatalf("the live transcription cannot time the middle of buffer %d", i)
		}
		got = append(got, at.Sub(captured[0]).String())
		want = append(want, captured[i].Add(-heldUpBuffer/2).Sub(captured[0]).String())
		read = append(read, came[i].Sub(captured[0]).String())
	}
	if !slices.Equal(got, want) {
		t.Errorf("the live transcription times the middle of each buffer at %v from the first buffer's capture, want %v, its capture less half a buffer; the buffers were read at %v", got, want, read)
	}
}

// TestTheVoiceHearsFromTheWakeWordAfterAHold fails if the voice does not get
// all of the room's audio from the wake word on, or gets any from before it,
// when the wake word is near the end of a buffer held up in the device
// behind another, and a third held up behind it: the real mic loop, capture
// gate, live transcription (on a test Deepgram) and tap, and the voice's
// loop, which starts the replay at the wake word's capture time as the live
// transcription gives it. Stamped by their reads, the buffers read back to
// back after the hold overlapped in time, the replay started in the newest,
// and the voice lost the 250 ms after the wake word (INFRA-9984).
func TestTheVoiceHearsFromTheWakeWordAfterAHold(t *testing.T) {
	runParallel(t)
	capture := newCaptureGate(nil, nil, nil)
	holdTheFirstWrite(capture)
	rig := startHearingRig(t, capture)

	// Buffer 0 is on time; the light's read holds its write up while
	// buffers 1 to 3 wait in the device. "Wispr" starts 230 ms into buffer
	// 2, held up behind buffer 1, with buffer 3 held up behind it.
	mic := newHeldUpMic(4)
	startHeldUpMicLoop(t, capture, mic, rig.rc, rig.tap)
	wake := 2*heldUpFrames + 230*16000/1000 // the wake word's first sample in the microphone's stream
	got := rig.hearFromWake(t, wake, 4*heldUpFrames)

	var want []int16
	for k := wake; k < 4*heldUpFrames; k++ {
		want = append(want, int16(k+1))
	}
	if !slices.Equal(got, want) {
		lost, before := heardFrom(got, wake, 4*heldUpFrames)
		t.Errorf("the voice heard %d samples, from the stream's sample %d: %v of the audio from the wake word on lost, and %v from before it; want the %d from sample %d (%v)",
			len(got), firstOr(got)-1, samplesTime(lost), samplesTime(before), len(want), wake, samplesTime(len(want)))
	}
}

// TestTheVoiceHearsFromTheWakeWordAfterAHoldOfTheMicrophone fails if, with the
// unit's own microphone code (audio.Mic, which times each buffer by its
// capture) in front of the mic loop, the voice loses more than a few ms of
// the room's audio from the wake word on, or gets any from before it, after
// a hold of the mic loop's write: whether the capture stream counts each
// frame as it comes or only whole 250 ms periods, as ALSA's rate converter
// does. The rest is TestTheVoiceHearsFromTheWakeWordAfterAHold's: the real
// mic loop, capture gate, live transcription and tap, and the voice's loop.
// Timed by the stream's count alone, a buffer held up on a stream that counts
// whole periods seemed captured as late as its read, up to a period late: its
// time overlapped the next buffer's, and the voice lost up to 205 ms after
// the wake word.
func TestTheVoiceHearsFromTheWakeWordAfterAHoldOfTheMicrophone(t *testing.T) {
	const (
		buffers = 5
		few     = 5 * time.Millisecond
	)
	for _, c := range []struct {
		hold       time.Duration
		buffer, at int // the wake word starts at ms of buffer
	}{
		{300 * time.Millisecond, 1, 220}, // in the one buffer held up, near its end
		{450 * time.Millisecond, 1, 100},
		{700 * time.Millisecond, 2, 100}, // in the second of two held up
	} {
		for _, count := range []struct {
			name string
			step int
		}{{"each frame", 1}, {"whole periods", heldUpFrames}} {
			t.Run(fmt.Sprintf("held %v, the wake word %d ms into buffer %d, a stream that counts %s", c.hold, c.at, c.buffer, count.name), func(t *testing.T) {
				device := audiotest.NewCapture(16000, count.step, buffers*heldUpFrames)
				device.Use(t) // before the mic: its end restores the devices after the mic closes
				capture := newCaptureGate(nil, nil, nil)
				var hold sync.Once
				capture.checkLight = func() { hold.Do(func() { time.Sleep(c.hold) }) }
				rig := startHearingRig(t, capture)
				mic, err := audio.NewMic("", 16000, heldUpFrames)
				if err != nil {
					t.Fatal(err)
				}
				if err := mic.Start(); err != nil {
					t.Fatal(err)
				}
				ctx, stop := context.WithCancel(t.Context())
				var loops sync.WaitGroup
				t.Cleanup(func() {
					stop()
					_ = mic.Close()
					if !joinMicLoops(&loops, testWait) {
						t.Error("mic loop not joined after the test")
					}
				})
				startMicMonitoring(ctx, &loops, capture, orderedMic{micStreamer: mic, device: newCaptureDevice(capture.IsPaused)}, audio.NewRecorder(t.TempDir()), rig.rc, rig.tap, func(time.Duration) {}, nopLogf, nil)

				wake := c.buffer*heldUpFrames + c.at*16000/1000 // the wake word's first sample in the microphone's stream
				lost, before := heardFrom(rig.hearFromWake(t, wake, buffers*heldUpFrames), wake, buffers*heldUpFrames)
				t.Logf("the voice lost %v of the audio from the wake word on, and got %v from before it", samplesTime(lost), samplesTime(before))
				if samplesTime(lost) > few || before > 0 {
					t.Errorf("the voice lost %v of the audio from the wake word on, want at most %v, and got %v from before it, want none", samplesTime(lost), few, samplesTime(before))
				}
			})
		}
	}
}

// hearingRig is the voice's loop, with a hearingVoice, and the voice's tap,
// and the live transcription on a test Deepgram, wired behind a capture gate
// as main wires them (startVoice, newLiveTranscription).
type hearingRig struct {
	rc     *transcribe.ResilientClient
	socket *listenedConn
	tap    *voice.Tap
	heard  hearingVoice
}

func startHearingRig(t *testing.T, capture *captureGate) hearingRig {
	t.Helper()
	peer, host := startListeningDeepgram(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	tap := voice.NewTap()
	output := audio.NewOutput(audio.OutputConfig{Open: noSpeaker})
	t.Cleanup(func() { _ = output.Close() })
	heard := hearingVoice{opened: make(chan *hearingConversation, 4)}
	var link voiceLink
	wireVoiceToCapture(capture, &link)
	if err := startVoice(&voiceDeps{
		output: output, tap: tap, link: &link,
		live:    func() (voice.Voice, error) { return heard, nil },
		enabled: func() bool { return true }, wakePhrases: []string{"Wispr"},
		session: func() string { return "meeting" },
		mark:    func() (string, uint64) { return "meeting", 1 },
		red:     func() bool { return true }, notify: func(string, string) {},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(link.Close)
	rc := newLiveTranscription(ctx, fixedKey("test-key"),
		&interfaces.ClientOptions{Host: host},
		constOpts(&interfaces.LiveTranscriptionOptions{Model: "nova-3", Language: "en-US", Encoding: "linear16", SampleRate: 16000, Channels: 1}),
		transcribe.ResilientConfig{SampleRate: 16000, InitialReconnectDelay: 20 * time.Millisecond, MaxReconnectBackoff: 50 * time.Millisecond},
		transcriptCallback{voice: &link, stamp: capture.voiceStamp}, newWarningsRegistry(), nil, nopLogf)
	t.Cleanup(func() { _ = rc.Close() })
	waitUntil(t, "a socket", func() bool { return rc.IsConnected() && peer.latest() != nil })
	return hearingRig{rc: rc, socket: peer.latest(), tap: tap, heard: heard}
}

// hearFromWake waits until the test Deepgram has the microphone's stream up
// to its sample end, gives the voice's loop Deepgram's final of a wake phrase
// said from the stream's sample wake to end, and returns the room audio the
// voice it wakes gets.
func (r hearingRig) hearFromWake(t *testing.T, wake, end int) []int16 {
	t.Helper()
	waitUntil(t, "the stream at the socket", func() bool { return r.socket.streamSeconds() >= samplesTime(end).Seconds() })
	at, ok := r.socket.heardAt(uint16(wake + 1))
	if !ok {
		t.Fatal("control: the socket did not get the wake word's audio")
	}
	from := int(math.Round(at * 16000)) // the wake word's first sample in the socket's stream
	if err := r.socket.conn.WriteMessage(websocket.TextMessage, finalOf("Wispr, what is new?", from, from+end-wake)); err != nil {
		t.Fatalf("send the wake's result: %v", err)
	}
	var c *hearingConversation
	select {
	case c = <-r.heard.opened:
	case <-time.After(testWait):
		t.Fatal("control: the wake opened no conversation of the voice")
	}
	waitUntil(t, "the replay at the voice", func() bool { return len(c.samples()) > 0 })
	time.Sleep(200 * time.Millisecond) // anything more the replay would bring
	return c.samples()
}

// heardFrom is how many of the stream's samples from wake to end are not in
// got (lost), and how many of got are from before wake (before).
func heardFrom(got []int16, wake, end int) (lost, before int) {
	kept := map[int16]bool{}
	for _, s := range got {
		if int(s) <= wake {
			before++
		}
		kept[s] = true
	}
	for k := wake; k < end; k++ {
		if !kept[int16(k+1)] {
			lost++
		}
	}
	return lost, before
}

// samplesTime is how long n samples at 16 kHz last.
func samplesTime(n int) time.Duration { return time.Duration(n) * time.Second / 16000 }

// firstOr is s's first sample, or 0 when it has none.
func firstOr(s []int16) int {
	if len(s) == 0 {
		return 0
	}
	return int(s[0])
}

// hearingVoice is a voice whose conversations keep the room audio the voice's
// loop gives them.
type hearingVoice struct{ opened chan *hearingConversation }

func (hearingVoice) Engine() string     { return config.VoiceEngineGPTLive }
func (hearingVoice) KeepsSession() bool { return true }

func (v hearingVoice) Open(_ context.Context, s *voice.Start) (voice.Conversation, error) {
	c := &hearingConversation{events: make(chan voice.TalkEvent, 8)}
	go func() {
		for f := range s.Audio {
			c.mu.Lock()
			c.heard = append(c.heard, f.PCM...)
			c.mu.Unlock()
		}
	}()
	v.opened <- c
	return c, nil
}

// hearingConversation keeps the room audio its session gets, and says nothing.
type hearingConversation struct {
	events chan voice.TalkEvent

	mu     sync.Mutex
	heard  []int16
	closed bool
}

func (c *hearingConversation) samples() []int16 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.heard)
}

func (*hearingConversation) Mute(bool) error                                    { return nil }
func (*hearingConversation) Context(context.Context, string) error              { return nil }
func (*hearingConversation) Answer(context.Context, string, tools.Result) error { return nil }
func (*hearingConversation) HoldAudio(bool)                                     {}
func (c *hearingConversation) Events() <-chan voice.TalkEvent                   { return c.events }
func (*hearingConversation) Pending() int                                       { return 0 }
func (*hearingConversation) Saved() []voice.SeedTurn                            { return nil }

func (c *hearingConversation) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		close(c.events)
	}
	return nil
}
