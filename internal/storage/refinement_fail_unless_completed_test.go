package storage

import "testing"

// TestFailRefinementUnlessCompletedKeepsACompletedRefinement fails if the
// write of a failure seen outside any attempt at a session's refinement
// (cmd/ghost-wispr's merge hook) replaces a refinement that an attempt
// completed, or does not record failed a refinement that is not completed.
// A generation that is not the session's writes nothing, as
// UpdateRefinementAtGeneration's fence does.
func TestFailRefinementUnlessCompletedKeepsACompletedRefinement(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	endedWith(t, store, "20261120080131", "/audio/a.mp3", RefinementRunning)
	endedWith(t, store, "20261120081500", "/audio/b.mp3", RefinementPending)
	if err := store.UpdateRefinementAtGeneration("20261120081500", "the refined line", RefinementCompleted, "", 0); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name       string
		id         string
		generation int
		wrote      bool
		status     string
		transcript string
	}{
		{name: "a generation that is not the session's", id: "20261120080131", generation: 1, wrote: false, status: RefinementRunning},
		{name: "a running refinement", id: "20261120080131", generation: 0, wrote: true, status: RefinementFailed},
		{name: "a completed refinement", id: "20261120081500", generation: 0, wrote: false, status: RefinementCompleted, transcript: "the refined line"},
	} {
		wrote, err := store.FailRefinementUnlessCompleted(test.id, test.generation)
		if err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		got, err := store.GetSession(test.id)
		if err != nil {
			t.Fatal(err)
		}
		if wrote != test.wrote || got.RefinementStatus != test.status || got.RefinedTranscript != test.transcript {
			t.Errorf("%s: wrote=%t, left the refinement %q with %q; want wrote=%t, %q with %q", test.name, wrote, got.RefinementStatus, got.RefinedTranscript, test.wrote, test.status, test.transcript)
		}
	}
}
