package voice_test

import (
	"context"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

type dgReadbackSpeaker struct {
	output  **audio.Output
	played  chan string
	release chan struct{}
}

func (s *dgReadbackSpeaker) Say(ctx context.Context, text string) (monoclock.Stamp, error) {
	out := *s.output
	owner := new(byte)
	ended := make(chan audio.SpeechEvent, 1)
	remove := out.OnSpeech(func(e audio.SpeechEvent) {
		if e.Input == audio.InputVoice && e.Owner == owner && !e.Started {
			ended <- e
		}
	})
	defer remove()
	p := out.Begin(audio.InputVoice, owner)
	frame := make([]byte, 4800)
	for i := 0; i < len(frame); i += 2 {
		frame[i], frame[i+1] = 0x00, 0x40
	}
	if err := p.WriteAll(ctx, frame, audio.AudioFormat{SampleRate: 24000, Channels: 1, Encoding: audio.EncodingPCM16}); err != nil {
		return monoclock.Stamp{}, err
	}
	if err := p.Drain(ctx); err != nil {
		return monoclock.Stamp{}, err
	}
	select {
	case e := <-ended:
		s.played <- text
		select {
		case <-s.release:
			return monoclock.Stamp{Wall: e.AudibleEnd, Mono: e.AudibleEndMono}, nil
		case <-ctx.Done():
			return monoclock.Stamp{}, ctx.Err()
		}
	case <-ctx.Done():
		return monoclock.Stamp{}, ctx.Err()
	}
}

func TestTheReadBackIsOurAudioAndTheAgentsIsDropped(t *testing.T) {
	store := &liveActStore{}
	writer := &liveActWriter{writes: make(chan struct{}, 1)}
	var out *audio.Output
	speaker := &dgReadbackSpeaker{output: &out, played: make(chan string, 1), release: make(chan struct{})}
	set := tools.New(&tools.Config{Store: store, Writer: writer, Speak: speaker})
	r := newDGRig(t, func(r *dgRig) { r.functions = set })
	out = r.out
	c := r.wake("write a comment on LINUX-1622")
	c.FunctionCallRequest(dgagenttest.Call{ID: "c1", Name: "comment", Arguments: `{"issue":"LINUX-1622","body":"details"}`, ClientSide: true})
	select {
	case <-speaker.played:
	case <-time.After(liveWait):
		t.Fatal("our readback did not play")
	}
	started := r.voiceStarts()
	if started == 0 {
		t.Fatal("readback produced no speaker start")
	}
	c.ConversationText("assistant", "I will write that comment.")
	c.Samples(tone(100 * time.Millisecond))
	c.AgentAudioDone()
	time.Sleep(300 * time.Millisecond)
	if r.voiceStarts() != started {
		t.Fatal("the agent's speech played during our readback")
	}
	close(speaker.release)
	r.closeGate()
	select {
	case <-writer.writes:
		t.Fatal("the pause did not cancel the write")
	default:
	}
}
