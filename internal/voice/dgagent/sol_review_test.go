package dgagent

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// Sol's three reviews of PR #270 (infra1027-reports voice-debug/s4-live,
// pr270-sol-r1.md at 2dc8d02b, -r2.md at 47ff1bcb, -r3.md at f3b9d8d1),
// ported from the probes beside them as permanent tests. Each failed at the
// commit its review names. They read the session through the rv helpers
// (sol_review_helpers_test.go), so each runs at that commit with that
// revision's answer in their place. Where the delivery contract changed what
// a probe's control expects, the test says so.

const (
	confirmed = voice.OutcomeConfirmed
	held      = voice.OutcomeHeld
	unknown   = voice.OutcomeUnknown
)

// TestReviewLateDoneKeepsActUncertainty is round 1's finding 1: words of a
// reply an act's hold cut, which come after the hold, and after the reply's
// AgentAudioDone, were reported heard and saved. They must be unknown, with
// or without the AgentAudioDone before them; the control, with no hold, has
// the same late words heard and saved.
func TestReviewLateDoneKeepsActUncertainty(t *testing.T) {
	for _, c := range []struct {
		name       string
		hold, done bool
	}{
		{"control_no_hold", false, true},
		{"control_without_audio_done", true, false},
		{"audio_done_before_late_words", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := open(t, s1Set...)
			rv := newRV(t, o)
			mode := o.conv.(voice.AudioHoldMode)
			o.conn.ConversationText("assistant", "The answer begins.")
			d := 2 * time.Second
			if !c.hold {
				d = 100 * time.Millisecond
			}
			o.conn.Audio(tone(d, 3000))
			rv.waitKind(voice.SpeechStarted)
			if c.hold {
				mode.HoldAudioMode(true, true)
				if got := rv.decided("The answer begins."); got != unknown {
					t.Fatalf("the cut reply is %s, want unknown", outcomeName(got))
				}
			}
			if c.done {
				o.conn.AgentAudioDone()
			}
			rv.barrier()
			if c.hold {
				mode.HoldAudioMode(false, false)
			}
			o.conn.ConversationText("assistant", "The withheld remainder.")
			want := unknown
			if !c.hold {
				want = confirmed
			}
			got := rv.decided("The withheld remainder.")
			if got != want || rv.saved("The withheld remainder.") != (want == confirmed) {
				t.Fatalf("the late words are %s, saved %v; want %s, saved %v",
					outcomeName(got), rv.saved("The withheld remainder."), outcomeName(want), want == confirmed)
			}
		})
	}
}

// TestReviewAnActCutDoesNotReseedTheUnheardReply is round 1's finding 2:
// the words of a reply an act's hold cut stayed in Saved, so the next
// session got them as History. The control plays the reply whole: its words
// are confirmed and the next session's History holds them.
func TestReviewAnActCutDoesNotReseedTheUnheardReply(t *testing.T) {
	const text = "The requested deployment has definitely completed."
	for _, cut := range []bool{false, true} {
		name := "control_fully_played"
		if cut {
			name = "act_cuts_reply"
		}
		t.Run(name, func(t *testing.T) {
			o := open(t, s1Set...)
			rv := newRV(t, o)
			o.conn.ConversationText("assistant", text)
			d := 60 * time.Millisecond
			if cut {
				d = 2 * time.Second
			}
			o.conn.Audio(tone(d, 3000))
			rv.waitKind(voice.SpeechStarted)
			want := confirmed
			if cut {
				o.conv.(voice.AudioHoldMode).HoldAudioMode(true, true)
				want = unknown
			} else {
				rv.waitKind(voice.SpeechEnded)
				o.conn.AgentAudioDone()
			}
			if got := rv.decided(text); got != want {
				t.Fatalf("the reply is %s, want %s", outcomeName(got), outcomeName(want))
			}
			saved := o.conv.Saved()
			next := openWith(t, Config{}, voice.Start{SessionID: "next-seed", Seed: voice.Seed{Turns: saved}})
			found := false
			for _, message := range next.settings.Agent.Context.Messages {
				found = found || strings.Contains(message.Content, text)
			}
			if found == cut {
				t.Fatalf("cut=%v, and the next session's History holds the reply: %v; Saved() = %+v", cut, found, saved)
			}
		})
	}
}

