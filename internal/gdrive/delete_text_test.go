package gdrive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/storage/storagetest"
)

const textSecret = "bravo text secret"

// recordingHash is the SHA-256 of the recording at path.
func recordingHash(t *testing.T, path string) string {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(contents)
	return hex.EncodeToString(sum[:])
}

func deleteRefinedAudioForTest(t *testing.T, store *storage.SQLiteStore, sessionID string, liveSegmentID int64, span *storage.DeletedSpan) error {
	t.Helper()
	index, revision, segments := publishRefinedSegmentsForTest(t, store, sessionID, liveSegmentID, span.AudioPath, span.SHA256Before)
	return store.DeleteRefinedSegmentAudio(sessionID, segments[index].ID, revision, span)
}

func deleteRefinedTextForTest(t *testing.T, store *storage.SQLiteStore, sessionID string, liveSegmentID int64, span storage.TextDeletionSpan) error {
	t.Helper()
	index, revision, segments := publishRefinedSegmentsForTest(t, store, sessionID, liveSegmentID, span.AudioPath, span.SHA256)
	return store.DeleteRefinedSegmentText(sessionID, segments[index].ID, revision)
}

func publishRefinedSegmentsForTest(t *testing.T, store *storage.SQLiteStore, sessionID string, liveSegmentID int64, recordingPath, recordingHash string) (int, int, []storageSegmentForTest) {
	t.Helper()
	live, err := store.GetSegments(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	index := -1
	words := make([]storage.RefinedWord, 0, len(live))
	refined := make([]storage.RefinedSegment, 0, len(live))
	for i := range live {
		segment := &live[i]
		if segment.ID == liveSegmentID {
			index = i
		}
		words = append(words, storage.RefinedWord{
			RecordingPath: recordingPath, RecordingSHA256: recordingHash, Ordinal: i,
			Text: segment.Text, Speaker: segment.Speaker, Start: segment.StartTime, End: segment.EndTime,
		})
		refined = append(refined, storage.RefinedSegment{
			RecordingPath: recordingPath, RecordingSHA256: recordingHash, FirstWordOrdinal: i, LastWordOrdinal: i,
			Text: segment.Text, Speaker: segment.Speaker, Start: segment.StartTime, End: segment.EndTime,
		})
	}
	if index < 0 {
		t.Fatalf("live segment %d not found", liveSegmentID)
	}
	revision, _, err := storagetest.PublishRefinement(store, sessionID, storage.RefinedTranscript(words), "test", words, refined)
	if err != nil {
		t.Fatal(err)
	}
	segments, err := store.GetSegments(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]storageSegmentForTest, len(segments))
	for i := range segments {
		out[i] = storageSegmentForTest{ID: segments[i].ID}
	}
	return index, revision, out
}

type storageSegmentForTest struct {
	ID int64
}

// folderFiles returns the id and content of each file in folder, by name,
// failing the test if a name has another number of copies than one.
func folderFiles(t *testing.T, wire *wireDrive, folder string) map[string]wireFile {
	t.Helper()
	files := map[string]wireFile{}
	for name, copies := range wire.in(folder) {
		if len(copies) != 1 {
			t.Fatalf("folder %s holds %d copies of %s, want 1", folder, len(copies), name)
		}
		files[name] = *copies[0]
	}
	return files
}

