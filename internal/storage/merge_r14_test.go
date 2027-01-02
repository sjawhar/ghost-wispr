package storage

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMergeRefinementKeepsAndDeletesAnUntimedSourceSegment(t *testing.T) {
	runParallel(t)
	store, err := openTestStore(filepath.Join(t.TempDir(), "merge-untimed.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession("without-recording", started); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendSegment("without-recording", transcribeSegment("alpha words without a recording", 0, started)); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("without-recording", started.Add(time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession("with-recording", started.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("with-recording", started.Add(61*time.Minute), "/audio/with-recording.mp3", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.MergeSessions("merged", []string{"without-recording", "with-recording"}, started, started.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	words := []RefinedWord{{RecordingPath: "/audio/with-recording.mp3", RecordingSHA256: "recording", Ordinal: 0, Text: "Bravo words.", Start: 0, End: 1}}
	if _, _, err := publishRefinementForTest(store, "merged", RefinedTranscript(words), "test", words, BuildRefinedSegments(words)); err != nil {
		t.Fatal(err)
	}
	merged, err := store.GetSession("merged")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(merged.CanonicalTranscript, "alpha words without a recording") {
		t.Fatalf("merged canonical transcript dropped untimed text: %q", merged.CanonicalTranscript)
	}
	segments, err := store.GetSegments("merged")
	if err != nil {
		t.Fatal(err)
	}
	var untimedID, timedID int64
	for _, segment := range segments {
		if strings.Contains(segment.Text, "alpha words") {
			untimedID = segment.ID
		}
		if strings.Contains(segment.Text, "Bravo words") {
			timedID = segment.ID
		}
	}
	if untimedID == 0 {
		t.Fatal("refinement dropped text from the source with no recording")
	}
	if err := store.DeleteRefinedSegmentText("merged", timedID, 1); err != nil {
		t.Fatalf("delete timed text: %v", err)
	}
	segments, err = store.GetSegments("merged")
	if err != nil {
		t.Fatal(err)
	}
	untimedID = 0
	for _, segment := range segments {
		if strings.Contains(segment.Text, "alpha words") {
			untimedID = segment.ID
		}
	}
	if untimedID == 0 {
		t.Fatal("timed delete rebuilt away the untimed segment")
	}
	if err := store.DeleteRefinedSegmentText("merged", untimedID, 0); err != nil {
		t.Fatalf("delete untimed text: %v", err)
	}
	// A refinement that starts after the deletion publishes.
	if _, _, err := publishRefinementForTest(store, "merged", RefinedTranscript(words), "test", words, BuildRefinedSegments(words)); err != nil {
		t.Fatalf("publish after untimed deletion: %v", err)
	}
	segments, err = store.GetSegments("merged")
	if err != nil {
		t.Fatal(err)
	}
	for _, segment := range segments {
		if strings.Contains(segment.Text, "alpha words") {
			t.Fatal("refinement brought back deleted untimed text")
		}
	}
}

func TestMergeFencesSourcesAndKeepsTheirSegmentsHidden(t *testing.T) {
	runParallel(t)
	store, err := openTestStore(filepath.Join(t.TempDir(), "merge-fence.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	for i, id := range []string{"a", "b"} {
		at := started.Add(time.Duration(i) * time.Hour)
		if err := store.CreateSession(id, at); err != nil {
			t.Fatal(err)
		}
		if err := store.EndSession(id, at.Add(time.Minute), "/audio/"+id+".mp3", ""); err != nil {
			t.Fatal(err)
		}
	}
	// Writers a source's merge overtakes: a refinement attempt that claimed
	// its transcription, one that started and has not claimed it, and a
	// summary.
	claimed, err := startAndClaimRefinementForTest(store, "a")
	if err != nil {
		t.Fatal(err)
	}
	unclaimed, err := store.StartRefinement("b", OwesRefinement)
	if err != nil {
		t.Fatal(err)
	}
	summary, err := store.StartSummary("a", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MergeSessions("merged", []string{"a", "b"}, started, started.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	merged, err := store.GetSession("merged")
	if err != nil {
		t.Fatal(err)
	}
	if merged.RefinementStatus != RefinementPending {
		t.Fatalf("merged refinement status = %q, want pending", merged.RefinementStatus)
	}
	generation, err := store.DeletionGeneration("a")
	if err != nil {
		t.Fatal(err)
	}
	if generation != 1 {
		t.Fatalf("merged source deletion generation = %d, want 1", generation)
	}
	// Each source names its recording and the fence numbers again, so only
	// the merged status refuses the writes below.
	if _, err := store.DB().Exec(`UPDATE sessions SET audio_path = '/audio/' || id || '.mp3', refinement_generation = deletion_generation, summary_generation = deletion_generation WHERE id IN ('a', 'b')`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StartRefinement("a", OwesRefinement); !errors.Is(err, ErrRefinementNotOwed) && !errors.Is(err, ErrRefinementRunning) {
		t.Fatalf("start refinement for merged source = %v, want refusal", err)
	}
	if _, ok, err := store.ClaimRefinement(unclaimed, "/audio/b.mp3"); ok || (err != nil && !errors.Is(err, ErrSuperseded)) {
		t.Fatalf("claim refinement for merged source = claimed:%t err:%v, want refused", ok, err)
	}
	if _, err := store.StartSummary("a", nil); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("start summary for merged source = %v, want refusal", err)
	}
	if err := store.UpdateSummary(summary, SummaryReadAt(generation), SummaryFields{Title: "stale", Summary: "stale", Preset: "default", SpeakerNames: "{}", Model: "test"}); !errors.Is(err, ErrSuperseded) {
		t.Fatalf("publish summary for merged source = %v, want refusal", err)
	}
	if _, _, err := store.PublishRefinement(claimed, "", "test", nil, nil); !errors.Is(err, ErrSuperseded) {
		t.Fatalf("publish refinement for merged source = %v, want refusal", err)
	}
	if _, err := store.DB().Exec(`INSERT INTO segments(session_id, speaker, text, start_time, end_time, timestamp) VALUES('a', 0, 'stale hidden text', 0, 1, ?)`, started.UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	segments, err := store.GetSegments("a")
	if err != nil {
		t.Fatal(err)
	}
	if len(segments) != 0 {
		t.Fatalf("merged source GET segments = %#v, want no stale segments", segments)
	}
}

func TestMergeWithoutRecordingsIsNoAudio(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession("source", started); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("source", started.Add(time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.MergeSessions("merged", []string{"source"}, started, started.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	merged, err := store.GetSession("merged")
	if err != nil {
		t.Fatal(err)
	}
	if merged.RefinementStatus != RefinementNoAudio {
		t.Fatalf("merged refinement status = %q, want no_audio", merged.RefinementStatus)
	}
}

func TestMergeCarriesAudioRemovalFromAGarbageCollectedSource(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession("gc-removed", started); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("gc-removed", started.Add(time.Minute), "/audio/gc-removed.mp3", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET audio_path = '', audio_removed_at = ? WHERE id = 'gc-removed'`, started.Add(time.Hour).UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if err := store.MergeSessions("merged", []string{"gc-removed"}, started, started.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	merged, err := store.GetSession("merged")
	if err != nil {
		t.Fatal(err)
	}
	if merged.AudioRemovedAt == "" {
		t.Fatal("merge with garbage-collected audio lost the removal marker")
	}
}

func TestLateRefinementPublicationAfterRemergeIsRefused(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	for i, id := range []string{"a", "b", "c"} {
		at := started.Add(time.Duration(i) * time.Hour)
		if err := store.CreateSession(id, at); err != nil {
			t.Fatal(err)
		}
		if err := store.EndSession(id, at.Add(time.Minute), "/audio/"+id+".mp3", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.MergeSessions("middle", []string{"b", "c"}, started.Add(time.Hour), started.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	claim, err := startAndClaimRefinementForTest(store, "middle")
	if err != nil {
		t.Fatalf("claim middle refinement: %v", err)
	}
	if err := store.MergeSessions("top", []string{"a", "middle"}, started, started.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	words := []RefinedWord{{RecordingPath: "/audio/b.mp3", RecordingSHA256: "b", Ordinal: 0, Text: "late secret", Start: 0, End: 1}}
	if _, _, err := store.PublishRefinement(claim, RefinedTranscript(words), "test", words, BuildRefinedSegments(words)); !errors.Is(err, ErrSuperseded) {
		t.Fatalf("late refinement publication = %v, want refusal", err)
	}
}
