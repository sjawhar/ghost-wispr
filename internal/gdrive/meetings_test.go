package gdrive

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

// TestANewNotesVersionReplacesTheFileInPlace fails if a new notes version
// does not replace notes.md in place (the same file, so its links and
// revision history stay, in the same folder) or leaves the earlier text.
func TestANewNotesVersionReplacesTheFileInPlace(t *testing.T) {
	store := openStore(t)
	id := notedMeeting(t, store, "Release planning", "The release moves to Friday.")
	drive := newFakeDrive()
	o := NewOrchestrator(drive, store)
	syncMeetings(t, o)
	folder := readMeeting(t, store, id).GDriveFolderID
	before, _ := document(t, drive, folder, "notes.md")

	if version := newNotesVersion(t, store, id, "Release planning", "The release moves to Monday."); version != 2 {
		t.Fatalf("control: the new notes version is %d, want 2", version)
	}
	syncMeetings(t, o)

	m := readMeeting(t, store, id)
	if m.SyncState != storage.SyncStateSynced || m.GDriveFolderID != folder || len(drive.folders) != 1 {
		t.Errorf("after the new version's sync: %q in folder %q of %d; want synced in %s, the one folder", m.SyncState, m.GDriveFolderID, len(drive.folders), folder)
	}
	after, content := document(t, drive, folder, "notes.md")
	if after != before {
		t.Errorf("notes.md is file %s after the new version, want %s updated in place", after, before)
	}
	if !strings.Contains(content, "- The release moves to Monday.\n") || strings.Contains(content, "Friday") {
		t.Errorf("notes.md after the new version:\n%s\nwant version 2's bottom line and none of version 1's", content)
	}
}

// TestAnEmptiedVersionReplacesTheFile fails if the version a deletion makes
// by emptying a meeting's notes leaves notes.md holding the notes it
// emptied, is not recorded synced, or makes a second file.
func TestAnEmptiedVersionReplacesTheFile(t *testing.T) {
	store := openStore(t)
	id := notedMeeting(t, store, "Release planning", "The release moves to Friday.")
	drive := newFakeDrive()
	o := NewOrchestrator(drive, store)
	syncMeetings(t, o)
	folder := readMeeting(t, store, id).GDriveFolderID

	emptyTheNotes(t, store)
	if m := readMeeting(t, store, id); m.NotesVersion != 2 || m.NotesJSON != "" || m.SyncState != storage.SyncStatePending {
		t.Fatalf("control: after the deletion version %d, notes %q, %q; want version 2 emptied and pending", m.NotesVersion, m.NotesJSON, m.SyncState)
	}
	syncMeetings(t, o)

	if m := readMeeting(t, store, id); m.SyncState != storage.SyncStateSynced || m.GDriveFolderID != folder {
		t.Errorf("after the emptied version's sync: %q in folder %q, want synced in %s", m.SyncState, m.GDriveFolderID, folder)
	}
	_, content := document(t, drive, folder, "notes.md")
	if strings.Contains(content, "Friday") || !strings.Contains(content, "a deletion emptied them") {
		t.Errorf("notes.md after the emptied version:\n%s\nwant it to say the notes were emptied, with none of their words", content)
	}
}

// TestAnEmptiedVersionWithNothingOnDriveMakesNoFolder fails if an emptied
// version of notes that never reached Drive makes a folder only to say so,
// or is left owing a sync.
func TestAnEmptiedVersionWithNothingOnDriveMakesNoFolder(t *testing.T) {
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

// TestAVersionThatChangedDuringTheUploadIsNotRecorded fails if a sync whose
// version was replaced by a newer one while it uploaded records the meeting
// synced, or if the next sweep does not upload the newer version into the
// same file.
func TestAVersionThatChangedDuringTheUploadIsNotRecorded(t *testing.T) {
	store := openStore(t)
	id := notedMeeting(t, store, "Release planning", "The release moves to Friday.")
	drive := newFakeDrive()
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
	before, _ := document(t, drive, m.GDriveFolderID, "notes.md")

	syncMeetings(t, o)

	after := readMeeting(t, store, id)
	if after.SyncState != storage.SyncStateSynced || after.GDriveFolderID != m.GDriveFolderID || len(drive.folders) != 1 {
		t.Errorf("after the next sweep: %q in folder %q of %d, want synced in %s", after.SyncState, after.GDriveFolderID, len(drive.folders), m.GDriveFolderID)
	}
	file, content := document(t, drive, m.GDriveFolderID, "notes.md")
	if file != before || !strings.Contains(content, "Monday") || strings.Contains(content, "Friday") {
		t.Errorf("notes.md after the next sweep is %s:\n%s\nwant %s holding version 2 alone", file, content, before)
	}
}

// TestAFailedUploadIsRetriedIntoTheSameFolder fails if an upload that fails
// after its folder was made is not recorded failed at its version, or if the
// next sweep does not upload into that folder but makes a second one.
func TestAFailedUploadIsRetriedIntoTheSameFolder(t *testing.T) {
	store := openStore(t)
	id := notedMeeting(t, store, "Release planning", "The release moves to Friday.")
	drive := newFakeDrive()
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
	if _, content := document(t, drive, m.GDriveFolderID, "notes.md"); !strings.Contains(content, "Friday") {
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
	o := NewOrchestrator(syncer, store)

	syncMeetings(t, o)

	folder := readMeeting(t, store, id).GDriveFolderID
	made := wire.find(folder)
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
	if got := wire.find(folder).Name; got != "2026-11-10-meeting-release-moved" {
		t.Errorf("the meeting's folder after the new title is named %q, want 2026-11-10-meeting-release-moved", got)
	}
}