// TestReviewActHoldMarksBufferedRepliesUncertain is round 1's finding 3: an
// act's hold that cut two replies waiting at a blocked speaker marked only
// the first: the one Cancel drops every playback of the voice input. Both
// must be unknown. The control has no hold: once the speaker takes audio,
// both play whole and are confirmed.
func TestReviewActHoldMarksBufferedRepliesUncertain(t *testing.T) {
	for _, hold := range []bool{false, true} {
		name := "control_no_hold"
		if hold {
			name = "act_hold_cuts_both"
		}
		t.Run(name, func(t *testing.T) {
			o, d := openSampleOutput(t, true)
			rv := newRV(t, o)
			o.conn.ConversationText("assistant", "First buffered reply.")
			o.conn.Audio(pcm16(samplePattern(0x1101, OutputRate*3/100)...))
			waitDevice(t, d)
			o.conn.AgentAudioDone()
			rv.through("Second question.")
			o.conn.ConversationText("assistant", "Second buffered reply.")
			o.conn.Audio(pcm16(samplePattern(0x3301, OutputRate*3/100)...))
			o.conn.AgentAudioDone()
			eventually(t, "both replies to have playbacks with audio queued", func() bool {
				return rvReplies(o) == 2 && rvReply(o, 0).written > 0 && rvReply(o, 1).playback && rvReply(o, 1).written > 0
			})
			if n := len(d.played()); n != 0 {
				t.Fatalf("the blocked device took %d samples", n)
			}
			want := confirmed
			if hold {
				o.conv.(voice.AudioHoldMode).HoldAudioMode(true, true)
				want = unknown
			}
			d.openGate()
			for _, words := range []string{"First buffered reply.", "Second buffered reply."} {
				if got := rv.decided(words); got != want {
					t.Errorf("%q is %s, want %s", words, outcomeName(got), outcomeName(want))
				}
			}
		})
	}
}

// TestReviewActHoldDuringAnAudioGap is round 1's finding 4: an act's hold
// that came once the speaker had played all of a reply's audio so far, but
// before its AgentAudioDone, left it heard, though the hold dropped the rest.
// It must be unknown. The control's AgentAudioDone, and its confirmation,
// come before the hold: it stays confirmed.
func TestReviewActHoldDuringAnAudioGap(t *testing.T) {
	const text = "A complete sentence whose audio is still arriving."
	for _, completed := range []bool{true, false} {
		name := "control_completed_reply"
		if !completed {
			name = "streaming_gap_before_remaining_audio"
		}
		t.Run(name, func(t *testing.T) {
			o, d := openSampleOutput(t, false)
			rv := newRV(t, o)
			o.conn.ConversationText("assistant", text)
			o.conn.Audio(pcm16(samplePattern(0x1101, OutputRate/10)...))
			rv.waitKind(voice.SpeechStarted)
			rv.waitKind(voice.SpeechEnded)
			if completed {
				o.conn.AgentAudioDone()
				if got := rv.decided(text); got != confirmed {
					t.Fatalf("the completed reply is %s before the hold, want confirmed", outcomeName(got))
				}
			}
			o.conv.(voice.AudioHoldMode).HoldAudioMode(true, true)
			if !completed {
				o.conn.Audio(pcm16(samplePattern(0x3301, OutputRate/5)...))
				o.conn.AgentAudioDone()
			}
			rv.through("Review event barrier.")
			want := confirmed
			if !completed {
				want = unknown
			}
			if got := rv.decided(text); got != want {
				t.Fatalf("the reply is %s, want %s", outcomeName(got), outcomeName(want))
			}
			if n := countPatternSamples(d.played(), 0x3301); n != 0 {
				t.Fatalf("%d samples of the reply's rest played during the hold", n)
			}
		})
	}
}

