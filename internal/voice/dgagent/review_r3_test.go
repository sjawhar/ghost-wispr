package dgagent

import (
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// The third review of PR #270 (infra1027-reports voice-debug/s4-live,
// its round-3 report at f3b9d8d1), ported from the probes beside it as
// permanent tests. They read the session through the rv helpers
// (review_helpers_test.go), so each runs at that commit with that
// revision's answer in their place. Where the delivery contract changed what
// a probe's control expects, the test says so.

const (
	confirmed = voice.OutcomeConfirmed
	held      = voice.OutcomeHeld
	unknown   = voice.OutcomeUnknown
)

// TestReviewR3AnsweredReplyThenRoomInterrupt is from round 3's finding 2: a
// reply played, with no AgentAudioDone; a call's answer went to Deepgram;
// the room spoke over the reply. Its late words must be unknown. A reviewer's
// control, the room's cut alone, expected them heard: on the delivery
// contract a reply the room cuts before its AgentAudioDone is unknown as a
// whole (decision 8), so that case wants them unknown, and the control that
// can show them heard is the reply sealed before the answer, and not cut.
func TestReviewR3AnsweredReplyThenRoomInterrupt(t *testing.T) {
	const before = "The reply awaiting its completion message."
	const after = "Late words of the interrupted reply."
	for _, c := range []struct {
		name      string
		done, cut bool
	}{
		{"control_done_before_answer_no_cut", true, false},
		{"room_cut", false, true},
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
			rv.answer("before-room-cut")
			if c.cut {
				o.conn.UserStartedSpeaking()
				rv.barrier()
				cut, answerNext := rvSession(o)
				if st := rvReply(o, 0); !st.current || st.sealed || !cut || !answerNext {
					t.Fatalf("fixture: the reply is %+v, cut %v, answer next %v; want the answered, unsealed, room-cut reply", st, cut, answerNext)
				}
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
			rvRecover(t, o, rv, d)
			if n := countPatternSamples(d.played(), 0x3301); n != 0 {
				t.Errorf("%d cut-tail samples played", n)
			}
		})
	}
}

// rvRecover answers a call, as a reply of its own even when the reply before
// it had no AgentAudioDone, and checks that reply's audio plays whole as a
// speech of its own. Every reply since the room's last turn was sealed by
// the answer, so its words are confirmed and saved.
func rvRecover(t *testing.T, o *opened, rv *rvLog, d *sampleDevice) {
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
	if o := rv.decided(words); o != confirmed || !rv.saved(words) {
		t.Fatalf("the recovery words are %s, saved %v; want confirmed and saved", outcomeName(o), rv.saved(words))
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

// TestReviewR3LateWordsDuringPlainHold is round 3's omitted state of words
// during a plain hold. A completed reply waiting at the blocked speaker,
// which the plain hold cuts, is held (D8). The words that come during and
// after the hold, which can only be its late words, take its outcome. Held
// words are not in Saved (D10); the loop gives them to the next session as
// held.
func TestReviewR3LateWordsDuringPlainHold(t *testing.T) {
	const before = "The plain hold cuts this answer."
	const during = "Words during the plain hold."
	const after = "Words after the plain hold."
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
	rvRecover(t, o, rv, d)
	rvCutPrefix(t, d.played(), old, samplePattern(0x7701, OutputRate/10))
}

// TestReviewR3CloseWithTheDeviceBlocked is round 3's omitted state of Close
// with the device blocked. The reply and its words are undecided until
// Close, which makes them unknown before Closed (K1: within 500 ms). Saved
// never holds them, Close returns while the device stays blocked, Closed is
// the last event and comes once, and no queued audio plays after it.
func TestReviewR3CloseWithTheDeviceBlocked(t *testing.T) {
	const before = "The answer that is pending at close."
	const during = "Words received just before close."
	o, d := openSampleOutput(t, true)
	rv := newRV(t, o)
	old := samplePattern(0x1101, OutputRate/5)
	o.conn.ConversationText("assistant", before)
	o.conn.Audio(pcm16(old...))
	waitDevice(t, d)
	o.conn.ConversationText("assistant", during)
	o.conn.Audio(pcm16(samplePattern(0x3301, OutputRate/25)...))
	rv.through("Review R3 event fence.")
	for _, words := range []string{before, during} {
		if got := rv.outcome(words); got != 0 || rv.saved(words) {
			t.Errorf("before Close: %q is %s, saved %v; want undecided, not saved", words, outcomeName(got), rv.saved(words))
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
}

// TestReviewR3RoomInterruptBeforeAudioDone is round 3's omitted state of the
// room's cut before the reply's AgentAudioDone. The reply is unknown as a
// whole, its words in flight and its late words too (decision 8; a reviewer's
// control expected the cut alone to keep them heard). No audio in flight
// plays, and a real room turn recovers: the next reply plays whole,
// confirmed and saved.
func TestReviewR3RoomInterruptBeforeAudioDone(t *testing.T) {
	const before = "The reply the room will interrupt."
	const during = "Words in flight while the room interrupts."
	const after = "Late words before audio done."
	o, d := openSampleOutput(t, true, function("dispatch_read"))
	rv := newRV(t, o)
	old := samplePattern(0x1101, OutputRate/5)
	o.conn.ConversationText("assistant", before)
	o.conn.Audio(pcm16(old...))
	waitDevice(t, d)
	o.conn.UserStartedSpeaking()
	o.conn.ConversationText("assistant", during)
	o.conn.Audio(pcm16(samplePattern(0x3301, OutputRate/25)...))
	rv.barrier()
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
		t.Error("interrupted in-flight audio played")
	}
}
