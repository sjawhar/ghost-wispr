package gdrive

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/api/drive/v3"

	"github.com/sjawhar/ghost-wispr/internal/meetingnotes"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// notesSession is the one session of the meeting notedMeeting makes.
const notesSession = "20261110100000"

// notesMeetingStart is when the meeting notedMeeting makes starts.
var notesMeetingStart = time.Date(2026, 11, 10, 9, 55, 0, 0, time.UTC)

// notedMeeting makes, in store, ended session notesSession at 10:00 on 10
// November and the meeting over it from notesMeetingStart to 11:00, with
// a first notes version whose bottom line starts with bottomLine, titled
// title. It returns the meeting's id.
func notedMeeting(t *testing.T, store *storage.SQLiteStore, title, bottomLine string) string {
	t.Helper()
	started := notesMeetingStart.Add(5 * time.Minute)
	if err := store.CreateSession(notesSession, started); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendSegment(notesSession, transcribe.Segment{Text: "We met.", EndTime: 2, Timestamp: started}); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession(notesSession, started.Add(time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	m, err := store.CreateMeetingOver(t.Context(), notesMeetingStart, notesMeetingStart.Add(65*time.Minute))
	if err != nil {
		t.Fatalf("CreateMeetingOver: %v", err)
	}
	if version := newNotesVersion(t, store, m.ID, title, bottomLine); version != 1 {
		t.Fatalf("control: the first notes version is %d, want 1", version)
	}
	return m.ID
}

// newNotesVersion stores the next version of meeting id's notes, titled
// title, whose bottom line starts with bottomLine, and returns its number.
func newNotesVersion(t *testing.T, store *storage.SQLiteStore, id, title, bottomLine string) int {
	t.Helper()
	ctx := t.Context()
	generation, err := store.StartMeetingNotes(ctx, id)
	if err != nil {
		t.Fatalf("StartMeetingNotes: %v", err)
	}
	notes := &storage.Notes{BottomLine: []string{bottomLine, "QA signs off on Thursday.", "The docs ship with it."}}
	version, err := store.StoreMeetingNotes(ctx, id, generation, title, notes)
	if err != nil {
		t.Fatalf("StoreMeetingNotes: %v", err)
	}
	return version
}

// readMeeting reads meeting id, failing the test if it cannot.
func readMeeting(t *testing.T, store *storage.SQLiteStore, id string) storage.Meeting {
	t.Helper()
	m, err := store.Meeting(t.Context(), id)
	if err != nil {
		t.Fatalf("Meeting %s: %v", id, err)
	}
	return m
}

// emptyTheNotes stands in for a deletion in the meeting's session ("Delete
// text"), which moves the session's deletion generation: the meeting's notes
// are emptied, as a new version.
func emptyTheNotes(t *testing.T, store *storage.SQLiteStore) {
	t.Helper()
	if _, err := store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = ?`, notesSession); err != nil {
		t.Fatalf("delete in session %s: %v", notesSession, err)
	}
}

// syncMeetings runs SyncMeetings, failing the test on its error.
func syncMeetings(t *testing.T, o *Orchestrator) {
	t.Helper()
	if err := o.SyncMeetings(context.Background()); err != nil {
		t.Fatalf("SyncMeetings: %v", err)
	}
}

// notesDrive is fakeDrive with the Drive file operations that replace a
// meeting's notes: an upload makes a file of a new id, and a delete removes
// the file, as Drive's Files.Delete removes a file with its revisions.
// failDeletes makes each delete fail, as a sync cut off between its upload
// and its deletes does; failVerifies each verify, as a sync cut off between
// its upload and its verify does.
type notesDrive struct {
	*fakeDrive
	failDeletes  bool
	failVerifies bool
	deleted      []string
}

func newNotesDrive() *notesDrive { return &notesDrive{fakeDrive: newFakeDrive()} }

var (
	errDeleteCut = errors.New("delete cut off")
	errVerifyCut = errors.New("verify cut off")
)

// CheckFolder returns nil for a folder the fake holds.
func (d *notesDrive) CheckFolder(ctx context.Context, folderID string) error {
	if on, _ := d.FolderOnDrive(ctx, folderID); !on {
		return fmt.Errorf("folder %s is not on Drive", folderID)
	}
	return nil
}

func (d *notesDrive) ListFolderFiles(_ context.Context, folderID string) ([]*drive.File, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	files := d.folders[folderID]
	listed := make([]*drive.File, 0, len(files))
	for i := range files {
		listed = append(listed, &drive.File{
			Id: files[i].ID, Name: files[i].Name, ModifiedTime: files[i].ModifiedTime.Format(time.RFC3339Nano),
			AppProperties: map[string]string{contentHashProperty: files[i].ContentHash},
		})
	}
	return listed, nil
}

func (d *notesDrive) UploadFile(_ context.Context, folderID string, file *SyncFile) (string, error) {
	if d.onUpload != nil {
		d.onUpload()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.put(folderID, file); err != nil {
		return "", err
	}
	files := d.folders[folderID]
	return files[len(files)-1].ID, nil
}

func (d *notesDrive) VerifyFile(_ context.Context, fileID string, expected *SyncFile) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failVerifies {
		return fmt.Errorf("verify %s: %w", fileID, errVerifyCut)
	}
	for _, files := range d.folders {
		for i := range files {
			if files[i].ID != fileID {
				continue
			}
			if files[i].ContentHash != expected.SHA256 {
				return fmt.Errorf("file %s does not hold content hash %q", fileID, expected.SHA256)
			}
			return nil
		}
	}
	return fmt.Errorf("file %s is not on Drive", fileID)
}

func (d *notesDrive) DeleteFile(_ context.Context, fileID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failDeletes {
		return fmt.Errorf("delete %s: %w", fileID, errDeleteCut)
	}
	for folder, files := range d.folders {
		kept := files[:0]
		for i := range files {
			if files[i].ID != fileID {
				kept = append(kept, files[i])
			}
		}
		d.folders[folder] = kept
	}
	d.deleted = append(d.deleted, fileID)
	return nil
}

// notesCopies returns the ids of the notes.md files in folder folder.
func (d *notesDrive) notesCopies(folder string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var ids []string
	for i := range d.folders[folder] {
		if d.folders[folder][i].Name == meetingNotesFile {
			ids = append(ids, d.folders[folder][i].ID)
		}
	}
	return ids
}

// gone reports whether file id was deleted and no folder holds it.
func (d *notesDrive) gone(id string) bool {
	d.mu.Lock()
	deleted := slices.Contains(d.deleted, id)
	d.mu.Unlock()
	for folder := range d.folderIDs() {
		if slices.Contains(d.notesCopies(folder), id) {
			return false
		}
	}
	return deleted
}

// folderIDs returns the ids of the folders the fake holds.
func (d *notesDrive) folderIDs() map[string]bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	ids := make(map[string]bool, len(d.folders))
	for id := range d.folders {
		ids[id] = true
	}
	return ids
}

// TestAMeetingsNotesGoToAFolderOfItsOwn fails if SyncMeetings does not put a
// meeting's current notes, as a person reads them, in notes.md in a Drive
// folder of the meeting's own, record that folder and the version as
// synced, or uploads a synced meeting again.
func TestAMeetingsNotesGoToAFolderOfItsOwn(t *testing.T) {
	store := openStore(t)
	id := notedMeeting(t, store, "Release planning", "The release moves to Friday.")
	drive := newFakeDrive()
	o := NewOrchestrator(drive, store)

	syncMeetings(t, o)

	m := readMeeting(t, store, id)
	if m.SyncState != storage.SyncStateSynced || m.GDriveFolderID == "" {
		t.Fatalf("after the sync: %q in folder %q, want synced in a folder", m.SyncState, m.GDriveFolderID)
	}
	if len(drive.folders) != 1 {
		t.Errorf("Drive holds %d folders, want the meeting's one", len(drive.folders))
	}
	if files := drive.files(m.GDriveFolderID); len(files) != 1 {
		t.Errorf("the meeting's folder holds %d files, want notes.md alone", len(files))
	}
	_, content := document(t, drive, m.GDriveFolderID, "notes.md")
	for _, want := range []string{"# Release planning\n", "## Bottom line\n\n- The release moves to Friday.\n"} {
		if !strings.Contains(content, want) {
			t.Errorf("notes.md lacks %q:\n%s", want, content)
		}
	}

	uploaded := drive.uploaded
	syncMeetings(t, o)
	if drive.uploaded != uploaded {
		t.Errorf("a second sweep uploaded %d files for a synced meeting, want none", drive.uploaded-uploaded)
	}
}

// TestANewMeetingNotesVersionReplacesTheFile fails if a new notes version
// leaves the earlier version's notes.md on Drive, whose revisions would keep
// its text, or leaves the folder other than one notes.md holding the new
// version alone, in the same folder.
func TestANewMeetingNotesVersionReplacesTheFile(t *testing.T) {
	store := openStore(t)
	id := notedMeeting(t, store, "Release planning", "The release moves to Friday.")
	drive := newNotesDrive()
	o := NewOrchestrator(drive, store)
	syncMeetings(t, o)
	folder := readMeeting(t, store, id).GDriveFolderID
	before, _ := document(t, drive.fakeDrive, folder, "notes.md")

	if version := newNotesVersion(t, store, id, "Release planning", "The release moves to Monday."); version != 2 {
		t.Fatalf("control: the new notes version is %d, want 2", version)
	}
	syncMeetings(t, o)

	m := readMeeting(t, store, id)
	if m.SyncState != storage.SyncStateSynced || m.GDriveFolderID != folder || len(drive.folders) != 1 {
		t.Errorf("after the new version's sync: %q in folder %q of %d; want synced in %s, the one folder", m.SyncState, m.GDriveFolderID, len(drive.folders), folder)
	}
	after, content := document(t, drive.fakeDrive, folder, "notes.md")
	if after == before || !drive.gone(before) {
		t.Errorf("notes.md is file %s after the new version, and file %s gone: %v; want a new file, and %s deleted", after, before, drive.gone(before), before)
	}
	if !strings.Contains(content, "- The release moves to Monday.\n") || strings.Contains(content, "Friday") {
		t.Errorf("notes.md after the new version:\n%s\nwant version 2's bottom line and none of version 1's", content)
	}
}

// TestAnEmptiedMeetingNotesVersionReplacesTheFile fails if the version a
// deletion makes by emptying a meeting's notes leaves the file that held the
// notes it emptied on Drive (its revisions keep them), leaves notes.md
// holding them, is not recorded synced, or leaves a second file.
func TestAnEmptiedMeetingNotesVersionReplacesTheFile(t *testing.T) {
	store := openStore(t)
	id := notedMeeting(t, store, "Release planning", "The release moves to Friday.")
	drive := newNotesDrive()
	o := NewOrchestrator(drive, store)
	syncMeetings(t, o)
	folder := readMeeting(t, store, id).GDriveFolderID
	before, _ := document(t, drive.fakeDrive, folder, "notes.md")

	emptyTheNotes(t, store)
	if m := readMeeting(t, store, id); m.NotesVersion != 2 || m.NotesJSON != "" || m.SyncState != storage.SyncStatePending {
		t.Fatalf("control: after the deletion version %d, notes %q, %q; want version 2 emptied and pending", m.NotesVersion, m.NotesJSON, m.SyncState)
	}
	syncMeetings(t, o)

	if m := readMeeting(t, store, id); m.SyncState != storage.SyncStateSynced || m.GDriveFolderID != folder {
		t.Errorf("after the emptied version's sync: %q in folder %q, want synced in %s", m.SyncState, m.GDriveFolderID, folder)
	}
	after, content := document(t, drive.fakeDrive, folder, "notes.md")
	if after == before || !drive.gone(before) {
		t.Errorf("notes.md is file %s after the emptied version, and file %s gone: %v; want a new file, and %s deleted", after, before, drive.gone(before), before)
	}
	if strings.Contains(content, "Friday") || !strings.Contains(content, "a deletion emptied them") {
		t.Errorf("notes.md after the emptied version:\n%s\nwant it to say the notes were emptied, with none of their words", content)
	}
}

// TestTheFirstMeetingNotesAfterADeletionReplaceTheFile fails if the first
// notes made after a deletion, synced before the emptied version reached
// Drive, leave the file of the notes before the deletion on Drive, or leave
// the folder other than one notes.md holding the new notes alone.
func TestTheFirstMeetingNotesAfterADeletionReplaceTheFile(t *testing.T) {
	store := openStore(t)
	id := notedMeeting(t, store, "Release planning", "The release moves to Friday.")
	drive := newNotesDrive()
	o := NewOrchestrator(drive, store)
	syncMeetings(t, o)
	folder := readMeeting(t, store, id).GDriveFolderID
	before, _ := document(t, drive.fakeDrive, folder, "notes.md")

	emptyTheNotes(t, store)
	if version := newNotesVersion(t, store, id, "Release planning", "The release moves to Monday."); version != 3 {
		t.Fatalf("control: the notes after the deletion are version %d, want 3", version)
	}
	syncMeetings(t, o)

	if m := readMeeting(t, store, id); m.SyncState != storage.SyncStateSynced || m.GDriveFolderID != folder {
		t.Errorf("after version 3's sync: %q in folder %q, want synced in %s", m.SyncState, m.GDriveFolderID, folder)
	}
	after, content := document(t, drive.fakeDrive, folder, "notes.md")
	if after == before || !drive.gone(before) {
		t.Errorf("notes.md is file %s after the deletion's notes, and file %s gone: %v; want a new file, and %s deleted", after, before, drive.gone(before), before)
	}
	if !strings.Contains(content, "- The release moves to Monday.\n") || strings.Contains(content, "Friday") {
		t.Errorf("notes.md after the deletion's notes:\n%s\nwant version 3's bottom line and none of version 1's", content)
	}
}

// TestAMeetingNotesSyncCutOffBetweenUploadAndDeleteIsFinishedNext fails if
// a sync cut off after it uploaded a deletion's version and before it
// deleted the earlier file is recorded other than failed, or if the next
// sync does not find that upload, keep it and delete the earlier file.
func TestAMeetingNotesSyncCutOffBetweenUploadAndDeleteIsFinishedNext(t *testing.T) {
	store := openStore(t)
	id := notedMeeting(t, store, "Release planning", "The release moves to Friday.")
	drive := newNotesDrive()
	o := NewOrchestrator(drive, store)
	syncMeetings(t, o)
	folder := readMeeting(t, store, id).GDriveFolderID
	before, _ := document(t, drive.fakeDrive, folder, "notes.md")
	emptyTheNotes(t, store)

	drive.failDeletes = true
	if err := o.SyncMeetings(context.Background()); !errors.Is(err, errDeleteCut) {
		t.Fatalf("SyncMeetings with every delete failing: %v, want the delete's error", err)
	}
	copies := drive.notesCopies(folder)
	if m := readMeeting(t, store, id); m.SyncState != storage.SyncStateFailed || len(copies) != 2 || !slices.Contains(copies, before) {
		t.Fatalf("after the cut-off sync: %q, notes.md files %v; want failed, with %s and the upload", m.SyncState, copies, before)
	}
	uploaded := copies[0]
	if uploaded == before {
		uploaded = copies[1]
	}
	uploads := drive.uploaded

	drive.failDeletes = false
	syncMeetings(t, o)

	if m := readMeeting(t, store, id); m.SyncState != storage.SyncStateSynced || m.GDriveFolderID != folder {
		t.Errorf("after the next sync: %q in folder %q, want synced in %s", m.SyncState, m.GDriveFolderID, folder)
	}
	after, content := document(t, drive.fakeDrive, folder, "notes.md")
	if after != uploaded || drive.uploaded != uploads || !drive.gone(before) {
		t.Errorf("after the next sync notes.md is %s, with %d more uploads, and %s gone: %v; want the cut-off sync's upload %s kept, none more, and %s deleted",
			after, drive.uploaded-uploads, before, drive.gone(before), uploaded, before)
	}
	if strings.Contains(content, "Friday") || !strings.Contains(content, "a deletion emptied them") {
		t.Errorf("notes.md after the next sync:\n%s\nwant the emptied version alone", content)
	}
}

// TestAMeetingNotesUploadCutOffBeforeItsVerifyIsResumedFromItsRecord fails if
// a sync cut off after it uploaded a new version and before it verified the
// upload has not recorded that upload as the version's notes.md, or if the
// next sync does not keep that recorded upload, with no upload more, and
// delete the earlier file.
func TestAMeetingNotesUploadCutOffBeforeItsVerifyIsResumedFromItsRecord(t *testing.T) {
	store := openStore(t)
	id := notedMeeting(t, store, "Release planning", "The release moves to Friday.")
	drive := newNotesDrive()
	o := NewOrchestrator(drive, store)
	syncMeetings(t, o)
	folder := readMeeting(t, store, id).GDriveFolderID
	before, _ := document(t, drive.fakeDrive, folder, "notes.md")
	newNotesVersion(t, store, id, "Release planning", "The release moves to Monday.")

	drive.failVerifies = true
	if err := o.SyncMeetings(context.Background()); !errors.Is(err, errVerifyCut) {
		t.Fatalf("SyncMeetings with every verify failing: %v, want the verify's error", err)
	}
	copies := drive.notesCopies(folder)
	if len(copies) != 2 || !slices.Contains(copies, before) {
		t.Fatalf("control: notes.md files after the cut-off sync %v, want %s and the upload", copies, before)
	}
	uploaded := copies[0]
	if uploaded == before {
		uploaded = copies[1]
	}
	if m := readMeeting(t, store, id); m.SyncState != storage.SyncStateFailed || m.GDriveNotesFileID != uploaded || m.GDriveNotesVersion != 2 {
		t.Fatalf("after the cut-off sync: %q, the recorded notes.md %q of version %d; want failed, with upload %s recorded for version 2",
			m.SyncState, m.GDriveNotesFileID, m.GDriveNotesVersion, uploaded)
	}
	uploads := drive.uploaded

	drive.failVerifies = false
	syncMeetings(t, o)

	after, content := document(t, drive.fakeDrive, folder, "notes.md")
	if after != uploaded || drive.uploaded != uploads || !drive.gone(before) {
		t.Errorf("after the next sync notes.md is %s, with %d more uploads, and %s gone: %v; want the recorded upload %s kept, none more, and %s deleted",
			after, drive.uploaded-uploads, before, drive.gone(before), uploaded, before)
	}
	if !strings.Contains(content, "Monday") || strings.Contains(content, "Friday") {
		t.Errorf("notes.md after the next sync:\n%s\nwant version 2 alone", content)
	}
}

// TestARecordedMeetingNotesUploadGoneFromTheFolderIsUploadedAgain fails if a
// version whose recorded upload left the meeting's folder before the sync
// verified it is not uploaded again, synced and the earlier file deleted:
// keeping the record would fail the verify at every sync.
func TestARecordedMeetingNotesUploadGoneFromTheFolderIsUploadedAgain(t *testing.T) {
	store := openStore(t)
	id := notedMeeting(t, store, "Release planning", "The release moves to Friday.")
	drive := newNotesDrive()
	o := NewOrchestrator(drive, store)
	syncMeetings(t, o)
	folder := readMeeting(t, store, id).GDriveFolderID
	before, _ := document(t, drive.fakeDrive, folder, "notes.md")
	newNotesVersion(t, store, id, "Release planning", "The release moves to Monday.")
	drive.failVerifies = true
	if err := o.SyncMeetings(context.Background()); !errors.Is(err, errVerifyCut) {
		t.Fatalf("SyncMeetings with every verify failing: %v, want the verify's error", err)
	}
	recorded := readMeeting(t, store, id).GDriveNotesFileID
	if recorded == "" || recorded == before {
		t.Fatalf("control: the recorded upload is %q, want the cut-off sync's upload", recorded)
	}
	drive.failVerifies = false
	if err := drive.DeleteFile(context.Background(), recorded); err != nil {
		t.Fatal(err)
	}
	uploads := drive.uploaded

	syncMeetings(t, o)

	m := readMeeting(t, store, id)
	after, content := document(t, drive.fakeDrive, folder, "notes.md")
	if m.SyncState != storage.SyncStateSynced || drive.uploaded != uploads+1 || after == recorded || after == before || !drive.gone(before) {
		t.Errorf("after the next sync: %q, %d more uploads, notes.md %s, and %s gone: %v; want synced, one more upload, a new file, and %s deleted",
			m.SyncState, drive.uploaded-uploads, after, before, drive.gone(before), before)
	}
	if m.GDriveNotesFileID != after || !strings.Contains(content, "Monday") {
		t.Errorf("after the next sync the recorded notes.md is %q and notes.md %s holds:\n%s\nwant %s recorded, holding version 2", m.GDriveNotesFileID, after, content, after)
	}
}

// TestEachMeetingNotesVersionIsANewFileEvenWithTheSameContent fails if a
// version whose notes read as the version before them keeps the file
// uploaded for that earlier version, rather than a new file of its own, or
// leaves that earlier file on Drive.
func TestEachMeetingNotesVersionIsANewFileEvenWithTheSameContent(t *testing.T) {
	store := openStore(t)
	id := notedMeeting(t, store, "Release planning", "The release moves to Friday.")
	drive := newNotesDrive()
	o := NewOrchestrator(drive, store)
	syncMeetings(t, o)
	folder := readMeeting(t, store, id).GDriveFolderID
	newNotesVersion(t, store, id, "Release planning", "The release moves to Monday.")
	syncMeetings(t, o)
	second, secondContent := document(t, drive.fakeDrive, folder, "notes.md")

	if version := newNotesVersion(t, store, id, "Release planning", "The release moves to Monday."); version != 3 {
		t.Fatalf("control: the third notes version is %d, want 3", version)
	}
	m := readMeeting(t, store, id)
	notes, err := storage.ParseNotes(m.NotesJSON)
	if err != nil {
		t.Fatal(err)
	}
	if third := meetingnotes.Markdown(&m, notes); third != secondContent {
		t.Fatalf("control: version 3 reads\n%s\nwant it to read as version 2:\n%s", third, secondContent)
	}
	syncMeetings(t, o)

	if m := readMeeting(t, store, id); m.SyncState != storage.SyncStateSynced {
		t.Errorf("after version 3's sync: %q, want synced", m.SyncState)
	}
	if third, _ := document(t, drive.fakeDrive, folder, "notes.md"); third == second || !drive.gone(second) {
		t.Errorf("notes.md is file %s after version 3, and version 2's file %s gone: %v; want a new file, and %s deleted", third, second, drive.gone(second), second)
	}
}

// TestAFailedMeetingNotesUploadLeavesTheEarlierNotes fails if a new version
// whose upload fails deletes the earlier notes.md, leaving the folder with no
// notes, or if the next sync does not replace it with the new version.
func TestAFailedMeetingNotesUploadLeavesTheEarlierNotes(t *testing.T) {
	store := openStore(t)
	id := notedMeeting(t, store, "Release planning", "The release moves to Friday.")
	drive := newNotesDrive()
	o := NewOrchestrator(drive, store)
	syncMeetings(t, o)
	folder := readMeeting(t, store, id).GDriveFolderID
	before, _ := document(t, drive.fakeDrive, folder, "notes.md")
	newNotesVersion(t, store, id, "Release planning", "The release moves to Monday.")

	drive.failAfter = drive.uploaded
	if err := o.SyncMeetings(context.Background()); !errors.Is(err, errUploadCut) {
		t.Fatalf("SyncMeetings with every upload failing: %v, want the upload's error", err)
	}
	if m := readMeeting(t, store, id); m.SyncState != storage.SyncStateFailed {
		t.Errorf("after the failed upload: %q, want failed", m.SyncState)
	}
	if file, content := document(t, drive.fakeDrive, folder, "notes.md"); file != before || !strings.Contains(content, "Friday") {
		t.Fatalf("after the failed upload notes.md is %s:\n%s\nwant %s holding version 1", file, content, before)
	}

	drive.failAfter = 0
	syncMeetings(t, o)

	after, content := document(t, drive.fakeDrive, folder, "notes.md")
	if after == before || !drive.gone(before) || !strings.Contains(content, "Monday") || strings.Contains(content, "Friday") {
		t.Errorf("after the next sync notes.md is %s:\n%s\nwant a new file holding version 2 alone, and %s deleted", after, content, before)
	}
}

// TestAnEmptiedMeetingVersionWithNothingOnDriveMakesNoFolder fails if an
// emptied version of notes that never reached Drive makes a folder only to
// say so, or is left owing a sync.
func TestAnEmptiedMeetingVersionWithNothingOnDriveMakesNoFolder(t *testing.T) {
	store := openStore(t)
	id := notedMeeting(t, store, "Release planning", "The release moves to Friday.")
	emptyTheNotes(t, store)
	drive := newFakeDrive()

	syncMeetings(t, NewOrchestrator(drive, store))

	if m := readMeeting(t, store, id); m.NotesVersion != 2 || m.SyncState != storage.SyncStateSynced || m.GDriveFolderID != "" {
		t.Errorf("after the sync: version %d %q in folder %q, want version 2 synced with no folder", m.NotesVersion, m.SyncState, m.GDriveFolderID)
	}
	if len(drive.folders) != 0 {
		t.Errorf("Drive holds %d folders, want none", len(drive.folders))
	}
}

// TestAMeetingVersionThatChangedDuringTheUploadIsNotRecorded fails if a sync
// whose version was replaced by a newer one while it uploaded records the
// meeting synced, or if the next sweep does not replace that upload, in the
// same folder, with the newer version.
func TestAMeetingVersionThatChangedDuringTheUploadIsNotRecorded(t *testing.T) {
	store := openStore(t)
	id := notedMeeting(t, store, "Release planning", "The release moves to Friday.")
	drive := newNotesDrive()
	drive.onUpload = func() {
		drive.onUpload = nil
		newNotesVersion(t, store, id, "Release planning", "The release moves to Monday.")
	}
	o := NewOrchestrator(drive, store)

	syncMeetings(t, o)

	m := readMeeting(t, store, id)
	if m.NotesVersion != 2 {
		t.Fatalf("control: the version during the upload is %d, want 2", m.NotesVersion)
	}
	if m.SyncState != storage.SyncStatePending || m.GDriveFolderID == "" {
		t.Fatalf("after the stale upload: %q in folder %q, want version 2 still pending, in the folder made", m.SyncState, m.GDriveFolderID)
	}
	before, _ := document(t, drive.fakeDrive, m.GDriveFolderID, "notes.md")

	syncMeetings(t, o)

	after := readMeeting(t, store, id)
	if after.SyncState != storage.SyncStateSynced || after.GDriveFolderID != m.GDriveFolderID || len(drive.folders) != 1 {
		t.Errorf("after the next sweep: %q in folder %q of %d, want synced in %s", after.SyncState, after.GDriveFolderID, len(drive.folders), m.GDriveFolderID)
	}
	file, content := document(t, drive.fakeDrive, m.GDriveFolderID, "notes.md")
	if file == before || !drive.gone(before) || !strings.Contains(content, "Monday") || strings.Contains(content, "Friday") {
		t.Errorf("notes.md after the next sweep is %s:\n%s\nwant a new file holding version 2 alone, and %s deleted", file, content, before)
	}
}

// TestAFailedMeetingUploadIsRetriedIntoTheSameFolder fails if an upload that
// fails after its folder was made is not recorded failed at its version, or
// if the next sweep does not upload into that folder but makes a second one.
func TestAFailedMeetingUploadIsRetriedIntoTheSameFolder(t *testing.T) {
	store := openStore(t)
	id := notedMeeting(t, store, "Release planning", "The release moves to Friday.")
	drive := newNotesDrive()
	drive.uploaded, drive.failAfter = 1, 1
	o := NewOrchestrator(drive, store)

	if err := o.SyncMeetings(context.Background()); err == nil {
		t.Fatal("SyncMeetings with every upload failing: no error")
	}
	m := readMeeting(t, store, id)
	if m.SyncState != storage.SyncStateFailed || m.GDriveFolderID == "" || len(drive.folders) != 1 {
		t.Fatalf("after the failed upload: %q in folder %q of %d, want failed in the folder made", m.SyncState, m.GDriveFolderID, len(drive.folders))
	}

	drive.failAfter = 0
	syncMeetings(t, o)

	if after := readMeeting(t, store, id); after.SyncState != storage.SyncStateSynced || after.GDriveFolderID != m.GDriveFolderID || len(drive.folders) != 1 {
		t.Errorf("after the retry: %q in folder %q of %d, want synced in %s, the one folder", after.SyncState, after.GDriveFolderID, len(drive.folders), m.GDriveFolderID)
	}
	if _, content := document(t, drive.fakeDrive, m.GDriveFolderID, "notes.md"); !strings.Contains(content, "Friday") {
		t.Errorf("notes.md after the retry:\n%s\nwant version 1", content)
	}
}

// TestTwoSyncsOfANewMeetingMakeOneFolder fails if a sync that starts while
// another uploads a meeting's first version makes the meeting a second
// folder, which keeps a copy of the notes no later version replaces: the
// Drive sweep and the meeting runner both sync meetings.
func TestTwoSyncsOfANewMeetingMakeOneFolder(t *testing.T) {
	store := openStore(t)
	id := notedMeeting(t, store, "Release planning", "The release moves to Friday.")
	drive := newFakeDrive()
	o := NewOrchestrator(drive, store)
	var uploads atomic.Int32
	secondUploading := make(chan struct{})
	second := make(chan error, 1)
	drive.onUpload = func() {
		switch uploads.Add(1) {
		case 1:
			go func() { second <- o.SyncMeetings(context.Background()) }()
			select {
			case <-secondUploading:
			case <-time.After(300 * time.Millisecond):
			}
		case 2:
			close(secondUploading)
		}
	}

	syncMeetings(t, o)
	if err := <-second; err != nil {
		t.Fatalf("the second SyncMeetings: %v", err)
	}

	if m := readMeeting(t, store, id); len(drive.folders) != 1 || m.SyncState != storage.SyncStateSynced {
		t.Fatalf("after two syncs at once Drive holds %d folders and the meeting is %q; want one folder, synced", len(drive.folders), m.SyncState)
	}
}

// TestTheMeetingsFolderIsNamedByDateAndTitle fails, through the real Syncer,
// if the meeting's folder is not beside the sessions' folders in the folder
// the app syncs into, named by the meeting's date and title, or is not
// renamed in place when a new version changes the title; or if notes.md is
// not a Google Doc, as a session's summary.md is.
func TestTheMeetingsFolderIsNamedByDateAndTitle(t *testing.T) {
	store := openStore(t)
	id := notedMeeting(t, store, "Release planning", "The release moves to Friday.")
	wire, syncer := newWireDrive(t)
	wire.allowDeletes = true
	o := NewOrchestrator(syncer, store)

	syncMeetings(t, o)

	folder := readMeeting(t, store, id).GDriveFolderID
	wire.mu.Lock()
	made := wire.find(folder)
	wire.mu.Unlock()
	if made == nil || made.Parent != wire.rootID || made.Name != "2026-11-10-meeting-release-planning" {
		t.Fatalf("the meeting's folder = %+v, want 2026-11-10-meeting-release-planning in %s", made, wire.rootID)
	}
	notes := wire.in(folder)["notes.md"]
	if len(notes) != 1 || notes[0].MimeType != "application/vnd.google-apps.document" {
		t.Fatalf("notes.md in the meeting's folder = %+v, want one Google Doc", notes)
	}

	newNotesVersion(t, store, id, "Release, moved", "The release moves to Monday.")
	syncMeetings(t, o)

	if m := readMeeting(t, store, id); m.GDriveFolderID != folder || m.SyncState != storage.SyncStateSynced {
		t.Fatalf("after the new title's sync: %q in folder %q, want synced in %s", m.SyncState, m.GDriveFolderID, folder)
	}
	wire.mu.Lock()
	name := wire.find(folder).Name
	wire.mu.Unlock()
	if name != "2026-11-10-meeting-release-moved" {
		t.Errorf("the meeting's folder after the new title is named %q, want 2026-11-10-meeting-release-moved", name)
	}
	if notes := wire.in(folder)["notes.md"]; len(notes) != 1 || notes[0].MimeType != "application/vnd.google-apps.document" {
		t.Errorf("notes.md after the new version = %+v, want one Google Doc", notes)
	}
}

// TestADeletionsMeetingVersionLeavesNoRevisionOfTheEarlierNotes fails,
// through the real Syncer, if the version a deletion makes leaves on Drive
// the file that held the earlier notes, whose revisions keep the deleted
// words, deletes it other than with Files.Delete (Drive's trash keeps a
// file), or leaves the folder other than one notes.md, of one revision,
// holding the emptied version: a second copy Drive made of a retried upload
// included.
func TestADeletionsMeetingVersionLeavesNoRevisionOfTheEarlierNotes(t *testing.T) {
	store := openStore(t)
	id := notedMeeting(t, store, "Release planning", "The release moves to Friday.")
	wire, syncer := newWireDrive(t)
	wire.allowDeletes = true
	o := NewOrchestrator(syncer, store)
	syncMeetings(t, o)
	folder := readMeeting(t, store, id).GDriveFolderID
	earlier := wire.in(folder)["notes.md"]
	if len(earlier) != 1 || !strings.Contains(string(earlier[0].Content), "Friday") {
		t.Fatalf("control: notes.md before the deletion = %+v, want one file holding version 1", earlier)
	}
	earlierID := earlier[0].ID

	emptyTheNotes(t, store)
	wire.mu.Lock()
	wire.duplicateUploadAt = wire.uploads + 1
	wire.mu.Unlock()
	syncMeetings(t, o)

	if m := readMeeting(t, store, id); m.SyncState != storage.SyncStateSynced || m.GDriveFolderID != folder {
		t.Errorf("after the emptied version's sync: %q in folder %q, want synced in %s", m.SyncState, m.GDriveFolderID, folder)
	}
	wire.mu.Lock()
	stillThere, deleted := wire.find(earlierID) != nil, slices.Contains(wire.deletedIDs, earlierID)
	wire.mu.Unlock()
	if stillThere || !deleted {
		t.Errorf("file %s, which held version 1: on Drive %v, deleted with Files.Delete %v; want deleted", earlierID, stillThere, deleted)
	}
	notes := wire.in(folder)["notes.md"]
	if len(notes) != 1 {
		t.Fatalf("the folder holds %d notes.md after the emptied version, want 1", len(notes))
	}
	if content := string(notes[0].Content); notes[0].RevisionCount != 1 || strings.Contains(content, "Friday") || !strings.Contains(content, "a deletion emptied them") {
		t.Errorf("notes.md after the emptied version has %d revisions and holds:\n%s\nwant one revision, saying the notes were emptied, with none of their words", notes[0].RevisionCount, content)
	}
}

// TestAMeetingNotesFileUpdatedInPlaceIsNeverKeptAsTheReplacement fails,
// through the real Syncer, if a sync keeps as a version's notes.md a file it
// did not upload for that version: here the one the earlier code updated in
// place, which holds the version's content while its revisions keep the
// version before it. The sync must upload a new file of one revision and
// delete that one with Files.Delete.
func TestAMeetingNotesFileUpdatedInPlaceIsNeverKeptAsTheReplacement(t *testing.T) {
	store := openStore(t)
	id := notedMeeting(t, store, "Release planning", "The release moves to Friday.")
	wire, syncer := newWireDrive(t)
	wire.allowDeletes = true
	o := NewOrchestrator(syncer, store)
	syncMeetings(t, o)
	folder := readMeeting(t, store, id).GDriveFolderID
	newNotesVersion(t, store, id, "Release planning", "The release moves to Monday.")
	m := readMeeting(t, store, id)
	notes, err := storage.ParseNotes(m.NotesJSON)
	if err != nil {
		t.Fatal(err)
	}
	// The earlier code's sync of version 2: notes.md updated in place.
	if err := syncer.UploadInto(context.Background(), folder, []SyncFile{{
		Name: meetingNotesFile, MimeType: "application/vnd.google-apps.document", Content: []byte(meetingnotes.Markdown(&m, notes)), ContentType: "text/plain",
	}}); err != nil {
		t.Fatalf("update notes.md in place: %v", err)
	}
	inPlace := wire.in(folder)["notes.md"]
	if len(inPlace) != 1 || inPlace[0].RevisionCount != 2 || !strings.Contains(string(inPlace[0].Content), "Monday") {
		t.Fatalf("control: notes.md updated in place = %s, want one file of two revisions holding version 2", describeFiles(inPlace))
	}
	inPlaceID := inPlace[0].ID

	syncMeetings(t, o)

	if m := readMeeting(t, store, id); m.SyncState != storage.SyncStateSynced || m.GDriveFolderID != folder {
		t.Errorf("after version 2's sync: %q in folder %q, want synced in %s", m.SyncState, m.GDriveFolderID, folder)
	}
	wire.mu.Lock()
	stillThere, deleted := wire.find(inPlaceID) != nil, slices.Contains(wire.deletedIDs, inPlaceID)
	wire.mu.Unlock()
	if stillThere || !deleted {
		t.Errorf("file %s, updated in place: on Drive %v, deleted with Files.Delete %v; want deleted", inPlaceID, stillThere, deleted)
	}
	after := wire.in(folder)["notes.md"]
	if len(after) != 1 || after[0].RevisionCount != 1 || !strings.Contains(string(after[0].Content), "Monday") {
		t.Errorf("notes.md after version 2's sync = %s, want one new file of one revision holding version 2", describeFiles(after))
	}
}

// TestAPersonsNotesFileInTheMeetingsFolderIsKept fails, through the real
// Syncer, if a new version's sync deletes a notes.md a person put in the
// meeting's folder (it carries none of the app's properties), or does not
// replace the app's own notes.md beside it.
func TestAPersonsNotesFileInTheMeetingsFolderIsKept(t *testing.T) {
	store := openStore(t)
	id := notedMeeting(t, store, "Release planning", "The release moves to Friday.")
	wire, syncer := newWireDrive(t)
	wire.allowDeletes = true
	o := NewOrchestrator(syncer, store)
	syncMeetings(t, o)
	folder := readMeeting(t, store, id).GDriveFolderID
	appNotes := wire.in(folder)["notes.md"]
	if len(appNotes) != 1 {
		t.Fatalf("control: the app's notes.md = %s, want one file", describeFiles(appNotes))
	}
	earlierID := appNotes[0].ID
	personsID := wire.add(folder, "notes.md", "application/vnd.google-apps.document", []byte("What we took away from the release meeting."), nil)

	newNotesVersion(t, store, id, "Release planning", "The release moves to Monday.")
	syncMeetings(t, o)

	if m := readMeeting(t, store, id); m.SyncState != storage.SyncStateSynced {
		t.Errorf("after version 2's sync: %q, want synced", m.SyncState)
	}
	wire.mu.Lock()
	persons, personsDeleted := wire.find(personsID), slices.Contains(wire.deletedIDs, personsID)
	earlierThere := wire.find(earlierID) != nil
	wire.mu.Unlock()
	if persons == nil || personsDeleted || string(persons.Content) != "What we took away from the release meeting." {
		t.Errorf("the person's notes.md %s after version 2's sync: %+v, deleted %v; want it kept as it was", personsID, persons, personsDeleted)
	}
	if earlierThere {
		t.Errorf("the app's notes.md of version 1, %s, is still on Drive", earlierID)
	}
	var apps []*wireFile
	for _, f := range wire.in(folder)["notes.md"] {
		if f.ID != personsID {
			apps = append(apps, f)
		}
	}
	if len(apps) != 1 || !strings.Contains(string(apps[0].Content), "Monday") || strings.Contains(string(apps[0].Content), "Friday") {
		t.Errorf("the app's notes.md after version 2's sync = %s, want one file holding version 2 alone", describeFiles(apps))
	}
}

// describeFiles is files as a failure reads them: each id, revision count
// and content.
func describeFiles(files []*wireFile) string {
	described := make([]string, 0, len(files))
	for _, f := range files {
		described = append(described, fmt.Sprintf("%s (%d revisions) %q", f.ID, f.RevisionCount, f.Content))
	}
	return "[" + strings.Join(described, ", ") + "]"
}
