package gdrive

import (
	"context"
	"errors"
	"fmt"

	"github.com/sjawhar/ghost-wispr/internal/meetingnotes"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// meetingStore is what the sync of meetings' notes reads and writes (part of
// OrchestratorStore). A mark at a version the meeting has left changes
// nothing and reports false.
type meetingStore interface {
	MeetingsOwingSync(ctx context.Context) ([]storage.Meeting, error)
	// RecordMeetingFolder stores a newly made Drive folder as the meeting's,
	// before the first upload into it.
	RecordMeetingFolder(ctx context.Context, id, folderID string) error
	// RecordMeetingNotesFile stores fileID as the notes.md a sync uploaded
	// for version of the meeting's notes, before the sync verifies it or
	// deletes anything, so the next attempt resumes from that upload.
	RecordMeetingNotesFile(ctx context.Context, id string, version int, fileID string) error
	MarkMeetingSynced(ctx context.Context, id string, version int, folderID string) (bool, error)
	MarkMeetingSyncFailed(ctx context.Context, id string, version int) (bool, error)
}

// meetingNotesFile is the name of a meeting's notes in its Drive folder.
const meetingNotesFile = "notes.md"

// SyncMeetings puts the current notes of each meeting that owes Drive them
// (storage.MeetingsOwingSync) in notes.md, in a Drive folder of the
// meeting's own beside its sessions' folders, and records the version
// synced, or failed, which the next call tries again. A meeting's sessions
// can change (a merge, a delete) and can sync later than its notes, so the
// notes go to no session's folder. Each new version, an emptied one too, is
// a new notes.md that replaces the earlier one (replaceMeetingNotes), so
// neither the file nor its revisions keep the words a deletion took out; a
// version replaced while it uploaded is recorded as nothing, and the next
// call uploads the newer one.
func (o *Orchestrator) SyncMeetings(ctx context.Context) error {
	o.meetings.Lock()
	defer o.meetings.Unlock()
	meetings, err := o.store.MeetingsOwingSync(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for i := range meetings {
		if err := o.syncMeeting(ctx, &meetings[i]); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (o *Orchestrator) syncMeeting(ctx context.Context, m *storage.Meeting) error {
	notes, err := storage.ParseNotes(m.NotesJSON)
	if err != nil {
		return o.meetingSyncFailed(ctx, m, err)
	}
	if notes == nil && m.GDriveFolderID == "" {
		// Emptied before any version reached Drive: nothing there holds the
		// words, and a folder made now would only say so.
		return o.markMeetingSynced(ctx, m, "")
	}
	file := SyncFile{
		Name:        meetingNotesFile,
		MimeType:    "application/vnd.google-apps.document",
		Content:     []byte(meetingnotes.Markdown(m, notes)),
		ContentType: "text/plain",
	}
	folderName := m.StartAt.UTC().Format("2006-01-02") + "-meeting-" + slugify(m.Title)
	folderID, err := o.uploadMeeting(ctx, m, &file, folderName)
	if err != nil {
		return o.meetingSyncFailed(ctx, m, err)
	}
	return o.markMeetingSynced(ctx, m, folderID)
}

// uploadMeeting puts file in m's Drive folder, named folderName, and returns
// the folder's id. The folder is made at the first upload and recorded
// before anything goes into it, so a retry after a failure uploads into it
// rather than making a second one; later uploads replace notes.md
// (replaceMeetingNotes) and rename the folder in place when the title
// changed.
func (o *Orchestrator) uploadMeeting(ctx context.Context, m *storage.Meeting, file *SyncFile, folderName string) (string, error) {
	if m.GDriveFolderID == "" {
		return o.uploader.UploadWithFolderRecorded(ctx, folderName, []SyncFile{*file}, func(folderID string) error {
			return o.store.RecordMeetingFolder(ctx, m.ID, folderID)
		})
	}
	if err := o.uploader.Serialize(func() error { return o.replaceMeetingNotes(ctx, m, file) }); err != nil {
		return m.GDriveFolderID, err
	}
	return m.GDriveFolderID, o.uploader.RenameFolder(ctx, m.GDriveFolderID, folderName)
}

// replaceMeetingNotes makes file, version m.NotesVersion of m's notes, the
// app's one notes.md in m's Drive folder. It keeps the notes.md an earlier
// attempt uploaded for this version and recorded (RecordMeetingNotesFile),
// or uploads a new one and records it; verifies the file kept; and only then
// deletes the app's other notes.md files there (deleteOldMeetingNotes).
// Every version is a new file, never an update in place and never a file
// found there holding the same content: Drive keeps an updated file's
// earlier content in its revisions, which only deleting the file removes,
// so a file the earlier code updated in place, or one uploaded for an
// earlier version, can keep a deletion's words. A failure before the deletes
// leaves the earlier notes.md, and the next attempt resumes from the record.
func (o *Orchestrator) replaceMeetingNotes(ctx context.Context, m *storage.Meeting, file *SyncFile) error {
	folderID := m.GDriveFolderID
	if err := o.uploader.CheckFolder(ctx, folderID); err != nil {
		return err
	}
	file.SHA256 = contentHash(file)
	keep, err := o.recordedMeetingNotes(ctx, m, file)
	if err != nil {
		return err
	}
	if keep == "" {
		if keep, err = o.uploader.UploadFile(ctx, folderID, file); err != nil {
			return err
		}
		if err := o.store.RecordMeetingNotesFile(ctx, m.ID, m.NotesVersion, keep); err != nil {
			return err
		}
	}
	if err := o.uploader.VerifyFile(ctx, keep, file); err != nil {
		return fmt.Errorf("verify %s %s: %w", meetingNotesFile, keep, err)
	}
	if err := o.deleteOldMeetingNotes(ctx, folderID, keep); err != nil {
		return err
	}
	// The folder may have gone to the trash during the replacement.
	return o.uploader.CheckFolder(ctx, folderID)
}

// recordedMeetingNotes returns the notes.md recorded as uploaded for m's
// current notes version while m's folder still holds it with file's content,
// or "": then the version needs an upload of its own.
func (o *Orchestrator) recordedMeetingNotes(ctx context.Context, m *storage.Meeting, file *SyncFile) (string, error) {
	if m.GDriveNotesFileID == "" || m.GDriveNotesVersion != m.NotesVersion {
		return "", nil
	}
	listed, err := o.uploader.ListFolderFiles(ctx, m.GDriveFolderID)
	if err != nil {
		return "", err
	}
	for _, f := range listed {
		if f.Id == m.GDriveNotesFileID && f.Name == meetingNotesFile && f.AppProperties[contentHashProperty] == file.SHA256 {
			return f.Id, nil
		}
	}
	return "", nil
}

// deleteOldMeetingNotes deletes, with DeleteFile, each notes.md in Drive
// folder folderID that carries the app's content hash property, but keep,
// the copy replaceMeetingNotes uploaded, recorded and verified: a delete
// takes a file's revisions with it, where the trash would keep them. The app
// sets that property on each file it uploads or updates, and Drive shows a
// file's app properties only to the app that set them, so a notes.md a
// person put there has none and stays. The folder is listed after the
// upload, so a second copy Drive made of it (a retried request whose first
// answer was lost) goes too.
func (o *Orchestrator) deleteOldMeetingNotes(ctx context.Context, folderID, keep string) error {
	listed, err := o.uploader.ListFolderFiles(ctx, folderID)
	if err != nil {
		return err
	}
	for _, f := range listed {
		if f.Name != meetingNotesFile || f.Id == keep || f.AppProperties[contentHashProperty] == "" {
			continue
		}
		if err := o.uploader.DeleteFile(ctx, f.Id); err != nil {
			return fmt.Errorf("delete the earlier %s %s: %w", meetingNotesFile, f.Id, err)
		}
	}
	return nil
}

func (o *Orchestrator) markMeetingSynced(ctx context.Context, m *storage.Meeting, folderID string) error {
	synced, err := o.store.MarkMeetingSynced(ctx, m.ID, m.NotesVersion, folderID)
	switch {
	case err != nil:
		return err
	case !synced:
		o.logger.Info("gdrive meeting notes changed during the sync; the next sweep uploads the new version", "operation", "sync_meeting", "meeting_id", m.ID, "notes_version", m.NotesVersion)
	default:
		o.logger.Info("gdrive meeting notes synced", "operation", "sync_meeting", "meeting_id", m.ID, "notes_version", m.NotesVersion, "drive_folder_id", folderID)
	}
	return nil
}

// meetingSyncFailed records that the sync of m's notes version failed with
// cause, and returns why.
func (o *Orchestrator) meetingSyncFailed(ctx context.Context, m *storage.Meeting, cause error) error {
	err := fmt.Errorf("sync version %d of meeting %s's notes to Drive: %w", m.NotesVersion, m.ID, cause)
	if _, markErr := o.store.MarkMeetingSyncFailed(ctx, m.ID, m.NotesVersion); markErr != nil {
		err = errors.Join(err, markErr)
	}
	o.logger.Warn("gdrive meeting notes sync failed; the next sweep tries again", "operation", "sync_meeting", "meeting_id", m.ID, "notes_version", m.NotesVersion, "error", err)
	return err
}