// TestReviewQueuedAudioDoneBeforeItsFirstWords is round 2's finding: a reply
// whose audio waited in the session's queue, with no playback and no words
// yet, after its AgentAudioDone, was not marked when an act's hold dropped
// its audio; its first words after the hold were heard and saved. They must
// be unknown and none of its audio may play. The control has no hold: the
// reply plays whole, and its words are confirmed and saved.
func TestReviewQueuedAudioDoneBeforeItsFirstWords(t *testing.T) {
	const words = "The second answer was never played."
	reply := samplePattern(0x3301, OutputRate*6/100)
	for _, cut := range []bool{false, true} {
		name := "control_no_hold"
		if cut {
			name = "act_hold_before_first_transcript"
		}
		t.Run(name, func(t *testing.T) {
			o, d := openSampleOutput(t, true)
			rv := newRV(t, o)
			o.conn.ConversationText("assistant", "First blocking reply.")
			o.conn.Audio(pcm16(samplePattern(0x1101, OutputRate*2)...))
			waitDevice(t, d)
			o.conn.AgentAudioDone()
			rv.through("And the next question?")
			o.conn.Audio(pcm16(reply...))
			o.conn.AgentAudioDone()
			rv.barrier()
			if st := rvReply(o, 1); rvReplies(o) != 2 || st.playback || st.words || !st.sealed || !st.last {
				t.Fatalf("fixture: the second reply is %+v, want it the last, sealed, no playback and no words yet", st)
			}
			if cut {
				mode := o.conv.(voice.AudioHoldMode)
				mode.HoldAudioMode(true, true)
				mode.HoldAudioMode(false, false)
			}
			o.conn.ConversationText("assistant", words)
			d.openGate()
			want := confirmed
			if cut {
				want = unknown
			} else {
				eventually(t, "the reply at the device", func() bool { return countPatternSamples(d.played(), 0x3301) == len(reply) })
			}
			if got := rv.decided(words); got != want || rv.saved(words) != !cut {
				t.Fatalf("the words are %s, saved %v; want %s, saved %v", outcomeName(got), rv.saved(words), outcomeName(want), !cut)
			}
			if cut {
				rv.through("Barrier.")
				next := samplePattern(0x7701, OutputRate/10)
				sendSampleReply(o, []string{"text", "audio", "done"}, "The next reply.", next)
				eventually(t, "the next reply at the device", func() bool { return countPatternSamples(d.played(), 0x7701) >= len(next) })
				if n := countPatternSamples(d.played(), 0x3301); n != 0 {
					t.Fatalf("%d samples of the dropped reply played", n)
				}
			}
		})
	}
}

// TestReviewR3ActHoldBetweenDequeueAndPlayback is round 3's finding 1: the
// player took a reply's audio from the queue, and before it began the
// reply's Playback an act's hold came: the reply was in no queue, had no
// playback and no words, and its later words were heard and saved though
// none of its audio played. They must be unknown. The control has no hold:
// the reply plays whole, confirmed and saved.
func TestReviewR3ActHoldBetweenDequeueAndPlayback(t *testing.T) {
	const words = "This dequeued reply was not heard."
	for _, hold := range []bool{false, true} {
		name := "control_no_hold"
		if hold {
			name = "act_hold_after_dequeue"
		}
		t.Run(name, func(t *testing.T) {
			o, d := openSampleOutput(t, false)
			pause := rvPauseTaken(t, o)
			rv := newRV(t, o)
			reply := samplePattern(0x3301, OutputRate*6/100)
			o.conn.Audio(pcm16(reply...))
			id := pause.wait(t)
			o.conn.AgentAudioDone()
			rv.barrier()
			if st := rvReply(o, 0); st.id != id || st.queued || st.playback || st.words || !st.sealed || !st.last {
				t.Fatalf("fixture: the reply is %+v, want it taken from the queue, sealed, the last, no playback and no words", st)
			}
			if hold {
				mode := o.conv.(voice.AudioHoldMode)
				mode.HoldAudioMode(true, true)
				mode.HoldAudioMode(false, false)
			}
			o.conn.ConversationText("assistant", words)
			rv.waitKind(voice.Said)
			pause.release()
			want := confirmed
			if hold {
				want = unknown
				rv.through("Next question.")
				next := samplePattern(0x7701, OutputRate/10)
				sendSampleReply(o, []string{"text", "audio", "done"}, "Next reply.", next)
				eventually(t, "the next reply at the device", func() bool { return countPatternSamples(d.played(), 0x7701) >= len(next) })
			} else {
				eventually(t, "the reply at the device", func() bool { return countPatternSamples(d.played(), 0x3301) == len(reply) })
			}
			n := countPatternSamples(d.played(), 0x3301)
			if got := rv.decided(words); got != want || rv.saved(words) != !hold || hold && n != 0 {
				t.Fatalf("hold %v: %d samples played, the words are %s, saved %v; want %s", hold, n, outcomeName(got), rv.saved(words), outcomeName(want))
			}
		})
	}
}

