package concierge

import (
	"encoding/json"
	"testing"

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// A reply to a question GPT-Live asked by itself is read as a reply to
// Wispr's own question is (Main, after Sol's twenty-second review of #191):
// Sol's TestSol191R22ClarificationKeyReply shows a key said alone reaches the
// model with the question first asked in its context. This is its other
// edge, also on a slow machine (slowMachine; dispatch://INFRA-6969).

// TestSideTalkAfterGPTLivesOwnQuestionIsNotAnswered: after GPT-Live's own
// "Anything else?", "okay, let's move on to the realtime voice budget" goes
// to the Concierge's model in the room's words, as after Wispr's own
// question; the model ends it as side talk (end_quietly), so no holder is
// asked and the voice gets no words to say.
func TestSideTalkAfterGPTLivesOwnQuestionIsNotAnswered(t *testing.T) {
	const reply = "okay, let's move on to the realtime voice budget"
	for _, m := range machines {
		t.Run("side talk"+m.name, func(t *testing.T) {
			r, v, w := openVoiceBOn(t, "what is happening with the recorder?")
			if m.slow {
				slowMachine(r, v)
			}
			r.model.mu.Lock()
			r.model.turns = [][]*genai.GenerateContentResponse{{chunk(call("q", "end_quietly", map[string]any{}, ""))}}
			r.model.mu.Unlock()
			w.send(map[string]any{"type": "session.output_transcript.delta", "delta": "The recorder is on. Anything else?"})
			vendorSpeaks(t, w, r)
			r.hearNow(reply, true)
			sendDelegation(w, "reply", 1000)
			within(t, v.calls, "the reply's call")
			var answer voice.AnswerResult
			if err := json.Unmarshal(within(t, v.results, "the reply's result"), &answer); err != nil {
				t.Fatal(err)
			}
			if answer.Say != "" || len(holderMessages(r)) != 0 || modelQuestion(r) != reply {
				t.Errorf("side talk after GPT-Live's own question: say %q, holders %q, the model asked %q; want %q asked of the model, nothing said or sent", answer.Say, holderMessages(r), modelQuestion(r), reply)
			}
		})
	}
}
