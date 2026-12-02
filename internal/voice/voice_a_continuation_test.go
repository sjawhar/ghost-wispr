package voice_test

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tts"
)

// heldEngine synthesises 20 ms of audio for each text; its first text waits
// until release closes, as a slow synthesis does, and entered closes once it
// began.
type heldEngine struct {
	entered chan struct{}
	release <-chan struct{}
	once    sync.Once
}

func (*heldEngine) Name() string { return "held" }
func (*heldEngine) Format() audio.AudioFormat {
	return audio.AudioFormat{SampleRate: 24000, Channels: 1, Encoding: audio.EncodingPCM16}
}

func (e *heldEngine) Stream(ctx context.Context, _ string, emit func([]byte) error) error {
	first := false
	e.once.Do(func() { first = true; close(e.entered) })
	if first {
		select {
		case <-e.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	pcm := make([]byte, 960)
	for i := 0; i < len(pcm); i += 2 {
		pcm[i], pcm[i+1] = 0x20, 0x03
	}
	return emit(pcm)
}

// countingStream is a playback stream that takes each write in 10 ms, and
// counts them.
type countingStream struct{ writes atomic.Int64 }

func (s *countingStream) Write([]int16) error {
	time.Sleep(10 * time.Millisecond)
	s.writes.Add(1)
	return nil
}
func (*countingStream) Drop() (int, error) { return 0, nil }
func (*countingStream) Close() error       { return nil }

// factConcierge answers each turn with one fact, and works on until its
// context ends, as a model that goes on does; asks has each turn, says
// each Say's result.
type factConcierge struct {
	asks    chan string
	says    chan error
	answers chan voice.PendingAnswer
}

func (*factConcierge) Heard(context.Context, *voice.Exchange, string)          {}
func (c *factConcierge) Answers() <-chan voice.PendingAnswer                   { return c.answers }
func (*factConcierge) QuestionsAsked() uint64                                  { return 0 }
func (*factConcierge) NeverMind(context.Context, string, uint64) (bool, error) { return false, nil }
func (*factConcierge) Spoken(context.Context, string) error                    { return nil }
func (*factConcierge) Dropped(context.Context, string) error                   { return nil }
func (*factConcierge) Holds(context.Context, string) bool                      { return true }
func (c *factConcierge) Answer(ctx context.Context, _ *voice.Exchange, turn string, say voice.SayFunc) error {
	c.asks <- turn
	err := say(ctx, "The release is ready.", voice.Fact)
	c.says <- err
	if err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

// capturedFinal is a final result of text, its words captured from captured
// on, at start on the socket.
func capturedFinal(text string, captured time.Time, start float64) *voice.Transcript {
	now := monoclock.Now()
	tr := &voice.Transcript{Text: text, IsFinal: true, SpeechFinal: true, GateOpen: true, At: now.Wall, Mono: now.Mono, From: captured, FromExact: true}
	for i, word := range strings.Fields(text) {
		at := start + 0.2*float64(i)
		tr.Words = append(tr.Words, voice.Word{Text: word, Start: at, End: at + 0.15, At: captured.Add(time.Duration(i) * 200 * time.Millisecond)})
	}
	return tr
}

func within[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(3 * time.Second):
		t.Fatalf("no %s", what)
		var zero T
		return zero
	}
}

// TestARequestGoesOnUntilVoiceAsFirstFactPlays (real voice A over a real
// audio.Output, no device) fails if a request that goes on after voice A
// queued the answer's first fact, before any of its audio played (the
// speaker's stream is still opening), is dropped: the continuation closes
// when the fact's first frame plays (audio.Playback.Played), not when it is
// queued (Sol's second review of #225, finding 1). The controls: while the
// fact is still synthesised the request joins, and once its audio played it
// does not.
func TestARequestGoesOnUntilVoiceAsFirstFactPlays(t *testing.T) {
	for _, stage := range []string{"control: while the fact is synthesised", "the fact queued, before its audio plays", "control: the fact's audio played"} {
		t.Run(stage, func(t *testing.T) {
			synthesised, played := stage != "control: while the fact is synthesised", stage == "control: the fact's audio played"
			streamGate, synthGate := make(chan struct{}), make(chan struct{})
			openStream, releaseSynth := sync.OnceFunc(func() { close(streamGate) }), sync.OnceFunc(func() { close(synthGate) })
			engine := &heldEngine{entered: make(chan struct{}), release: synthGate}
			stream := &countingStream{}
			opening := make(chan struct{}, 1)
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				select {
				case opening <- struct{}{}:
				default:
				}
				<-streamGate
				return stream, 24000, nil
			}})
			var sup *voice.Supervisor
			t.Cleanup(func() {
				openStream()
				releaseSynth()
				if sup != nil {
					sup.Close()
				}
				if err := out.Close(); err != nil {
					t.Errorf("Output.Close: %v", err)
				}
			})
			started := make(chan struct{}, 4)
			var starts atomic.Int64
			out.OnSpeech(func(e audio.SpeechEvent) {
				if e.Input == audio.InputVoice && e.Started {
					starts.Add(1)
					select {
					case started <- struct{}{}:
					default:
					}
				}
			})
			c := &factConcierge{asks: make(chan string, 8), says: make(chan error, 8), answers: make(chan voice.PendingAnswer)}
			v := tts.New(engine)
			sup = voice.NewSupervisor(&voice.SupervisorConfig{
				Voice: func() (voice.Voice, error) { return v, nil }, Concierge: c,
				Speaker: voice.SpeakerOf(out), WakePhrases: []string{"Wispr"},
				Session: func() string { return "meeting-1" }, Red: func() bool { return true },
				TurnWait: time.Minute, FollowUpWait: time.Minute,
				Logf: t.Logf,
			})
			captured := time.Now().Add(-10 * time.Second)
			sup.OnTranscript(capturedFinal("Wispr, check the release.", captured, 10))
			if got := within(t, "the first turn", c.asks); got != "check the release." {
				t.Fatalf("first turn %q", got)
			}
			within(t, "the fact's synthesis", engine.entered)
			if synthesised {
				releaseSynth()
				if err := within(t, "the fact queued", c.says); err != nil {
					t.Fatal(err)
				}
			}
			if played {
				openStream()
				within(t, "the voice's speech start", started)
			} else {
				within(t, "the stream held opening", opening)
				if got := stream.writes.Load(); got != 0 {
					t.Fatalf("control: %d writes reached the held stream", got)
				}
				if got := starts.Load(); got != 0 {
					t.Fatalf("control: the voice's speech started %d times before the stream opened", got)
				}
			}
			sup.OnTranscript(capturedFinal("Then ask the agent for its result.", captured.Add(2*time.Second), 20))
			if played {
				select {
				case got := <-c.asks:
					t.Fatalf("a final after the fact's audio played was joined: %q", got)
				case <-time.After(300 * time.Millisecond):
				}
				return
			}
			if got, want := within(t, "the joined turn", c.asks), "check the release. Then ask the agent for its result."; got != want {
				t.Fatalf("joined turn %q, want %q", got, want)
			}
		})
	}
}