// TestReviewR3AnsweredHoldThenRoomInterrupt is round 3's finding 2: a reply
// played, with no AgentAudioDone; a call's answer went to Deepgram; an act's
// hold began and the room spoke over the reply; its late words, after the
// hold, were heard and saved. They must be unknown. Sol's control, the
// room's cut alone, expected them heard: on the delivery contract a reply
// the room cuts before its AgentAudioDone is unknown as a whole (decision 8),
// so that case wants them unknown too, and the control that can show them
// heard is the reply sealed before the answer, neither held nor cut.
func TestReviewR3AnsweredHoldThenRoomInterrupt(t *testing.T) {
	const before = "The reply awaiting its completion message."
	const after = "Late words of the interrupted reply."
	for _, c := range []struct {
		name            string
		done, hold, cut bool
	}{
		{"control_done_before_answer_no_cut", true, false, false},
		{"room_cut_without_act", false, false, true},
		{"answered_hold_then_room_cut", false, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			o, d := openSampleOutput(t, false, function("dispatch_read"))
			rv := newRV(t, o)
			o.conn.ConversationText("assistant", before)
			o.conn.Audio(pcm16(samplePattern(0x1101, OutputRate/10)...))
			rv.waitKind(voice.SpeechEnded)
			if c.done {
				o.conn.AgentAudioDone()
				if got := rv.decided(before); got != confirmed {
					t.Fatalf("the sealed reply is %s, want confirmed", outcomeName(got))
				}
			}
			rv.barrier()
			rv.answer("before-act-and-room-cut")
			mode := o.conv.(voice.AudioHoldMode)
			if c.hold {
				mode.HoldAudioMode(true, true)
			}
			if c.cut {
				o.conn.UserStartedSpeaking()
				rv.barrier()
				cut, answerNext := rvSession(o)
				if st := rvReply(o, 0); !st.current || st.sealed || !cut || !answerNext {
					t.Fatalf("fixture: the reply is %+v, cut %v, answer next %v; want the answered, unsealed, room-cut reply", st, cut, answerNext)
				}
			}
			if c.hold {
				mode.HoldAudioMode(false, false)
			}
			if !c.cut {
				if got := rv.decided(before); got != confirmed || !rv.saved(before) {
					t.Fatalf("control: the reply is %s, saved %v; want confirmed and saved", outcomeName(got), rv.saved(before))
				}
				return
			}
			o.conn.ConversationText("assistant", after)
			o.conn.Audio(pcm16(samplePattern(0x3301, OutputRate/10)...))
			o.conn.AgentAudioDone()
			rv.through("Review R3 event fence.")
			if got := rv.decided(after); got != unknown || rv.saved(after) || rv.speechOf(after) != rvReply(o, 0).id {
				t.Fatalf("the late words are %s on speech %d, saved %v; want unknown on the cut reply %d, not saved",
					outcomeName(got), rv.speechOf(after), rv.saved(after), rvReply(o, 0).id)
			}
			if got := rv.decided(before); got != unknown || rv.saved(before) {
				t.Fatalf("the cut reply's words are %s, saved %v; want unknown", outcomeName(got), rv.saved(before))
			}
			// The cut reply's AgentAudioDone came before the answer: the
			// recovery's words are its own.
			rvRecover(t, o, rv, d, true)
			if n := countPatternSamples(d.played(), 0x3301); n != 0 {
				t.Errorf("%d cut-tail samples played", n)
			}
		})
	}
}

