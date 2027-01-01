package storage

import (
	"errors"
	"testing"
)

// TestAFailureBeforeTheClaimKeepsACompletedRefinement fails if the failure
// of an attempt at a session's refinement (FailRefinement) replaces a
// refinement an earlier attempt completed when it failed before it claimed
// the transcription (cmd/ghost-wispr's merge hook fails such an attempt), or
// does not record failed a refinement it claimed. Either way the attempt's
// mark goes. A deletion after the claim makes the failure stale: it writes
// nothing and returns ErrSuperseded.
func TestAFailureBeforeTheClaimKeepsACompletedRefinement(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	const stale, running, completed = "20261120080000", "20261120080131", "20261120081500"
	endedWith(t, store, stale, "/audio/s.mp3", RefinementPending)
	endedWith(t, store, running, "/audio/a.mp3", RefinementPending)
	endedWith(t, store, completed, "/audio/b.mp3", RefinementPending)
	if _, _, err := store.PublishRefinement(claimedRefinementForTest(t, store, completed), "the refined line", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	claims := map[string]RefinementClaim{
		stale:     claimedRefinementForTest(t, store, stale),
		running:   claimedRefinementForTest(t, store, running),
		completed: startAttempt(t, store, completed),
	}
	// A deletion after the claim moves the transcript generation.
	setRowForTest(t, store, stale, `deletion_generation = deletion_generation + 1`)
	for _, test := range []struct {
		name       string
		id         string
		wrote      bool
		status     string
		resume     string
		transcript string
	}{
		{name: "an attempt a deletion overtook", id: stale, wrote: false, status: RefinementRunning},
		{name: "a running refinement", id: running, wrote: true, status: RefinementFailed},
		{name: "a completed refinement", id: completed, wrote: true, status: RefinementCompleted, transcript: "the refined line"},
	} {
		_, _, err := store.FailRefinement(claims[test.id], "the transcription failed")
		if err != nil && !errors.Is(err, ErrSuperseded) {
			t.Fatalf("%s: %v", test.name, err)
		}
		wrote := err == nil
		got, err := store.GetSession(test.id)
		if err != nil {
			t.Fatal(err)
		}
		if wrote != test.wrote || got.RefinementStatus != test.status || got.RefinedTranscript != test.transcript {
			t.Errorf("%s: wrote=%t, left the refinement %q with %q; want wrote=%t, %q with %q", test.name, wrote, got.RefinementStatus, got.RefinedTranscript, test.wrote, test.status, test.transcript)
		}
		if resume := refinementResume(t, store, test.id); resume != test.resume {
			t.Errorf("%s: refinement_resume %q after the failure, want %q", test.name, resume, test.resume)
		}
	}
}
