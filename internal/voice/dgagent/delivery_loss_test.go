package dgagent

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// lossDevice plays each frame at the voice rate and gives no account, so
// nothing settles while it plays. Once armed, its next Drop reports that it
// gave back far more than the Output keeps: the Output loses the audio past
// its history, and each playback with unsettled samples there ends with
// ErrDeviceLost (#274's Output.lose).
type lossDevice struct{ armed atomic.Bool }

func (*lossDevice) Write(frame []int16) error {
	time.Sleep(time.Duration(len(frame)) * time.Second / OutputRate)
	return nil
}

func (d *lossDevice) Drop() (int, error) {
	if d.armed.Swap(false) {
		return 1 << 20, nil
	}
	return 0, nil
}

func (*lossDevice) Close() error { return nil }

// genErr is how pb's generation ended: nil while it runs.
func genErr(pb *audio.Playback) error {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := pb.WaitSettled(ctx, math.MaxInt64); !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// TestAPlainHoldIsNotCreditedWithADeviceLoss fails if a plain hold, held
// after it judged its speeches and before its own cut (pauseCutting), is
// credited with audio the device lost there: a take-back of another input's
// audio larger than the Output's history ends the reply's Playback with
// ErrDeviceLost, so the hold's CancelPlaybacks does not end it, and the reply
// must be unknown and not in Saved. The loss's settle watch is held until the
// hold's cut has returned, so the hold's attribution is what decides. The
// control, with no loss, is held.
func TestAPlainHoldIsNotCreditedWithADeviceLoss(t *testing.T) {
	const total = OutputRate * 3
	for _, loss := range []bool{false, true} {
		name := "control: the hold's own cut"
		if loss {
			name = "a device loss before the hold's cut"
		}
		t.Run(name, func(t *testing.T) {
			d := &lossDevice{}
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return d, OutputRate, nil }})
			t.Cleanup(func() { _ = out.Close() })
			o := openWith(t, Config{}, voice.Start{SessionID: "device-loss", Out: out})
			l := newTalkLog(t, o)
			s := o.conv.(*session)
			cutting, settled := pausePair(t, s)
			const words = "A reply whose audio the device loses."
			o.conn.ConversationText("assistant", words)
			o.conn.Audio(pcm16(samplePattern(0x3301, total)...))
			o.conn.AgentAudioDone()
			l.barrier()
			l.until("the reply to start", func() bool { return l.count(voice.SpeechStarted) > 0 })
			s.mu.Lock()
			pb := s.speeches[0].pb
			s.mu.Unlock()
			// A second of it played, more than the Output's history, so a
			// loss covers samples of it, none of which settled (no account).
			// The Output holds about 200 ms ahead, so the player waits in a
			// write of the rest: the hold's stop ends that write, and the
			// decision after it (playFailed) starts the settle watch the
			// loss wakes.
			eventually(t, "a second of the reply at the device", func() bool {
				_, played, _ := pb.SpeechProgress()
				return played >= time.Second
			})
			if _, played, ended := pb.SpeechProgress(); ended || played > 2*time.Second {
				t.Fatalf("fixture: the reply played %s (ended %v) before the hold, want most of it left", played, ended)
			}
			held := make(chan struct{})
			go func() { s.HoldAudio(true); close(held) }()
			cutting.wait(t, "the hold between judging its speeches and its cut")
			if loss {
				chime := out.Begin(audio.InputChime, "loss-chime")
				for pcm := pcm16(samplePattern(0x0701, OutputRate/5)...); len(pcm) > 0; pcm = pcm[min(speechFrame, len(pcm)):] {
					if err := chime.Write(t.Context(), pcm[:min(speechFrame, len(pcm))], speechFormat); err != nil {
						t.Fatal(err)
					}
				}
				eventually(t, "the chime at the device", func() bool {
					_, played, _ := chime.SpeechProgress()
					return played > 0
				})
				d.armed.Store(true)
				out.CancelPlaybacks(chime)
				eventually(t, "the device to lose the reply's audio", func() bool { return errors.Is(genErr(pb), audio.ErrDeviceLost) })
				settled.wait(t, "the loss's settle watch")
			}
			cutting.release()
			select {
			case <-held:
			case <-time.After(testWait):
				t.Fatal("the plain hold did not return")
			}
			settled.release()
			want := voice.OutcomeHeld
			if loss {
				want = voice.OutcomeUnknown
			}
			if got := l.decided(words); got != want || savedHolds(o.conv, words) {
				t.Fatalf("the reply is %s, saved %v; want %s, not saved", outcomeName(got), savedHolds(o.conv, words), outcomeName(want))
			}
		})
	}
}
