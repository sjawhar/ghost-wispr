package main

import "testing"

type gapCountingLoop struct {
	voiceControl
	gaps int64
}

func (l gapCountingLoop) MidAnswerGaps() int64 { return l.gaps }

// TestTheStatusReadsTheLoopsMidAnswerGaps fails unless GET /api/status's
// hook (voiceLink.MidAnswerGaps) reads the exchange loop's count through the
// engine switch, and reads 0 before the voice starts.
func TestTheStatusReadsTheLoopsMidAnswerGaps(t *testing.T) {
	runParallel(t)
	var link voiceLink
	if n := link.MidAnswerGaps(); n != 0 {
		t.Fatalf("before the voice starts: %d, want 0", n)
	}
	link.set(newEngineSwitch(gapCountingLoop{gaps: 3}, nil, func() string { return "" }))
	if n := link.MidAnswerGaps(); n != 3 {
		t.Fatalf("with the loop's count at 3: %d", n)
	}
}
