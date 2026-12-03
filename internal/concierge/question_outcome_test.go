package concierge

import (
	"testing"

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// TestEachTurnNamesHowItEnded fails if an answer leaves on its exchange
// (voice.Exchange.Outcome, which the question log keeps) anything but how
// the turn ended as the Concierge saw it: answered; asked back, when the
// model's last sentence asks the room a question; or the question sent to an
// agent.
func TestEachTurnNamesHowItEnded(t *testing.T) {
	for _, tc := range []struct {
		name, holder, turn string
		rounds             [][]*genai.GenerateContentResponse
		want               voice.QuestionOutcome
	}{
		{"answered", "none", "what is happening with ABC-12", [][]*genai.GenerateContentResponse{
			{chunk(text("ABC-12 is in progress."))},
		}, voice.OutcomeAnswered},
		{"asked an agent", "session", "ask the agent on ABC-12 whether the tap is merged", [][]*genai.GenerateContentResponse{
			{chunk(call("c1", "issue_holder", map[string]any{"key": "ABC-12"}, ""))},
			{chunk(call("c2", "ask_agent", map[string]any{"session": "agent-7", "question": "is the tap merged", "issue_key": "ABC-12"}, ""))},
			{chunk(text("ABC-12 is in progress. I asked its agent."))},
		}, voice.OutcomeAskedAgent},
		{"asked back", "none", "what is happening with ABC-12", [][]*genai.GenerateContentResponse{
			{chunk(text("ABC-12 is in progress. Do you mean its status or its holder?"))},
		}, voice.OutcomeAskedBack},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			heldIssue(r, tc.holder, false)
			r.model.turns = tc.rounds
			spoken := answerTurn(t, r, tc.turn)
			if r.exchange.Outcome != tc.want || r.exchange.IssueKey != "ABC-12" {
				t.Fatalf("%q: outcome %q, issue %q, spoken %+v; want %q about ABC-12", tc.turn, r.exchange.Outcome, r.exchange.IssueKey, spoken, tc.want)
			}
		})
	}
}
