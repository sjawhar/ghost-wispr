package dgagent

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// Sol's review of PR #270 at 814f939c (round 7), ported as permanent tests.
// Each failed there: a one-byte first audio message began no reply, so the
// reply escaped the hold it began under; an Answer whose context had ended
// sent nothing but still moved the reply boundary, releasing a held reply's
// audio; and a decision read the written count between a write's return and
// its count, so a plain hold was credited with a playback it did not end.
// The third probe pauses the player at pauseReturned, which 814f939c gets
// from a two-line shim at the same place.

// playbackBarrier has the room speak, then plays a complete reply of its own,
// and waits until all of it is at the device: what was queued before it has
// played or never will.
func playbackBarrier(t *testing.T, o *opened, l *talkLog, d *sampleDevice) {
	t.Helper()
	l.through("The next question.")
	next := samplePattern(0x7701, OutputRate*3/100)
	sendSampleReply(o, []string{"text", "audio", "done"}, "The barrier reply.", next)
	eventually(t, "the barrier reply at the device", func() bool { return countPatternSamples(d.played(), 0x7701) >= len(next) })
}

// TestReviewR7FirstHalfSampleKeepsHold fails if a reply whose first audio
// message holds a single byte, half a sample, escapes the hold it began
// under: a plain hold's reply must be held and an act's unknown, and none of
// its audio may play, though the hold ends before its words and the rest of
// its audio come. The control's first message holds two bytes, one sample.
func TestReviewR7FirstHalfSampleKeepsHold(t *testing.T) {
	const words = "A reply whose first message is one byte."
	reply := samplePattern(0x3301, OutputRate*3/100)
	for _, prefix := range []int{2, 1} {
		for _, act := range []bool{false, true} {
			t.Run(fmt.Sprintf("prefix_%d/act_%v", prefix, act), func(t *testing.T) {
				o, d := openSampleOutput(t, false)
				l := newTalkLog(t, o)
				mode := o.conv.(voice.AudioHoldMode)
				mode.HoldAudioMode(true, act)
				pcm := pcm16(reply...)
				o.conn.Audio(pcm[:prefix])
				l.barrier()
				mode.HoldAudioMode(false, false)
				o.conn.ConversationText("assistant", words)
				o.conn.Audio(pcm[prefix:])
				o.conn.AgentAudioDone()
				want := held
				if act {
					want = unknown
				}
				got := l.decided(words)
				playbackBarrier(t, o, l, d)
				if n := countPatternSamples(d.played(), 0x3301); got != want || savedHolds(o.conv, words) || n != 0 {
					t.Fatalf("the reply is %s, saved %v, %d of %d samples played; want %s, not saved, none played",
						outcomeName(got), savedHolds(o.conv, words), n, len(reply), outcomeName(want))
				}
			})
		}
	}
}

// TestReviewR7CanceledAnswerKeepsReplyBoundary fails if an Answer whose
// context ended before it was called, which sends no FunctionCallResponse,
// moves the reply boundary: the rest of a reply that began during a plain
// hold, which stays dropped after the hold, must not play as a reply of its
// own. The control has no Answer.
func TestReviewR7CanceledAnswerKeepsReplyBoundary(t *testing.T) {
	original := samplePattern(0x3301, OutputRate*3/100)
	for _, cancelled := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancelled_answer_%v", cancelled), func(t *testing.T) {
			o, d := openSampleOutput(t, false, function("dispatch_read"))
			l := newTalkLog(t, o)
			pcm := pcm16(original...)
			o.conv.HoldAudio(true)
			o.conn.ConversationText("assistant", "The held reply.")
			o.conn.Audio(pcm[:len(pcm)/2])
			l.barrier()
			o.conv.HoldAudio(false)
			o.conn.FunctionCallRequest(dgagenttest.Call{ID: "fc_cancel", Name: "dispatch_read", Arguments: `{}`, ClientSide: true})
			l.until("the call", func() bool { return l.count(voice.Call) > 0 })
			if cancelled {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				if err := o.conv.Answer(ctx, "fc_cancel", tools.Result{Output: `{}`}); !errors.Is(err, context.Canceled) {
					t.Fatalf("Answer with an ended context returned %v, want context.Canceled", err)
				}
			}
			o.conn.Audio(pcm[len(pcm)/2:])
			o.conn.AgentAudioDone()
			l.barrier()
			playbackBarrier(t, o, l, d)
			if n := countPatternSamples(d.played(), 0x3301); n != 0 {
				t.Fatalf("%d samples of the held reply played", n)
			}
		})
	}
}

// TestReviewR7WrittenCountCannotMisattributeOutsideCancel fails if a
// decision made while a write has returned and its samples are not yet
// counted lets a plain hold be credited with an end it did not cause: the
// player is held there (pauseReturned) while a plain hold drops the reply,
// later words make the session decide, and a Cancel of the voice input from
// outside ends the Playback. The hold ended nothing, so the reply must be
// unknown and not in Saved. The control makes no decision in that window.
func TestReviewR7WrittenCountCannotMisattributeOutsideCancel(t *testing.T) {
	const words = "The reply whose write is not yet counted."
	for _, decision := range []bool{false, true} {
		t.Run(fmt.Sprintf("decision_before_write_count_%v", decision), func(t *testing.T) {
			o, _ := openSampleOutput(t, false)
			l := newTalkLog(t, o)
			s := o.conv.(*session)
			returned := pauseOnce(t, o, pauseReturned)
			o.conn.ConversationText("assistant", words)
			o.conn.Audio(pcm16(samplePattern(0x3301, OutputRate*6/100)...))
			o.conn.AgentAudioDone()
			returned.wait(t, "the first write's return")
			l.barrier()
			held := make(chan struct{})
			go func() { s.HoldAudio(true); close(held) }()
			eventually(t, "the hold to drop the reply", func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return s.speeches[0].dropped
			})
			if decision {
				o.conn.ConversationText("assistant", "Later words.")
				l.barrier()
			}
			s.out.Cancel(audio.InputVoice)
			returned.release()
			select {
			case <-held:
			case <-time.After(testWait):
				t.Fatal("the plain hold did not return")
			}
			if got := l.decided(words); got != unknown || savedHolds(o.conv, words) {
				st := rvReply(o, 0)
				t.Fatalf("the reply is %s, saved %v (written %d); want unknown: the hold ended no playback",
					outcomeName(got), savedHolds(o.conv, words), st.written)
			}
		})
	}
}
