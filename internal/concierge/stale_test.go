package concierge

import (
	"slices"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// TestASpokenKeyIsReadInTheFormsDeepgramWrites (R5; live at 08d3b8b): Deepgram
// writes a project that is a keyterm in capitals, and its number after a
// pause, with a thousands comma, in words, or, with smart formatting, as a
// date ("INFRA 10/27", office run of 2026-11-21); each is the key. A
// lowercase word before a number in words is no key.
func TestASpokenKeyIsReadInTheFormsDeepgramWrites(t *testing.T) {
	for words, want := range map[string][]string{
		"When is happening with INFRA? 4592.":                                    {"INFRA-4592"},
		"Is INFRA 4,592 in review?":                                              {"INFRA-4592"},
		"What changed on INFRA four thousand five hundred and ninety two today?": {"INFRA-4592"},
		"what is happening with INFRA forty-five ninety-two":                     {"INFRA-4592"},
		"what about INFRA four five nine two":                                    {"INFRA-4592"},
		"What is the progress on INFRA 4592?":                                    {"INFRA-4592"},
		"what about ABC-12 and xyz 34":                                           {"ABC-12", "XYZ-34"},
		"What's the status of INFRA ten twenty seven?":                           {"INFRA-1027"},
		"What's the status of INFRA 10/27?":                                      {"INFRA-1027"},
		"Miss Burr, what's the status of infra 10/27?":                           {"INFRA-1027"},
		"I counted forty two people":                                             nil,
		"is INFRA one ready":                                                     nil,
	} {
		if got := (projectsView{}).issueKeys(words); !slices.Equal(got, want) {
			t.Errorf("issueKeys(%q) = %q, want %q", words, got, want)
		}
	}
}

// TestEveryFormOfAKeyReadsAsTheKey fails if a spoken or formatted form of an
// issue key reaches the Concierge's read as another issue, or as none: on
// 2026-11-21 "infra 10/27", smart formatting's date for "infra ten twenty
// seven", was read as INFRA-10. Nor may a date or an amount read as a key:
// "pencilled in for 10/27" and "in for five thousand dollars" read as
// INFRA-1027 and INFRA-5000 once a date's slash was taken out and a spoken
// thousand read (Sol's reviews of #133 at 2044b4c and 51143e4), where main
// reads no key. Each form goes the way a turn does: the Supervisor writes
// the spoken keys of Dispatch's projects as keys (transcript.WriteKeys), and
// the Concierge reads the records of the keys the turn names (namedKeys).
func TestEveryFormOfAKeyReadsAsTheKey(t *testing.T) {
	r := newRig(t)
	projects := r.records.projects
	for _, tc := range []struct {
		said string
		want string // the key read, none for no key
	}{
		{"What's the status of INFRA-1027?", "INFRA-1027"},
		{"What's the status of INFRA 1027?", "INFRA-1027"},
		{"what's the status of infra 1027?", "INFRA-1027"},
		{"What's the status of INFRA 1,027?", "INFRA-1027"},
		{"What's the status of INFRA ten twenty seven?", "INFRA-1027"},
		{"what's the status of infra ten twenty seven?", "INFRA-1027"},
		{"what's the status of infra ten twenty-seven?", "INFRA-1027"},
		{"what's the status of infra one oh two seven?", "INFRA-1027"},
		{"What's the status of INFRA 10/27?", "INFRA-1027"},
		{"Wispr, what is happening with infra 10/27?", "INFRA-1027"},
		{"Miss Burr, what's the status of infra 10/27?", "INFRA-1027"},
		{"what's the status of in for 10/27?", "INFRA-1027"},
		{"what's the status of INFRA fifteen?", "INFRA-15"},
		{"what's the status of infra one thousand and twenty seven?", "INFRA-1027"},
		{"what's the status of INFRA four thousand five hundred and ninety two?", "INFRA-4592"},
		{"what's the status of in for four thousand five hundred and ninety two?", "INFRA-4592"},
		{"The review is on 10/27.", ""},
		{"Are we pencilled in for 10/27?", ""},
		{"Are we pencilled in for 1027?", "INFRA-1027"},
		{"Are we in for five thousand dollars?", ""},
	} {
		turn := transcript.WriteKeys(tc.said, projects)
		keys := r.concierge.viewProjects().namedKeys(turn, true)
		got := ""
		if len(keys) > 0 {
			got = keys[0]
		}
		if got != tc.want {
			t.Errorf("%q read as %q (turn %q, keys %q), want %q", tc.said, got, turn, keys, tc.want)
		}
	}
}
