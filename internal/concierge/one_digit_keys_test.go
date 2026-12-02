package concierge

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// TestAOneDigitKeyIsReadWhenItsProjectIsHeld (live on 2026-11-25): "Who is
// working on INFRA-7?" was no key, since a key's number needed two digits;
// the turn searched "infra" instead. It fails on main (c57adc3) unless a
// key of one digit whose project the turn's view holds is the turn's key in
// every form the transcript writes ("INFRA-7", "infra 7", "INFRA seven",
// "INFRA? 7.", "A B C 7").
func TestAOneDigitKeyIsReadWhenItsProjectIsHeld(t *testing.T) {
	r := newRig(t)
	// newRig's projects are ABC, XYZ, DEF and INFRA.
	view := r.concierge.viewProjects()
	for turn, want := range map[string][]string{
		"Who is working on INFRA-7?":     {"INFRA-7"},
		"What is happening with INFRA 7": {"INFRA-7"},
		"what about infra 7":             {"INFRA-7"},
		"what about INFRA seven":         {"INFRA-7"},
		"Who is working on INFRA? 7.":    {"INFRA-7"},
		"the status of ABC-9 please":     {"ABC-9"},
		"what about ABC-9 and XYZ-12":    {"XYZ-12", "ABC-9"},
	} {
		if got := view.namedKeys(turn, true); !slices.Equal(got, want) {
			t.Errorf("namedKeys(%q) = %q, want %q", turn, got, want)
		}
	}
	for said, want := range map[string]string{
		"what about A B C 7":     "what about ABC-7",
		"what about A B C seven": "what about ABC-7",
		"I O U 5 dollars":        "I O U 5 dollars",
		"the A B C one":          "the A B C one",
		"A B C one oh five":      "A B C one oh five",
	} {
		if got := view.readSpelledKeys(said); got != want {
			t.Errorf("readSpelledKeys(%q) = %q; want %q", said, got, want)
		}
	}
}

// TestAOneDigitAfterAWordThatIsNoProjectIsSpeech: a number of one digit
// after a word that is no project of Dispatch's is speech ("the last 7
// days", "room 2 is free"), and so is one with a decimal or thousands part
// ("infra 6.8", "infra 7,500"); a version beside a key stays out ("version
// 2.5 of infra 12 shipped" is INFRA-12 alone). After a project, "one" is
// speech ("the INFRA one"), and so is a number word before "oh" ("INFRA one
// oh five"), the start of a longer number. With no project known, no
// one-digit word is a key. This is a control: it passes on main, and fails
// if a one-digit number is read as a key with no view, with its decimal
// part, or from "one" or a word before "oh".
func TestAOneDigitAfterAWordThatIsNoProjectIsSpeech(t *testing.T) {
	r := newRig(t)
	view := r.concierge.viewProjects()
	for turn, want := range map[string][]string{
		"what changed in the last 7 days":   nil,
		"does it build on infra 6.8":        nil,
		"is infra 7,500 dollars over":       nil,
		"version 2.5 of infra 12 shipped":   {"INFRA-12"},
		"what about infra 45.92 and ABC-12": {"ABC-12", "INFRA-45"},
		// "One" after a project is as often a pronoun, and a number word
		// before "oh" starts a longer number.
		"the INFRA one":                nil,
		"is INFRA one of our projects": nil,
		"what about INFRA one oh five": nil,
		"is INFRA one ready":           nil,
	} {
		if got := view.namedKeys(turn, true); !slices.Equal(got, want) {
			t.Errorf("namedKeys(%q) = %q, want %q", turn, got, want)
		}
	}
	for _, turn := range []string{"room 2 is free", "version 2.5 of infra 12 shipped", "X V 6 evals", "is INFRA one ready"} {
		for _, key := range (projectsView{}).issueKeys(turn) {
			if key != "INFRA-12" {
				t.Errorf("issueKeys(%q) with no view holds %q, a one-digit word", turn, key)
			}
		}
	}
}

// oneDigitIssue is INFRA-7, claimed by live agent session agent-7, whose
// newest event is fresh; a search of "infra" would run past its bound.
func oneDigitIssue(r *rig) {
	r.records.issues["INFRA-7"] = &dispatch.Issue{
		Key: "INFRA-7", Title: "Realtime voice", Status: "in_progress",
		UpdatedAt: testNow.Add(-5 * time.Minute),
		Claim:     &dispatch.Claim{Actor: actor("session", "agent-7", "Worker on INFRA-7")},
	}
	r.records.events["INFRA-7"] = []dispatch.Event{{Type: "comment.created", CreatedAt: testNow.Add(-5 * time.Minute)}}
	r.agents.states["agent-7"] = envoy.SessionInfo{SessionID: "agent-7", State: envoy.StateLive}
	r.records.searchDelay, r.records.kwDelay = time.Hour, time.Hour
	r.concierge.searchBound = 100 * time.Millisecond
}

// TestAOneDigitKeyIsAnsweredFromItsRecord (live on 2026-11-25): "Who is
// working on INFRA-7?" must read INFRA-7, not search "infra" and, the
// search past its bound, say "I cannot reach Dispatch yet." with the error
// sound. The first fact names the key. An ask about INFRA-7 sends the holder
// the question about INFRA-7, as for a key of two digits. It fails on main,
// which never reads INFRA-7.
func TestAOneDigitKeyIsAnsweredFromItsRecord(t *testing.T) {
	r := newRig(t)
	oneDigitIssue(r)
	r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("INFRA-7 is in progress, updated 5 minutes ago."))}}
	var spoken []said
	err := r.concierge.Answer(context.Background(), &r.exchange, "Who is working on INFRA-7?", recorder(&spoken))
	if errors.Is(err, voice.ErrUnreachable) || !slices.ContainsFunc(spoken, func(s said) bool { return s.text == "INFRA-7 is in progress, updated 5 minutes ago." }) {
		t.Fatalf("Answer = %v, spoken %+v; want INFRA-7's fact, no outage", err, spoken)
	}
	if calls := r.records.calls(); !slices.Contains(calls, "INFRA-7") {
		t.Fatalf("issue reads %q, want INFRA-7", calls)
	}
	if n := len(r.records.searches()); n != 0 {
		t.Fatalf("searched %d times, want none: the turn names its key", n)
	}
	if prompt := promptOf(t, r.model); !strings.Contains(prompt, `"key":"INFRA-7"`) {
		t.Errorf("the model was not given INFRA-7's record:\n%s", prompt)
	}

	r = newRig(t)
	oneDigitIssue(r)
	r.model.turns = [][]*genai.GenerateContentResponse{
		{chunk(call("c1", "issue_agents", map[string]any{"key": "INFRA-7"}, ""))},
		{chunk(call("c2", "ask_agent", map[string]any{"session": "agent-7", "question": "Is it merged?", "issue_key": "INFRA-7"}, ""))},
		{chunk(text("INFRA-7 is in progress."))},
	}
	answerTurn(t, r, "ask the agent on INFRA-7 is it merged")
	if len(r.agents.sent) != 1 || !strings.Contains(r.agents.sent[0].Message, "Question about INFRA-7: Is it merged?\n") {
		t.Fatalf("sent %+v, want the question %q about INFRA-7", r.agents.sent, "Is it merged?")
	}
}