// TestReviewR3AnsweredReplyWithoutAudioDone is round 3's probe of a call's
// answer standing in for a reply's AgentAudioDone: the reply played all it
// had, a call was answered, and an act's hold began. With no AgentAudioDone
// it never confirms (decision 8), so the hold makes it unknown; the control,
// sealed and confirmed before the answer, stays confirmed and saved.
func TestReviewR3AnsweredReplyWithoutAudioDone(t *testing.T) {
	const before = "The original reply before the tool result."
	for _, done := range []bool{true, false} {
		name := "control_AgentAudioDone_before_answer"
		if !done {
			name = "answer_without_AgentAudioDone"
		}
		t.Run(name, func(t *testing.T) {
			o, d := openSampleOutput(t, false, function("dispatch_read"))
			rv := newRV(t, o)
			o.conn.ConversationText("assistant", before)
			original := samplePattern(0x1101, OutputRate/10)
			o.conn.Audio(pcm16(original...))
			rv.waitKind(voice.SpeechEnded)
			if n := countPatternSamples(d.played(), 0x1101); n != len(original) {
				t.Fatalf("fixture played %d/%d samples", n, len(original))
			}
			if done {
				o.conn.AgentAudioDone()
				if got := rv.decided(before); got != confirmed {
					t.Fatalf("the sealed reply is %s, want confirmed", outcomeName(got))
				}
			}
			rv.barrier()
			rv.answer("before-act-hold")
			if st := rvReply(o, 0); st.sealed != done {
				t.Fatalf("fixture: the reply is %+v, want sealed %v", st, done)
			}
			mode := o.conv.(voice.AudioHoldMode)
			mode.HoldAudioMode(true, true)
			want := confirmed
			if !done {
				want = unknown
			}
			if got := rv.decided(before); got != want || rv.saved(before) != done {
				t.Errorf("the reply is %s, saved %v; want %s", outcomeName(got), rv.saved(before), outcomeName(want))
			}
			mode.HoldAudioMode(false, false)
			rvRecover(t, o, rv, d, done)
		})
	}
}

// rvRecover answers a call, as a reply of its own even when the reply before
// it had no AgentAudioDone, and checks that reply's audio plays whole as a
// speech of its own. Its words are confirmed and saved when every reply
// since the room's last turn was sealed by the answer (heard); else they may
// still be an earlier reply's words, and are unknown.
func rvRecover(t *testing.T, o *opened, rv *rvLog, d *sampleDevice, heard bool) {
	t.Helper()
	rv.answer("review_r3_recovery")
	const words = "The recovery answer plays in full."
	next := samplePattern(0x7701, OutputRate/10)
	sendSampleReply(o, []string{"text", "audio", "done"}, words, next)
	rv.waitKind(voice.SpeechEnded)
	eventually(t, "the recovery answer at the device", func() bool { return countPatternSamples(d.played(), 0x7701) >= len(next) })
	got := d.played()
	if !slices.Equal(got[len(got)-len(next):], next) || countPatternSamples(got, 0x7701) != len(next) {
		t.Fatalf("recovery audio is missing, duplicated, or reordered: %d samples", len(got))
	}
	want := unknown
	if heard {
		want = confirmed
	}
	if o := rv.decided(words); o != want || rv.saved(words) != heard {
		t.Fatalf("the recovery words are %s, saved %v; want %s", outcomeName(o), rv.saved(words), outcomeName(want))
	}
}

// rvCutPrefix checks that of the cut reply's audio, at most the one 10 ms
// frame the device had in hand played before the recovery.
func rvCutPrefix(t *testing.T, got, original, recovery []int16) {
	t.Helper()
	prefix := got[:len(got)-len(recovery)]
	if len(prefix) > OutputRate/100 || !slices.Equal(prefix, original[:len(prefix)]) {
		t.Errorf("cut audio is not the allowed in-flight prefix: %d samples before recovery", len(prefix))
	}
}

// TestReviewR3ActHoldDuringPlainHold is round 3's omitted state of an act's
// hold over a plain hold. A completed reply waiting at the blocked speaker,
// which the plain hold cuts, is held (D8), and an act's hold that begins
// later does not make it unknown: it was decided. The words that come during
// and after, which can only be its late words, take its outcome. Held words
// are not in Saved (D10); the loop gives them to the next session as held.
func TestReviewR3ActHoldDuringPlainHold(t *testing.T) {
	const before = "The plain hold cuts this answer."
	const during = "Words during the later act window."
	const after = "Words after that act window."
	for _, act := range []bool{false, true} {
		name := "control_plain_hold_only"
		if act {
			name = "act_over_plain_hold"
		}
		t.Run(name, func(t *testing.T) {
			o, d := openSampleOutput(t, true, function("dispatch_read"))
			rv := newRV(t, o)
			old := samplePattern(0x1101, OutputRate/5)
			o.conn.ConversationText("assistant", before)
			o.conn.Audio(pcm16(old...))
			waitDevice(t, d)
			o.conn.AgentAudioDone()
			rv.barrier()
			o.conv.HoldAudio(true)
			if got := rv.decided(before); got != held {
				t.Fatalf("the reply the plain hold cut is %s, want held", outcomeName(got))
			}
			if act {
				o.conv.(voice.AudioHoldMode).HoldAudioMode(true, true)
			}
			o.conn.ConversationText("assistant", during)
			rv.barrier()
			o.conv.HoldAudio(false)
			o.conn.ConversationText("assistant", after)
			rv.through("Review R3 event fence.")
			for _, words := range []string{before, during, after} {
				if got := rv.decided(words); got != held || rv.saved(words) {
					t.Errorf("%q is %s, saved %v; want held, not saved", words, outcomeName(got), rv.saved(words))
				}
			}
			d.openGate()
			rvRecover(t, o, rv, d, true)
			rvCutPrefix(t, d.played(), old, samplePattern(0x7701, OutputRate/10))
		})
	}
}

