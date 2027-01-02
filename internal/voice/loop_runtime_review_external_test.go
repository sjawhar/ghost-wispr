package voice_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/meeting"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

func TestClosingDuringOpenInstallsLocalAudioHold(t *testing.T) {
	voice.RunParallel(t)
	for _, action := range []string{"delete", "consent", "off"} {
		t.Run(action, func(t *testing.T) {
			server := gptlivetest.NewServer(t)
			v, err := gptlive.New(&gptlive.Config{URL: server.URL(), BackendModel: "backend", OpenBound: gptlivetest.NoOpenBound, Token: func(context.Context) (string, error) { return "access-token", nil }})
			if err != nil {
				t.Fatal(err)
			}
			delayed := &delayedInstallVoice{Voice: v, opening: make(chan voice.Conversation, 1), install: make(chan struct{}), hold: make(chan bool, 1), closing: make(chan struct{}), finish: make(chan struct{})}
			releaseInstall := sync.OnceFunc(func() { close(delayed.install) })
			releaseClose := sync.OnceFunc(func() { close(delayed.finish) })
			defer releaseInstall()
			defer releaseClose()
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				return &voice.PacedDevice{}, 48000, nil
			}})
			t.Cleanup(func() { _ = out.Close() })
			var starts atomic.Int32
			t.Cleanup(out.OnSpeech(func(event audio.SpeechEvent) {
				if event.Input == audio.InputVoice && event.Started {
					starts.Add(1)
				}
			}))
			var enabled atomic.Bool
			enabled.Store(true)
			l := voice.NewLoop(&voice.LoopConfig{
				Voice: func() (voice.Voice, error) { return delayed, nil }, Enabled: enabled.Load,
				Output: out, Tap: voice.NewTap(), Detector: transcript.New([]string{"Wispr"}),
			})
			t.Cleanup(l.Close)
			l.Apply(meeting.Started{Session: "sess-1", Seq: 1, SettledAt: time.Now()})
			l.Heard(&voice.Transcript{Text: "Wispr, what is happening?", IsFinal: true, SpeechFinal: true, GateOpen: true, At: time.Now(), Placement: placedIn("sess-1")})
			conn := server.Connection(t)
			conn.Start(t)
			opening := <-delayed.opening
			switch action {
			case "delete":
				l.SegmentsDeleted("sess-1", []meeting.Span{{To: time.Now().Add(time.Hour)}})
			case "consent":
				l.GateClosed(1)
			case "off":
				enabled.Store(false)
				l.EnabledChanged()
			}
			// Open can finish despite cancellation. Its socket's next audio is
			// queued after the close's own speaker Cancel, before installation.
			conn.OutputAudio(tone(100 * time.Millisecond))
			conn.InputTranscript("opening audio barrier")
			select {
			case event := <-opening.Events():
				if event.Kind != voice.Heard {
					t.Fatalf("startup gate emitted %v before installation", event.Kind)
				}
			case <-time.After(liveWait):
				t.Fatal("opening audio was not processed")
			}
			releaseInstall()
			select {
			case hold := <-delayed.hold:
				if !hold {
					t.Error("closing conversation was installed with its audio released")
				}
			case <-time.After(liveWait):
				t.Fatal("loop did not install the conversation's audio state")
			}
			<-delayed.closing
			releaseClose()
			conn.Expect(t, gptlivetest.SessionClose)
			conn.SessionClosed()
			select {
			case <-conn.Done():
			case <-time.After(liveWait):
				t.Fatal("closed opening conversation retained its socket")
			}
			out.FlushSpeech()
			if got := starts.Load(); got != 0 {
				t.Errorf("closing startup audio played %d speeches", got)
			}
		})
	}
}

type delayedInstallVoice struct {
	*gptlive.Voice
	opening chan voice.Conversation
	install chan struct{}
	hold    chan bool
	closing chan struct{}
	finish  chan struct{}
}

func (v *delayedInstallVoice) Open(ctx context.Context, start *voice.Start) (voice.Conversation, error) {
	c, err := v.Voice.Open(context.WithoutCancel(ctx), start)
	if err != nil {
		return nil, err
	}
	v.opening <- c
	<-v.install
	return delayedCloseConversation{Conversation: c, v: v}, nil
}

type delayedCloseConversation struct {
	voice.Conversation
	v *delayedInstallVoice
}

func (c delayedCloseConversation) HoldAudio(hold bool) {
	c.Conversation.HoldAudio(hold)
	c.v.hold <- hold
}

func (c delayedCloseConversation) Close() error {
	close(c.v.closing)
	<-c.v.finish
	return c.Conversation.Close()
}
