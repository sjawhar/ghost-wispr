package voice

import (
	"fmt"
	"testing"
	"time"
)

// TestAMidAnswerGapIsCountedAndLogged fails unless the voice's MidAnswerGap
// event adds one to the loop's count (MidAnswerGaps, which GET /api/status
// reads) and writes a mid_answer_gap timing line with its session, gap_ms,
// speech and fragment, also while the talk is closing. Control: no count and
// no line before the event.
func TestAMidAnswerGapIsCountedAndLogged(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	r.voice.lingers = true
	c := r.wake("what is happening?")
	t.Cleanup(c.endEvents)
	c.setPending(1)
	r.l.mu.Lock()
	tk, sessionID := r.l.ex.talk, r.l.ex.sessionID
	r.l.mu.Unlock()
	lines := func() []timingLine {
		var out []timingLine
		for _, line := range r.timingLines() {
			if line.event == "mid_answer_gap" {
				out = append(out, line)
			}
		}
		return out
	}
	if n, got := r.l.MidAnswerGaps(), lines(); n != 0 || len(got) != 0 {
		t.Fatalf("control: count %d and lines %+v before any gap", n, got)
	}
	if !c.send(TalkEvent{Kind: MidAnswerGap, Speech: 7, Fragment: "answer-2", Gap: 2500 * time.Millisecond}) {
		t.Fatal("the loop did not take the gap")
	}
	got := lines()
	if n := r.l.MidAnswerGaps(); n != 1 || len(got) != 1 {
		t.Fatalf("after one gap: count %d, lines %+v; want 1 and 1", n, got)
	}
	if line := got[0]; line.sessionID != sessionID || fmt.Sprint(line.kv) != fmt.Sprint([]any{"gap_ms", int64(2500), "speech", uint64(7), "fragment", "answer-2"}) {
		t.Fatalf("mid_answer_gap line = %+v, want session %q, gap_ms 2500, speech 7, fragment answer-2", line, sessionID)
	}
	r.l.Stop("button")
	r.l.mu.Lock()
	closing := tk.closing
	r.l.mu.Unlock()
	if !closing {
		t.Fatal("control: the talk is not closing after the stop")
	}
	if !c.send(TalkEvent{Kind: MidAnswerGap, Speech: 8, Fragment: "answer-3", Gap: 3 * time.Second}) {
		t.Fatal("the closing talk's reader did not take the gap")
	}
	if n, got := r.l.MidAnswerGaps(), lines(); n != 2 || len(got) != 2 {
		t.Fatalf("after a gap while closing: count %d, lines %d; want 2 and 2", n, len(got))
	}
}
