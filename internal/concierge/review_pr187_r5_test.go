package concierge

import (
	"slices"
	"testing"
)

// Sol's fifth review of #187: letters said one by one name a key only of a
// project Dispatch knows.

// TestReview187R5SpelledKeysNameKnownProjects (the I): letters said one by
// one read as an issue key only when they name a project Dispatch knows; any
// other letters stay as said. A turn whose spelled letters name a key has
// that key's record read for the model; one whose letters name none has no
// record read.
func TestReview187R5SpelledKeysNameKnownProjects(t *testing.T) {
	r := newRig(t) // Dispatch knows ABC, XYZ, DEF and INFRA.
	for in, want := range map[string]string{
		"A B C thirteen":                 "ABC-13",
		"A. B. C. 12":                    "ABC-12",
		"what about D E F forty-one":     "what about DEF-41",
		"I O U twenty dollars":           "I O U twenty dollars",
		"A R S T fifteen hundred":        "A R S T fifteen hundred",
		"X V six evals":                  "X V six evals",
		"what's happening with A B C 13": "what's happening with ABC-13",
	} {
		if got := readKeys(r, in); got != want {
			t.Errorf("readSpelledKeys(%q) = %q, want %q", in, got, want)
		}
	}
	view := r.concierge.viewProjects()
	for in, want := range map[string][]string{
		"what's happening with A B C thirteen": {"ABC-13"},
		"I O U twenty dollars":                 nil,
		"what's happening with X V six evals?": nil,
	} {
		if got := view.namedKeys(in, true); !slices.Equal(got, want) {
			t.Errorf("namedKeys(%q) = %q, want %q", in, got, want)
		}
	}
}
