package storage

import (
	"maps"
	"testing"
	"time"
)

// TestRefinementMarksReadsEachMarkedSessionOfMany: RefinementMarks names
// each asked-for session that carries a mark, with its mark, whichever of its
// queries (refinementMarksChunk ids each) reads it; a session with no mark,
// one not asked for and an id with no row are absent. It writes nothing.
func TestRefinementMarksReadsEachMarkedSessionOfMany(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	day := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	ids := make([]string, 2*refinementMarksChunk+3)
	for i := range ids {
		ids[i] = day.Add(time.Duration(i) * time.Minute).Format("20060102150405")
	}
	marked := map[int]string{
		0:                          refinementResumeSealWait,
		refinementMarksChunk - 1:   refinementResumePending,
		refinementMarksChunk:       refinementResumeRestoring,
		2*refinementMarksChunk + 2: refinementResumeAttempted,
	}
	for _, i := range []int{0, 1, refinementMarksChunk - 1, refinementMarksChunk, 2*refinementMarksChunk + 2} {
		if err := store.CreateSession(ids[i], day.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if mark, ok := marked[i]; ok {
			if _, err := store.DB().Exec(`UPDATE sessions SET refinement_resume = ? WHERE id = ?`, mark, ids[i]); err != nil {
				t.Fatal(err)
			}
		}
	}
	unasked := day.Add(-time.Hour).Format("20060102150405")
	if err := store.CreateSession(unasked, day.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET refinement_resume = 'exhausted' WHERE id = ?`, unasked); err != nil {
		t.Fatal(err)
	}

	got, err := store.RefinementMarks(ids)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	for i, mark := range marked {
		want[ids[i]] = mark
	}
	if !maps.Equal(got, want) {
		t.Errorf("FAULT: RefinementMarks(%d ids) = %v, want %v", len(ids), got, want)
	}
	if got, err := store.RefinementMarks(nil); err != nil || len(got) != 0 {
		t.Errorf("FAULT: RefinementMarks(nil) = %v, %v; want none", got, err)
	}
}

// TestRefinementMarkHoldsNamesAnAttemptsHolds: a mark holds the refinement
// when an attempt owns it (seal_wait, restoring, attempted); no mark, an owed
// retry and a cut-off one hold nothing.
func TestRefinementMarkHoldsNamesAnAttemptsHolds(t *testing.T) {
	runParallel(t)
	for mark, holds := range map[string]bool{
		"":                        false,
		refinementResumePending:   false,
		refinementResumeExhausted: false,
		refinementResumeSealWait:  true,
		refinementResumeRestoring: true,
		refinementResumeAttempted: true,
	} {
		if got := RefinementMarkHolds(mark); got != holds {
			t.Errorf("FAULT: RefinementMarkHolds(%q) = %v, want %v", mark, got, holds)
		}
	}
}