// deleteTextFrom deletes, with "Delete text", the segment of session id
// holding textSecret, which recording holds from 1 to 2 s, and stands in for
// the refinement and summary that follow: refinement done, and the summary
// made again as summary ("" for one that came back empty).
func deleteTextFrom(t *testing.T, store *storage.SQLiteStore, id, recording, summary string) {
	t.Helper()
	segments, err := store.GetSegments(id)
	if err != nil {
		t.Fatal(err)
	}
	var secretID int64
	for i := range segments {
		if strings.Contains(segments[i].Text, textSecret) {
			secretID = segments[i].ID
		}
	}
	if secretID == 0 {
		t.Fatalf("control: session %s has no segment holding the secret", id)
	}
	if err := deleteRefinedTextForTest(t, store, id, secretID, storage.TextDeletionSpan{AudioPath: recording, Start: 1, End: 2, SHA256: recordingHash(t, recording)}); err != nil {
		t.Fatalf("delete refined text: %v", err)
	}
	status := storage.SummaryCompleted
	if summary == "" {
		status = storage.SummaryFailed
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET refinement_status = ?, summary_status = ?, summary = ? WHERE id = ?`,
		storage.RefinementCompleted, status, summary, id); err != nil {
		t.Fatal(err)
	}
}

// TestDeleteTextUpdatesTheDriveDocumentsInPlace fails if the sync after
// "Delete text" replaces or deletes a Drive file, leaves the words in the
// current transcript or summary, or touches the recording: the three file
// ids stay, and the documents are updated in place.
func TestDeleteTextUpdatesTheDriveDocumentsInPlace(t *testing.T) {
	for _, tc := range []struct {
		name    string
		summary string
	}{
		{name: "summary made again", summary: "The standup summary, made again."},
		{name: "summary came back empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openStore(t)
			const id = "20261112090000"
			recording, _ := round2Session(t, store, id, []string{"alpha stays.", textSecret + ".", "charlie stays."})
			if err := storagetest.StoreSummary(store, id, storage.SummaryFields{Title: "Standup", Summary: "The summary names the " + textSecret + ".", Preset: "default", SpeakerNames: "{}", Model: ""}); err != nil {
				t.Fatal(err)
			}
			wire, syncer := newWireDrive(t)
			o := NewOrchestrator(syncer, store)
			folder := syncedSession(t, store, o, id)
			before := folderFiles(t, wire, folder)
			for _, name := range []string{"transcript.md", "summary.md"} {
				if !strings.Contains(string(before[name].Content), textSecret) {
					t.Fatalf("control: Drive's %s does not hold the words before the deletion: %q", name, before[name].Content)
				}
			}
			recordingName := "audio-" + id + ".mp3"
			if _, ok := before[recordingName]; !ok || len(before) != 3 {
				t.Fatalf("control: the folder holds %d files, want transcript, summary and %s", len(before), recordingName)
			}
			recordingBefore := recordingHash(t, recording)

			deleteTextFrom(t, store, id, recording, tc.summary)
			if err := o.SyncSession(context.Background(), id); err != nil {
				t.Fatalf("sync after Delete text: %v", err)
			}

			after := folderFiles(t, wire, folder)
			if len(after) != 3 {
				t.Errorf("the folder holds %d files after Delete text, want the same 3", len(after))
			}
			for name, file := range before {
				if after[name].ID != file.ID {
					t.Errorf("%s has id %s after Delete text, want the same id %s", name, after[name].ID, file.ID)
				}
			}
			for _, name := range []string{"transcript.md", "summary.md"} {
				if strings.Contains(string(after[name].Content), textSecret) {
					t.Errorf("Drive's current %s still holds the deleted words: %q", name, after[name].Content)
				}
			}
			if !strings.Contains(string(after["transcript.md"].Content), "charlie stays.") {
				t.Errorf("Drive's transcript lost the words it keeps: %q", after["transcript.md"].Content)
			}
			if !bytes.Equal(after[recordingName].Content, before[recordingName].Content) || after[recordingName].RevisionCount != before[recordingName].RevisionCount {
				t.Error("the sync after Delete text changed the recording on Drive")
			}
			if got := recordingHash(t, recording); got != recordingBefore {
				t.Errorf("the local recording's SHA-256 is %s after Delete text, want %s", got, recordingBefore)
			}
			if state, _ := sessionState(t, store, id); state != storage.SyncStateSynced {
				t.Errorf("sync state %q after the sync, want synced", state)
			}
			if wire.deletes != 0 || len(wire.deletedIDs) != 0 {
				t.Errorf("the sync after Delete text deleted Drive files: %v", wire.deletedIDs)
			}
		})
	}
}

// TestDeleteTextRenamesTheDriveFolderForTheRegeneratedTitle fails if the
// folder's old title still holds deleted words after Delete text: it is part
// of the current Drive view, though its id and all files must stay.
func TestDeleteTextRenamesTheDriveFolderForTheRegeneratedTitle(t *testing.T) {
	store := openStore(t)
	const id = "20261112100000"
	recording, _ := round2Session(t, store, id, []string{"alpha stays.", textSecret + "."})
	if err := storagetest.StoreSummary(store, id, storage.SummaryFields{Title: "About " + textSecret, Summary: "summary " + textSecret, Preset: "default", SpeakerNames: "{}", Model: ""}); err != nil {
		t.Fatal(err)
	}
	wire, syncer := newWireDrive(t)
	o := NewOrchestrator(syncer, store)
	folder := syncedSession(t, store, o, id)
	if got := wire.find(folder).Name; !strings.Contains(got, "bravo-text-secret") {
		t.Fatalf("control: folder name %q does not hold the deleted words", got)
	}

	deleteTextFrom(t, store, id, recording, "clean summary")
	if _, err := store.DB().Exec(`UPDATE sessions SET title = 'Clean office meeting' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if err := o.SyncSession(context.Background(), id); err != nil {
		t.Fatalf("sync after Delete text: %v", err)
	}
	if got := wire.find(folder).Name; got != "2026-11-06-clean-office-meeting" {
		t.Errorf("folder %s name = %q, want its regenerated title", folder, got)
	}
}

// TestDeleteTextUpdatesMergedSourceFoldersInPlace fails if "Delete text" in
// a merged session leaves the words in the current documents of a source
// session's own Drive folder, which the merge left on Drive, or replaces
// any file there.
func TestDeleteTextUpdatesMergedSourceFoldersInPlace(t *testing.T) {
	store := openStore(t)
	recA, _ := round2Session(t, store, "20261112080000", []string{"alpha stays.", textSecret + "."})
	if err := storagetest.StoreSummary(store, "20261112080000", storage.SummaryFields{Title: "About " + textSecret, Summary: "The summary names the " + textSecret + ".", Preset: "default", SpeakerNames: "{}", Model: ""}); err != nil {
		t.Fatal(err)
	}
	_, _ = round2Session(t, store, "20261112083000", []string{"charlie stays."})
	// Source B started after A, so A's segments are attributed to A.
	if _, err := store.DB().Exec(`UPDATE sessions SET started_at = ? WHERE id = '20261112083000'`, time.Date(2026, 11, 6, 15, 30, 0, 0, time.UTC).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	wire, syncer := newWireDrive(t)
	o := NewOrchestrator(syncer, store)
	folderA := syncedSession(t, store, o, "20261112080000")
	if got := wire.find(folderA).Name; got != "2026-11-06-about-bravo-text-secret" {
		t.Fatalf("control: source folder %s name = %q, want its old title", folderA, got)
	}
	_ = syncedSession(t, store, o, "20261112083000")
	const merged = "20261112080000-merged"
	started := time.Date(2026, 11, 6, 15, 0, 0, 0, time.UTC)
	if err := store.MergeSessions(merged, []string{"20261112080000", "20261112083000"}, started, started.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Canonicalize(merged); err != nil {
		t.Fatal(err)
	}
	if err := storagetest.StoreSummary(store, merged, storage.SummaryFields{Title: "Merged", Summary: "merged summary", Preset: "default", SpeakerNames: "{}", Model: ""}); err != nil {
		t.Fatal(err)
	}
	mergedFolder := syncedSession(t, store, o, merged)
	sourceBefore := folderFiles(t, wire, folderA)
	if !strings.Contains(string(sourceBefore["transcript.md"].Content), textSecret) || !strings.Contains(string(sourceBefore["summary.md"].Content), textSecret) {
		t.Fatal("control: the source folder's documents do not hold the words before the deletion")
	}

	deleteTextFrom(t, store, merged, recA, "merged summary, made again")
	if err := o.SyncSession(context.Background(), merged); err != nil {
		t.Fatalf("sync after Delete text: %v", err)
	}

	for folder, before := range map[string]map[string]wireFile{folderA: sourceBefore} {
		after := folderFiles(t, wire, folder)
		for name, file := range before {
			if after[name].ID != file.ID {
				t.Errorf("source folder %s: %s has id %s, want the same id %s", folder, name, after[name].ID, file.ID)
			}
			if strings.Contains(string(after[name].Content), textSecret) {
				t.Errorf("source folder %s: the current %s still holds the deleted words: %q", folder, name, after[name].Content)
			}
		}
		if !strings.Contains(string(after["transcript.md"].Content), "alpha stays.") {
			t.Errorf("source folder %s: the transcript lost the words it keeps: %q", folder, after["transcript.md"].Content)
		}
	}
	if got := wire.find(folderA).Name; got != "2026-11-06-untitled" {
		t.Errorf("source folder %s name = %q, want untitled after its scrubbed title", folderA, got)
	}
	for name, file := range folderFiles(t, wire, mergedFolder) {
		if name != "transcript.md" && name != "summary.md" {
			continue
		}
		if strings.Contains(string(file.Content), textSecret) {
			t.Errorf("merged folder: the current %s still holds the deleted words", name)
		}
	}
	if len(wire.deletedIDs) != 0 {
		t.Errorf("Delete text deleted Drive files: %v", wire.deletedIDs)
	}
	// Refreshed once, the source owes nothing: the sweep leaves it alone.
	ids, err := store.GetSessionsNeedingSync()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if id == "20261112080000" {
			t.Errorf("the refreshed source is still listed for the sweep: %v", ids)
		}
	}
}

// TestASourceFolderTheSyncCouldNotReachIsRefreshedByTheSweep fails if a
// merged source's Drive folder that was in the trash when the merged
// session synced after "Delete text" is forgotten: once restored, the
// sweep must update its documents in place.
func TestASourceFolderTheSyncCouldNotReachIsRefreshedByTheSweep(t *testing.T) {
	store := openStore(t)
	recA, _ := round2Session(t, store, "20261112070000", []string{"alpha stays.", textSecret + "."})
	_, _ = round2Session(t, store, "20261112073000", []string{"charlie stays."})
	wire, syncer := newWireDrive(t)
	o := NewOrchestrator(syncer, store)
	folderA := syncedSession(t, store, o, "20261112070000")
	_ = syncedSession(t, store, o, "20261112073000")
	const merged = "20261112070000-merged"
	started := time.Date(2026, 11, 6, 15, 0, 0, 0, time.UTC)
	if err := store.MergeSessions(merged, []string{"20261112070000", "20261112073000"}, started, started.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Canonicalize(merged); err != nil {
		t.Fatal(err)
	}
	_ = syncedSession(t, store, o, merged)

	wire.trash(folderA)
	deleteTextFrom(t, store, merged, recA, "merged summary")
	if owed, err := store.DriveDocumentsOwed(merged); err != nil || !slices.Contains(owed, "20261112070000") {
		t.Fatalf("control: after Delete text the source's folder is not owed its documents: %v (%v)", owed, err)
	}
	if err := o.SyncSession(context.Background(), merged); err == nil {
		t.Error("the sync reported success though a source folder it owed documents is in the trash")
	}
	ids, err := store.GetSessionsNeedingSync()
	if err != nil {
		t.Fatal(err)
	}
	listed := false
	for _, id := range ids {
		listed = listed || id == "20261112070000"
	}
	if !listed {
		t.Fatalf("a source whose folder the sync could not reach is not listed for the sweep: %v", ids)
	}

	wire.mu.Lock()
	delete(wire.trashed, folderA)
	wire.mu.Unlock()
	sweep(t, store, o)
	if got := string(folderFiles(t, wire, folderA)["transcript.md"].Content); strings.Contains(got, textSecret) {
		t.Errorf("after the folder came back and the sweep ran, its transcript still holds the words: %q", got)
	}
}
