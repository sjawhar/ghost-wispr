package storage

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

func TestPublishRefinementReplacesLiveSegmentsWithTimedWords(t *testing.T) {
	runParallel(t)
	store, err := openTestStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession("s1", started); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendSegment("s1", transcribe.Segment{Text: "live segment", StartTime: 0, EndTime: 1, Timestamp: started}); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("s1", started.Add(time.Minute), "recording.mp3", ""); err != nil {
		t.Fatal(err)
	}

	words := []RefinedWord{
		{RecordingPath: "recording.mp3", RecordingSHA256: "hash", RecordingOrdinal: 0, Ordinal: 0, Text: "Um", Speaker: 2, Start: 0, End: 0.2},
		{RecordingPath: "recording.mp3", RecordingSHA256: "hash", RecordingOrdinal: 0, Ordinal: 1, Text: "hello.", Speaker: 2, Start: 0.2, End: 0.7},
		{RecordingPath: "recording.mp3", RecordingSHA256: "hash", RecordingOrdinal: 0, Ordinal: 2, Text: "Goodbye.", Speaker: 3, Start: 1, End: 1.5},
	}
	segments := []RefinedSegment{
		{RecordingPath: "recording.mp3", RecordingSHA256: "hash", RecordingOrdinal: 0, FirstWordOrdinal: 0, LastWordOrdinal: 1, Speaker: 2, Text: "Um hello.", Start: 0, End: 0.7},
		{RecordingPath: "recording.mp3", RecordingSHA256: "hash", RecordingOrdinal: 0, FirstWordOrdinal: 2, LastWordOrdinal: 2, Speaker: 3, Text: "Goodbye.", Start: 1, End: 1.5},
	}

	revision, err := store.PublishRefinementAtGeneration("s1", "Um hello. Goodbye.", "nova-3", words, segments, 0)
	if err != nil {
		t.Fatalf("PublishRefinementAtGeneration: %v", err)
	}
	if revision != 1 {
		t.Fatalf("revision = %d, want 1", revision)
	}

	session, err := store.GetSession("s1")
	if err != nil {
		t.Fatal(err)
	}
	if session.RefinedRevision != revision || session.RefinedTranscript != "Um hello. Goodbye." || session.CanonicalTranscript != "Um hello. Goodbye." || session.TranscriptSource != TranscriptSourceRefined {
		t.Errorf("published session = %#v, want revision %d and refined canonical transcript", session, revision)
	}
	gotSegments, err := store.StoredSegments("s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(gotSegments) != 2 || gotSegments[0].Text != "Um hello." || gotSegments[0].TranscriptRevision != revision || gotSegments[0].RecordingPath != "recording.mp3" || gotSegments[0].FirstWordOrdinal != 0 || gotSegments[1].Speaker != 3 {
		t.Fatalf("refined segments = %#v, want two provenance-carrying segments", gotSegments)
	}
	gotWords, err := store.RefinedWords("s1", revision)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotWords) != len(words) || gotWords[0].Text != "Um" || gotWords[0].Speaker != 2 || gotWords[0].RecordingSHA256 != "hash" || gotWords[2].Ordinal != 2 {
		t.Fatalf("refined words = %#v, want timed word provenance", gotWords)
	}
}

