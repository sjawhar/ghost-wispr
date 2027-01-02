package tools

import (
	"slices"
	"testing"
)

// TestTheVoiceHasOnlyTheFunctionsNamed fails if the set declares a function
// that is not named, also when none is, or does not return a name it has no
// function for.
func TestTheVoiceHasOnlyTheFunctionsNamed(t *testing.T) {
	for _, tc := range []struct{ names, declared, missing []string }{
		{[]string{"undo", "fly"}, []string{"undo"}, []string{"fly"}},
		{nil, nil, nil},
	} {
		s := New(&Config{Writer: &actWriter{}, Store: &actStore{}})
		if n := len(s.Functions()); n < 2 {
			t.Fatalf("control: the set declares %d functions before any is left out", n)
		}
		missing := s.Only(tc.names)
		var declared []string
		for _, f := range s.Functions() {
			declared = append(declared, f.Name)
		}
		if !slices.Equal(declared, tc.declared) || !slices.Equal(missing, tc.missing) {
			t.Errorf("Only(%q) declares %q and misses %q", tc.names, declared, missing)
		}
	}
}
