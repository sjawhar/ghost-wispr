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
	zone := o.zone()
	file := SyncFile{
		Name:        meetingNotesFile,
		MimeType:    "application/vnd.google-apps.document",
		Content:     []byte(meetingnotes.Markdown(m, notes, zone)),
		ContentType: "text/plain",
	}
	folderName := storage.MeetingDay(m.StartAt, zone) + "-meeting-" + slugify(m.Title)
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
	if err := o.uploader.Serialize(func() error { return o.replaceMeetingNotes(ctx, m.GDriveFolderID, file) }); err != nil {
		return m.GDriveFolderID, err
	}
	return m.GDriveFolderID, o.uploader.RenameFolder(ctx, m.GDriveFolderID, folderName)
}

// replaceMeetingNotes makes file the one notes.md in Drive folder folderID.
// It keeps the newest notes.md that already holds file's content (an upload
// of an earlier attempt) or uploads file, verifies what it keeps, and only
// then deletes the other copies (deleteOldMeetingNotes). Every version is a
// new file, never an update in place: Drive keeps an updated file's earlier
// content in its revisions, which only deleting the file removes, and
// nothing records which generation the copy on Drive was made at, so a sync
// cannot tell whether a deletion came since. A failure before the deletes
// leaves the earlier notes.md, and the next attempt finds the upload and
// finishes them.
func (o *Orchestrator) replaceMeetingNotes(ctx context.Context, folderID string, file *SyncFile) error {
	if err := o.uploader.CheckFolder(ctx, folderID); err != nil {
		return err
	}
	file.SHA256 = contentHash(file)
	listed, err := o.uploader.ListFolderFiles(ctx, folderID)
	if err != nil {
		return err
	}
	var uploaded []driveFile
	for _, f := range listed {
		if f.Name == meetingNotesFile && f.AppProperties[contentHashProperty] == file.SHA256 {
			uploaded = append(uploaded, toDriveFile(f))
		}
	}
	keep := ""
	if len(uploaded) != 0 {
		keep = newestFile(uploaded).ID
	} else if keep, err = o.uploader.UploadFile(ctx, folderID, file); err != nil {
		return err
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

// deleteOldMeetingNotes deletes every notes.md in Drive folder folderID but
// keep, the copy replaceMeetingNotes verified, with DeleteFile: a delete
// takes a file's revisions with it, where the trash would keep them. The
// folder is listed after the upload, so a second copy Drive made of it (a
// retried request whose first answer was lost) goes too.
func (o *Orchestrator) deleteOldMeetingNotes(ctx context.Context, folderID, keep string) error {
	listed, err := o.uploader.ListFolderFiles(ctx, folderID)
	if err != nil {
		return err
	}
	for _, f := range listed {
		if f.Name != meetingNotesFile || f.Id == keep {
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