// TestARefinementOwesTheSummaryOfTheOldNumbers fails if a refinement of a
// session outside any meeting leaves the speaker map its summary made from
// the live words (the speaker filter would answer with names of the old
// numbers), or leaves that summary as made rather than owed again
// (StartOwedSummary). It also fails if a summary, or a failure, of a run that
// read the live words before the refinement is stored after it, or if one
// that reads the refined words is not stored with its map.
func TestARefinementOwesTheSummaryOfTheOldNumbers(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	voiceSession(t, store, "s", meetingClock, meetingClock.Add(5*time.Minute), "s.mp3", []transcribe.Segment{
		{Speaker: 0, Text: "Morning, all.", StartTime: 0, EndTime: 1},
		{Speaker: 1, Text: "Ship it.", StartTime: 1, EndTime: 2},
	}, "{}")
	if _, err := store.MeetingForSession(t.Context(), "s"); err == nil {
		t.Fatal("control: s is in a meeting")
	}
	read := func() SummaryRead {
		t.Helper()
		_, _, read, err := store.CanonicalizeForSummary("s")
		if err != nil {
			t.Fatal(err)
		}
		return read
	}
	summarize := func(names string, read SummaryRead) error {
		return store.UpdateSummaryAtRead("s", "Standup", "We agreed to ship.", SummaryCompleted, "default", names, "a-model", read)
	}
	const live = `{"0":{"name":"Wen","confidence":"mentioned"}}`
	if err := summarize(live, read()); err != nil {
		t.Fatal(err)
	}
	if got := speakerMapOf(t, store, "s"); got != live {
		t.Fatalf("control: the summary of the live words left map %s, want %s", got, live)
	}
	slow := read()
	refineVoiceSession(t, store, "s", []RefinedWord{
		{RecordingPath: "s.mp3", RecordingSHA256: "hs", Ordinal: 0, Text: "Morning,", Speaker: 1, Start: 0, End: 0.5},
		{RecordingPath: "s.mp3", RecordingSHA256: "hs", Ordinal: 1, Text: "all.", Speaker: 1, Start: 0.5, End: 1},
		{RecordingPath: "s.mp3", RecordingSHA256: "hs", Ordinal: 2, Text: "Ship", Speaker: 0, Start: 1, End: 1.5},
		{RecordingPath: "s.mp3", RecordingSHA256: "hs", Ordinal: 3, Text: "it.", Speaker: 0, Start: 1.5, End: 2},
	})
	refined, err := store.GetSession("s")
	if err != nil {
		t.Fatal(err)
	}
	if refined.SpeakerNames != "{}" || refined.SummaryStatus != SummaryPending || refined.Summary != "We agreed to ship." {
		t.Errorf("after the refinement, map %s, summary %s %q; want {} and the summary owed again, its text kept", refined.SpeakerNames, refined.SummaryStatus, refined.Summary)
	}
	if err := summarize(live, slow); !errors.Is(err, ErrSummaryRevisionMoved) {
		t.Errorf("a summary that read the live words stored after the refinement with %v, want ErrSummaryRevisionMoved", err)
	}
	if _, err := store.FailSummaryAtRead("s", "summarization failed: model unavailable", slow); !errors.Is(err, ErrSummaryRevisionMoved) {
		t.Errorf("a failure of the run that read the live words stored after the refinement with %v, want ErrSummaryRevisionMoved", err)
	}
	if got, err := store.GetSession("s"); err != nil || got.SpeakerNames != "{}" || got.SummaryStatus != SummaryPending {
		t.Errorf("after the run that read the live words, map %s, summary %s (%v); want {} and still owed", got.SpeakerNames, got.SummaryStatus, err)
	}
	attempt, err := store.StartBackfillSummary("s")
	if err != nil {
		t.Fatalf("a backlog takes the owed summary: %v", err)
	}
	if _, err := store.StartOwedSummary("s"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("StartOwedSummary while a backlog makes the summary: %v, want sql.ErrNoRows", err)
	}
	const named = `{"1":{"name":"Wen","confidence":"mentioned"}}`
	fresh := read()
	if err := store.UpdateSummaryAtClaim("s", "Standup", "We agreed to ship.", SummaryCompleted, "default", named, "a-model", SummaryClaim{Generation: fresh.Generation, Revision: fresh.Revision, Attempt: attempt}); err != nil {
		t.Fatal(err)
	}
	if again, err := store.GetSession("s"); err != nil || again.SpeakerNames != named || again.SummaryStatus != SummaryCompleted {
		t.Errorf("after a summary of the refined words, map %s, summary %s (%v); want %s, completed", again.SpeakerNames, again.SummaryStatus, err, named)
	}
	if _, err := store.StartOwedSummary("s"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("StartOwedSummary after the new summary: %v, want sql.ErrNoRows", err)
	}
}

func TestDeleteRefinedSegmentTextDeletesOnlyTheSelectedRepeatedWords(t *testing.T) {
	runParallel(t)
	store, err := openTestStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession("s1", started); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("s1", started.Add(time.Minute), "recording.mp3", ""); err != nil {
		t.Fatal(err)
	}
	words := []RefinedWord{
		{RecordingPath: "recording.mp3", RecordingSHA256: "hash", Ordinal: 0, Text: "Repeat", Start: 0, End: 0.2},
		{RecordingPath: "recording.mp3", RecordingSHA256: "hash", Ordinal: 1, Text: "again.", Start: 0.2, End: 0.5},
		{RecordingPath: "recording.mp3", RecordingSHA256: "hash", Ordinal: 2, Text: "Repeat", Start: 1, End: 1.2},
		{RecordingPath: "recording.mp3", RecordingSHA256: "hash", Ordinal: 3, Text: "stays.", Start: 1.2, End: 1.5},
	}
	segments := BuildRefinedSegments(words)
	revision, err := store.PublishRefinementAtGeneration("s1", RefinedTranscript(words), "nova-3", words, segments, 0)
	if err != nil {
		t.Fatal(err)
	}
	before, err := store.GetSegments("s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != 2 {
		t.Fatalf("control: segments = %#v, want two repeated phrases", before)
	}

	if err := store.DeleteRefinedSegmentText("s1", before[0].ID, revision); err != nil {
		t.Fatalf("DeleteRefinedSegmentText: %v", err)
	}
	after, err := store.StoredSegments("s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 1 || after[0].Text != "Repeat stays." || after[0].FirstWordOrdinal != 2 {
		t.Fatalf("remaining segments = %#v, want only the selected occurrence removed", after)
	}
	session, err := store.GetSession("s1")
	if err != nil {
		t.Fatal(err)
	}
	if session.RefinedRevision != revision+1 {
		t.Fatalf("revision after deletion = %d, want %d", session.RefinedRevision, revision+1)
	}
	remaining, err := store.RefinedWords("s1", session.RefinedRevision)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 2 || remaining[0].Ordinal != 2 || remaining[1].Ordinal != 3 {
		t.Fatalf("remaining words = %#v, want only the selected occurrence removed", remaining)
	}
	if session.RefinementStatus != RefinementCompleted || session.RefinedTranscript != "Repeat stays." || session.CanonicalTranscript != "Repeat stays." || session.TranscriptSource != TranscriptSourceRefined {
		t.Fatalf("session after refined deletion = %#v, want the rebuilt refined transcript", session)
	}
	if err := store.DeleteRefinedSegmentText("s1", before[1].ID, revision); !errors.Is(err, ErrStaleTranscriptRevision) {
		t.Fatalf("stale selection after rebuilt ids = %v, want stale transcript revision", err)
	}
	spans, err := store.TextDeletionSpans("recording.mp3")
	if err != nil {
		t.Fatal(err)
	}
	if len(spans) != 1 || spans[0] != (TextDeletionSpan{AudioPath: "recording.mp3", Start: 0, End: 0.5, SHA256: "hash", Model: "nova-3"}) {
		t.Fatalf("text spans = %#v, want selected word span", spans)
	}
}

