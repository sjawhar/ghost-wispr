package gptlive

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// TestAPlayingToolTailCarriesNoContinuation fails if a continuation that
// completes during the quiet tail of the tool phase's acknowledgement takes
// that speech as its answer, with no voiced audio of its own: the
// acknowledgement has no response owner, and a completion must not adopt it
// by that alone, or D1's close of the acknowledgement releases the
// delegation before its answer played or was dropped. The control: a loud
// answer delta in the same speech after the completion, whose close then
// rightly releases it. Sol's review of #271 (finding 2).
func TestAPlayingToolTailCarriesNoContinuation(t *testing.T) {
	runParallel(t)
	for _, answerAudio := range []bool{true, false} {
		name := "control: the answer's voiced audio"
		if !answerAudio {
			name = "the tool phase's quiet tail only"
		}
		t.Run(name, func(t *testing.T) {
			out, _ := newWireOutput(t)
			s, conn := openLifecycleSession(t, out, nil)
			events := logEvents(s)
			conn.DelegationCreated("d", "tool-response")
			conn.FunctionCall("d", "call", "read", json.RawMessage(`{}`))
			events.wait(t, "the tool call", 5*time.Second, func(e []timedEvent) bool { return len(ofKind(e, voice.Call)) == 1 })
			conn.OutputAudio(toneDelta(2400, 3000))
			events.wait(t, "the tool phase's speech", 5*time.Second, func(e []timedEvent) bool { return len(ofKind(e, voice.SpeechStarted)) == 1 })
			conn.ResponseCompleted("d")
			events.barrier(t, conn, "tool completion")
			if err := s.Answer(context.Background(), "call", tools.Result{Output: "result"}); err != nil {
				t.Fatal(err)
			}
			conn.Expect(t, gptlivetest.ResponseItemCreate)
			conn.Expect(t, gptlivetest.ResponseCreate)
			conn.ResponseCreated("d", "answer-response")
			conn.OutputAudio(make([]int16, 2400))
			conn.ResponseCompleted("d")
			events.barrier(t, conn, "answer completion")
			if got := s.Pending(); got != 1 {
				t.Fatalf("control: Pending before the speech's end = %d, want 1", got)
			}
			if answerAudio {
				conn.OutputAudio(toneDelta(2400, 3000))
			}
			sendQuiet(conn, 2100*time.Millisecond)
			events.wait(t, "the speech's end", 5*time.Second, func(e []timedEvent) bool { return len(ofKind(e, voice.SpeechEnded)) == 1 })
			got, want := s.Pending(), 1
			if answerAudio {
				want = 0
			}
			if got != want {
				t.Fatalf("Pending after the tool phase's speech ended = %d, want %d: the continuation's voiced audio came = %t", got, want, answerAudio)
			}
		})
	}
}