// TestReviewR3NoAgentAudioDoneConservatism is round 3's omitted state of a
// reply with no AgentAudioDone: all of its audio so far played, then an act's
// hold. It never confirms, and the hold makes it and its later words
// unknown. The control's AgentAudioDone, and its confirmation, come before
// the hold: its words during and after the hold are its late words, and
// stay confirmed (an act's hold judges what played, not when words come).
func TestReviewR3NoAgentAudioDoneConservatism(t *testing.T) {
	const before = "All samples so far have played."
	const during = "Suppressed while the act is running."
	const after = "The unfinished answer continues."
	for _, done := range []bool{true, false} {
		name := "control_done_before_hold"
		if !done {
			name = "no_AgentAudioDone"
		}
		t.Run(name, func(t *testing.T) {
			o, d := openSampleOutput(t, false, function("dispatch_read"))
			rv := newRV(t, o)
			firstAudio := samplePattern(0x1101, OutputRate/10)
			o.conn.ConversationText("assistant", before)
			o.conn.Audio(pcm16(firstAudio...))
			rv.waitKind(voice.SpeechEnded)
			if !slices.Equal(d.played(), firstAudio) {
				t.Fatal("fixture did not finish playing the first audio before the hold")
			}
			if done {
				o.conn.AgentAudioDone()
				if got := rv.decided(before); got != confirmed {
					t.Fatalf("the sealed reply is %s before the hold, want confirmed", outcomeName(got))
				}
			}
			rv.barrier()
			mode := o.conv.(voice.AudioHoldMode)
			mode.HoldAudioMode(true, true)
			o.conn.ConversationText("assistant", during)
			rv.barrier()
			mode.HoldAudioMode(false, false)
			o.conn.ConversationText("assistant", after)
			if !done {
				o.conn.Audio(pcm16(samplePattern(0x3301, OutputRate/20)...))
			}
			rv.through("Review R3 event fence.")
			want := confirmed
			if !done {
				want = unknown
			}
			for _, words := range []string{before, during, after} {
				if got := rv.decided(words); got != want || rv.saved(words) != done {
					t.Errorf("%q is %s, saved %v; want %s", words, outcomeName(got), rv.saved(words), outcomeName(want))
				}
			}
			// The room's turn (the fence) came since the reply: the
			// recovery's words are its own.
			rvRecover(t, o, rv, d, true)
			if n := countPatternSamples(d.played(), 0x3301); n != 0 {
				t.Errorf("%d samples the hold dropped played", n)
			}
		})
	}
}

