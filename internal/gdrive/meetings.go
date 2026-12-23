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
// notes go to no session's folder. Each new version replaces notes.md in
// place, an emptied one too, so Drive keeps none of the words a deletion
// took out; a version replaced while it uploaded is recorded as nothing,
// and the next call uploads the newer one.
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
// rather than making a second one; later uploads update the file in place
// (planUpload) and rename the folder in place when the title changed.
func (o *Orchestrator) uploadMeeting(ctx context.Context, m *storage.Meeting, file *SyncFile, folderName string) (string, error) {
	files := []SyncFile{*file}
	if m.GDriveFolderID == "" {
		return o.uploader.UploadWithFolderRecorded(ctx, folderName, files, func(folderID string) error {
			return o.store.RecordMeetingFolder(ctx, m.ID, folderID)
		})
	}
	if err := o.uploader.UploadInto(ctx, m.GDriveFolderID, files); err != nil {
		return m.GDriveFolderID, err
	}
	return m.GDriveFolderID, o.uploader.RenameFolder(ctx, m.GDriveFolderID, folderName)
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
