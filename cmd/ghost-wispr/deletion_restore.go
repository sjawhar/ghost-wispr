package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"google.golang.org/api/drive/v3"

	recordingname "github.com/sjawhar/ghost-wispr/internal/recording"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/stopping"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// restoreDeletionRecordings combines the session's locally known recordings
// with every audio file Drive has for it, restoring only missing local files.
// Each entry of the session's audio path is read where recording.Resolve
// finds it (as written, then in audioDir), so the recording spliced is the one
// the app plays and syncs; one found in neither place is restored into
// audioDir. A download it gives up goes as source discards its downloads
// (discarderOf).
func restoreDeletionRecordings(ctx context.Context, guard recordingRestoreGuard, session *storage.Session, audioDir string, source deletionRecordingSource, allowPrecutRecording string) (deletionRecordingSet, error) {
	set := deletionRecordingSet{}
	discard := discarderOf(source)
	keepDownloads := false
	defer func() {
		if !keepDownloads {
			for _, path := range set.Downloaded {
				_ = discard(path)
			}
		}
	}()

	byName := make(map[string]string)
	for _, entry := range recordingname.Entries(session.AudioPath) {
		path := recordingname.Resolve(entry, audioDir)
		byName[filepath.Base(path)] = path
	}
	driveFiles := make(map[string][]*drive.File)
	driveFolders := make(map[string]string)
	driveSourceIDs := make(map[string]string)
	addDriveFiles := func(folderID string, expected map[string]struct{}, sourceID string) error {
		files, err := source.ListFolderFiles(ctx, folderID)
		if err != nil {
			return fmt.Errorf("list Drive recordings in folder %s: %w", folderID, err)
		}
		for _, file := range files {
			name, ok := recordingname.LocalName(file.Name)
			if !strings.HasPrefix(file.MimeType, "audio/") || !ok {
				continue
			}
			if len(expected) != 0 {
				if _, matches := expected[recordingname.Key(name)]; !matches {
					continue
				}
			}
			driveFiles[name] = append(driveFiles[name], file)
			if _, known := byName[name]; !known {
				if strings.TrimSpace(audioDir) == "" {
					return fmt.Errorf("restore Drive recording %s: audio directory is not configured", file.Name)
				}
				byName[name] = filepath.Join(audioDir, name)
			}
			if _, known := driveFolders[name]; !known {
				driveFolders[name] = folderID
				driveSourceIDs[name] = sourceID
			}
		}
		return nil
	}
	// allKnown reports whether byName names a recording for every key in
	// expected.
	allKnown := func(expected map[string]struct{}) bool {
		for key := range expected {
			found := false
			for name := range byName {
				if recordingname.Key(name) == key {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
		return true
	}
	if source != nil {
		if session.GDriveFolderID != "" {
			if err := addDriveFiles(session.GDriveFolderID, nil, session.ID); err != nil {
				return deletionRecordingSet{}, err
			}
		}
		if session.AudioRemovedAt != "" {
			sources, err := guard.RefinementRecordingSources(session.ID)
			if err != nil {
				return deletionRecordingSet{}, fmt.Errorf("list Drive recording sources for session %s: %w", session.ID, err)
			}
			for _, sourceSession := range sources {
				if sourceSession.GDriveFolderID == "" && sourceSession.FallbackGDriveFolderID == "" {
					continue
				}
				expected := make(map[string]struct{}, len(sourceSession.RecordingPaths))
				for _, path := range sourceSession.RecordingPaths {
					if key := recordingname.Key(path); key != "" && key != "." {
						expected[key] = struct{}{}
					}
				}
				if len(expected) == 0 {
					expected[sourceSession.ID] = struct{}{}
				}
				if allKnown(expected) {
					continue
				}
				if sourceSession.FallbackGDriveFolderID != "" && sourceSession.FallbackGDriveFolderID != sourceSession.GDriveFolderID {
					if err := addDriveFiles(sourceSession.FallbackGDriveFolderID, expected, sourceSession.ID); err != nil {
						return deletionRecordingSet{}, err
					}
				}
				if !allKnown(expected) && sourceSession.GDriveFolderID != "" {
					if err := addDriveFiles(sourceSession.GDriveFolderID, expected, sourceSession.ID); err != nil {
						return deletionRecordingSet{}, err
					}
				}
			}
		}
	}
	if len(byName) == 0 {
		return deletionRecordingSet{}, nil
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	set.Paths = make([]string, 0, len(names))
	for _, name := range names {
		path := byName[name]
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			set.Paths = append(set.Paths, path)
			continue
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return deletionRecordingSet{}, fmt.Errorf("stat recording %s: %w", path, err)
		}
		folderID := driveFolders[name]
		if source == nil || folderID == "" {
			return deletionRecordingSet{}, fmt.Errorf("recording %s is missing locally and cannot be restored from Drive", path)
		}
		staged, err := downloadDestination(path)
		if err != nil {
			return deletionRecordingSet{}, err
		}
		sourceID := driveSourceIDs[name]
		if sourceID == "" {
			sourceID = session.ID
		}
		if err := downloadDriveRecording(ctx, guard, sourceID, folderID, source, driveFiles[name], staged, path, recordingname.FileName(path), filepath.Base(path) == allowPrecutRecording); err != nil {
			_ = discard(staged)
			return deletionRecordingSet{}, err
		}
		if err := os.Rename(staged, path); err != nil {
			_ = discard(staged)
			return deletionRecordingSet{}, fmt.Errorf("install restored recording %s: %w", path, err)
		}
		if err := syncRecordingDirectory(path); err != nil {
			_ = discard(path)
			return deletionRecordingSet{}, err
		}
		set.Paths = append(set.Paths, path)
		set.Downloaded = append(set.Downloaded, path)
	}
	keepDownloads = true
	return set, nil
}

// downloadDiscarder is a recording source whose downloads a restore erases
// when it gives one up (discardDownload), rather than unlinks: the replay's
// (replayDownloads), whose downloads are whole copies of a meeting's audio
// in its scratch folder.
type downloadDiscarder interface {
	discardDownload(path string) error
}

// discarderOf is how a restore removes a download of source it gives up: as
// source discards it (downloadDiscarder), or unlinked, as the unit's segment
// deletions remove the copies they download (removeFiles).
func discarderOf(source deletionRecordingSource) func(path string) error {
	if d, ok := source.(downloadDiscarder); ok {
		return d.discardDownload
	}
	return os.Remove
}

func downloadDriveRecording(ctx context.Context, guard recordingRestoreGuard, sessionID, folderID string, source deletionRecordingSource, files []*drive.File, destination, recordingPath, driveName string, allowPrecut bool) error {
	if len(files) == 0 {
		return fmt.Errorf("drive has no recording named %s", driveName)
	}
	expected, cut, err := guard.LatestRecordingSHA256(recordingPath)
	if err != nil {
		return fmt.Errorf("read latest cut hash for recording %s: %w", destination, err)
	}
	if cut && !allowPrecut {
		for _, file := range files {
			if file.Sha256Checksum != expected {
				return fmt.Errorf("refuse Drive recording %s: SHA-256 %q does not match the latest cut hash %q", file.Name, file.Sha256Checksum, expected)
			}
		}
	}
	if err := source.DownloadRecording(ctx, folderID, driveName, destination); err != nil {
		return fmt.Errorf("restore recording %s: %w", filepath.Base(destination), err)
	}
	if cut && !allowPrecut {
		hash, err := recordingname.SHA256(destination)
		if err != nil {
			_ = discarderOf(source)(destination)
			return fmt.Errorf("hash restored recording %s: %w", destination, err)
		}
		if hash != expected {
			_ = discarderOf(source)(destination)
			return fmt.Errorf("refuse restored recording %s: SHA-256 %q does not match the latest cut hash %q", destination, hash, expected)
		}
	}
	return nil
}

// ensureDeletionRecordings finds or restores a session's recordings before a
// deletion or a refinement. Drive is opened only for a session that has a
// folder there or whose audio was removed from this unit: a merge whose audio
// was removed before it had a folder of its own restores from its sources'
// folders.
func ensureDeletionRecordings(ctx context.Context, store *storage.SQLiteStore, session *storage.Session, audioDir string, openDrive func(context.Context) (deletionRecordingSource, error)) (deletionRecordingSet, error) {
	var source deletionRecordingSource
	if session.GDriveFolderID != "" || session.AudioRemovedAt != "" {
		opened, err := openDrive(ctx)
		if err != nil {
			return deletionRecordingSet{}, err
		}
		source = opened
	}
	return restoreDeletionRecordings(ctx, store, session, audioDir, source, "")
}

func retryRefinementAfterRestoringRecording(ctx context.Context, sessionID string, restore func(context.Context, string) error, refine func(context.Context, string) error) error {
	if err := restore(ctx, sessionID); err != nil {
		return err
	}
	return refine(ctx, sessionID)
}

// refinementAudioRestoreStore is what restoring a session's recordings for a
// refinement reads and writes.
type refinementAudioRestoreStore interface {
	GetSession(id string) (storage.Session, error)
	RestoreAudioForRefinement(claim storage.RefinementClaim, beforeAudioPath, restoredAudioPath string) (bool, error)
	RestoreAudioUnrefined(id, beforeAudioPath, restoredAudioPath string) (bool, error)
	RefinementHeld(claim storage.RefinementClaim) (bool, error)
	DriveRestoreAllowed(sessionID string) (bool, error)
	RefinementRecordingPaths(sessionID string) ([]string, error)
}

func hasLocalRefinementRecording(session *storage.Session, audioDir string) (bool, error) {
	if session.AudioRemovedAt != "" {
		return false, nil
	}
	entries := 0
	for _, entry := range recordingname.Entries(session.AudioPath) {
		entries++
		path := recordingname.Resolve(entry, audioDir)
		info, err := os.Stat(path)
		switch {
		case err == nil && !info.IsDir():
		case err != nil && !errors.Is(err, os.ErrNotExist):
			return false, fmt.Errorf("check recording %s: %w", path, err)
		default:
			return false, nil
		}
	}
	return entries > 0, nil
}

// errDriveCopyNotSynced is why a session whose recording was removed from
// this unit cannot be refined while its Drive copy is not synced
// (refinementRecordingAvailable). Any write to the session makes the copy
// pending until the next sync, while the recording stays on Drive.
var errDriveCopyNotSynced = errors.New("the recording was removed from this unit and its Drive copy is not synced")

func refinementRecordingAvailable(session *storage.Session, audioDir string) error {
	local, err := hasLocalRefinementRecording(session, audioDir)
	if err != nil {
		return err
	}
	if local {
		return nil
	}
	if session.AudioRemovedAt == "" {
		return errors.New("no recording is available on this unit or Drive")
	}
	if strings.TrimSpace(session.GDriveFolderID) == "" {
		return errors.New("the recording was removed from this unit, but no Drive folder is listed")
	}
	if session.SyncState == storage.SyncStateRemoteDeleted {
		return errors.New("the recording was removed from this unit and its Drive folder is deleted")
	}
	if session.SyncStatus != storage.SyncSynced {
		return errDriveCopyNotSynced
	}
	return nil
}

func missingRefinementRecordings(required, restored []string) []string {
	available := make(map[string]struct{}, len(restored))
	for _, path := range restored {
		if key := recordingname.Key(path); key != "" && key != "." {
			available[key] = struct{}{}
		}
	}
	missing := make([]string, 0, len(required))
	seen := make(map[string]struct{}, len(required))
	for _, path := range required {
		name := filepath.Base(strings.TrimSpace(path))
		key := recordingname.Key(path)
		if key == "" || key == "." {
			continue
		}
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		if _, found := available[key]; !found {
			missing = append(missing, name)
		}
	}
	return missing
}

// restoreRefinementRecording restores, with restore, the recordings of
// session that this unit lacks and records them for its refinement, under
// the session's deletion lock: no deletion or other restore of the session
// runs meanwhile. It reads session again first; store and audioDir are
// arguments so a retry or a recovery restores from the source it has.
func (d *segmentDeleteRunner) restoreRefinementRecording(ctx context.Context, store refinementAudioRestoreStore, session *storage.Session, audioDir string, restore func(context.Context, storage.Session) (deletionRecordingSet, error)) error {
	unlock := d.locks.lock(session.ID)
	defer unlock()
	current, err := store.GetSession(session.ID)
	if err != nil {
		return fmt.Errorf("read session %s before restoring its recording: %w", session.ID, err)
	}
	*session = current

	local, err := hasLocalRefinementRecording(session, audioDir)
	if err != nil {
		return err
	}
	if local {
		return nil
	}
	allowed, err := store.DriveRestoreAllowed(session.ID)
	if err != nil {
		return fmt.Errorf("check whether Drive restoration is allowed for session %s: %w", session.ID, err)
	}
	if !allowed {
		return fmt.Errorf("drive restoration is blocked while session %s owes a replacement", session.ID)
	}
	recordings, err := restore(ctx, *session)
	if err != nil {
		return fmt.Errorf("restore recording for refinement: %w", err)
	}
	cleanupDownloads := recordings.Downloaded
	defer func() { removeFiles(cleanupDownloads) }()
	if len(recordings.Paths) == 0 {
		return errors.New("no recording is available on this unit or Drive")
	}
	if session.AudioRemovedAt != "" {
		required, err := store.RefinementRecordingPaths(session.ID)
		if err != nil {
			return fmt.Errorf("list recordings known to session %s: %w", session.ID, err)
		}
		if len(required) == 0 {
			required = recordingname.Entries(session.AudioPath)
		}
		if missing := missingRefinementRecordings(required, recordings.Paths); len(missing) > 0 {
			return fmt.Errorf("drive did not restore recording %s for session %s; restore it from Drive's trash, then retry refinement", strings.Join(missing, ", "), session.ID)
		}
	}
	restoredAudioPath := strings.Join(recordings.Paths, ",")
	if restoredAudioPath == session.AudioPath {
		if session.AudioRemovedAt == "" {
			cleanupDownloads = nil
			return nil
		}
		return errors.New("drive did not restore every recording removed from this unit")
	}
	// The restore is a step of the caller's attempt at the refinement, whose
	// claim ctx carries (startRefinement): it writes only while that attempt
	// holds the refinement, and leaves it pending, marked for that attempt
	// (storage.SQLiteStore.RestoreAudioForRefinement). Once another attempt
	// has begun its outcome stands, and this restore records nothing over
	// it. With no claim (a unit that refines no recording, or a session it
	// owes no refinement) the restore only brings the recording back, and
	// the refinement is left as it was found, but for a no_audio one, which
	// becomes failed with its recording back (RestoreAudioUnrefined).
	var restored bool
	claim, carried, err := refinementClaimOf(ctx, session.ID)
	if err != nil {
		return err
	}
	if carried {
		restored, err = store.RestoreAudioForRefinement(claim, session.AudioPath, restoredAudioPath)
	} else {
		restored, err = store.RestoreAudioUnrefined(session.ID, session.AudioPath, restoredAudioPath)
	}
	if err != nil {
		return fmt.Errorf("record restored audio for refinement: %w", err)
	}
	if !restored {
		if carried {
			if held, err := store.RefinementHeld(claim); err == nil && !held {
				return fmt.Errorf("record restored audio for refinement: %w", errRestoreSuperseded)
			}
		}
		if current, err := store.GetSession(session.ID); err == nil {
			cleanupDownloads = downloadsNotNamedBy(current.AudioPath, recordings.Downloaded)
		}
		return fmt.Errorf("recording changed while restoring it for refinement")
	}
	cleanupDownloads = nil
	return nil
}

func downloadsNotNamedBy(audioPath string, downloads []string) []string {
	named := make(map[string]struct{})
	for _, path := range recordingname.Entries(audioPath) {
		if name := filepath.Base(path); name != "." {
			named[name] = struct{}{}
		}
	}
	unclaimed := make([]string, 0, len(downloads))
	for _, path := range downloads {
		if _, found := named[filepath.Base(path)]; !found {
			unclaimed = append(unclaimed, path)
		}
	}
	return unclaimed
}

// errRestoreSuperseded is why a restore of a session's recordings for its
// refinement recorded nothing: another attempt at the refinement owns it.
var errRestoreSuperseded = fmt.Errorf("another attempt at the session's refinement began, or was under way, while the recording was restored: %w", session.ErrRefinementSuperseded)

// retryOutcome runs retry, the attempt at session sessionID's refinement
// whose claim ctx carries (startRefinement), and returns its error. The
// attempt's outcome is on the session's row (its commit, or
// failRefinement), where GET /api/status reads its warning
// (refinementWarnings); this only logs. A failure the attempt no longer
// holds (refinementHeld) is another attempt's to record: its error then
// wraps session.ErrRefinementSuperseded, so its caller (a merge) makes no
// fallback summary either. A retry that gave way (refinementGaveWay)
// failed nothing, and neither did one the stop cut off (stopping.ErrStopped):
// the next start retries it.
func retryOutcome(ctx context.Context, store refinementHeldStore, sessionID string, retry func(context.Context, string) error) error {
	err := retry(ctx, sessionID)
	switch {
	case err == nil:
		return nil
	case refinementGaveWay(err):
		slog.Info("retry refinement gave way: another attempt's outcome stands, or the wait for the sealed lines ended and the refinement stays owed", "session_id", sessionID, "error", err)
		return err
	case errors.Is(err, stopping.ErrStopped):
		slog.Info("retry refinement cut off by the stop; the next start retries it", "session_id", sessionID, "error", err)
		return err
	case !refinementHeld(ctx, store, sessionID):
		slog.Info("retry refinement failed, but another attempt at the session's refinement began since it started; its outcome stands", "session_id", sessionID, "error", err)
		return fmt.Errorf("%w: %w", err, session.ErrRefinementSuperseded)
	}
	slog.Warn("retry refinement failed", "session_id", sessionID, "error", err)
	return err
}

// retryRefinement is the "Retry refinement" action: it restores the
// session's recordings this unit lacks (ensureRecordings), then refines it.
// Its outcome is on the session's row, which GET /api/status warns of. It is one attempt at the
// refinement, its restore included: the one whose claim ctx carries (the
// start's automatic retry, a merge, or a person's press,
// pressRetryRefinement), or else one it starts (startRefinement). A restore
// that fails is that attempt's outcome, recorded with its reason
// (failRefinement), which also makes the summary the session is owed. On a
// unit that refines no recording, or for a session it owes none
// (storage.ErrRefinementNotOwed), it starts nothing: the press only
// restores the recording. It runs as work the stop cuts off and waits for
// (d.background.Run), whoever calls it.
func (d *segmentDeleteRunner) retryRefinement(ctx context.Context, sessionID string) error {
	return d.background.Run(ctx, func(ctx context.Context) error {
		ctx, err := d.startRefinement(ctx, sessionID)
		if err != nil && !errors.Is(err, storage.ErrRefinementNotOwed) {
			if refinementGaveWay(err) {
				slog.Info("retry refinement not started: another attempt's refinement runs, and its outcome stands", "session_id", sessionID, "error", err)
			}
			return fmt.Errorf("retry the refinement of session %s: %w", sessionID, err)
		}
		restore := func(ctx context.Context, sessionID string) error {
			session, err := d.store.GetSession(sessionID)
			if err != nil {
				return err
			}
			if err := d.restoreRefinementRecording(ctx, d.store, &session, d.audioDir(), d.ensureRecordings); err != nil {
				if refinementGaveWay(err) {
					return err
				}
				return d.failRefinement(ctx, sessionID, session.StartedAt, err.Error(), err)
			}
			return nil
		}
		return retryOutcome(ctx, d.store, sessionID, func(ctx context.Context, sessionID string) error {
			return retryRefinementAfterRestoringRecording(ctx, sessionID, restore, func(ctx context.Context, sessionID string) error {
				session, err := d.store.GetSession(sessionID)
				if err != nil {
					return fmt.Errorf("get session %s before retry refinement: %w", sessionID, err)
				}
				return d.refine(ctx, sessionID, session.AudioPath, session.StartedAt)
			})
		})
	})
}

// pressRetryRefinement is a person's press of Retry refinement, the API's
// control (decision D2): inside work the session manager admits, it starts
// the attempt at session sessionID's refinement now and returns the start's
// error (storage.ErrRefinementRunning while another attempt's refinement
// runs, stopping.ErrStopped once the app stops), or else the rest of the
// retry (retryRefinement, under that attempt's claim), which the route runs
// as store work. On a unit that refines no recording it starts nothing, and
// the rest only restores the recording. An attempt it started whose rest a
// stop cuts off before it runs stays owed: the next start's recovery retries
// it once.
func (d *segmentDeleteRunner) pressRetryRefinement(ctx context.Context, sessionID string) (func(context.Context), error) {
	var started context.Context
	err := d.background.Run(ctx, func(ctx context.Context) error {
		var err error
		started, err = d.startRefinement(ctx, sessionID)
		if errors.Is(err, storage.ErrRefinementNotOwed) {
			return nil
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) {
		_ = d.retryRefinement(withClaimOf(ctx, started, sessionID), sessionID)
	}, nil
}

// automaticRetryRefused is the entry check of the start's automatic retry
// of session sessionID's refinement (stopRecovery.retryRefused): why it
// cannot run on this unit now, or nil. The unit refines no recording, or
// the recording is on neither the unit nor Drive
// (refinementRecordingAvailable). A failed read of the session refuses
// nothing: the retry runs, and its own read fails. Nor does a Drive copy
// that is not synced now (errDriveCopyNotSynced): a write to the session
// since the stop, as the start's backfill of its summary, makes it pending
// while the recording stays on Drive, and the retry's restore reads Drive
// and records its own outcome.
func (d *segmentDeleteRunner) automaticRetryRefused(_ context.Context, sessionID string) error {
	if d.refines == nil || !d.refines() {
		return errors.New("this unit no longer refines recordings")
	}
	session, err := d.store.GetSession(sessionID)
	if err != nil {
		return nil
	}
	if err := refinementRecordingAvailable(&session, d.audioDir()); err != nil && !errors.Is(err, errDriveCopyNotSynced) {
		return err
	}
	return nil
}

// checkRefinementRecording returns why session sessionID has no recording a
// refinement could use, on this unit or on Drive, or nil
// (refinementRecordingAvailable): the check Retry refinement answers with
// before it starts.
func (d *segmentDeleteRunner) checkRefinementRecording(_ context.Context, sessionID string) error {
	session, err := d.store.GetSession(sessionID)
	if err != nil {
		return err
	}
	return refinementRecordingAvailable(&session, d.audioDir())
}
