package dgagent

import (
	"fmt"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// TestAContinuationsWordsNameTheReplyTheyContinue fails if the words of a
// reply that a call's answer began while another reply was under way (no
// AgentAudioDone yet: speech.cont) do not name, in their Said's Continues,
// the reply they continue (Sol's seventh review, medium: the phone guessed
// the join from when the words came, so confirmed words of a continuation
// whose text came before any audio were left out of its echo record). The
// control: when the first reply had its AgentAudioDone before the call, the
// answer's reply continues none, and its Said's Continues is 0.
func TestAContinuationsWordsNameTheReplyTheyContinue(t *testing.T) {
	const before = "Here is what I found."
	const after = "The rollback plan waits for your review."
	for _, sealed := range []bool{false, true} {
		t.Run(fmt.Sprint("the first reply sealed before the call ", sealed), func(t *testing.T) {
			o, _ := openSampleOutput(t, false, function("dispatch_read"))
			l := newTalkLog(t, o)
			rv := &rvLog{l: l}
			o.conn.ConversationText("assistant", before)
			o.conn.Audio(pcm16(samplePattern(0x1201, OutputRate*3/10)...))
			rv.waitKind(voice.SpeechStarted)
			if sealed {
				o.conn.AgentAudioDone()
			}
			rv.answer("r8-continue")
			o.conn.ConversationText("assistant", after)
			l.until("the Said of the words after the answer", func() bool { _, ok := l.fragment(after); return ok })
			first, ok := l.fragment(before)
			if !ok || first.Speech == 0 {
				t.Fatalf("the words before the call came on no reply: %+v", first)
			}
			second, _ := l.fragment(after)
			if second.Speech == first.Speech {
				t.Fatalf("the answer's words came on the reply before the call, %d; want a reply of their own", first.Speech)
			}
			want := first.Speech
			if sealed {
				want = 0
			}
			if second.Continues != want {
				t.Errorf("the Said of the answer's words names Continues %d; want %d (the reply before the call is %d)", second.Continues, want, first.Speech)
			}
		})
	}
}
