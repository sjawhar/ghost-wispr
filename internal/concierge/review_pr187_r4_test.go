package concierge

import (
	"slices"
	"testing"
)

// Sol's fourth review of #187: a key whose project is said letter by letter.

// TestReview187R4ASpelledProjectIsAKey (Sol's I): a key whose project is
// said letter by letter, as the voice now says one ("A B C thirteen"), is
// that key when Dispatch knows the project (round 5); spelled letters that
// make no key stay as they were.
func TestReview187R4ASpelledProjectIsAKey(t *testing.T) {
	r := newRig(t) // Dispatch knows ABC, XYZ, DEF and INFRA.
	view := r.concierge.viewProjects()
	for in, want := range map[string][]string{
		"A B C thirteen":                          {"ABC-13"},
		"A B C forty-five ninety-two":             {"ABC-4592"},
		"what changed on D E F fifteen hundred":   {"DEF-1500"},
		"A. B. C. 12":                             {"ABC-12"},
		"what changed on A R S T fifteen hundred": nil,
		"X V six evals":                           nil,
		"X V 6 evals":                             nil,
		"a b testing":                             nil,
	} {
		if got := view.issueKeys(readKeys(r, in)); !slices.Equal(got, want) {
			t.Errorf("issueKeys(%q) = %q, want %q", in, got, want)
		}
	}
}
