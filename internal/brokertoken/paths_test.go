package brokertoken

import (
	"context"
	"testing"
)

// TestATradeNamesThePathsOnlyWhenTheyAreSet fails if a source with Paths
// trades without envoy_paths "legacy native" and envoy_member=true, or if a source
// without them names either field: with none the trade is as it was before
// (TestATradeShowsTheUnitsGoogleIdentityUnderItsSession checks that form
// field for field). These are cases (a) and (b) of the unit's trades; each
// row is the other's control.
func TestATradeNamesThePathsOnlyWhenTheyAreSet(t *testing.T) {
	for name, tc := range map[string]struct {
		paths        []string
		want, member string
		named        bool
	}{
		"no paths":  {},
		"two paths": {paths: []string{"legacy", "native"}, want: "legacy native", member: "true", named: true},
	} {
		t.Run(name, func(t *testing.T) {
			broker := newStubBroker(t, "tok-1")
			paths := tc.paths
			source, err := NewSource(&Config{BrokerURL: broker.URL, Session: testSessionName, Subject: (&subjects{}).mint, Paths: paths})
			if err != nil {
				t.Fatal(err)
			}
			if len(paths) > 0 {
				paths[0] = "changed after NewSource"
			}
			if _, err := source.Token(context.Background()); err != nil {
				t.Fatalf("Token: %v", err)
			}
			trades := broker.traded()
			if len(trades) != 1 {
				t.Fatalf("the broker was sent %d trades, want 1", len(trades))
			}
			form := trades[0].form
			_, hasPaths := form["envoy_paths"]
			_, hasMember := form["envoy_member"]
			if hasPaths != tc.named || hasMember != tc.named {
				t.Fatalf("the trade names envoy_paths %v and envoy_member %v, want both %v: %v", hasPaths, hasMember, tc.named, form)
			}
			if got := form.Get("envoy_paths"); got != tc.want {
				t.Errorf("the trade names envoy_paths %q, want %q", got, tc.want)
			}
			if got := form.Get("envoy_member"); got != tc.member {
				t.Errorf("the trade names envoy_member %q, want %q", got, tc.member)
			}
		})
	}
}
