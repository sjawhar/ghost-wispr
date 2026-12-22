package voice_test

import (
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
)

func TestQuietDuringOpenCannotPlayBeforeInstallation(t *testing.T) {
	voice.RunParallel(t)
	r := newLiveRig(t, func(r *liveRig) {
		r.installing = make(chan voice.Conversation, 1)
		r.installGate = make(chan struct{})
	})
	release := sync.OnceFunc(func() { close(r.installGate) })
	defer release()
	r.hear("Wispr, what is happening?")
	conn := r.server.Connection(t)
	conn.Start(t)
	var opening voice.Conversation
	select {
	case opening = <-r.installing:
	case <-time.After(liveWait):
		t.Fatal("conversation did not reach the installation gate")
	}
	r.quiet()
	conn.OutputAudio([]int16{1000, 1000})
	conn.InputTranscript("startup barrier")
	select {
	case event := <-opening.Events():
		if event.Kind != voice.Heard {
			t.Fatalf("opening event = %v, want transcript barrier without playback", event.Kind)
		}
	case <-time.After(liveWait):
		t.Fatal("opening socket did not process startup audio")
	}
	time.Sleep(100 * time.Millisecond)
	if got := r.voiceStarts(); got != 0 {
		t.Errorf("quiet during Open allowed %d startup speeches before installation", got)
	}
	release()
	conn.Expect(t, gptlivetest.SessionThinking)
	conn.Expect(t, gptlivetest.SessionMute)
	// The next wake releases the same session; real playback is the control.
	// Its held results are told before the unmute.
	r.hear("Wispr, anything more?")
	conn.Expect(t, gptlivetest.SessionThinking)
	conn.Expect(t, gptlivetest.SessionUnmute)
	conn.OutputAudio([]int16{2000, 2000})
	waitUntil(t, "installed session to play after the next wake", func() bool { return r.voiceStarts() == 1 })
}