func TestAudioCutShiftsLaterRefinedWords(t *testing.T) {
	runParallel(t)
	store, err := openTestStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession("s1", started); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("s1", started.Add(time.Minute), "recording.mp3", ""); err != nil {
		t.Fatal(err)
	}
	words := []RefinedWord{
		{RecordingPath: "recording.mp3", RecordingSHA256: "before", Ordinal: 0, Text: "Cut.", Start: 0, End: 0.5},
		{RecordingPath: "recording.mp3", RecordingSHA256: "before", Ordinal: 1, Text: "Later.", Start: 1, End: 1.5},
	}
	revision, err := store.PublishRefinementAtGeneration("s1", RefinedTranscript(words), "nova-3", words, BuildRefinedSegments(words), 0)
	if err != nil {
		t.Fatal(err)
	}
	segments, err := store.GetSegments("s1")
	if err != nil {
		t.Fatal(err)
	}
	span := DeletedSpan{SessionID: "s1", AudioPath: "recording.mp3", SessionAudioPath: "recording.mp3", Start: 0, End: 0.5, SHA256Before: "before", SHA256After: "after"}
	if err := store.DeleteRefinedSegmentAudio("s1", segments[0].ID, revision, &span); err != nil {
		t.Fatalf("DeleteRefinedSegmentAudio: %v", err)
	}
	if err := store.MarkSpliceComplete(&span); err != nil {
		t.Fatalf("MarkSpliceComplete: %v", err)
	}
	session, err := store.GetSession("s1")
	if err != nil {
		t.Fatal(err)
	}
	remaining, err := store.RefinedWords("s1", session.RefinedRevision)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 1 || remaining[0].Text != "Later." || remaining[0].Start != 0.5 || remaining[0].End != 1 || remaining[0].RecordingSHA256 != "after" {
		t.Fatalf("words after splice = %#v, want later word shifted to the new recording", remaining)
	}
	afterSegments, err := store.GetSegments("s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(afterSegments) != 1 || afterSegments[0].StartTime != 0.5 || afterSegments[0].EndTime != 1 {
		t.Fatalf("segments after splice = %#v, want shifted timed segment", afterSegments)
	}
}

func TestDeleteRefinedSegmentRefusesStaleRevision(t *testing.T) {
	runParallel(t)
	store, err := openTestStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession("s1", started); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("s1", started.Add(time.Minute), "recording.mp3", ""); err != nil {
		t.Fatal(err)
	}
	words := []RefinedWord{{RecordingPath: "recording.mp3", RecordingSHA256: "hash", Ordinal: 0, Text: "Keep.", Start: 0, End: 0.5}}
	revision, err := store.PublishRefinementAtGeneration("s1", RefinedTranscript(words), "nova-3", words, BuildRefinedSegments(words), 0)
	if err != nil {
		t.Fatal(err)
	}
	segments, err := store.GetSegments("s1")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteRefinedSegmentText("s1", segments[0].ID, revision+1); !errors.Is(err, ErrStaleTranscriptRevision) {
		t.Fatalf("stale refined delete = %v, want stale transcript revision", err)
	}
	remaining, err := store.RefinedWords("s1", revision)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 1 {
		t.Fatalf("stale revision deleted words: %#v", remaining)
	}
}