// TestReviewR3TwoActHoldsInARow is round 3's omitted state of two act holds
// in a row. A completed reply, confirmed before them, stays confirmed, and
// its words during and after them too; an unfinished one, waiting at the
// blocked speaker, is unknown with its words, and no audio of the holds
// plays. The control has no holds: everything plays and is confirmed.
func TestReviewR3TwoActHoldsInARow(t *testing.T) {
	for _, completed := range []bool{true, false} {
		state := "completed_reply"
		if !completed {
			state = "unfinished_reply"
		}
		t.Run(state, func(t *testing.T) {
			for _, holds := range []bool{false, true} {
				name := "control_no_holds"
				if holds {
					name = "two_separate_act_holds"
				}
				t.Run(name, func(t *testing.T) {
					o, d := openSampleOutput(t, !completed, function("dispatch_read"))
					rv := newRV(t, o)
					const before = "The answer before both act windows."
					old := samplePattern(0x1101, OutputRate/5)
					o.conn.ConversationText("assistant", before)
					o.conn.Audio(pcm16(old...))
					if completed {
						o.conn.AgentAudioDone()
						if got := rv.decided(before); got != confirmed {
							t.Fatalf("the completed reply is %s before the holds, want confirmed", outcomeName(got))
						}
					} else {
						waitDevice(t, d)
					}
					rv.barrier()
					mode := o.conv.(voice.AudioHoldMode)
					tail := samplePattern(0x3301, OutputRate/25)
					words := []string{before}
					for epoch := 1; epoch <= 2; epoch++ {
						if holds {
							mode.HoldAudioMode(true, true)
						}
						words = append(words, fmt.Sprintf("Words during act window %d.", epoch))
						o.conn.ConversationText("assistant", words[len(words)-1])
						if !completed {
							o.conn.Audio(pcm16(tail...))
						}
						rv.barrier()
						if holds {
							mode.HoldAudioMode(false, false)
						}
						words = append(words, fmt.Sprintf("Words after act window %d.", epoch))
						o.conn.ConversationText("assistant", words[len(words)-1])
						rv.barrier()
					}
					if !completed {
						o.conn.AgentAudioDone()
					}
					d.openGate()
					want := confirmed
					if holds && !completed {
						want = unknown
					}
					for _, w := range words {
						if got := rv.decided(w); got != want || rv.saved(w) != (want == confirmed) {
							t.Errorf("%q is %s, saved %v; want %s", w, outcomeName(got), rv.saved(w), outcomeName(want))
						}
					}
					if !completed && !holds {
						eventually(t, "the control's audio at the device", func() bool { return countPatternSamples(d.played(), 0x3301) == 2*len(tail) })
					}
					// Every reply is sealed by the answer: the recovery's
					// words are its own.
					rvRecover(t, o, rv, d, true)
					got := d.played()
					switch {
					case completed:
						if want := slices.Concat(old, samplePattern(0x7701, OutputRate/10)); !slices.Equal(got, want) {
							t.Errorf("completed reply or recovery audio changed: got %d, want %d samples", len(got), len(want))
						}
					case holds:
						rvCutPrefix(t, got, old, samplePattern(0x7701, OutputRate/10))
						if countPatternSamples(got, 0x3301) != 0 {
							t.Error("audio during an act hold played after the second release")
						}
					default:
						if want := slices.Concat(old, tail, tail, samplePattern(0x7701, OutputRate/10)); !slices.Equal(got, want) {
							t.Errorf("control cannot see every sample: got %d, want %d; mismatch %d", len(got), len(want), firstMismatch(got, want))
						}
					}
				})
			}
		})
	}
}

// TestReviewR3CloseDuringActHold is round 3's omitted state of Close during
// an act's hold, with the device blocked. With the hold, the reply and its
// words are unknown before Close; without it, they are undecided until
// Close, which makes them unknown before Closed (K1: within 500 ms). Saved
// never holds them, Close returns while the device stays blocked, Closed is
// the last event and comes once, and no queued audio plays after it.
func TestReviewR3CloseDuringActHold(t *testing.T) {
	const before = "The answer that is pending at close."
	const during = "Words received just before close."
	for _, hold := range []bool{false, true} {
		name := "control_close_without_hold"
		if hold {
			name = "close_during_act_hold"
		}
		t.Run(name, func(t *testing.T) {
			o, d := openSampleOutput(t, true)
			rv := newRV(t, o)
			old := samplePattern(0x1101, OutputRate/5)
			o.conn.ConversationText("assistant", before)
			o.conn.Audio(pcm16(old...))
			waitDevice(t, d)
			mode := o.conv.(voice.AudioHoldMode)
			if hold {
				mode.HoldAudioMode(true, true)
			}
			o.conn.ConversationText("assistant", during)
			o.conn.Audio(pcm16(samplePattern(0x3301, OutputRate/25)...))
			rv.through("Review R3 event fence.")
			want := voice.Outcome(0)
			if hold {
				want = unknown
			}
			for _, words := range []string{before, during} {
				if got := rv.outcome(words); got != want || rv.saved(words) {
					t.Errorf("before Close: %q is %s, saved %v; want %s, not saved", words, outcomeName(got), rv.saved(words), outcomeName(want))
				}
			}
			closed := make(chan error, 1)
			began := time.Now()
			go func() { closed <- o.conv.Close() }()
			select {
			case err := <-closed:
				if err != nil {
					t.Fatalf("Close: %v", err)
				}
			case <-time.After(750 * time.Millisecond):
				t.Fatal("Close exceeded 500 ms plus 250 ms scheduling allowance while the device was blocked")
			}
			t.Logf("Close returned after %s with the device still blocked", time.Since(began))
			last, closedCount := rv.ended()
			if last.Kind != voice.Closed || closedCount != 1 {
				t.Fatalf("the events end with %+v, and %d Closed", last, closedCount)
			}
			for _, words := range []string{before, during} {
				if got := rv.outcome(words); got != unknown || rv.saved(words) {
					t.Errorf("after Close: %q is %s, saved %v; want unknown before Closed, not saved", words, outcomeName(got), rv.saved(words))
				}
			}
			d.openGate()
			eventually(t, "the in-flight device frame after Close", func() bool { return len(d.played()) != 0 })
			time.Sleep(350 * time.Millisecond)
			got := d.played()
			if len(got) > OutputRate/100 || !slices.Equal(got, old[:len(got)]) || countPatternSamples(got, 0x3301) != 0 {
				t.Errorf("queued audio played after Close beyond the in-flight frame: %d samples", len(got))
			}
		})
	}
}

// TestReviewR3RoomInterruptDuringActHold is round 3's omitted state of the
// room's cut during an act's hold, before the reply's AgentAudioDone. The
// reply is unknown as a whole, its words in flight and its late words too,
// with the hold or without it (decision 8; Sol's control expected the cut
// alone to keep them heard). No audio in flight plays, and a real room turn
// recovers: the next reply plays whole, confirmed and saved.
func TestReviewR3RoomInterruptDuringActHold(t *testing.T) {
	const before = "The reply the room will interrupt."
	const during = "Words in flight while the room interrupts."
	const after = "Late words after the hold but before audio done."
	for _, hold := range []bool{false, true} {
		name := "room_interrupt_without_hold"
		if hold {
			name = "room_interrupt_during_act_hold"
		}
		t.Run(name, func(t *testing.T) {
			o, d := openSampleOutput(t, true, function("dispatch_read"))
			rv := newRV(t, o)
			old := samplePattern(0x1101, OutputRate/5)
			o.conn.ConversationText("assistant", before)
			o.conn.Audio(pcm16(old...))
			waitDevice(t, d)
			mode := o.conv.(voice.AudioHoldMode)
			if hold {
				mode.HoldAudioMode(true, true)
			}
			o.conn.UserStartedSpeaking()
			o.conn.ConversationText("assistant", during)
			o.conn.Audio(pcm16(samplePattern(0x3301, OutputRate/25)...))
			rv.barrier()
			if hold {
				mode.HoldAudioMode(false, false)
			}
			o.conn.ConversationText("assistant", after)
			o.conn.Audio(pcm16(samplePattern(0x5501, OutputRate/25)...))
			o.conn.AgentAudioDone()
			rv.through("Review R3 event fence.")
			first := rv.speechOf(before)
			for _, words := range []string{before, during, after} {
				if got := rv.decided(words); got != unknown || rv.saved(words) || rv.speechOf(words) != first {
					t.Errorf("%q is %s on speech %d, saved %v; want unknown on the cut reply %d", words, outcomeName(got), rv.speechOf(words), rv.saved(words), first)
				}
			}
			d.openGate()
			rv.through("Please answer this new question.")
			const nextWords = "A fresh answer after the interruption."
			next := samplePattern(0x7701, OutputRate/10)
			sendSampleReply(o, []string{"text", "audio", "done"}, nextWords, next)
			if got := rv.decided(nextWords); got != confirmed || !rv.saved(nextWords) || rv.speechOf(nextWords) == first {
				t.Fatalf("the new turn's answer is %s on speech %d, saved %v; want a confirmed reply of its own", outcomeName(got), rv.speechOf(nextWords), rv.saved(nextWords))
			}
			got := d.played()
			if len(got) < len(next) || !slices.Equal(got[len(got)-len(next):], next) {
				t.Error("new-turn answer audio is incomplete or reordered")
			}
			rvCutPrefix(t, got, old, next)
			if countPatternSamples(got, 0x3301) != 0 || countPatternSamples(got, 0x5501) != 0 {
				t.Error("interrupted in-flight audio played during or after the act hold")
			}
		})
	}
}
