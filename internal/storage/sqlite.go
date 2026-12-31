package storage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/sjawhar/ghost-wispr/internal/erase"
	"github.com/sjawhar/ghost-wispr/internal/recording"
	gwstatus "github.com/sjawhar/ghost-wispr/internal/status"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

const (
	SummaryPending   = gwstatus.SummaryPending
	SummaryRunning   = gwstatus.SummaryRunning
	SummaryCompleted = gwstatus.SummaryCompleted
	SummaryFailed    = gwstatus.SummaryFailed

	RefinementPending   = gwstatus.RefinementPending
	RefinementRunning   = gwstatus.RefinementRunning
	RefinementCompleted = gwstatus.RefinementCompleted
	RefinementFailed    = gwstatus.RefinementFailed
	RefinementNoAudio   = gwstatus.RefinementNoAudio

	SessionActive    = gwstatus.SessionActive
	SessionEnded     = gwstatus.SessionEnded
	SessionDiscarded = gwstatus.SessionDiscarded
	SessionMerged    = gwstatus.SessionMerged

	SyncPending = gwstatus.SyncPending
	SyncSynced  = gwstatus.SyncSynced
	SyncFailed  = gwstatus.SyncFailed

	EnvoyPublishPending   = gwstatus.EnvoyPublishPending
	EnvoyPublishPublished = gwstatus.EnvoyPublishPublished
	EnvoyPublishFailed    = gwstatus.EnvoyPublishFailed
	EnvoyPublishSkipped   = gwstatus.EnvoyPublishSkipped

	SyncStatePending        = gwstatus.SyncStatePending
	SyncStateSyncing        = gwstatus.SyncStateSyncing
	SyncStateSynced         = gwstatus.SyncStateSynced
	SyncStateFailed         = gwstatus.SyncStateFailed
	SyncStateRetryScheduled = gwstatus.SyncStateRetryScheduled
	SyncStateRemoteDeleted  = gwstatus.SyncStateRemoteDeleted

	TranscriptSourceStreaming = gwstatus.TranscriptSourceStreaming
	TranscriptSourceRefined   = gwstatus.TranscriptSourceRefined

	ComponentStatusConnected    = gwstatus.ComponentStatusConnected
	ComponentStatusDisconnected = gwstatus.ComponentStatusDisconnected
	ComponentStatusReconnecting = gwstatus.ComponentStatusReconnecting
	ComponentStatusError        = gwstatus.ComponentStatusError
	ComponentStatusOK           = gwstatus.ComponentStatusOK
	ComponentStatusOpen         = gwstatus.ComponentStatusOpen
	ComponentStatusClosed       = gwstatus.ComponentStatusClosed
	ComponentStatusPaused       = gwstatus.ComponentStatusPaused
	ComponentStatusResuming     = gwstatus.ComponentStatusResuming
	ComponentStatusStalled      = gwstatus.ComponentStatusStalled
)

type Session struct {
	ID                  string     `json:"id"`
	Title               string     `json:"title"`
	StartedAt           time.Time  `json:"started_at"`
	EndedAt             *time.Time `json:"ended_at,omitempty"`
	Status              string     `json:"status"`
	Summary             string     `json:"summary"`
	SummaryModel        string     `json:"summary_model"`
	SummaryVersion      int        `json:"summary_version"`
	SummaryStatus       string     `json:"summary_status"`
	SummaryPreset       string     `json:"summary_preset"`
	SpeakerNames        string     `json:"speaker_names"`
	RefinedTranscript   string     `json:"refined_transcript"`
	RefinementStatus    string     `json:"refinement_status"`
	RefinementModel     string     `json:"refinement_model"`
	RefinedRevision     int        `json:"refined_revision"`
	AudioPath           string     `json:"audio_path"`
	AudioRemovedAt      string     `json:"audio_removed_at"` // when disk pressure removed audio (RFC 3339), "" if never: all of it, or part when AudioPath names what is left; the session is kept
	RestoredAt          string     `json:"restored_at"`      // when a Drive import restored the session, "" otherwise
	SummaryError        string     `json:"summary_error"`    // why the last summary attempt failed, "" once one completes; sync errors are in ErrorMessage
	SyncStatus          string     `json:"sync_status"`
	EnvoyPublishStatus  string     `json:"envoy_publish_status"`
	SyncState           string     `json:"sync_state"`
	RetryCount          int        `json:"retry_count"`
	LastSyncAttempt     *time.Time `json:"last_sync_attempt,omitempty"`
	ErrorMessage        string     `json:"error_message"`
	GDriveFolderID      string     `json:"gdrive_folder_id"`
	MergedInto          string     `json:"merged_into"`
	CanonicalTranscript string     `json:"canonical_transcript"`
	TranscriptSource    string     `json:"transcript_source"`
	DriveReplacePending bool       `json:"drive_replace_pending"`
	TestSession         bool       `json:"test_session"` // a test session (CreateTestSession), whose words never leave the unit
}

type SearchResult struct {
	SessionID string  `json:"session_id"`
	Title     string  `json:"title"`
	Snippet   string  `json:"snippet"`
	Rank      float64 `json:"rank"`
}

type SearchOptions struct {
	DateFrom string // RFC3339 format, optional
	DateTo   string // RFC3339 format, optional
	Preset   string // summary_preset value, optional
	Speaker  string // speaker name or numeric index, optional
}

// AggregateOptions controls filtering and grouping for cross-session aggregation.
type AggregateOptions struct {
	DateFrom string // RFC3339 format, optional
	DateTo   string // RFC3339 format, optional
	Preset   string // summary_preset value, optional
	GroupBy  string // "date" (default) or "preset"
}

// AggregateResult holds cross-session statistics.
type AggregateResult struct {
	SessionCount int              `json:"session_count"`
	Groups       []AggregateGroup `json:"groups"`
}

// AggregateGroup is a single grouping bucket.
type AggregateGroup struct {
	Key      string           `json:"key"`
	Count    int              `json:"count"`
	Sessions []SessionSummary `json:"sessions"`
}

// SessionSummary is a lightweight session representation for aggregation.
type SessionSummary struct {
	ID            string    `json:"id"`
	Title         string    `json:"title"`
	StartedAt     time.Time `json:"started_at"`
	SummaryPreset string    `json:"summary_preset"`
}

type StoredEmbedding struct {
	SessionID  string
	ChunkIndex int
	Vector     []float32
	TextHash   string
	Model      string
	CreatedAt  time.Time
}

type StoredEvent struct {
	ID        int64     `json:"id"`
	EventType string    `json:"event_type"`
	Payload   string    `json:"payload"`
	CreatedAt time.Time `json:"created_at"`
}

var ftsQueryTokenPattern = regexp.MustCompile(`[-+]?[\p{L}\p{N}_]+`)

type SQLiteStore struct {
	db *sql.DB
	// gate refuses every statement once the store is closing, and Close
	// waits for those under way (storeGate).
	gate *storeGate
	// path is the database file, beside which createPreMigrationBackup keeps
	// its backup.
	path string
	// skipFlushes says the store commits, and writes its files, without
	// flushing them to disk (openSQLiteStore).
	skipFlushes bool
	// eraseMu keeps a deletion's erase from the write-ahead log and the
	// backup, and a retry of an owed one (RetryOwedErasure), from running at
	// once: both overwrite the log and take the backup again.
	eraseMu       sync.Mutex
	voiceErasedMu sync.RWMutex
	voiceErased   func(string)
}

func syncStatusFromState(syncState string) string {
	if syncState == SyncStateSynced {
		return SyncSynced
	}
	if syncState == SyncStatePending || syncState == SyncStateSyncing {
		return SyncPending
	}
	return SyncFailed
}

// skipFlushes is set in a test binary (SkipFlushesForTests).
var skipFlushes atomic.Bool

// SkipFlushesForTests makes the stores opened after it commit, and write
// their files, without flushing them to disk: SQLite's synchronous=OFF, and
// no fsync of a backup or a directory. What they write then outlives the
// process, not the machine. Only a test binary calls it, in its TestMain
// before its tests open any store: its stores keep nothing past the test,
// and opening one flushes about 80 times, which a busy disk can make seconds
// (a 4 KiB fsync took 1.1 s beside a 4 GB write, 2026-12-15). Anywhere else
// it panics (testing.Testing): a program's stores flush each commit, or a
// power cut loses what the program said it saved.
func SkipFlushesForTests() {
	if !testing.Testing() {
		panic("storage.SkipFlushesForTests called outside a test binary: a program's stores must flush each commit to disk")
	}
	skipFlushes.Store(true)
}

func NewSQLiteStore(dbPath string) (*SQLiteStore, error) {
	return openSQLiteStore(dbPath, skipFlushes.Load())
}

// openSQLiteStore opens the store at dbPath, which, with skip, commits and
// writes its files without flushing them to disk, as SkipFlushesForTests
// makes every store do. This package's tests choose per store: one that
// checks what reaches the disk (durability, the backup, the write-ahead log,
// the pragmas) flushes, one that checks queries, migrations or logic skips
// (newTestSQLiteStore). A skip outside a test binary panics, as
// SkipFlushesForTests does.
func openSQLiteStore(dbPath string, skip bool) (*SQLiteStore, error) {
	if skip && !testing.Testing() {
		panic("storage: a store that skips its flushes opened outside a test binary: a program's stores must flush each commit to disk")
	}
	if strings.TrimSpace(dbPath) == "" {
		dbPath = filepath.Join("data", "ghost-wispr.db")
	}

	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("create db directory: %w", err)
	}

	// The per-connection settings are part of the name every connection opens,
	// so one that database/sql opens again after dropping the first has them
	// too: secure_delete (a deleted segment's freed pages are zeroed, the
	// freelist included, which is what keeps its words out of the database
	// file; see postDeleteMaintenance), temporary data in memory (a sort or
	// index SQLite spills to a temporary file would leave transcript text in
	// the blocks it frees), foreign keys (the cascades that remove a session's
	// rows) and the busy timeout. Set with PRAGMA once, they held for the first
	// connection only. A store that skips its flushes also skips the flush of
	// each commit.
	dsn := fmt.Sprintf("%s?_pragma=secure_delete(1)&_pragma=temp_store(2)&_pragma=foreign_keys(1)&_pragma=busy_timeout(%d)", dbPath, busyTimeoutMillis)
	if skip {
		dsn += "&_pragma=synchronous(OFF)"
	}
	gate := &storeGate{}
	db := sql.OpenDB(&gatedConnector{dsn: dsn, gate: gate})

	// One connection keeps refined deletion out of Canonicalize's transaction.
	// TestR7OpenTransactionExcludesRefinedDelete guards this invariant.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	store := &SQLiteStore{db: db, gate: gate, path: dbPath, skipFlushes: skip}

	if err := store.init(dbPath); err != nil {
		_ = db.Close()
		return nil, err
	}

	return store, nil
}

// createPreMigrationBackup writes a copy of the database to s.path +
// ".pre-migrate.bak" before migrations run. It copies through s.db, the store's
// own connection, with VACUUM INTO, and never opens the database file itself:
// closing a second descriptor of that file drops every POSIX lock this
// process holds on it, the locks SQLite took. Another SQLite process (the
// sqlite3 command, a backup script) that opens and closes the database after
// that takes itself for its last user and deletes the write-ahead log, and
// every later write of the app then goes to a deleted file, lost on a crash.
// The copy is written beside the backup, flushed to disk and put in its
// place, so a backup cut off part way leaves the last one as it was; a backup
// that fails removes its unfinished copy. The backup it replaces, and an
// unfinished copy it removes, are overwritten with zeros before the file
// system frees them (erase): they hold transcripts.
// If the DB file doesn't exist (fresh install), the backup is skipped.
// If backup fails, a warning is logged but startup continues (degraded is better than dead).
func (s *SQLiteStore) createPreMigrationBackup() (err error) {
	dbPath := s.path
	// Check if DB file exists (skip backup for fresh installs)
	_, err = os.Stat(dbPath)
	if err != nil {
		if os.IsNotExist(err) {
			// Fresh install, no backup needed
			return nil
		}
		return fmt.Errorf("stat db file: %w", err)
	}

	backupPath := preMigrationBackupPath(dbPath)
	partPath := backupPath + ".part"
	// VACUUM INTO writes only a file that does not exist yet: remove the
	// copy a backup cut off part way left.
	if err := erase.Remove(partPath); err != nil && !os.IsNotExist(err) && !errors.Is(err, erase.ErrLeftover) {
		return fmt.Errorf("remove unfinished backup: %w", err)
	}
	defer func() {
		if err != nil {
			_ = erase.Remove(partPath)
		}
	}()
	// VACUUM INTO reads one consistent snapshot of the database, the
	// write-ahead log included.
	if err := vacuumInto(s.db, partPath); err != nil {
		return fmt.Errorf("copy db to backup: %w", err)
	}
	// SQLite does not flush the copy VACUUM INTO writes.
	if err := s.syncFile(partPath); err != nil {
		return fmt.Errorf("flush backup: %w", err)
	}
	if err := erase.Replace(partPath, backupPath); err != nil && !errors.Is(err, erase.ErrLeftover) {
		return fmt.Errorf("replace backup: %w", err)
	}
	// The rename lasts only once the directory naming it is on disk.
	if err := s.syncFile(filepath.Dir(backupPath)); err != nil {
		return fmt.Errorf("flush backup directory: %w", err)
	}

	slog.Info("pre-migration backup created", "path", backupPath)
	return nil
}

// vacuumInto writes a copy of db to the file at path, which must not exist.
// It needs free space about the size of the database. Tests replace it to
// fail as a full disk does.
var vacuumInto = func(db *sql.DB, path string) error {
	_, err := db.Exec(`VACUUM INTO ?`, path)
	return err
}

// syncFile flushes the file at path to disk, unless the store skips its
// flushes (openSQLiteStore).
func (s *SQLiteStore) syncFile(path string) error {
	if s.skipFlushes {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// sessionColumns are the sessions table's columns, each as CREATE TABLE and
// ALTER TABLE ADD COLUMN take it, in the order a new database has them.
// init adds each one that a table an earlier build made lacks. The first
// builds made id, started_at and status, which ALTER cannot add.
var sessionColumns = []string{
	`id TEXT PRIMARY KEY`,
	`title TEXT NOT NULL DEFAULT ''`,
	`started_at TEXT NOT NULL`,
	`ended_at TEXT`,
	`status TEXT NOT NULL`,
	`summary TEXT NOT NULL DEFAULT ''`,
	`summary_model TEXT NOT NULL DEFAULT ''`,
	`summary_version INTEGER NOT NULL DEFAULT 1`,
	`summary_status TEXT NOT NULL DEFAULT 'pending'`,
	`summary_preset TEXT NOT NULL DEFAULT ''`,
	`speaker_names TEXT NOT NULL DEFAULT '{}'`,
	`refined_transcript TEXT NOT NULL DEFAULT ''`,
	`refinement_status TEXT NOT NULL DEFAULT 'pending'`,
	`refinement_model TEXT NOT NULL DEFAULT ''`,
	`refined_revision INTEGER NOT NULL DEFAULT 0`,
	`audio_path TEXT NOT NULL DEFAULT ''`,
	`envoy_publish_status TEXT NOT NULL DEFAULT 'pending'`,
	`gdrive_folder_id TEXT NOT NULL DEFAULT ''`,
	`merged_into TEXT NOT NULL DEFAULT ''`,
	`retry_count INTEGER NOT NULL DEFAULT 0`,
	`last_sync_attempt TEXT`,
	`error_message TEXT NOT NULL DEFAULT ''`,
	`sync_state TEXT NOT NULL DEFAULT 'PENDING'`,
	`canonical_transcript TEXT NOT NULL DEFAULT ''`,
	`transcript_source TEXT NOT NULL DEFAULT ''`,
	`drive_replace_pending INTEGER NOT NULL DEFAULT 0`,
	`deletion_generation INTEGER NOT NULL DEFAULT 0`,
	`refinement_generation INTEGER NOT NULL DEFAULT 0`,
	`summary_generation INTEGER NOT NULL DEFAULT 0`,
	`drive_replace_since TEXT NOT NULL DEFAULT ''`,
	`drive_replace_failures INTEGER NOT NULL DEFAULT 0`,
	`drive_replace_error TEXT NOT NULL DEFAULT ''`,
	`sync_status TEXT NOT NULL DEFAULT 'pending'`,
	`audio_removed_at TEXT NOT NULL DEFAULT ''`,
	`restored_at TEXT NOT NULL DEFAULT ''`,
	`sync_claim TEXT NOT NULL DEFAULT ''`,
	// 1 while Drive may lack the session's current summary and transcript
	// though it is synced (mark-synced-documents-unverified, in init); a sync
	// of it that completes sets 0 (MarkSynced). The age policy never deletes
	// a session marked 1.
	`documents_unverified INTEGER NOT NULL DEFAULT 0`,
	// Why the last summary attempt failed, apart from error_message, which
	// says why the last sync did.
	`summary_error TEXT NOT NULL DEFAULT ''`,
	// The sync state a sync's claim came from, while it holds the session:
	// startup recovery puts a sync claimed from REMOTE_DELETED back.
	`sync_claimed_from TEXT NOT NULL DEFAULT ''`,
	// 1 while a merged source's own Drive folder holds documents that a
	// refined "Delete text" in the session it was merged into changed: the
	// next sync of either updates them in place (DriveDocumentsOwed,
	// ClearDriveDocumentsPending).
	`drive_documents_pending INTEGER NOT NULL DEFAULT 0`,
	// The sample rate the session's raw recording is captured at
	// (SetSessionSampleRate); 0 for a session from before it was kept, which
	// was captured at 16000 Hz.
	`sample_rate INTEGER NOT NULL DEFAULT 0`,
	// The automatic retry of a refinement a stop cut off: 'pending' while
	// the next start owes it, 'attempted' from its claim until it ends,
	// 'exhausted' once a stop cut that retry off too, 'seal_wait' while the
	// refinement waits to start for its lines to be sealed
	// (MarkRefinementSealWait), '' otherwise (RecoverStaleRefinements,
	// ClaimRefinementResume).
	`refinement_resume TEXT NOT NULL DEFAULT ''`,
	// The deletion generation the refinement a stop cut off was at when the
	// start found it: its owed retry is for that transcript, and a deletion
	// since ends it (ClaimRefinementResume).
	`refinement_resume_generation INTEGER NOT NULL DEFAULT 0`,
	// When an end of the active session closed its recording
	// (RecordSessionClose), '' before one has: the next start ends a session
	// the app stopped inside at that time (RecoverStaleSessions).
	`closed_at TEXT NOT NULL DEFAULT ''`,
	// Counts the starts of the session's summary, each an attempt: a summary
	// batch job's claim (summary_batches.attempt) stores its result only
	// while it is the session's attempt (StartSummary, UpdateSummaryAtClaim).
	// 0 for a session from before it was kept.
	`summary_attempt INTEGER NOT NULL DEFAULT 0`,
	// 1 for a test session (CreateTestSession), which an acceptance step
	// opens and deletes: nothing summarizes, refines, uploads or announces
	// it, and every pass that takes sessions for that work leaves it out
	// (ErrTestSession). 0 for every other session.
	`test_session INTEGER NOT NULL DEFAULT 0`,
	// The transcript revision (refined_revision) read in the same
	// transaction as the text a summarizer last summarized, or -1 while none
	// has: a summary completed while summaries were off, or before this was
	// kept, which no stored field tells apart from a summarizer's, or one
	// whose writer read no revision with its text. A completed summary with
	// no text is owed (owedEmptySummary) unless it is a summarizer's of the
	// current revision: a transcript too short to summarize gets its title
	// alone. A refinement published while the summary was made moves
	// refined_revision past it.
	`summarized_revision INTEGER NOT NULL DEFAULT -1`,
	// 0 for a session the session manager created whose recording has not
	// started yet (RecordingToStart), until RecordingStarted or its end
	// records that it has; 1 for every other session, and for every row
	// written before this was kept, which the column's default gives. The
	// next start discards an active session with 0 and no line
	// (RecoverStaleSessions).
	`recording_started INTEGER NOT NULL DEFAULT 1`,
}

func (s *SQLiteStore) init(dbPath string) error {
	pragmas := []string{
		"PRAGMA journal_mode = WAL",
	}
	for _, p := range pragmas {
		if _, err := s.db.Exec(p); err != nil {
			return fmt.Errorf("apply pragma %q: %w", p, err)
		}
	}
	// A session delete records a raw erase before it moves the raw file to its
	// hidden name. Restore those live files before any Leftovers pass can
	// overwrite them. A failed restore remains reserved and is reported to the
	// caller at startup rather than preventing the app from starting.
	if err := s.restoreRawEraseReservations(); err != nil {
		return err
	}
	reserved, err := s.ReservedRawErasePaths()
	if err != nil {
		return err
	}
	// Finish erasing a backup the app stopped part way through replacing,
	// except any raw file that a live session's reservation still protects.
	if err := erase.LeftoversExcept(filepath.Dir(dbPath), func(path string) bool { return reserved[path] }); err != nil {
		slog.Warn("failed to erase leftover backups", "path", dbPath, "error", err)
	}
	// A scratch table overwriteWriteAheadLog left when the app stopped goes
	// before the backup is taken, or the backup would carry it and never again
	// have the database's schema (sameSchema).
	if _, err := s.db.Exec(`DROP TABLE IF EXISTS ` + walScratchTable); err != nil {
		return fmt.Errorf("drop the write-ahead log scratch table: %w", err)
	}
	// What a delete outside this build left (a deleted session's events and
	// index entries) goes before the backup is taken, at the first start after
	// such a delete, so the backup holds none of it; its erase from the
	// write-ahead log is finished with the owed erases below
	// (retryOwedErasure).
	if err := s.dropWhatDeletedSessionsLeft(); err != nil {
		return err
	}

	// Create pre-migration backup after pragmas are set (which creates the DB file)
	backupTaken := true
	if err := s.createPreMigrationBackup(); err != nil {
		backupTaken = false
		slog.Warn("failed to create pre-migration backup", "path", dbPath, "error", err)
	}

	if _, err := s.db.Exec("CREATE TABLE IF NOT EXISTS sessions (\n\t" + strings.Join(sessionColumns, ",\n\t") + "\n)"); err != nil {
		return fmt.Errorf("create sessions table: %w", err)
	}

	// raw_erase_reservations names a raw file's original and hidden paths
	// before the session delete moves it. On the next startup, a reservation
	// whose session still exists restores that raw file before Leftovers
	// overwrites hidden erasures. DeleteSession removes its reservations in
	// the same transaction as their session rows.
	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS raw_erase_reservations (
			session_id TEXT NOT NULL,
			original_path TEXT NOT NULL,
			hidden_path TEXT NOT NULL UNIQUE,
			PRIMARY KEY (session_id, original_path)
		);
	`); err != nil {
		return fmt.Errorf("create raw erase reservations table: %w", err)
	}

	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS app_state (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		);
	`); err != nil {
		return fmt.Errorf("create app_state table: %w", err)
	}

	// deleted_session_files records each session a person's delete or GC's
	// age delete took, with the files of it to erase (absolute paths, as a
	// JSON array), in the transaction that deletes the rows
	// (recordDeletedSessionAudio). The kept recordings pass erases those
	// files a stop left behind, then clears the record (DeletedSessionAudio,
	// ClearDeletedSessionAudio). It erases no other file of a session with no
	// row: a restored backup has no row for the sessions recorded since it.
	// Earlier heads of the change that added it (#76) made it as
	// deleted_session_audio, with an audio_path column; no release carried
	// that table, so it is dropped rather than read.
	if _, err := s.db.Exec(`
		DROP TABLE IF EXISTS deleted_session_audio;
		CREATE TABLE IF NOT EXISTS deleted_session_files (
			session_id TEXT PRIMARY KEY,
			files TEXT NOT NULL DEFAULT '[]'
		);
	`); err != nil {
		return fmt.Errorf("create deleted session audio table: %w", err)
	}

	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS drive_replacements (
			session_id TEXT NOT NULL,
			generation INTEGER NOT NULL DEFAULT 0,
			name TEXT NOT NULL,
			old_id TEXT NOT NULL,
			new_id TEXT NOT NULL,
			state TEXT NOT NULL,
			PRIMARY KEY (session_id, generation, name, old_id),
			FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
	`); err != nil {
		return fmt.Errorf("create drive replacements table: %w", err)
	}

	// drive_replacement_folders is the ledger of the Drive folders a segment
	// deletion (session_id, generation) owes a replacement: the session's own
	// and each merged source's that had one when the deletion committed.
	// folder_session_id names the session whose folder it is. A folder stays
	// owed until it is replaced or found gone, so the deletion is finished
	// only when none is owed.
	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS drive_replacement_folders (
			session_id TEXT NOT NULL,
			generation INTEGER NOT NULL,
			folder_session_id TEXT NOT NULL,
			state TEXT NOT NULL DEFAULT '` + DriveReplacementFolderOwed + `',
			PRIMARY KEY (session_id, generation, folder_session_id),
			FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
	`); err != nil {
		return fmt.Errorf("create drive replacement folders table: %w", err)
	}

	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS envoy_lifecycle_events (
			event_type TEXT NOT NULL,
			session_id TEXT NOT NULL,
			PRIMARY KEY (event_type, session_id),
			FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
	`); err != nil {
		return fmt.Errorf("create envoy lifecycle events table: %w", err)
	}

	if _, err := s.db.Exec(`
		CREATE VIRTUAL TABLE IF NOT EXISTS sessions_fts USING fts5(
			title, summary, canonical_transcript,
			content='sessions', content_rowid='rowid'
		);
	`); err != nil {
		return fmt.Errorf("create sessions_fts table: %w", err)
	}

	if err := addColumns(s.db, "sessions", sessionColumns...); err != nil {
		return err
	}

	if _, err := s.db.Exec(
		`UPDATE sessions SET envoy_publish_status = ? WHERE envoy_publish_status = ?`,
		EnvoyPublishPending,
		"rejected",
	); err != nil {
		return fmt.Errorf("recover rejected envoy publishes: %w", err)
	}

	// Sessions that ended without a saved recording before no_audio existed
	// can never be refined either: move them off pending.
	if _, err := s.db.Exec(
		`UPDATE sessions SET refinement_status = ? WHERE status = 'ended' AND audio_path = '' AND refinement_status = ?`,
		RefinementNoAudio, RefinementPending,
	); err != nil {
		return fmt.Errorf("mark sessions without a recording no_audio: %w", err)
	}

	// A merge used to leave its sources naming the recordings it gave the
	// merged session; the merged session alone names them now.
	if _, err := s.db.Exec(`UPDATE sessions SET audio_path = '' WHERE status = 'merged' AND audio_path != ''`); err != nil {
		return fmt.Errorf("move recordings off merged sources: %w", err)
	}

	if err := s.runOnce("resync-merged-session-audio",
		// Drive sync uploaded no audio for a merged session (it stat'ed the
		// joined path of its recordings), yet marked it synced. Sync those
		// sessions again: every session naming several recordings, and every
		// merge target, including one disk pressure had cut down to a single
		// recording. They keep their Drive folder; the sync adds what it lacks.
		`UPDATE sessions SET sync_status = 'pending', sync_state = 'PENDING', retry_count = 0, error_message = ''
		 WHERE status = 'ended' AND sync_status = 'synced' AND audio_path != ''
		   AND (audio_path LIKE '%,%' OR id IN (SELECT merged_into FROM sessions WHERE status = 'merged'))`,
	); err != nil {
		return err
	}

	if err := s.runOnce("mark-synced-documents-unverified",
		// Earlier versions left a session synced when its summary or
		// transcript changed after its sync (it synced while its summary was
		// running, or was summarized again, refined again or retitled), and
		// nothing records what they uploaded. So every session synced when
		// this version first opens the database is marked as having
		// documents not verified on Drive, which keeps it from the age
		// policy until a sync of it completes. Its sync state and folder stay
		// as they are: nothing is uploaded for it until its documents change.
		`UPDATE sessions SET documents_unverified = 1 WHERE sync_status = 'synced'`,
	); err != nil {
		return err
	}

	// An earlier build of this change ran a first form of this move as
	// "move-summary-failures-out-of-error-message"; its row in migrations
	// stays, and nothing reads it.
	if err := s.runOnce("move-summary-failures-to-summary-error",
		// Earlier versions wrote why a summary failed into error_message,
		// which says why the last sync failed. Those messages, which no sync
		// writes, move to summary_error unless a summary has since completed
		// (then they go) or summary_error already says why a later attempt
		// failed (then that stays). A summary left running or pending keeps
		// its old reason until its next attempt.
		`UPDATE sessions
		 SET summary_error = CASE WHEN summary_status != 'completed' AND summary_error = '' THEN error_message ELSE summary_error END,
		     error_message = ''
		 WHERE error_message LIKE 'summarization failed: %'
		    OR error_message LIKE 'failed to get canonical transcript: %'
		    OR error_message LIKE 'failed to store summary: %'`,
	); err != nil {
		return err
	}

	if err := s.runOnce("restored-sessions-synced",
		// Earlier versions stored a session restored from Drive synced with no
		// sync state; it is SYNCED, as ImportSession now stores it.
		`UPDATE sessions SET sync_state = 'SYNCED' WHERE sync_state = '' AND sync_status = 'synced'`,
	); err != nil {
		return err
	}

	// The triggers are made in one transaction, so another connection to the
	// database sees the old sessions_au or the new one, never neither.
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin creating sessions triggers: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []string{
		`CREATE TRIGGER IF NOT EXISTS sessions_ai AFTER INSERT ON sessions BEGIN
			INSERT INTO sessions_fts(rowid, title, summary, canonical_transcript)
			VALUES (new.rowid, new.title, new.summary, new.canonical_transcript);
		END;`,
		`CREATE TRIGGER IF NOT EXISTS sessions_ad AFTER DELETE ON sessions BEGIN
			INSERT INTO sessions_fts(sessions_fts, rowid, title, summary, canonical_transcript)
			VALUES('delete', old.rowid, old.title, old.summary, old.canonical_transcript);
		END;`,
		// A session row's delete, by any build, is recorded, so the next
		// start clears what it left (dropWhatDeletedSessionsLeft) and a start
		// with nothing deleted does not. It is made again, so a database the
		// build before made it on records the delete in
		// sessionsDeletedUnsweptKey too; that build makes it only if it is
		// missing, so it keeps this one after a rollback.
		`DROP TRIGGER IF EXISTS ` + sessionsDeletedTrigger,
		`CREATE TRIGGER ` + sessionsDeletedTrigger + ` AFTER DELETE ON sessions BEGIN
			INSERT OR IGNORE INTO app_state(key, value) VALUES('` + sessionsDeletedKey + `', '1');
			INSERT OR IGNORE INTO app_state(key, value) VALUES('` + sessionsDeletedUnsweptKey + `', '1');
		END;`,
		// The index follows only the columns it holds, so the update of other
		// columns that sessions_documents_changed (below) makes inside its
		// own run never reaches it. Earlier versions fired on every update:
		// that nested update could then run this trigger before its run for
		// the outer update of the row (the order SQLite runs a table's
		// triggers in is not defined), and delete from the index text it did
		// not hold yet (SQLITE_CORRUPT_VTAB).
		`DROP TRIGGER IF EXISTS sessions_au`,
		`CREATE TRIGGER sessions_au AFTER UPDATE OF title, summary, canonical_transcript ON sessions BEGIN
			INSERT INTO sessions_fts(sessions_fts, rowid, title, summary, canonical_transcript)
			VALUES('delete', old.rowid, old.title, old.summary, old.canonical_transcript);
			INSERT INTO sessions_fts(rowid, title, summary, canonical_transcript)
			VALUES (new.rowid, new.title, new.summary, new.canonical_transcript);
		END;`,
		// A synced session's documents on Drive are its summary and
		// transcript as a sync renders them, from its title, times, summary,
		// preset and canonical transcript. A write that changes one of these
		// (a summary made again, a title edited, a refinement retried) sends
		// the session back to pending sync in the same statement, keeping its
		// Drive folder, so the sweep updates its documents there in place and
		// GC, gated on sync, does not delete it until they are. Its segments,
		// from which a transcript is rendered when it has no canonical one,
		// change only while it is recorded, when a restore imports them, and
		// when a merge moves them off it, in the transaction that marks it
		// merged: the sweep and GC take only ended sessions, and the merged
		// session that now holds them is new, so not synced.
		`DROP TRIGGER IF EXISTS sessions_documents_changed`,
		`CREATE TRIGGER sessions_documents_changed
		AFTER UPDATE OF title, started_at, ended_at, summary, summary_preset, canonical_transcript ON sessions
		WHEN new.sync_status = 'synced' AND (
			new.title IS NOT old.title OR new.started_at IS NOT old.started_at OR new.ended_at IS NOT old.ended_at OR
			new.summary IS NOT old.summary OR new.summary_preset IS NOT old.summary_preset OR
			new.canonical_transcript IS NOT old.canonical_transcript)
		BEGIN
			UPDATE sessions SET sync_status = 'pending', sync_state = 'PENDING' WHERE id = new.id;
		END;`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("create sessions trigger: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit sessions triggers: %w", err)
	}

	if _, err := s.db.Exec(`INSERT INTO sessions_fts(sessions_fts) VALUES('rebuild')`); err != nil {
		return fmt.Errorf("rebuild sessions_fts index: %w", err)
	}

	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS segments (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			speaker INTEGER NOT NULL,
			text TEXT NOT NULL,
			start_time REAL NOT NULL,
			end_time REAL NOT NULL,
			timestamp TEXT NOT NULL,
			transcript_revision INTEGER NOT NULL DEFAULT 0,
			recording_path TEXT NOT NULL DEFAULT '',
			recording_sha256 TEXT NOT NULL DEFAULT '',
			recording_ordinal INTEGER NOT NULL DEFAULT 0,
			first_word_ordinal INTEGER NOT NULL DEFAULT -1,
			last_word_ordinal INTEGER NOT NULL DEFAULT -1,
			untimed INTEGER NOT NULL DEFAULT 0,
			untimed_source_id TEXT NOT NULL DEFAULT '',
			source_session_id TEXT NOT NULL DEFAULT '',
			FOREIGN KEY(session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
	`); err != nil {
		return fmt.Errorf("create segments table: %w", err)
	}

	if err := addColumns(s.db, "segments",
		`transcript_revision INTEGER NOT NULL DEFAULT 0`,
		`recording_path TEXT NOT NULL DEFAULT ''`,
		`recording_sha256 TEXT NOT NULL DEFAULT ''`,
		`recording_ordinal INTEGER NOT NULL DEFAULT 0`,
		`first_word_ordinal INTEGER NOT NULL DEFAULT -1`,
		`last_word_ordinal INTEGER NOT NULL DEFAULT -1`,
		`untimed INTEGER NOT NULL DEFAULT 0`,
		`untimed_source_id TEXT NOT NULL DEFAULT ''`,
		`source_session_id TEXT NOT NULL DEFAULT ''`,
	); err != nil {
		return err
	}

	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS refined_words (
			session_id TEXT NOT NULL,
			transcript_revision INTEGER NOT NULL,
			recording_path TEXT NOT NULL,
			recording_sha256 TEXT NOT NULL,
			recording_ordinal INTEGER NOT NULL,
			ordinal INTEGER NOT NULL,
			text TEXT NOT NULL,
			speaker INTEGER NOT NULL,
			start_time REAL NOT NULL,
			end_time REAL NOT NULL,
			model TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (session_id, transcript_revision, recording_path, recording_sha256, ordinal),
			FOREIGN KEY(session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
	`); err != nil {
		return fmt.Errorf("create refined words table: %w", err)
	}
	// model: the batch model that timed the word. Every word published before
	// the column existed came from a refinement of its whole session with one
	// model, its session's refinement model.
	if err := addColumns(s.db, "refined_words", `model TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`UPDATE refined_words SET model = COALESCE((SELECT refinement_model FROM sessions WHERE sessions.id = refined_words.session_id), '') WHERE model = ''`); err != nil {
		return fmt.Errorf("backfill refined words model: %w", err)
	}

	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS recording_sources (
			merged_session_id TEXT NOT NULL,
			recording_path TEXT NOT NULL,
			source_session_id TEXT NOT NULL,
			PRIMARY KEY (merged_session_id, recording_path),
			FOREIGN KEY(merged_session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
	`); err != nil {
		return fmt.Errorf("create recording sources table: %w", err)
	}
	// restored_recordings: the recording file names a Drive restore found in
	// a restored session's folder. A restored session's audio is not on this
	// unit, so a later merge or retry names its recordings from here.
	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS restored_recordings (
			session_id TEXT NOT NULL,
			recording_path TEXT NOT NULL,
			PRIMARY KEY (session_id, recording_path),
			FOREIGN KEY(session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
	`); err != nil {
		return fmt.Errorf("create restored recordings table: %w", err)
	}

	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS deleted_segments (
			session_id TEXT NOT NULL,
			audio_path TEXT NOT NULL,
			start REAL NOT NULL,
			end REAL NOT NULL,
			sha256_before TEXT NOT NULL,
			sha256_after TEXT NOT NULL,
			splice_complete INTEGER NOT NULL DEFAULT 0,
			deleted_at TEXT NOT NULL,
			FOREIGN KEY(session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
	`); err != nil {
		return fmt.Errorf("create deleted_segments table: %w", err)
	}
	if err := addColumns(s.db, "deleted_segments", `splice_complete INTEGER NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	// deleted_text_spans: where, in a recording that keeps them, the words of
	// a refined "Delete text" are: the recording's file name, its span and
	// SHA-256, never the words. Refinement drops the words it finds in a span.
	// A span belongs to its recording, not to the session the deletion was
	// made in (session_id), which a merge can leave as a row of its own that is
	// deleted while the recording lives on: so no foreign key takes it.
	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS deleted_text_spans (
			session_id TEXT NOT NULL,
			recording TEXT NOT NULL,
			start REAL NOT NULL,
			end REAL NOT NULL,
			sha256 TEXT NOT NULL,
			deleted_at TEXT NOT NULL,
			model TEXT NOT NULL DEFAULT ''
		);
	`); err != nil {
		return fmt.Errorf("create deleted_text_spans table: %w", err)
	}
	// model: the batch model the span's word times came from. A span recorded
	// before the column existed takes its session's refinement model.
	if err := addColumns(s.db, "deleted_text_spans", `model TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`UPDATE deleted_text_spans SET model = COALESCE((SELECT refinement_model FROM sessions WHERE sessions.id = deleted_text_spans.session_id), '') WHERE model = ''`); err != nil {
		return fmt.Errorf("backfill deleted_text_spans model: %w", err)
	}
	// refused_cuts: a "Delete text and audio" the check after the cut refused
	// (RecordRefusedCut), so the segment's words are still in its recording:
	// the recording's file name and the segment's time, never the words. The
	// status page warns of it until the words are gone; a splice of the
	// recording moves or drops it (moveRefusedCutsAfterSplice). Like
	// deleted_text_spans it belongs to the recording, so no foreign key.
	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS refused_cuts (
			session_id TEXT NOT NULL,
			recording TEXT NOT NULL,
			start REAL NOT NULL,
			end REAL NOT NULL,
			refused_at TEXT NOT NULL,
			UNIQUE(session_id, recording, start, end)
		);
	`); err != nil {
		return fmt.Errorf("create refused_cuts table: %w", err)
	}
	// erase_directories: a directory a whole-file audio erase was started in
	// (RecordEraseDirectory), and the file system it was on (device). An
	// erase cut off by a stop leaves a .erasing-* file there that no row may
	// lead to any more; the startup cleanup finishes it and then forgets the
	// directory, once it was there to clean (RecordingDirectories,
	// ForgetEraseDirectories). A row is kept per directory and file system,
	// so an erase on one file system does not replace the row of an erase
	// owed on another (a disk not mounted, its mount point showing the file
	// system below).
	if err := migrateEraseDirectories(s.db); err != nil {
		return err
	}

	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS summary_requests (
			session_id TEXT NOT NULL,
			prompt_hash TEXT NOT NULL,
			created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(session_id, prompt_hash)
		);
	`); err != nil {
		return fmt.Errorf("create summary_requests table: %w", err)
	}

	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS summary_batches (
			batch_name TEXT NOT NULL,
			session_id TEXT NOT NULL,
			generation INTEGER NOT NULL,
			state TEXT NOT NULL DEFAULT 'pending',
			provider TEXT NOT NULL DEFAULT '',
			attempt INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (batch_name, session_id),
			FOREIGN KEY(session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
	`); err != nil {
		return fmt.Errorf("create summary_batches table: %w", err)
	}
	if err := addColumns(s.db, "summary_batches",
		// The provider that took each batch job, which polls it
		// (RecordSummaryBatch); '' for a job recorded before it was kept.
		`provider TEXT NOT NULL DEFAULT ''`,
		// The summary attempt each claim started (StartBatchSummary): its
		// result stores only while that is the session's attempt. 0 for a
		// claim recorded before it was kept, as every session's attempt then
		// is, until its next start.
		`attempt INTEGER NOT NULL DEFAULT 0`,
	); err != nil {
		return err
	}

	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS embeddings (
			session_id TEXT NOT NULL,
			chunk_index INTEGER NOT NULL,
			embedding BLOB NOT NULL,
			text_hash TEXT NOT NULL,
			model TEXT NOT NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (session_id, chunk_index),
			FOREIGN KEY(session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
	`); err != nil {
		return fmt.Errorf("create embeddings table: %w", err)
	}
	// A build before named providers stored each vector's model as
	// gemini/<model> or openai/<model>; the indexer now names it as its
	// provider does (gemini-embedding-2), whichever provider serves it, and
	// would embed each such chunk again at its session's next index. The
	// vectors are the model's, so only the name changes. Run once: a gateway
	// model written afterwards may itself start with openai/ or gemini/.
	if err := s.runOnce("embedding-model-provider-names", `UPDATE embeddings SET model = substr(model, instr(model, '/') + 1) WHERE model LIKE 'gemini/%' OR model LIKE 'openai/%'`); err != nil {
		return fmt.Errorf("migrate embedding model names: %w", err)
	}

	// voice_record: the meeting voice's record (voice_record.go), one row for
	// each thing an exchange heard, said, called, wrote or sent, and each
	// reply an agent sent back. Write and message rows hold the model's
	// supplied arguments; a write call refused after pause holds them too. The
	// foreign key deletes a session's rows with it, in the
	// delete's own transaction, so the write-ahead log erase that follows
	// the delete covers them; a segment deletion erases the heard and said
	// rows heard in its segment
	// (eraseQuestionsHeardIn). heard_from and heard_to are when the
	// exchange's words were said, on the wall clock. Each reply event is
	// stored once across all recording sessions.
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS voice_record ` + voiceRecordSchema); err != nil {
		return fmt.Errorf("create voice_record table: %w", err)
	}
	if err := addColumns(s.db, "voice_record", `announced_at TEXT`, `reason TEXT`, `arguments TEXT`, `speech INTEGER NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	if err := migrateVoiceRecordIDs(s.db); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_voice_record_session_id ON voice_record(session_id, heard_from);
		CREATE TABLE IF NOT EXISTS voice_reply_erasures (event_id TEXT PRIMARY KEY);
		CREATE TABLE IF NOT EXISTS voice_reply_duplicate_events (
			voice_record_id INTEGER PRIMARY KEY REFERENCES voice_record(id) ON DELETE CASCADE,
			event_id TEXT NOT NULL
		);
		CREATE TRIGGER IF NOT EXISTS erase_duplicate_voice_reply_event BEFORE DELETE ON voice_record
		BEGIN
			INSERT OR IGNORE INTO voice_reply_erasures(event_id)
				SELECT event_id FROM voice_reply_duplicate_events WHERE voice_record_id = OLD.id;
		END;
		CREATE TRIGGER IF NOT EXISTS erase_voice_reply_event AFTER DELETE ON voice_record
		WHEN OLD.kind = 'reply' AND OLD.event_id IS NOT NULL
		BEGIN
			INSERT OR IGNORE INTO voice_reply_erasures(event_id) VALUES(OLD.event_id);
		END;
		CREATE INDEX IF NOT EXISTS idx_voice_record_message_event ON voice_record(event_id) WHERE kind = 'message';
	`); err != nil {
		return fmt.Errorf("create voice_record table: %w", err)
	}
	// Keep each old duplicate's event id separately, without deleting its row
	// or words. The oldest row remains the global original. Deleting either
	// copy still tombstones the event.
	if err := s.runOnce("voice-reply-events-global", `
		DROP INDEX IF EXISTS idx_voice_record_reply_event;
		INSERT INTO voice_reply_duplicate_events(voice_record_id, event_id)
			SELECT id, event_id FROM voice_record AS r
			WHERE kind = 'reply' AND event_id IS NOT NULL
			  AND id != (SELECT MIN(id) FROM voice_record
			             WHERE kind = 'reply' AND event_id = r.event_id);
		UPDATE voice_record SET event_id = NULL
			WHERE id IN (SELECT voice_record_id FROM voice_reply_duplicate_events);
		CREATE UNIQUE INDEX idx_voice_record_reply_event ON voice_record(event_id) WHERE kind = 'reply';
	`); err != nil {
		return fmt.Errorf("migrate reply event uniqueness: %w", err)
	}
	// Rebuilding an older rowid table drops its indexes, including an index
	// whose migration was already recorded.
	if _, err := s.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_voice_record_reply_event ON voice_record(event_id) WHERE kind = 'reply'`); err != nil {
		return fmt.Errorf("create reply event uniqueness index: %w", err)
	}
	if err := s.runOnce("held-said-delivery", `
		UPDATE voice_record SET status = 'delivery_held'
		WHERE kind = 'said' AND held != 0 AND COALESCE(status, '') = '';
	`); err != nil {
		return fmt.Errorf("migrate held voice delivery: %w", err)
	}
	if err := s.runOnce("clear-ended-session-held-results", `
		UPDATE voice_record SET held = 0 WHERE held != 0
		  AND session_id IN (SELECT id FROM sessions WHERE status != 'active');
	`); err != nil {
		return fmt.Errorf("clear held results of ended sessions: %w", err)
	}

	// voice_question_erasures: each span a segment deletion erased the
	// record's words in, for each session, with no words
	// (eraseQuestionsHeardIn), so a heard or said row whose write lands after
	// the deletion is refused. The foreign key deletes a session's rows with
	// it.
	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS voice_question_erasures (
			session_id TEXT NOT NULL,
			heard_from TEXT NOT NULL,
			heard_to TEXT NOT NULL,
			FOREIGN KEY(session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
		CREATE INDEX IF NOT EXISTS idx_voice_question_erasures_session_id ON voice_question_erasures(session_id);
	`); err != nil {
		return fmt.Errorf("create voice_question_erasures table: %w", err)
	}
	// The question log and the ledger of questions to agents, which a build
	// before the record kept, go into the record (migrateOldVoiceTables).
	if err := migrateOldVoiceTables(s.db); err != nil {
		return err
	}

	if _, err := s.db.Exec("CREATE INDEX IF NOT EXISTS idx_sessions_started_at ON sessions(started_at)"); err != nil {
		return fmt.Errorf("create sessions index: %w", err)
	}
	if _, err := s.db.Exec("CREATE INDEX IF NOT EXISTS idx_segments_session_id ON segments(session_id, timestamp)"); err != nil {
		return fmt.Errorf("create segments index: %w", err)
	}
	if _, err := s.db.Exec("CREATE INDEX IF NOT EXISTS idx_deleted_segments_session_audio ON deleted_segments(session_id, audio_path)"); err != nil {
		return fmt.Errorf("create deleted segments index: %w", err)
	}

	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS mcp_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			event_type TEXT NOT NULL,
			payload TEXT NOT NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		);
	`); err != nil {
		return fmt.Errorf("create mcp_events table: %w", err)
	}

	if err := s.runOnce("discard-unattributable-live-events", `
		DELETE FROM mcp_events
		WHERE event_type = 'live_transcript'
		  AND CASE
			WHEN json_valid(payload) THEN COALESCE(json_extract(payload, '$.session_id'), '') = ''
			ELSE 1
		  END
	`); err != nil {
		return fmt.Errorf("discard unattributable live events: %w", err)
	}

	if _, err := s.db.Exec("CREATE INDEX IF NOT EXISTS idx_mcp_events_created_at ON mcp_events(created_at)"); err != nil {
		return fmt.Errorf("create mcp_events index: %w", err)
	}

	// joined_agents: the agents that listen to a meeting (joined_agents.go),
	// a row for each join. The row stays after the join ends, so a past
	// recorder session's page lists who listened to it. No foreign key names
	// the recorder session: a join is not tied to one (it can wait for the
	// next), and a deleted recorder session does not end a join. left_at is
	// NULL while the join is open, which the partial unique index keys on, so
	// an agent has at most one open join. The owed columns hold the last
	// pointer the unit still owes the agent after its join ended, and the
	// flight columns the pointer whose send is out, which is the unit's only
	// record of one (joined_agents.go, PointerFlight). checked is
	// set once an answer from Envoy has checked the join's binding: a row
	// bound to a meeting and not checked is one whose agent the rounds read
	// until a check is done (voice, checkBindingsLocked). A row binds at most
	// once, so no write that binds it needs to clear the mark.
	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS joined_agents (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			agent TEXT NOT NULL,
			title TEXT NOT NULL DEFAULT '',
			session_id TEXT NOT NULL DEFAULT '',
			joined_at TEXT NOT NULL,
			left_at TEXT,
			leave_reason TEXT NOT NULL DEFAULT '',
			since_ms INTEGER NOT NULL DEFAULT 0,
			owed INTEGER NOT NULL DEFAULT 0,
			owed_since_ms INTEGER NOT NULL DEFAULT 0,
			owed_to_ms INTEGER NOT NULL DEFAULT 0,
			owed_lines INTEGER NOT NULL DEFAULT 0,
			checked INTEGER NOT NULL DEFAULT 0,
			flight INTEGER NOT NULL DEFAULT 0,
			flight_since_ms INTEGER NOT NULL DEFAULT 0,
			flight_to_ms INTEGER NOT NULL DEFAULT 0,
			flight_lines INTEGER NOT NULL DEFAULT 0,
			flight_ended INTEGER NOT NULL DEFAULT 0
		);
	`); err != nil {
		return fmt.Errorf("create joined agents table: %w", err)
	}
	// A join written before a flight was kept on its row has none out, and
	// one written before the check mark (87a4b09f's table) has had no
	// binding checked, which the rounds then check as for a new row.
	if err := addColumns(s.db, "joined_agents",
		`checked INTEGER NOT NULL DEFAULT 0`,
		`flight INTEGER NOT NULL DEFAULT 0`,
		`flight_since_ms INTEGER NOT NULL DEFAULT 0`,
		`flight_to_ms INTEGER NOT NULL DEFAULT 0`,
		`flight_lines INTEGER NOT NULL DEFAULT 0`,
		`flight_ended INTEGER NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	// At most one open join of an agent for each meeting, a waiting join
	// ('') counted as one meeting: an agent whose join is bound to a meeting
	// whose end has begun or failed holds a second, waiting join for the
	// next meeting beside it (AddJoinedAgentBeside), and never two waiting
	// joins. session_id is NOT NULL, so a waiting join holds '' and no NULL
	// can be stored; the COALESCE keeps the rule if that ever changes, since
	// a unique index holds each NULL distinct. The index of one open join of
	// an agent before it goes; dropping it and creating this one each open
	// is a no-op once done, and touches no row.
	if _, err := s.db.Exec(`
		DROP INDEX IF EXISTS idx_joined_agents_open;
		CREATE UNIQUE INDEX IF NOT EXISTS idx_joined_agents_open_meeting ON joined_agents(agent, COALESCE(session_id, '')) WHERE left_at IS NULL;
		CREATE INDEX IF NOT EXISTS idx_joined_agents_session ON joined_agents(session_id);
	`); err != nil {
		return fmt.Errorf("index joined agents: %w", err)
	}
	// joined_agent_order: for each agent, where the newest JOIN or LEAVE the
	// unit applied stands in the Envoy listener's stream (joined_agents.go,
	// MessageOrder). A frame answered nak comes again after later ones, so
	// the roster keeps the order the agent sent them in here, across a
	// restart, and passes over a message older than the newest one applied.
	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS joined_agent_order (
			agent TEXT PRIMARY KEY,
			stream_id TEXT NOT NULL,
			seq INTEGER NOT NULL
		);
	`); err != nil {
		return fmt.Errorf("create joined agent order table: %w", err)
	}

	// A session that owed Drive a replacement before the folder ledger
	// existed owes it for its own folder and each merged source's that has
	// one, as refined audio deletion records it now.
	if err := s.runOnce("record-owed-drive-replacement-folders", `
		WITH RECURSIVE owner(session_id, generation, folder_session_id) AS (
			SELECT id, deletion_generation, id FROM sessions WHERE drive_replace_pending = 1
			UNION
			SELECT owner.session_id, owner.generation, sessions.id FROM sessions JOIN owner ON sessions.merged_into = owner.folder_session_id
		)
		INSERT OR IGNORE INTO drive_replacement_folders(session_id, generation, folder_session_id, state)
		SELECT owner.session_id, owner.generation, owner.folder_session_id, '`+DriveReplacementFolderOwed+`'
		FROM owner JOIN sessions ON sessions.id = owner.folder_session_id
		WHERE sessions.gdrive_folder_id != ''
	`); err != nil {
		return fmt.Errorf("record owed drive replacement folders: %w", err)
	}
	// Finish the erase of deletions it was owed for when the app stopped. The
	// backup taken at this start holds none of their words.
	if err := s.retryOwedErasure(backupTaken); err != nil {
		slog.Warn("failed to finish an owed erase of deleted segments", "path", dbPath, "error", err)
	}

	return nil
}

// Close closes the store: it refuses every statement from now on, waits for
// those under way, then closes the database's connection. CloseWithin bounds
// the wait.
func (s *SQLiteStore) Close() error {
	return s.CloseWithin(context.Background())
}

// CloseWithin closes the store as Close does, waiting within ctx for the
// statements and transactions under way. When they outlast ctx, it leaves
// the connection open under them and returns ctx's error: the store refuses
// every other statement, and a process that exits then leaves SQLite to the
// operating system, which its write-ahead log makes safe. It never closes
// the database under a writer.
//
// It closes the connection, not the handle (sql.DB.Close): a statement after
// it then fails with stopping.ErrStopped, from the gate, where on a closed
// handle database/sql would answer that the database is closed. The handle's
// one idle goroutine stays until the process exits.
func (s *SQLiteStore) CloseWithin(ctx context.Context) error {
	if s == nil || s.db == nil {
		return nil
	}
	if err := s.gate.close(ctx); err != nil {
		return err
	}
	// No idle connection is kept, so the store's one closes now; the shut
	// gate refuses to open another.
	s.db.SetMaxIdleConns(0)
	return nil
}

func (s *SQLiteStore) DB() *sql.DB {
	return s.db
}

// runOnce runs a data migration the first time a database is opened by a
// version that has it, and records it in the migrations table, in one
// transaction: a migration that must not repeat (one that sends sessions to
// sync again) runs once per database.
func (s *SQLiteStore) runOnce(name, stmt string) error {
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS migrations (name TEXT PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		return fmt.Errorf("create migrations table: %w", err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin migration %s: %w", name, err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(`INSERT OR IGNORE INTO migrations(name, applied_at) VALUES(?, ?)`, name, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("record migration %s: %w", name, err)
	}
	if added, err := res.RowsAffected(); err != nil || added == 0 {
		return err
	}
	if _, err := tx.Exec(stmt); err != nil {
		return fmt.Errorf("migration %s: %w", name, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration %s: %w", name, err)
	}
	return nil
}

// addColumns adds to table each of columns, a column as ALTER TABLE ADD
// COLUMN takes it, that the table lacks. It reads the table's columns once,
// and runs no ALTER for a column the table has. Another process that opens
// the database at the same time can add a column after the read; its
// duplicate-column error is no failure.
func addColumns(db *sql.DB, table string, columns ...string) error {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return fmt.Errorf("read the columns of %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return fmt.Errorf("read the columns of %s: %w", table, err)
		}
		have[name] = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the columns of %s: %w", table, err)
	}
	for _, column := range columns {
		name, _, _ := strings.Cut(column, " ")
		if have[name] {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return fmt.Errorf("add column %s to %s: %w", name, table, err)
		}
	}
	return nil
}

// ErrSessionExists is the error CreateSession returns, creating nothing, for
// an id a session already has, or a deleted session still recorded in
// deleted_session_files.
var ErrSessionExists = errors.New("a session with this id exists")

// SetSessionSampleRate records rate as the sample rate session id's raw
// recording is captured at: a raw .pcm stores no rate, and a recording saved
// from it later (a kept raw recording, after a stop inside the session) must
// be encoded at that rate. An unknown session is refused with sql.ErrNoRows.
func (s *SQLiteStore) SetSessionSampleRate(id string, rate int) error {
	res, err := s.db.Exec(`UPDATE sessions SET sample_rate = ? WHERE id = ?`, rate, id)
	if err != nil {
		return fmt.Errorf("record the sample rate of session %s: %w", id, err)
	}
	if rows, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("record the sample rate of session %s: %w", id, err)
	} else if rows == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// SessionSampleRate returns the sample rate session id's raw recording was
// captured at (SetSessionSampleRate), or 0 for a session a build before that
// recorded none for. An unknown session is refused with sql.ErrNoRows.
func (s *SQLiteStore) SessionSampleRate(id string) (int, error) {
	return sessionSampleRate(s.db, id)
}

func sessionSampleRate(q querier, id string) (int, error) {
	var rate int
	if err := q.QueryRow(`SELECT sample_rate FROM sessions WHERE id = ?`, id).Scan(&rate); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, sql.ErrNoRows
		}
		return 0, fmt.Errorf("read the sample rate of session %s: %w", id, err)
	}
	return rate, nil
}

// CreateSession creates session id, active since startedAt. An id a session
// already has is refused with ErrSessionExists, and that session is left as
// it is. So is the id of a deleted session whose audio the kept recordings
// pass has not cleared yet: that pass erases the audio files of the id. With
// RecordingToStart the session is one whose recording is still to start.
func (s *SQLiteStore) CreateSession(id string, startedAt time.Time, opts ...CreateOption) error {
	return s.createSession(id, startedAt, false, opts)
}

// CreateTestSession is CreateSession for a test session: one an acceptance
// step records the room in, reads and deletes (POST /api/resume with
// test_session). Its words never leave the unit: no summary reads them
// (CanonicalizeForSummaryAt), no refinement or Drive sync claims it
// (ClaimRefinement, ClaimSync), no Envoy event is queued for it
// (EnqueueEnvoyLifecycleEvent), no merge takes it, and every pass that lists
// sessions for that work leaves it out.
func (s *SQLiteStore) CreateTestSession(id string, startedAt time.Time, opts ...CreateOption) error {
	return s.createSession(id, startedAt, true, opts)
}

// CreateOption is something more a session's creation says
// (CreateSession, CreateTestSession).
type CreateOption int

// RecordingToStart creates the session as one whose recording is still to
// start (recording_started 0), as the session manager's start does
// (session.Manager.startSession), which creates the session before it starts
// the recording. RecordingStarted, or the session's end (RecordSessionClose,
// EndSession), records that it started. A start whose recording failed, and
// whose discard the store refused, leaves such a row active: the next start
// discards it whatever files are on disk (RecoverStaleSessions), since its
// recording never started, so it is no meeting and no join is bound to it.
// Without the option the session is one whose recording started, as is
// every row written before the column was kept.
const RecordingToStart CreateOption = 1

// RecordingStarted records that the recording of session id, created with
// RecordingToStart, has started: the next start, if the app stops inside
// it, ends it as a meeting (RecoverStaleSessions).
func (s *SQLiteStore) RecordingStarted(id string) error {
	if _, err := s.db.Exec(`UPDATE sessions SET recording_started = 1 WHERE id = ?`, id); err != nil {
		return fmt.Errorf("record that the recording of session %s started: %w", id, err)
	}
	return nil
}

// ErrTestSession refuses work that would take a test session's words off the
// unit: a summary, a refinement, a Drive sync, an Envoy event or a merge
// (CreateTestSession).
var ErrTestSession = errors.New("it is a test session, whose words never leave the unit")

// TestSession reports whether session id is a test session
// (CreateTestSession); sql.ErrNoRows for an unknown session.
func (s *SQLiteStore) TestSession(id string) (bool, error) {
	var test bool
	if err := s.db.QueryRow(`SELECT test_session FROM sessions WHERE id = ?`, id).Scan(&test); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, sql.ErrNoRows
		}
		return false, fmt.Errorf("read whether session %s is a test session: %w", id, err)
	}
	return test, nil
}

func (s *SQLiteStore) createSession(id string, startedAt time.Time, test bool, opts []CreateOption) error {
	if strings.TrimSpace(id) == "" {
		return errors.New("session id is required")
	}

	res, err := s.db.Exec(
		`INSERT INTO sessions(id, started_at, status, summary_status, envoy_publish_status, test_session, recording_started)
		 SELECT ?, ?, 'active', ?, ?, ?, ?
		 WHERE NOT EXISTS (SELECT 1 FROM deleted_session_files WHERE session_id = ?)
		 ON CONFLICT(id) DO NOTHING`,
		id,
		startedAt.UTC().Format(time.RFC3339Nano),
		SummaryPending,
		EnvoyPublishPending,
		test,
		!slices.Contains(opts, RecordingToStart),
		id,
	)
	if err != nil {
		return fmt.Errorf("create session %s: %w", id, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("create session %s: %w", id, err)
	}
	if rows == 0 {
		return fmt.Errorf("create session %s: %w", id, ErrSessionExists)
	}
	return nil
}

// RecordSessionClose records closedAt as the time an end of active session id
// closed its recording, before the end saves the recording and writes the
// session's end. An end that does not finish (a stop's deadline cuts it off)
// leaves the session active, and the next start ends it at this time
// (RecoverStaleSessions): its raw recording, whose last write would say when,
// may already be saved and gone. The same write records that the session's
// recording started (RecordingStarted): an end closes only a recording that
// did.
func (s *SQLiteStore) RecordSessionClose(id string, closedAt time.Time) error {
	if _, err := s.db.Exec(`UPDATE sessions SET closed_at = ?, recording_started = 1 WHERE id = ? AND status = 'active'`,
		closedAt.UTC().Format(time.RFC3339Nano), id); err != nil {
		return fmt.Errorf("record when session %s closed: %w", id, err)
	}
	return nil
}

// EndOption is something more a write that leaves a session's refinement
// pending says in that write's own statement: the end of a session
// (EndSession), a merge (MergeSessions), the recording kept for a session
// that ended without one (RecordKeptRecording) and the recordings restored
// for a person's Retry (RestoreAudioForRefinement).
type EndOption int

// OwesRefinement says the write owes the session a refinement it has not
// started: it left the session a recording, and this unit refines one
// (session.Manager.RefinesRecordings), which only the caller knows (the
// column refinement_status is pending by default also on a unit with no
// batch transcriber). The write marks it (refinement_resume seal_wait, as
// MarkRefinementSealWait does), so a process exit or a stop before the
// refinement's claim (ClaimRefinement), which alone clears the mark while
// the session is still refined, leaves it owed the next start's automatic
// retry: that start's recovery writes the retry in the mark's place
// (RecoverStaleRefinements). A discard clears it with the session
// (DiscardSession). It marks nothing for a test session, or with no
// recording. Without it the end, the merge and the kept recording leave the
// refinement pending with no retry owed, which is how the refinements of a
// unit that refines nothing read; the Retry's restore then leaves a
// refinement as it found it, but for a no_audio one, which becomes failed
// since its recording is back (RestoreAudioForRefinement).
const OwesRefinement EndOption = 1

// RefinementOwed is the option a write takes when owed says this unit
// refines the recording the write leaves the session: OwesRefinement, else
// none.
func RefinementOwed(owed bool) []EndOption {
	if !owed {
		return nil
	}
	return []EndOption{OwesRefinement}
}

// EndSession ends a session with its saved recording. A session that ends
// without one (it could not be saved, or none was made) can never be refined,
// so its refinement status becomes the terminal no_audio in the same write.
// queueEvent, unless "", is a lifecycle event the same transaction queues
// for the session (EnqueueEnvoyLifecycleEvent): the end and its event are
// saved together, so an event whose send the stop refuses stays queued for
// the next start's sweep. With OwesRefinement, the same write marks the
// refinement the end owes. The same write records that the session's
// recording started (RecordingStarted): an end comes only after it has.
func (s *SQLiteStore) EndSession(id string, endedAt time.Time, audioPath, queueEvent string, opts ...EndOption) error {
	owesRefinement := slices.Contains(opts, OwesRefinement)
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("end session %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(
		`UPDATE sessions SET ended_at = ?, status = 'ended', audio_path = ?, recording_started = 1,
			refinement_status = CASE WHEN ? = '' THEN ? ELSE refinement_status END,
			refinement_resume = CASE WHEN ? AND ? != '' AND test_session = 0 AND refinement_resume != ? THEN ? ELSE refinement_resume END
		 WHERE id = ? AND status != ?`,
		endedAt.UTC().Format(time.RFC3339Nano),
		audioPath,
		audioPath,
		RefinementNoAudio,
		owesRefinement, audioPath, refinementResumeAttempted, refinementResumeSealWait,
		id,
		SessionMerged,
	)
	if err != nil {
		return fmt.Errorf("end session %s: %w", id, err)
	}

	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("end session rows affected: %w", err)
	}
	if rows == 0 {
		var status, mergedInto string
		if err := tx.QueryRow(`SELECT status, merged_into FROM sessions WHERE id = ?`, id).Scan(&status, &mergedInto); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return sql.ErrNoRows
			}
			return fmt.Errorf("read session %s after end: %w", id, err)
		}
		if status == SessionMerged {
			return &sessionRefusal{action: "end", sessionID: id, reason: "it was already merged into " + mergedInto, sentinel: ErrSessionMerged}
		}
		return sql.ErrNoRows
	}
	if err := clearHeldResults(tx, id); err != nil {
		return err
	}
	if queueEvent != "" {
		if _, err := tx.Exec(queueLifecycleEvent, queueEvent, id); err != nil {
			return fmt.Errorf("queue %s event for session %s: %w", queueEvent, id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("end session %s: %w", id, err)
	}
	return nil
}

// DiscardSession retires session id: it keeps no meeting, and nothing refines
// it. The same write clears the mark of a refinement owed and not yet claimed
// (OwesRefinement, MarkRefinementSealWait), which nothing will run, and ends
// the hold of the session's held results (clearHeldResults), as an end's
// write does: nothing will say them now.
func (s *SQLiteStore) DiscardSession(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("discard session %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(`UPDATE sessions SET status = 'discarded',
			refinement_resume = CASE WHEN refinement_resume = ? THEN '' ELSE refinement_resume END
		WHERE id = ?`, refinementResumeSealWait, id)
	if err != nil {
		return fmt.Errorf("discard session %s: %w", id, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("discard session rows affected: %w", err)
	}
	if rows == 0 {
		return sql.ErrNoRows
	}
	if err := clearHeldResults(tx, id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("discard session %s: %w", id, err)
	}
	return nil
}

// clearHeldResults ends the hold of session sessionID's held results in tx,
// the write that ends or discards the session (EndSession, endStaleSession,
// DiscardSession): no voice will say them in it now. Every such write calls
// it, so whatever else an end must write about the held results goes here
// once and reaches every path.
func clearHeldResults(tx *sql.Tx, sessionID string) error {
	if _, err := tx.Exec(`UPDATE voice_record SET held = 0 WHERE session_id = ? AND held != 0`, sessionID); err != nil {
		return fmt.Errorf("clear the held results of session %s: %w", sessionID, err)
	}
	return nil
}

func (s *SQLiteStore) CountSegments(sessionID string) (int, error) {
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM segments WHERE session_id = ?`, sessionID).Scan(&count); err != nil {
		return 0, fmt.Errorf("count segments for session %s: %w", sessionID, err)
	}
	return count, nil
}

//nolint:gocritic // Store's established append API passes one immutable segment by value.
func (s *SQLiteStore) AppendSegment(sessionID string, seg transcribe.Segment) error {
	_, err := s.db.Exec(
		`INSERT INTO segments(session_id, speaker, text, start_time, end_time, timestamp) VALUES(?, ?, ?, ?, ?, ?)`,
		sessionID,
		seg.Speaker,
		strings.TrimSpace(seg.Text),
		seg.StartTime,
		seg.EndTime,
		seg.Timestamp.UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return fmt.Errorf("append segment for session %s: %w", sessionID, err)
	}
	return nil
}

// ErrMergeReplacementPending is the error MergeSessions returns, changing
// nothing, when a source session still owes Google Drive a replacement after
// a segment deletion: merged, it would leave the sync sweep before Drive lost
// the deleted words.
var ErrMergeReplacementPending = errors.New("a session to merge still has a deleted segment on Google Drive; merge it after its Drive files are replaced")

// ErrMergeSessionActive is returned without changing rows when a source is
// still recording. A recorder must finish before its session can be merged.
var ErrMergeSessionActive = errors.New("it is still recording; end it before merging")

// ErrMergeSourceUnavailable is returned without changing rows when a source
// is already merged into another session or was discarded.
var ErrMergeSourceUnavailable = errors.New("it can no longer be merged")

// ErrMergeSessionExists is returned without changing rows when the merged
// session's id is already taken, as when a merge is merged again with a
// session that started later and so keeps the same earliest start.
var ErrMergeSessionExists = errors.New("a session with that id already exists")

// ErrSessionMerged is returned without changing rows when a session to end
// was already merged into another.
var ErrSessionMerged = errors.New("it was already merged")

// sessionRefusal is a refusal to change one session. Its sentence names the
// session and the reason; errors.Is matches the sentinel it wraps.
type sessionRefusal struct {
	action    string
	sessionID string
	reason    string
	sentinel  error
}

func (e *sessionRefusal) Error() string {
	return fmt.Sprintf("cannot %s session %s: %s", e.action, e.sessionID, e.reason)
}

func (e *sessionRefusal) Unwrap() error { return e.sentinel }

// MergeSessions makes one ended session out of sourceIDs: it takes their
// lines and their recordings, and each source becomes merged into it. With
// any recording among them, the merged session's refinement is pending.
// With OwesRefinement, which the caller gives when this unit refines a
// recording (session.Manager.RefinesRecordings), the same write marks that
// refinement owed (refinement_resume seal_wait, as MarkRefinementSealWait
// does), so a process exit or a stop before the app claims it leaves it to
// the next start's automatic retry (RecoverStaleRefinements). Without it
// the merged refinement stays pending and owes nothing, as every refinement
// does on a unit that refines none.
func (s *SQLiteStore) MergeSessions(newID string, sourceIDs []string, startedAt, endedAt time.Time, opts ...EndOption) error {
	owesRefinement := slices.Contains(opts, OwesRefinement)
	if strings.TrimSpace(newID) == "" {
		return errors.New("new session id is required")
	}
	if len(sourceIDs) == 0 {
		return errors.New("at least one source session id is required")
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin merge tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if pending, err := deletedAudioPending(tx, newID); err != nil {
		return err
	} else if pending {
		return fmt.Errorf("merge into session %s: %w", newID, ErrSessionAudioPending)
	}

	placeholders, sourceArgs := placeholderList(sourceIDs)
	args := append([]any{newID}, sourceArgs...)

	var owing string
	err = tx.QueryRow(fmt.Sprintf(`SELECT id FROM sessions WHERE id IN (%s) AND NOT (%s) LIMIT 1`, placeholders, noOwedDriveReplacement), args[1:]...).Scan(&owing)
	switch {
	case err == nil:
		return fmt.Errorf("merge session %s: %w", owing, ErrMergeReplacementPending)
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("check sources for owed Drive replacements: %w", err)
	}
	var active string
	err = tx.QueryRow(
		fmt.Sprintf(`SELECT id FROM sessions WHERE id IN (%s) AND status = ? LIMIT 1`, placeholders),
		append(args[1:], SessionActive)...,
	).Scan(&active)
	switch {
	case err == nil:
		return &sessionRefusal{action: "merge", sessionID: active, reason: ErrMergeSessionActive.Error(), sentinel: ErrMergeSessionActive}
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("check sources for active session: %w", err)
	}
	// A test session never leaves the unit (CreateTestSession): a merge
	// would make it part of a session that is summarized and synced.
	var test string
	err = tx.QueryRow(
		fmt.Sprintf(`SELECT id FROM sessions WHERE id IN (%s) AND test_session = 1 LIMIT 1`, placeholders),
		args[1:]...,
	).Scan(&test)
	switch {
	case err == nil:
		return &sessionRefusal{action: "merge", sessionID: test, reason: ErrTestSession.Error(), sentinel: ErrMergeSourceUnavailable}
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("check sources for test session: %w", err)
	}
	var unavailable, unavailableStatus, mergedInto string
	err = tx.QueryRow(
		fmt.Sprintf(`SELECT id, status, merged_into FROM sessions WHERE id IN (%s) AND status IN (?, ?) LIMIT 1`, placeholders),
		append(args[1:], SessionMerged, SessionDiscarded)...,
	).Scan(&unavailable, &unavailableStatus, &mergedInto)
	switch {
	case err == nil:
		reason := "it was discarded"
		if unavailableStatus == SessionMerged {
			reason = "it was already merged into " + mergedInto
		}
		return &sessionRefusal{action: "merge", sessionID: unavailable, reason: reason, sentinel: ErrMergeSourceUnavailable}
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("check sources for unavailable session: %w", err)
	}
	var taken int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM sessions WHERE id = ?`, newID).Scan(&taken); err != nil {
		return fmt.Errorf("check merged session id %s: %w", newID, err)
	}
	if taken != 0 {
		return &sessionRefusal{action: "merge into", sessionID: newID, reason: ErrMergeSessionExists.Error(), sentinel: ErrMergeSessionExists}
	}

	_, err = tx.Exec(
		`INSERT INTO sessions(id, started_at, ended_at, status, summary_status, refinement_status) VALUES(?, ?, ?, 'ended', 'pending', 'no_audio')`,
		newID,
		startedAt.UTC().Format(time.RFC3339Nano),
		endedAt.UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return fmt.Errorf("create merged session: %w", err)
	}
	noAudioRows, err := tx.Query(
		fmt.Sprintf(`SELECT id FROM sessions WHERE id IN (%s) AND audio_path = '' AND audio_removed_at = ''`, placeholders),
		args[1:]...,
	)
	if err != nil {
		return fmt.Errorf("list sources without recordings: %w", err)
	}
	for noAudioRows.Next() {
		var sourceID string
		if err := noAudioRows.Scan(&sourceID); err != nil {
			_ = noAudioRows.Close()
			return fmt.Errorf("scan source without recording: %w", err)
		}
		if _, err := tx.Exec(`UPDATE segments
			SET untimed = 1,
				untimed_source_id = CASE WHEN untimed_source_id != '' THEN untimed_source_id ELSE ? END,
				transcript_revision = 0, recording_path = '', recording_sha256 = '', recording_ordinal = 0,
				first_word_ordinal = -1, last_word_ordinal = -1
			WHERE session_id = ?`, sourceID, sourceID); err != nil {
			_ = noAudioRows.Close()
			return fmt.Errorf("mark source segments untimed: %w", err)
		}
	}
	if err := errors.Join(noAudioRows.Err(), noAudioRows.Close()); err != nil {
		return fmt.Errorf("list sources without recordings: %w", err)
	}
	segQuery := fmt.Sprintf(
		`UPDATE segments SET source_session_id = CASE WHEN source_session_id = '' THEN session_id ELSE source_session_id END, session_id = ? WHERE session_id IN (%s)`,
		placeholders,
	)
	if _, err := tx.Exec(segQuery, args...); err != nil {
		return fmt.Errorf("move segments: %w", err)
	}

	audioQuery := fmt.Sprintf(
		`SELECT id, audio_path FROM sessions WHERE id IN (%s) AND audio_path != '' ORDER BY started_at ASC`,
		placeholders,
	)
	rows, err := tx.Query(audioQuery, args[1:]...)
	if err != nil {
		return fmt.Errorf("query audio paths: %w", err)
	}

	var audioPaths []string
	for rows.Next() {
		var sourceID, path string
		if err := rows.Scan(&sourceID, &path); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan audio paths: %w", err)
		}
		for _, recordingPath := range recording.Entries(path) {
			audioPaths = append(audioPaths, recordingPath)
			if _, err := tx.Exec(`INSERT OR REPLACE INTO recording_sources(merged_session_id, recording_path, source_session_id) VALUES(?, ?, ?)`, newID, recordingPath, sourceID); err != nil {
				_ = rows.Close()
				return fmt.Errorf("record merged recording source: %w", err)
			}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate audio paths: %w", err)
	}
	_ = rows.Close()
	removedRows, err := tx.Query(
		fmt.Sprintf(`SELECT id FROM sessions WHERE id IN (%s) AND audio_removed_at != ''`, placeholders),
		args[1:]...,
	)
	if err != nil {
		return fmt.Errorf("list sources with removed recordings: %w", err)
	}
	for removedRows.Next() {
		var sourceID string
		if err := removedRows.Scan(&sourceID); err != nil {
			_ = removedRows.Close()
			return fmt.Errorf("scan source with removed recording: %w", err)
		}
		paths, err := knownRecordingPaths(tx, sourceID)
		if err != nil {
			_ = removedRows.Close()
			return fmt.Errorf("list the recordings of source %s: %w", sourceID, err)
		}
		if len(paths) == 0 {
			paths = []string{sourceID + ".mp3"}
		}
		for _, recordingPath := range paths {
			if _, err := tx.Exec(`INSERT OR REPLACE INTO recording_sources(merged_session_id, recording_path, source_session_id) VALUES(?, ?, ?)`, newID, recordingPath, sourceID); err != nil {
				_ = removedRows.Close()
				return fmt.Errorf("record removed recording source: %w", err)
			}
		}
	}
	if err := errors.Join(removedRows.Err(), removedRows.Close()); err != nil {
		return fmt.Errorf("list sources with removed recordings: %w", err)
	}
	var audioRemovedAt string
	if err := tx.QueryRow(
		fmt.Sprintf(`SELECT COALESCE(MAX(audio_removed_at), '') FROM sessions WHERE id IN (%s)`, placeholders),
		args[1:]...,
	).Scan(&audioRemovedAt); err != nil {
		return fmt.Errorf("read source audio removal: %w", err)
	}
	if audioRemovedAt != "" {
		if _, err := tx.Exec(`UPDATE sessions SET audio_removed_at = ? WHERE id = ?`, audioRemovedAt, newID); err != nil {
			return fmt.Errorf("record removed source audio: %w", err)
		}
	}

	if len(audioPaths) > 0 {
		// With OwesRefinement the same write marks the refinement it
		// makes pending (as MarkRefinementSealWait does): the app claims
		// that refinement after this transaction commits
		// (cmd/ghost-wispr, onSessionMerged), and a mark written after
		// this write would leave a window in which a process exit or a
		// stop finds the refinement pending, not running and not marked,
		// which no start runs and the page offers no Retry for. The
		// merged session is never a test session (the merge refuses one
		// as a source) and its row is the one this transaction inserted,
		// so it bears no automatic retry this could replace. Without the
		// option nothing on this unit refines the merged recording, so
		// the refinement is owed nothing and the mark stays empty.
		resume := ""
		if owesRefinement {
			resume = refinementResumeSealWait
		}
		_, err = tx.Exec(`UPDATE sessions SET audio_path = ?, refinement_status = 'pending', refinement_resume = ? WHERE id = ?`,
			strings.Join(audioPaths, ","), resume, newID)
		if err != nil {
			return fmt.Errorf("set merged audio paths: %w", err)
		}
	}

	// The merged session now has the sources' recordings: one session names
	// each file, so removing the merged session's audio leaves no source
	// naming a file that is gone.
	markQuery := fmt.Sprintf(
		`UPDATE sessions
		 SET status = 'merged', merged_into = ?, audio_path = '', deletion_generation = deletion_generation + 1
		 WHERE id IN (%s)`,
		placeholders,
	)
	if _, err := tx.Exec(markQuery, args...); err != nil {
		return fmt.Errorf("mark sources merged: %w", err)
	}

	// A refused cut follows its segment's recording into the merged session,
	// where its words now are: the sources' refined words go with a later
	// "Delete text" there, so a warning keyed to a source would go with them.
	moveQuery := fmt.Sprintf(`UPDATE OR REPLACE refused_cuts SET session_id = ? WHERE session_id IN (%s)`, placeholders)
	if _, err := tx.Exec(moveQuery, args...); err != nil {
		return fmt.Errorf("move refused cuts to the merged session: %w", err)
	}

	return tx.Commit()
}

func (s *SQLiteStore) GetSessionsByDate(date string, includeDiscarded bool) ([]Session, error) {
	query := `SELECT id, title, started_at, ended_at, status, summary, summary_model, summary_version, summary_status, summary_preset, speaker_names, refined_transcript, refinement_status, refinement_model, refined_revision, audio_path, sync_status, envoy_publish_status, sync_state, retry_count, last_sync_attempt, error_message, gdrive_folder_id, merged_into, canonical_transcript, transcript_source, audio_removed_at, restored_at, summary_error, drive_replace_pending, test_session
		 FROM sessions
		 WHERE substr(started_at, 1, 10) = ?`
	if !includeDiscarded {
		query += ` AND status NOT IN ('discarded', 'merged')`
	}
	query += ` ORDER BY started_at DESC`

	rows, err := s.db.Query(query, date)
	if err != nil {
		return nil, fmt.Errorf("query sessions by date %s: %w", date, err)
	}
	defer func() { _ = rows.Close() }()

	return scanSessions(rows)
}

func (s *SQLiteStore) GetDates() ([]string, error) {
	rows, err := s.db.Query(
		`SELECT DISTINCT substr(started_at, 1, 10) AS date FROM sessions WHERE status != 'discarded' ORDER BY date DESC`,
	)
	if err != nil {
		return nil, fmt.Errorf("query dates: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var dates []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, fmt.Errorf("scan date: %w", err)
		}
		dates = append(dates, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate dates rows: %w", err)
	}

	return dates, nil
}

// GetSessionsWithEmptyTitles returns sessions where the title is empty or NULL.
func (s *SQLiteStore) GetSessionsWithEmptyTitles() ([]Session, error) {
	rows, err := s.db.Query(
		`SELECT id, title, started_at, ended_at, status, summary, summary_model, summary_version, summary_status, summary_preset, speaker_names, refined_transcript, refinement_status, refinement_model, refined_revision, audio_path, sync_status, envoy_publish_status, sync_state, retry_count, last_sync_attempt, error_message, gdrive_folder_id, merged_into, canonical_transcript, transcript_source, audio_removed_at, restored_at, summary_error, drive_replace_pending, test_session
		 FROM sessions WHERE (title = '' OR title IS NULL) AND status NOT IN ('discarded', 'merged') ORDER BY started_at DESC`,
	)
	if err != nil {
		return nil, fmt.Errorf("query sessions with empty titles: %w", err)
	}
	defer func() { _ = rows.Close() }()

	return scanSessions(rows)
}

// migrateEraseDirectories creates erase_directories keyed on the directory
// and its file system, and rebuilds, keeping its rows, one an earlier build
// keyed on the directory alone. That build recorded a directory as the
// caller named it, so a relative one (a relative audio_dir) is made absolute
// from the working directory, which the service fixes; RecordEraseDirectory
// now records only absolute paths. Every erase_directories table has the
// device column: none was published without it (no release holds the table
// at all, and main does not have it), so no ALTER adds it.
func migrateEraseDirectories(db *sql.DB) error {
	var keyColumns int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('erase_directories') WHERE pk > 0`).Scan(&keyColumns); err != nil {
		return fmt.Errorf("read the erase_directories key: %w", err)
	}
	if keyColumns == 2 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin keying erase_directories on the file system: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	type eraseDirectory struct {
		path   string
		device int64
	}
	var earlier []eraseDirectory
	if keyColumns == 1 {
		rows, err := tx.Query(`SELECT path, device FROM erase_directories`)
		if err != nil {
			return fmt.Errorf("read the earlier erase directories: %w", err)
		}
		for rows.Next() {
			var dir eraseDirectory
			if err := rows.Scan(&dir.path, &dir.device); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan an earlier erase directory: %w", err)
			}
			if dir.path, err = filepath.Abs(dir.path); err != nil {
				_ = rows.Close()
				return fmt.Errorf("make an earlier erase directory absolute: %w", err)
			}
			earlier = append(earlier, dir)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("read the earlier erase directories: %w", err)
		}
		if _, err := tx.Exec(`DROP TABLE erase_directories`); err != nil {
			return fmt.Errorf("drop the earlier erase directories: %w", err)
		}
	}
	if _, err := tx.Exec(`CREATE TABLE erase_directories (path TEXT NOT NULL, device INTEGER NOT NULL, PRIMARY KEY (path, device))`); err != nil {
		return fmt.Errorf("create erase_directories table: %w", err)
	}
	for _, dir := range earlier {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO erase_directories(path, device) VALUES(?, ?)`, dir.path, dir.device); err != nil {
			return fmt.Errorf("keep the earlier erase directory %s: %w", dir.path, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit keying erase_directories on the file system: %w", err)
	}
	return nil
}

// querier is what reading a session needs: the database, or a transaction.
type querier interface {
	QueryRow(query string, args ...any) *sql.Row
	Query(query string, args ...any) (*sql.Rows, error)
}

func (s *SQLiteStore) GetSession(id string) (Session, error) {
	return getSession(s.db, id)
}

// HasSession reports whether the database has session id.
func (s *SQLiteStore) HasSession(id string) (bool, error) {
	var exists bool
	if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM sessions WHERE id = ?)`, id).Scan(&exists); err != nil {
		return false, fmt.Errorf("check whether session %s exists: %w", id, err)
	}
	return exists, nil
}

// FirstSessionNotEndedBy is the recorder session a join made at at listens
// to: the oldest started that is not a test session, is recording or has
// ended, and had not ended by at, so it is still recording or ended after
// it; ok is false when there is none. A join that waits for a meeting binds
// by it, so a meeting that began and ended between two rounds is still the
// one it listens to. A discarded or merged session is none to listen to: it
// keeps no lines of its own, so a join bound to it would read a range that
// answers with nothing.
//
// It goes by the end and not the start: started_at is dated back by the
// recorder's preroll (session.Manager.recordingStart), so a session claimed
// after at can have started before it. A join made during an end does not
// listen to the session that ends, whose ended_at precedes it.
//
// started_at and ended_at hold RFC3339Nano, which leaves a time's trailing
// zeros out, so two times in one second do not sort in time order as text
// ("...:05Z" follows "...:05.9Z"). The text order is the time order down to
// the second, which is all the query uses: it cuts ended_at at the second
// before at, and the times themselves pick, of the rows left, the oldest
// start of a session that ended after at.
//
// An active row is a meeting to listen to only when it is live, the session
// recording now (session.Manager.MeetingPhase), and its recording had not
// closed by at (closed_at empty or after it, compared as times): an active
// row that is not live is one the app stopped inside or whose start failed,
// which the next start retires, and one whose recording closed before the
// join is ending, so the join listens to the next.
func (s *SQLiteStore) FirstSessionNotEndedBy(at time.Time, live string) (Session, bool, error) {
	id, err := s.firstSessionIDNotEndedBy(at, live)
	if err != nil || id == "" {
		return Session{}, false, err
	}
	session, err := getSession(s.db, id)
	if err != nil {
		return Session{}, false, err
	}
	return session, true, nil
}

// firstSessionIDNotEndedBy is the id FirstSessionNotEndedBy names, "" for
// none. It is its own call so that the rows, and the one connection the
// store holds open, are given back before the session is read.
func (s *SQLiteStore) firstSessionIDNotEndedBy(at time.Time, live string) (string, error) {
	cutoff := at.UTC().Truncate(time.Second).Add(-time.Second).Format(time.RFC3339)
	// ended_at > ? cuts at the second before at, and no tighter: comparing
	// the stored text against at itself is wrong, not merely rough.
	// RFC3339Nano leaves a time's trailing zeros out, so "...:05Z" sorts
	// AFTER "...:05.9Z", and the cut would drop an end that followed at, or
	// keep one that came before it, with nothing to say so. The rows below
	// are compared as times.
	//
	// The status list is the states a joined agent may be bound to, named
	// rather than excluded: a state added later is no meeting to listen to
	// until someone decides that it is. A merged session keeps no lines of
	// its own, and a discarded one is gone, so a join bound to either would
	// read a range that answers with nothing. The switch below guards this
	// list: it names the same two states, and a row in any other, which
	// only an edit of this list alone can let in, is an error, not a
	// meeting.
	rows, err := s.db.Query(`SELECT id, started_at, ended_at, status, COALESCE(closed_at, '') FROM sessions
		 WHERE (ended_at IS NULL OR ended_at > ?) AND test_session = 0 AND status IN (?, ?)`,
		cutoff, SessionActive, SessionEnded)
	if err != nil {
		return "", fmt.Errorf("find the first session not ended by %s: %w", cutoff, err)
	}
	defer func() { _ = rows.Close() }()
	var firstID string
	var firstAt time.Time
	for rows.Next() {
		var id, startedAt, status, closedAt string
		var endedAt sql.NullString
		if err := rows.Scan(&id, &startedAt, &endedAt, &status, &closedAt); err != nil {
			return "", fmt.Errorf("find the first session not ended by %s: %w", cutoff, err)
		}
		started, err := time.Parse(time.RFC3339Nano, startedAt)
		if err != nil {
			return "", fmt.Errorf("parse session %s started_at: %w", id, err)
		}
		if endedAt.Valid {
			ended, err := time.Parse(time.RFC3339Nano, endedAt.String)
			if err != nil {
				return "", fmt.Errorf("parse session %s ended_at: %w", id, err)
			}
			if !ended.After(at) {
				continue
			}
		}
		switch status {
		case SessionActive:
			if id != live {
				continue
			}
			if closedAt != "" {
				closed, err := time.Parse(time.RFC3339Nano, closedAt)
				if err != nil {
					return "", fmt.Errorf("parse session %s closed_at: %w", id, err)
				}
				if !closed.After(at) {
					continue
				}
			}
		case SessionEnded:
		default:
			return "", fmt.Errorf("find the first session not ended by %s: session %s is %q, which the query does not select", cutoff, id, status)
		}
		if firstID == "" || started.Before(firstAt) {
			firstID, firstAt = id, started
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("find the first session not ended by %s: %w", cutoff, err)
	}
	return firstID, nil
}

func getSession(q querier, id string) (Session, error) {
	row := q.QueryRow(
		`SELECT id, title, started_at, ended_at, status, summary, summary_model, summary_version, summary_status, summary_preset, speaker_names, refined_transcript, refinement_status, refinement_model, refined_revision, audio_path, sync_status, envoy_publish_status, sync_state, retry_count, last_sync_attempt, error_message, gdrive_folder_id, merged_into, canonical_transcript, transcript_source, audio_removed_at, restored_at, summary_error, drive_replace_pending, test_session FROM sessions WHERE id = ?`,
		id,
	)

	var sess Session
	var startedAt string
	var endedAt sql.NullString
	var lastSyncAttempt sql.NullString
	if err := row.Scan(&sess.ID, &sess.Title, &startedAt, &endedAt, &sess.Status, &sess.Summary, &sess.SummaryModel, &sess.SummaryVersion, &sess.SummaryStatus, &sess.SummaryPreset, &sess.SpeakerNames, &sess.RefinedTranscript, &sess.RefinementStatus, &sess.RefinementModel, &sess.RefinedRevision, &sess.AudioPath, &sess.SyncStatus, &sess.EnvoyPublishStatus, &sess.SyncState, &sess.RetryCount, &lastSyncAttempt, &sess.ErrorMessage, &sess.GDriveFolderID, &sess.MergedInto, &sess.CanonicalTranscript, &sess.TranscriptSource, &sess.AudioRemovedAt, &sess.RestoredAt, &sess.SummaryError, &sess.DriveReplacePending, &sess.TestSession); err != nil {
		return Session{}, fmt.Errorf("query session %s: %w", id, err)
	}

	parsedStart, err := time.Parse(time.RFC3339Nano, startedAt)
	if err != nil {
		return Session{}, fmt.Errorf("parse session %s started_at: %w", id, err)
	}
	sess.StartedAt = parsedStart

	if endedAt.Valid {
		parsedEnd, err := time.Parse(time.RFC3339Nano, endedAt.String)
		if err != nil {
			return Session{}, fmt.Errorf("parse session %s ended_at: %w", id, err)
		}
		sess.EndedAt = &parsedEnd
	}

	if lastSyncAttempt.Valid {
		parsedAttempt, err := time.Parse(time.RFC3339Nano, lastSyncAttempt.String)
		if err != nil {
			return Session{}, fmt.Errorf("parse session %s last_sync_attempt: %w", id, err)
		}
		sess.LastSyncAttempt = &parsedAttempt
	}

	return sess, nil
}

// UpdateSummaryAtGeneration stores session id's summary, its status, preset,
// speaker names and the model its provider reported, and its title unless
// title is "", only while generation, the transcript generation the writer
// read with the text it summarized, is still the session's and the
// session's summary run started at it. Otherwise it stores nothing and
// returns sql.ErrNoRows.
//
// An empty summary never replaces the one the session has: its summary,
// preset, speaker names and model stay (a session with none keeps none). A
// completed summary clears the error of the attempt before. Starting a
// summary and recording one that failed are StartSummary and
// FailSummaryAtGeneration, which keep the last good summary.
//
// It records no summarized transcript revision (noSummarizedRevision): its
// writer read none with the text, so an empty summary stays owed
// (owedEmptySummary). A summarizer's summary is UpdateSummaryAtRead.
//
// A changed completed summary not started by StartSummary (a batch result)
// gets a new summary version when the session's current version may already
// have been sent to Envoy, so Envoy does not drop it as a duplicate delivery.
func (s *SQLiteStore) UpdateSummaryAtGeneration(sessionID, title, summary, status, preset, speakerNames, model string, generation int) error {
	return s.updateSummary(sessionID, title, summary, status, preset, speakerNames, model, SummaryRead{Generation: generation, Revision: noSummarizedRevision}, "")
}

// UpdateSummaryAtRead is UpdateSummaryAtGeneration at read.Generation for a
// summary a summarizer made of the text read with read
// (CanonicalizeForSummaryAt). It records read.Revision as the transcript
// revision summarized (summarized_revision): an empty summary, the title
// alone a summarizer gives a transcript too short to summarize, is that
// revision's summary, which no backlog makes again until a refinement
// replaces the text (owedEmptySummary). The revision is the one read with
// the text, not the session's at the write: a refinement published while the
// summarizer ran has text it never read.
//
// It never replaces a summary of a newer revision: when the session's
// summary is of a revision past read.Revision (a refinement published
// while this summarizer ran, and that refinement's own summary stored
// first), it stores nothing and returns sql.ErrNoRows, as for a changed
// generation.
func (s *SQLiteStore) UpdateSummaryAtRead(sessionID, title, summary, status, preset, speakerNames, model string, read SummaryRead) error {
	return s.updateSummary(sessionID, title, summary, status, preset, speakerNames, model, read, ` AND summarized_revision <= ?`, read.Revision)
}

// CompleteWithoutSummarizerAtGeneration completes session id's summary with
// no text, as an app with no summarizer does (StartEmptySummary), at
// generation as UpdateSummaryAtGeneration stores one: the session keeps its
// summary, and still owes one (owedEmptySummary), which the first backlog
// with a summarizer makes.
func (s *SQLiteStore) CompleteWithoutSummarizerAtGeneration(id string, generation int) error {
	return s.updateSummary(id, "", "", SummaryCompleted, "", "{}", "", SummaryRead{Generation: generation, Revision: noSummarizedRevision}, "")
}

// UpdateSummaryAtClaim is UpdateSummaryAtGeneration for a summary batch
// job's result: it stores it only while claim, the job's claim of the
// session's summary (StartBatchSummary), is still the session's summary
// attempt, at the generation the job read. A summary started since (the
// start's backlog after a restart, a Resummarize) is the session's: the
// result stores nothing and returns sql.ErrNoRows. A batch job submits no
// empty transcript, so it records no summarized transcript revision.
func (s *SQLiteStore) UpdateSummaryAtClaim(sessionID, title, summary, status, preset, speakerNames, model string, claim SummaryClaim) error {
	return s.updateSummary(sessionID, title, summary, status, preset, speakerNames, model, SummaryRead{Generation: claim.Generation, Revision: noSummarizedRevision}, ` AND summary_attempt = ?`, claim.Attempt)
}

// updateSummary is UpdateSummaryAtGeneration at read.Generation of a session
// that also meets the SQL condition extra ("" for none, else
// " AND <condition>"), with its arguments, recording read.Revision as the
// summarized transcript revision (summarized_revision).
func (s *SQLiteStore) updateSummary(sessionID, title, summary, status, preset, speakerNames, model string, read SummaryRead, extra string, extraArgs ...any) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin summary update for session %s: %w", sessionID, err)
	}
	defer func() { _ = tx.Rollback() }()

	current, err := getSession(tx, sessionID)
	if err != nil {
		return err
	}
	if current.Status == SessionMerged {
		return sql.ErrNoRows
	}
	bumpVersion := summaryVersionChanges(&current, title, summary, status, preset, speakerNames, model)
	args := append([]any{
		title, title,
		summary, preset,
		summary, speakerNames,
		summary, summary,
		summary, model, model,
		bumpVersion,
		bumpVersion, EnvoyPublishPending,
		status,
		status, SummaryCompleted,
		read.Revision,
		sessionID,
		read.Generation,
		SessionMerged,
	}, extraArgs...)
	res, err := tx.Exec(
		`UPDATE sessions
		 SET title = CASE WHEN ? != '' THEN ? ELSE title END,
		     summary_preset = CASE WHEN ? != '' THEN ? ELSE summary_preset END,
		     speaker_names = CASE WHEN ? != '' THEN ? ELSE speaker_names END,
		     summary = CASE WHEN ? != '' THEN ? ELSE summary END,
		     summary_model = CASE WHEN ? != '' AND ? != '' THEN ? ELSE summary_model END,
		     summary_version = CASE WHEN ? THEN summary_version + 1 ELSE summary_version END,
		     envoy_publish_status = CASE WHEN ? THEN ? ELSE envoy_publish_status END,
		     summary_status = ?,
		     summary_error = CASE WHEN ? = ? THEN '' ELSE summary_error END,
		     summarized_revision = ?
		 WHERE id = ? AND summary_generation = deletion_generation AND deletion_generation = ? AND status != ?`+extra,
		args...,
	)
	if err != nil {
		return fmt.Errorf("update summary for session %s: %w", sessionID, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update summary rows affected: %w", err)
	}
	if rows == 0 {
		return sql.ErrNoRows
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit summary update for session %s: %w", sessionID, err)
	}
	return nil
}

// DeletionGeneration returns the current transcript generation for sessionID.
func (s *SQLiteStore) DeletionGeneration(sessionID string) (int, error) {
	var generation int
	if err := s.db.QueryRow(`SELECT deletion_generation FROM sessions WHERE id = ?`, sessionID).Scan(&generation); err != nil {
		return 0, fmt.Errorf("read deletion generation for session %s: %w", sessionID, err)
	}
	return generation, nil
}

// GetSessionWithGeneration reads session id and its transcript generation in
// one transaction, so a writer that derives a summary from the session can
// store it only at the generation of the text it read
// (UpdateSummaryAtGeneration).
func (s *SQLiteStore) GetSessionWithGeneration(id string) (Session, int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return Session{}, 0, fmt.Errorf("begin read of session %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()
	sess, err := getSession(tx, id)
	if err != nil {
		return Session{}, 0, err
	}
	var generation int
	if err := tx.QueryRow(`SELECT deletion_generation FROM sessions WHERE id = ?`, id).Scan(&generation); err != nil {
		return Session{}, 0, fmt.Errorf("read deletion generation for session %s: %w", id, err)
	}
	return sess, generation, nil
}

func summaryVersionChanges(current *Session, title, summary, status, preset, speakerNames, model string) bool {
	if status != SummaryCompleted || current.SummaryStatus == SummaryRunning {
		return false
	}
	if current.SummaryStatus != SummaryCompleted && current.Summary == "" && current.EnvoyPublishStatus == EnvoyPublishPending {
		return false
	}
	if title != "" && title != current.Title {
		return true
	}
	// An empty summary keeps the summary the session has, and with it the
	// model that made it.
	if summary != "" && model != "" && model != current.SummaryModel {
		return true
	}
	return summary != "" && (summary != current.Summary || preset != current.SummaryPreset || speakerNames != current.SpeakerNames)
}

// StartSummary marks session id's summary running, and not yet published to
// Envoy. Its title and summary stay as they are until a new summary is
// stored (UpdateSummaryAtGeneration): a summary that fails, or never ends,
// takes nothing away. The session gets a new summary version when its
// current one may already have been sent to Envoy: it is or was completed,
// or Envoy publishing
// of it was attempted. Each start is a new summary attempt
// (summary_attempt), which it returns: a batch job's claim of an earlier one
// stores nothing (UpdateSummaryAtClaim, FailSummaryAtClaim), and the worker
// that started it releases it if it ends with nothing stored
// (ReleaseSummary).
func (s *SQLiteStore) StartSummary(id string) (attempt int, err error) {
	return s.startSummary(id, "")
}

// startSummary is StartSummary of a session that also meets the SQL
// condition extra ("" for none, else " AND <condition>"), and returns the
// summary attempt it started; sql.ErrNoRows when it started none.
func (s *SQLiteStore) startSummary(id, extra string) (int, error) {
	var attempt int
	err := s.db.QueryRow(`UPDATE sessions SET summary_status = ?, envoy_publish_status = ?, summary_generation = deletion_generation, summary_attempt = summary_attempt + 1, summary_version = CASE WHEN summary_status = ? OR summary != '' OR envoy_publish_status != ? THEN summary_version + 1 ELSE summary_version END WHERE id = ? AND status != ?`+extra+` RETURNING summary_attempt`,
		SummaryRunning, EnvoyPublishPending, SummaryCompleted, EnvoyPublishPending, id, SessionMerged).Scan(&attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, sql.ErrNoRows
	}
	if err != nil {
		return 0, fmt.Errorf("start summary of session %s: %w", id, err)
	}
	return attempt, nil
}

// StartEmptySummary marks session id's summary running for the current
// transcript generation, as StartSummary does, for an app with no summarizer:
// the summary it then completes (CompleteWithoutSummarizerAtGeneration) is
// empty, which keeps the session's summary as it is. So it neither moves the
// summary version nor queues the session for Envoy again, and a summary Envoy
// already has is not sent at a new version. It is a new summary attempt, as
// StartSummary's, which it returns.
func (s *SQLiteStore) StartEmptySummary(id string) (attempt int, err error) {
	err = s.db.QueryRow(`UPDATE sessions SET summary_status = ?, summary_generation = deletion_generation, summary_attempt = summary_attempt + 1 WHERE id = ? AND status != ? RETURNING summary_attempt`,
		SummaryRunning, id, SessionMerged).Scan(&attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, sql.ErrNoRows
	}
	if err != nil {
		return 0, fmt.Errorf("start empty summary of session %s: %w", id, err)
	}
	return attempt, nil
}

// StartEmptySummaryAtGeneration marks session id's empty summary running only
// while generation is still current and no completed summary owns it: one
// completed while summaries were off still owes one (owedEmptySummary), and
// is taken. A stale empty writer must leave a newer completion alone. It is a
// new summary attempt, as StartSummary's, which it returns.
func (s *SQLiteStore) StartEmptySummaryAtGeneration(id string, generation int) (attempt int, err error) {
	err = s.db.QueryRow(`UPDATE sessions
		SET summary_status = ?, summary_generation = deletion_generation, summary_attempt = summary_attempt + 1
		WHERE id = ? AND deletion_generation = ? AND (summary_status IN (?, ?, ?) OR (`+owedEmptySummary+`)) AND status != ?
		RETURNING summary_attempt`,
		SummaryRunning, id, generation, SummaryPending, SummaryFailed, SummaryRunning, SessionMerged).Scan(&attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, sql.ErrNoRows
	}
	if err != nil {
		return 0, fmt.Errorf("start empty summary of session %s at generation %d: %w", id, generation, err)
	}
	return attempt, nil
}

// ReleaseSummary puts session id's summary back to pending while summary
// attempt attempt is still its own and running, and reports whether it did.
// The worker that started the attempt calls it when it ends with neither a
// summary nor a failure stored (the store refused the write, or it
// panicked): a running summary is one a worker makes now, which no backfill
// takes (GetSessionsForBackfill), so without it the summary would wait for
// the next start. A summary or failure stored, or an attempt started since,
// is left as it is.
func (s *SQLiteStore) ReleaseSummary(id string, attempt int) (bool, error) {
	res, err := s.db.Exec(`UPDATE sessions SET summary_status = ? WHERE id = ? AND summary_status = ? AND summary_attempt = ?`,
		SummaryPending, id, SummaryRunning, attempt)
	if err != nil {
		return false, fmt.Errorf("release summary attempt %d of session %s: %w", attempt, id, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("release summary rows affected: %w", err)
	}
	return rows > 0, nil
}

// FailSummaryAtGeneration records that making session id's summary failed,
// and why (errMsg, in summary_error: error_message keeps the last sync's
// error), and returns the session as it then is, only while generation, the
// transcript generation the summary run read, is still the session's and the
// run started at it; otherwise it records nothing and returns sql.ErrNoRows.
// The session keeps its title and its last good summary (with its preset and
// speaker names), the ones Drive holds: a failed summary takes nothing away.
func (s *SQLiteStore) FailSummaryAtGeneration(id, errMsg string, generation int) (Session, error) {
	return s.failSummary(id, errMsg, generation, "")
}

// FailSummaryAtClaim is FailSummaryAtGeneration for a summary batch job: it
// records the failure only while claim, the job's claim of the session's
// summary (StartBatchSummary), is still the session's summary attempt. A
// summary started since is the session's: a failure of the job, or its
// giving up, leaves it as it is and returns sql.ErrNoRows.
func (s *SQLiteStore) FailSummaryAtClaim(id, errMsg string, claim SummaryClaim) (Session, error) {
	return s.failSummary(id, errMsg, claim.Generation, ` AND summary_attempt = ?`, claim.Attempt)
}

// failSummary is FailSummaryAtGeneration of a session that also meets the
// SQL condition extra ("" for none, else " AND <condition>"), with its
// arguments.
func (s *SQLiteStore) failSummary(id, errMsg string, generation int, extra string, extraArgs ...any) (Session, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return Session{}, fmt.Errorf("fail summary of session %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()
	args := append([]any{SummaryFailed, errMsg, id, generation, SessionMerged}, extraArgs...)
	res, err := tx.Exec(`UPDATE sessions SET summary_status = ?, summary_error = ? WHERE id = ? AND summary_generation = deletion_generation AND deletion_generation = ? AND status != ?`+extra, args...)
	if err != nil {
		return Session{}, fmt.Errorf("fail summary of session %s: %w", id, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return Session{}, fmt.Errorf("fail summary rows affected: %w", err)
	}
	if rows == 0 {
		return Session{}, sql.ErrNoRows
	}
	sess, err := getSession(tx, id)
	if err != nil {
		return Session{}, err
	}
	if err := tx.Commit(); err != nil {
		return Session{}, fmt.Errorf("fail summary of session %s: %w", id, err)
	}
	return sess, nil
}

// UpdateRefinementAtGeneration atomically stores a refinement and the model
// reported by its provider, only while generation, the transcript generation
// ClaimRefinement returned, is still the session's. A refinement of the
// recording from before a segment deletion is refused (sql.ErrNoRows), also
// once the deletion's own refinement has claimed the session.
func (s *SQLiteStore) UpdateRefinementAtGeneration(sessionID, transcript, status, model string, generation int) error {
	res, err := s.db.Exec(
		`UPDATE sessions
		 SET refined_transcript = ?, refinement_status = ?,
		     refinement_model = CASE WHEN ? != '' THEN ? ELSE refinement_model END
		 WHERE id = ? AND refinement_generation = deletion_generation AND deletion_generation = ? AND status != ?`,
		transcript,
		status,
		model, model,
		sessionID,
		generation,
		SessionMerged,
	)
	if err != nil {
		return fmt.Errorf("update refinement for session %s: %w", sessionID, err)
	}

	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update refinement rows affected: %w", err)
	}
	if rows == 0 {
		return sql.ErrNoRows
	}

	return nil
}

// FailRefinementUnlessCompleted records session sessionID's refinement
// failed, fenced by generation as UpdateRefinementAtGeneration is, unless the
// refinement is completed, and reports whether it wrote. It is the write of a
// failure seen outside any attempt at the refinement (cmd/ghost-wispr's
// merge hook, whose restore of a recording failed before its own attempt
// began): an attempt that completed the refinement at that generation
// meanwhile keeps its transcript. The condition is in the UPDATE, so no
// completed result can land between a read of the status and the write.
func (s *SQLiteStore) FailRefinementUnlessCompleted(sessionID string, generation int) (bool, error) {
	res, err := s.db.Exec(
		`UPDATE sessions
		 SET refined_transcript = '', refinement_status = ?
		 WHERE id = ? AND refinement_generation = deletion_generation AND deletion_generation = ? AND status != ? AND refinement_status != ?`,
		RefinementFailed,
		sessionID,
		generation,
		SessionMerged,
		RefinementCompleted,
	)
	if err != nil {
		return false, fmt.Errorf("record the refinement of session %s failed: %w", sessionID, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("record the refinement of session %s failed: rows affected: %w", sessionID, err)
	}
	return rows > 0, nil
}

// ClaimRefinement marks session id's refinement running, dropping any earlier
// refined transcript and its model, only while the session still names
// audioPath, the recording the refinement will read. Disk pressure changes
// the audio path before it removes a file (MarkAudioRemoved), so once GC has
// taken the recording this reports false and the refinement must not start;
// and GC takes nothing from a session whose refinement is running. It returns
// the transcript generation it claimed at, the one the refinement stores its
// result at (UpdateRefinementAtGeneration). A claim by anything but the
// start's automatic retry ends an owed or exhausted automatic retry, and the
// mark of a refinement owed and not yet claimed (OwesRefinement,
// MarkRefinementSealWait), in the claim's own statement: while the session
// is still refined no other write clears that mark, so a refinement is
// never pending, not running and unmarked between the two. A discard clears
// it with the session (DiscardSession), and the next start's recovery
// replaces it with the automatic retry it then owes
// (RecoverStaleRefinements). A claim that finds the recording gone changes
// nothing, the mark included: the next start decides by the row then
// (RecoverStaleRefinements). The automatic
// retry's own claim keeps it attempted, so a stop that cuts it off is seen at
// the next start (RecoverStaleRefinements).
// A test session's refinement is never claimed (CreateTestSession): its
// recording never goes to the batch transcriber.
func (s *SQLiteStore) ClaimRefinement(id, audioPath string) (generation int, claimed bool, err error) {
	err = s.db.QueryRow(
		`UPDATE sessions SET refined_transcript = '', refinement_status = ?, refinement_model = '', refinement_generation = deletion_generation,
			refinement_resume = CASE WHEN refinement_resume = ? THEN refinement_resume ELSE '' END
		WHERE id = ? AND audio_path = ? AND audio_path != '' AND status != ? AND test_session = 0 RETURNING refinement_generation`,
		RefinementRunning, refinementResumeAttempted, id, audioPath, SessionMerged,
	).Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("claim refinement of session %s: %w", id, err)
	}
	return generation, true, nil
}

func (s *SQLiteStore) GetRefinement(sessionID string) (string, string, error) {
	var transcript, status string
	if err := s.db.QueryRow(`SELECT refined_transcript, refinement_status FROM sessions WHERE id = ?`, sessionID).Scan(&transcript, &status); err != nil {
		return "", "", fmt.Errorf("query refinement for session %s: %w", sessionID, err)
	}

	return transcript, status, nil
}

// Canonicalize sets the canonical transcript and source for sessionID. It
// returns the transcript and deletion generation it read in the transaction
// that writes it. With the store's single connection, refined deletion cannot
// interleave, so this does not retry a deletion.
func (s *SQLiteStore) Canonicalize(sessionID string) (string, int, error) {
	transcript, _, read, err := s.canonicalize(sessionID, false, nil)
	return transcript, read.Generation, err
}

// SummaryRead is what a summary's writer read in the same transaction as the
// text it summarizes: the transcript generation (deletion_generation), which
// fences its write against a deletion, and revision (refined_revision), the
// one its summary is of (UpdateSummaryAtRead).
type SummaryRead struct {
	Generation, Revision int
}

// noSummarizedRevision is the summarized_revision of a summary whose writer
// read no transcript revision with its text: no summarizer's, or one made
// before the revision was kept. An empty such summary stays owed
// (owedEmptySummary).
const noSummarizedRevision = -1

// CanonicalizeForSummaryAt is Canonicalize, and also returns, read in the
// same transaction, the transcript a summary reads: each segment on a line of
// its own after its speaker's label (transcribe.Segment.SpeakerLine), so the
// model names a speaker by the id the session stores the name under, with
// the transcript generation and revision read with it, for a summarizer's
// write (UpdateSummaryAtRead). The canonical transcript, the one stored and
// the one search indexes, has no labels. A refinement published before
// refinements kept their words (refined_revision 0) left the live segments,
// which are not its text: such a session is summarized from its refined
// text, unlabelled. A test session's transcript is refused with
// ErrTestSession (CreateTestSession): every summary reads its text here, and
// so does the settings page's test of a preset, so no summarizer receives it.
func (s *SQLiteStore) CanonicalizeForSummaryAt(sessionID string) (canonical, labeled string, read SummaryRead, err error) {
	return s.canonicalize(sessionID, true, nil)
}

// canonicalize is Canonicalize, and with labels CanonicalizeForSummaryAt. It
// accepts beforeWrite for deterministic storage tests. It runs with the sole
// database connection held, so the hook must not use the store.
func (s *SQLiteStore) canonicalize(sessionID string, labels bool, beforeWrite func()) (canonical, labeled string, read SummaryRead, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", "", SummaryRead{}, fmt.Errorf("begin canonicalize %s: %w", sessionID, err)
	}

	var refinedTranscript, refinementStatus string
	var test bool
	if err := tx.QueryRow(`SELECT refined_transcript, refinement_status, deletion_generation, refined_revision, test_session FROM sessions WHERE id = ?`, sessionID).Scan(&refinedTranscript, &refinementStatus, &read.Generation, &read.Revision, &test); err != nil {
		_ = tx.Rollback()
		return "", "", SummaryRead{}, fmt.Errorf("query refinement for canonicalize %s: %w", sessionID, err)
	}
	if labels && test {
		_ = tx.Rollback()
		return "", "", SummaryRead{}, fmt.Errorf("read the transcript of session %s for a summary: %w", sessionID, ErrTestSession)
	}

	refined := refinementStatus == RefinementCompleted && strings.TrimSpace(refinedTranscript) != ""
	// The segments hold the canonical text's words: the live ones, or the
	// refinement's once it kept its words (refined_revision).
	labelSegments := labels && (!refined || read.Revision > 0)
	var segs []StoredSegment
	if !refined || labelSegments {
		segs, err = getSegments(tx, sessionID)
		if err != nil {
			_ = tx.Rollback()
			return "", "", SummaryRead{}, fmt.Errorf("get segments for canonicalize %s: %w", sessionID, err)
		}
	}
	var source string
	if refined {
		canonical = strings.TrimSpace(refinedTranscript)
		source = TranscriptSourceRefined
	} else {
		canonical = canonicalTranscript(segs)
		source = TranscriptSourceStreaming
	}
	switch {
	case labelSegments:
		labeled = speakerTranscript(segs)
	case labels:
		labeled = canonical
	}
	if beforeWrite != nil {
		beforeWrite()
	}

	if _, err := tx.Exec(`UPDATE sessions SET canonical_transcript = ?, transcript_source = ? WHERE id = ?`, canonical, source, sessionID); err != nil {
		_ = tx.Rollback()
		return "", "", SummaryRead{}, fmt.Errorf("update canonical transcript for session %s: %w", sessionID, err)
	}
	if err := tx.Commit(); err != nil {
		return "", "", SummaryRead{}, fmt.Errorf("commit canonical transcript for session %s: %w", sessionID, err)
	}
	return canonical, labeled, read, nil
}

// GetCanonicalTranscriptWithGeneration reads the canonical transcript and the
// deletion generation atomically, so asynchronous writers can fence updates
// against the exact text they consumed.
func (s *SQLiteStore) GetCanonicalTranscriptWithGeneration(sessionID string) (string, string, int, error) {
	var transcript, source string
	var generation int
	if err := s.db.QueryRow(`SELECT canonical_transcript, transcript_source, deletion_generation FROM sessions WHERE id = ?`, sessionID).Scan(&transcript, &source, &generation); err != nil {
		return "", "", 0, fmt.Errorf("query canonical transcript generation for session %s: %w", sessionID, err)
	}
	return transcript, source, generation, nil
}

func (s *SQLiteStore) UpdateTitle(sessionID, title string) error {
	res, err := s.db.Exec(`UPDATE sessions SET title = ? WHERE id = ?`, title, sessionID)
	if err != nil {
		return fmt.Errorf("update title for session %s: %w", sessionID, err)
	}

	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update title rows affected: %w", err)
	}
	if rows == 0 {
		return sql.ErrNoRows
	}

	return nil
}

// UpdateEnvoyPublishStatusAtVersion changes delivery state only while the
// session still has summaryVersion. A late completion of an earlier summary
// must not mark a newer summary as delivered.
func (s *SQLiteStore) UpdateEnvoyPublishStatusAtVersion(sessionID string, summaryVersion int, status string) (bool, error) {
	res, err := s.db.Exec(
		`UPDATE sessions SET envoy_publish_status = ? WHERE id = ? AND summary_version = ?`,
		status,
		sessionID,
		summaryVersion,
	)
	if err != nil {
		return false, fmt.Errorf("update envoy publish status for session %s: %w", sessionID, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("update envoy publish status rows affected: %w", err)
	}
	return rows > 0, nil
}

// EnvoyLifecycleEvent is one session event awaiting a publish the Envoy hub
// took. Its idempotency key is rebuilt from the immutable type and ID.
type EnvoyLifecycleEvent struct {
	Type      string
	SessionID string
}

// queueLifecycleEvent queues the lifecycle event (event type, session id) for
// the Envoy sweep, and nothing for a test session (CreateTestSession), which
// Envoy never hears of.
const queueLifecycleEvent = `INSERT OR IGNORE INTO envoy_lifecycle_events(event_type, session_id)
	SELECT ?, id FROM sessions WHERE id = ? AND test_session = 0`

// EnqueueEnvoyLifecycleEvent queues the lifecycle event eventType of session
// sessionID, and refuses a test session's with ErrTestSession. The test and
// the insert are one statement apart, and a session is a test session from
// its creation on, so a test session never gets a row.
func (s *SQLiteStore) EnqueueEnvoyLifecycleEvent(eventType, sessionID string) error {
	if test, err := s.TestSession(sessionID); err == nil && test {
		return fmt.Errorf("enqueue envoy lifecycle event %s for session %s: %w", eventType, sessionID, ErrTestSession)
	}
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO envoy_lifecycle_events(event_type, session_id) VALUES(?, ?)`, eventType, sessionID); err != nil {
		return fmt.Errorf("enqueue envoy lifecycle event %s for session %s: %w", eventType, sessionID, err)
	}
	return nil
}

func (s *SQLiteStore) PendingEnvoyLifecycleEvents() ([]EnvoyLifecycleEvent, error) {
	rows, err := s.db.Query(`SELECT event_type, session_id FROM envoy_lifecycle_events ORDER BY rowid ASC`)
	if err != nil {
		return nil, fmt.Errorf("query pending envoy lifecycle events: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var events []EnvoyLifecycleEvent
	for rows.Next() {
		var event EnvoyLifecycleEvent
		if err := rows.Scan(&event.Type, &event.SessionID); err != nil {
			return nil, fmt.Errorf("scan pending envoy lifecycle event: %w", err)
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending envoy lifecycle events: %w", err)
	}
	return events, nil
}

func (s *SQLiteStore) MarkEnvoyLifecycleEventDelivered(eventType, sessionID string) error {
	if _, err := s.db.Exec(
		`DELETE FROM envoy_lifecycle_events WHERE event_type = ? AND session_id = ?`,
		eventType,
		sessionID,
	); err != nil {
		return fmt.Errorf("mark envoy lifecycle event %s for session %s delivered: %w", eventType, sessionID, err)
	}
	return nil
}

func (s *SQLiteStore) ClaimSummaryRequest(sessionID, promptHash string) (bool, error) {
	res, err := s.db.Exec(
		`INSERT OR IGNORE INTO summary_requests(session_id, prompt_hash) VALUES(?, ?)`,
		sessionID,
		promptHash,
	)
	if err != nil {
		return false, fmt.Errorf("claim summary request for session %s: %w", sessionID, err)
	}

	rows, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("claim summary rows affected: %w", err)
	}

	return rows > 0, nil
}

func scanSessions(rows *sql.Rows) ([]Session, error) {
	sessions := make([]Session, 0, 16)
	for rows.Next() {
		var sess Session
		var startedAt string
		var endedAt sql.NullString
		var lastSyncAttempt sql.NullString
		if err := rows.Scan(&sess.ID, &sess.Title, &startedAt, &endedAt, &sess.Status, &sess.Summary, &sess.SummaryModel, &sess.SummaryVersion, &sess.SummaryStatus, &sess.SummaryPreset, &sess.SpeakerNames, &sess.RefinedTranscript, &sess.RefinementStatus, &sess.RefinementModel, &sess.RefinedRevision, &sess.AudioPath, &sess.SyncStatus, &sess.EnvoyPublishStatus, &sess.SyncState, &sess.RetryCount, &lastSyncAttempt, &sess.ErrorMessage, &sess.GDriveFolderID, &sess.MergedInto, &sess.CanonicalTranscript, &sess.TranscriptSource, &sess.AudioRemovedAt, &sess.RestoredAt, &sess.SummaryError, &sess.DriveReplacePending, &sess.TestSession); err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}

		parsedStart, err := time.Parse(time.RFC3339Nano, startedAt)
		if err != nil {
			return nil, fmt.Errorf("parse started_at: %w", err)
		}
		sess.StartedAt = parsedStart

		if endedAt.Valid {
			parsedEnd, err := time.Parse(time.RFC3339Nano, endedAt.String)
			if err != nil {
				return nil, fmt.Errorf("parse ended_at: %w", err)
			}
			sess.EndedAt = &parsedEnd
		}

		if lastSyncAttempt.Valid {
			parsedAttempt, err := time.Parse(time.RFC3339Nano, lastSyncAttempt.String)
			if err != nil {
				return nil, fmt.Errorf("parse last_sync_attempt: %w", err)
			}
			sess.LastSyncAttempt = &parsedAttempt
		}

		sessions = append(sessions, sess)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sessions rows: %w", err)
	}

	return sessions, nil
}

// The states of a session's automatic refinement retry (refinement_resume).
const (
	refinementResumePending   = "pending"   // the next start owes the refinement a stop cut off one automatic retry
	refinementResumeAttempted = "attempted" // that retry is claimed, and has not ended
	refinementResumeExhausted = "exhausted" // a stop cut that retry off too: only a person's Retry runs it now
	refinementResumeSealWait  = "seal_wait" // a refinement is owed and not yet claimed: the write that made it pending owes it (OwesRefinement, MergeSessions, RecordKeptRecording, RestoreAudioForRefinement), or RefineSession is about to run it (MarkRefinementSealWait)
)

// MarkRefinementSealWait records that session id's refinement is owed and
// not yet claimed: RefineSession writes it before anything that can fail,
// before its wait for the session's lines to be sealed for everything that
// counts them (session.Manager.SetSessionSealedHook). Every write that
// leaves a session's refinement pending with a recording writes it in its
// own statement instead, where the caller owes it (OwesRefinement): the end
// of a session (EndSession), a merge (MergeSessions), the recording kept
// for a session that ended without one (RecordKeptRecording) and the
// recordings restored for a person's Retry (RestoreAudioForRefinement).
// A process exit or a stop before the refinement's claim leaves the
// refinement unstarted; the next start owes it one automatic retry, as it
// owes one a stop cut off while it ran (RecoverStaleRefinements). Only the
// refinement's claim clears the
// mark (ClaimRefinement), in the claim's own statement, and a discard
// (DiscardSession); a claim that fails leaves it, so the refinement stays
// owed. The mark replaces an owed or exhausted automatic retry, as the claim
// a moment later does: the refinement runs now, the start cannot claim the
// owed retry while it waits, and a stop during the wait leaves one automatic
// retry owed. It never replaces the start's own retry (attempted): a stop
// during that retry's wait leaves it exhausted, as a stop during its run
// does.
func (s *SQLiteStore) MarkRefinementSealWait(id string) error {
	if _, err := s.db.Exec(`UPDATE sessions SET refinement_resume = ?
		WHERE id = ? AND refinement_resume != ? AND status != ? AND test_session = 0`,
		refinementResumeSealWait, id, refinementResumeAttempted, SessionMerged); err != nil {
		return fmt.Errorf("record that the refinement of session %s is owed: %w", id, err)
	}
	return nil
}

// RecoverStaleRefinements marks failed every refinement left running by an
// earlier run of the app, which stopped inside it: nothing is running when the
// app starts. Failed lets GC, which leaves a running refinement's session and
// audio alone, go on, and offers a Retry. So a stop during a meeting's
// refinement does not leave it failed until a person presses Retry, the store
// records that the start owes each such refinement one automatic retry
// (RefinementResumes, ClaimRefinementResume); an owed retry the start has not
// reached stays owed at the next. A refinement owed and not yet claimed,
// which the stop found waiting for its session's lines to be sealed or
// which never started, is cut off the same way, and is owed the same retry.
// The write that made such a refinement pending marked it in its own
// statement (OwesRefinement, MergeSessions, RecordKeptRecording,
// RestoreAudioForRefinement, MarkRefinementSealWait), so this reads the
// mark and not the row's state: a refinement that is merely pending, with
// no mark, is one no unit of this app owes, as on a unit with no batch
// transcriber, and is left as it is. A mark the row no longer bears out
// owes nothing, and stays as it is: a session merged into another or
// discarded is refined no more, and one whose recording GC took is
// no_audio, which keeps its own Retry. A refinement whose automatic retry
// was itself cut off, by a crash or
// a hang in it or by another stop, is owed no more: it is exhausted, so a
// refinement that crashes the process is not run again at every restart.
func (s *SQLiteStore) RecoverStaleRefinements() error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("recover stale refinements: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []struct {
		query string
		args  []any
	}{
		// An automatic retry that had not ended: a stop cut it off, while it
		// ran, or before it started, as when its restore of the recording
		// made the refinement pending and it then waited for the sealed
		// lines (RestoreAudioForRefinement, MarkRefinementSealWait), or GC
		// then took that recording again (no_audio, which keeps its Retry).
		{`UPDATE sessions SET refinement_status = CASE WHEN refinement_status IN (?, ?) THEN ? ELSE refinement_status END, refinement_resume = ?
			WHERE refinement_resume = ? AND refinement_status IN (?, ?, ?, ?)`,
			[]any{RefinementRunning, RefinementPending, RefinementFailed, refinementResumeExhausted, refinementResumeAttempted, RefinementRunning, RefinementFailed, RefinementPending, RefinementNoAudio}},
		// One that completed, before the stop recorded its end.
		{`UPDATE sessions SET refinement_resume = '' WHERE refinement_resume = ?`, []any{refinementResumeAttempted}},
		// Every other refinement the stop cut off, running or owed and not
		// yet claimed, is owed one, for its transcript as it is now. A mark
		// on a session merged, discarded, or whose recording is gone is not.
		{`UPDATE sessions SET refinement_status = ?, refinement_resume = ?, refinement_resume_generation = deletion_generation
			WHERE refinement_status = ? OR (refinement_resume = ? AND refinement_status != ? AND status NOT IN (?, ?))`,
			[]any{RefinementFailed, refinementResumePending, RefinementRunning, refinementResumeSealWait, RefinementNoAudio, SessionMerged, SessionDiscarded}},
	} {
		if _, err := tx.Exec(stmt.query, stmt.args...); err != nil {
			return fmt.Errorf("recover stale refinements: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("recover stale refinements: %w", err)
	}
	return nil
}

// RefinementsToRetry lists, oldest first, the sessions whose refinement
// failed and is owed no automatic retry: only a person's Retry refines them
// now. A refinement the start retries on its own (refinement_resume
// 'pending'), or whose automatic retry a stop cut off ('exhausted', which the
// start warns of with its own words), is not listed, and neither is a test
// session, nor one merged into another or discarded. The start reads it
// before anything can start a refinement, so that a warning that tells the
// person to press Retry outlives a restart: the warning is in memory, the
// failed refinement is in the store.
func (s *SQLiteStore) RefinementsToRetry() ([]string, error) {
	rows, err := s.db.Query(`SELECT id FROM sessions WHERE refinement_status = ? AND refinement_resume NOT IN (?, ?) AND test_session = 0 AND status NOT IN (?, ?) ORDER BY id`,
		RefinementFailed, refinementResumePending, refinementResumeExhausted, SessionMerged, SessionDiscarded)
	if err != nil {
		return nil, fmt.Errorf("list failed refinements to retry: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("list failed refinements to retry: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list failed refinements to retry: %w", err)
	}
	return ids, nil
}

// RefinementResumes returns, oldest first, the sessions whose refinement a
// stop cut off and the start owes one automatic retry (pending), and those
// whose automatic retry a stop cut off too (exhausted), which a person's Retry
// alone runs again.
func (s *SQLiteStore) RefinementResumes() (pending, exhausted []string, err error) {
	rows, err := s.db.Query(`SELECT id, refinement_resume FROM sessions WHERE refinement_resume IN (?, ?) AND status != ? ORDER BY id`,
		refinementResumePending, refinementResumeExhausted, SessionMerged)
	if err != nil {
		return nil, nil, fmt.Errorf("list refinement retries a stop owes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, resume string
		if err := rows.Scan(&id, &resume); err != nil {
			return nil, nil, fmt.Errorf("list refinement retries a stop owes: %w", err)
		}
		if resume == refinementResumePending {
			pending = append(pending, id)
		} else {
			exhausted = append(exhausted, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("list refinement retries a stop owes: %w", err)
	}
	return pending, exhausted, nil
}

// ClaimRefinementResume records that the start's automatic retry of session
// id's refinement begins, before it does, and reports whether it may: only
// once, and only while the refinement is still the one a stop cut off, failed,
// or no_audio once GC took its synced recording, which the Retry action
// restores. A deletion from the session since the start found it ends the
// retry, as the same deletion made while the refinement ran fails it. A
// session that cannot take its owed retry (a deletion since, a person's Retry
// ran it, or it was merged) owes it no more.
//
// A refusal because the refinement is pending or running is not such a
// session: the refinement is under way, or it is owed and nothing is running
// it. The record stays there, the one sign that a retry is owed. Dropping it
// would leave a pending refinement not running and not marked, which no
// start runs and the page offers no Retry for; a running one the next
// start's recovery owes a retry again anyway (RecoverStaleRefinements).
func (s *SQLiteStore) ClaimRefinementResume(id string) (bool, error) {
	res, err := s.db.Exec(`UPDATE sessions SET refinement_resume = ?
		WHERE id = ? AND refinement_resume = ? AND refinement_status IN (?, ?) AND deletion_generation = refinement_resume_generation AND status != ?`,
		refinementResumeAttempted, id, refinementResumePending, RefinementFailed, RefinementNoAudio, SessionMerged)
	if err != nil {
		return false, fmt.Errorf("claim the automatic refinement retry of session %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("claim the automatic refinement retry of session %s: %w", id, err)
	}
	if n == 1 {
		return true, nil
	}
	if _, err := s.db.Exec(`UPDATE sessions SET refinement_resume = '' WHERE id = ? AND refinement_resume = ? AND refinement_status NOT IN (?, ?)`,
		id, refinementResumePending, RefinementPending, RefinementRunning); err != nil {
		return false, fmt.Errorf("drop the automatic refinement retry of session %s: %w", id, err)
	}
	return false, nil
}

// FinishRefinementResume records that session id's automatic refinement retry
// ended, whatever its result: the session owes nothing more. It means that
// the attempt is over, not that the refinement is done, so it keeps the
// record while the refinement is pending or running, as a refused claim
// does (ClaimRefinementResume): a person's Retry can have made the
// refinement pending again under the retry (RestoreAudioForRefinement), and
// clearing the record then would leave it pending, not running and not
// marked, which no start runs and the page offers no Retry for. Kept, the
// next start makes that refinement failed, which the page offers a Retry
// for, and owes no further automatic retry (RecoverStaleRefinements).
func (s *SQLiteStore) FinishRefinementResume(id string) error {
	if _, err := s.db.Exec(`UPDATE sessions SET refinement_resume = '' WHERE id = ? AND refinement_resume = ? AND refinement_status NOT IN (?, ?)`,
		id, refinementResumeAttempted, RefinementPending, RefinementRunning); err != nil {
		return fmt.Errorf("finish the automatic refinement retry of session %s: %w", id, err)
	}
	return nil
}

// RecoverStaleSessions ends every session still marked active, which the app
// stopped inside (a power cut, a crash), and returns their ids. Each ends when
// its audio stopped, not now, which can be long after: the time an end of it
// closed its recording (RecordSessionClose), when an end got that far before
// the app stopped; else the last write of its raw recording in audioDir. That
// time is kept between the session's start and now, the restart, since a
// clock set back or ahead while it recorded can stamp it outside them. A
// session with neither ends now. Each ends with no saved recording, so it
// cannot be refined (no_audio) until the app saves its raw recording as its
// recording. A session whose recording never started (RecordingToStart,
// with no RecordingStarted since), and which has no line, is discarded
// instead, whatever files are on disk: its start failed and the store
// refused its discard then (session.Manager.startSession), so it is no
// meeting, and a file named for it is one that start found or left, which
// stays nobody's. queueEvent, unless "", is a lifecycle event each session's
// end queues in the same transaction (as EndSession does): a recovered end
// is never saved without its event, so a stop before the event is sent
// leaves it for the next start's sweep. It also
// decides every pending voice delivery unknown: no conversation survives a
// restart to decide it, so only the app's own start may call it, before its
// voice starts.
func (s *SQLiteStore) RecoverStaleSessions(audioDir, queueEvent string) ([]string, error) {
	now := time.Now().UTC()
	if _, err := s.db.Exec(`UPDATE voice_record SET status = ? WHERE kind = 'said' AND status = ?`,
		VoiceDeliveryUnknown, VoiceDeliveryPending); err != nil {
		return nil, fmt.Errorf("finalize orphaned voice deliveries: %w", err)
	}

	rows, err := s.db.Query(`SELECT id, started_at, closed_at, recording_started FROM sessions WHERE status = 'active'`)
	if err != nil {
		return nil, fmt.Errorf("query active sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	type staleSession struct {
		id               string
		startedAt        string
		closedAt         string
		recordingStarted bool
	}
	var stale []staleSession
	for rows.Next() {
		var sess staleSession
		if err := rows.Scan(&sess.id, &sess.startedAt, &sess.closedAt, &sess.recordingStarted); err != nil {
			return nil, fmt.Errorf("scan active session: %w", err)
		}
		stale = append(stale, sess)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active sessions: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("iterate active sessions: %w", err)
	}

	ids := make([]string, 0, len(stale))
	for _, sess := range stale {
		endedAt, known := now, false
		if closedAt, err := time.Parse(time.RFC3339Nano, sess.closedAt); err == nil {
			endedAt, known = closedAt.UTC(), true
		} else if lastAudio, ok := lastRawWrite(audioDir, sess.id); ok {
			endedAt, known = lastAudio, true
		}
		if known {
			if startedAt, err := time.Parse(time.RFC3339Nano, sess.startedAt); err == nil && endedAt.Before(startedAt) {
				endedAt = startedAt.UTC()
			}
			if endedAt.After(now) {
				endedAt = now
			}
		}
		// A session whose recording never started, or one with no close
		// time and no recording on disk, raw or saved, as a read of the
		// whole audio directory shows (hasRecordingFiles), left nothing of a
		// meeting behind: retired as discarded when it has no line either.
		orphan := !sess.recordingStarted || (!known && !hasRecordingFiles(audioDir, sess.id))
		if err := s.endStaleSession(sess.id, endedAt, queueEvent, orphan); err != nil {
			return nil, err
		}
		ids = append(ids, sess.id)
	}

	return ids, nil
}

// endStaleSession ends active session id at endedAt with no recording, and
// queues queueEvent for it, unless "", in the same transaction. An orphan, a
// session whose recording never started, or one with no close time and no
// recording on disk, with no segment counted in the same transaction, is
// retired as discarded instead: it is no meeting (the start of its recording
// failed, or the app stopped before it took a word). It is retired as an
// ended session is otherwise, with its held results cleared and its event
// queued.
func (s *SQLiteStore) endStaleSession(id string, endedAt time.Time, queueEvent string, orphan bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("end stale session %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(
		`UPDATE sessions SET ended_at = ?, refinement_status = ?,
			status = CASE WHEN ? AND NOT EXISTS (SELECT 1 FROM segments WHERE session_id = sessions.id) THEN ? ELSE ? END
		WHERE id = ? AND status = ?`,
		endedAt.Format(time.RFC3339Nano), RefinementNoAudio, orphan, SessionDiscarded, SessionEnded, id, SessionActive,
	)
	if err != nil {
		return fmt.Errorf("end stale session %s: %w", id, err)
	}
	if ended, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("end stale session %s: %w", id, err)
	} else if ended > 0 {
		if err := clearHeldResults(tx, id); err != nil {
			return err
		}
		if queueEvent != "" {
			if _, err := tx.Exec(queueLifecycleEvent, queueEvent, id); err != nil {
				return fmt.Errorf("queue %s event for stale session %s: %w", queueEvent, id, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("end stale session %s: %w", id, err)
	}
	return nil
}

// hasRecordingFiles reports whether audioDir may hold a file named for
// session sessionID's recording, raw or saved (sessionID.pcm, .mp3, .wav): a
// saved recording no session names yet is given to its session by the kept
// recordings pass, so its session is a meeting. It reports false only once it
// has read the whole directory and found none: a directory it cannot read
// (no permission, an I/O error) or that is not there can hold one, and a
// session discarded for a recording it could not see is one the kept
// recordings pass never gives it to.
//
// The limit: a recording drive that is not mounted reads as a directory that
// is not there only when audioDir is below the drive's mount point. When
// audioDir is the mount point itself, the unmounted drive leaves the empty
// directory under it, which reads whole and holds no file: a stale session
// with no close time then reads as having left no recording, and
// RecoverStaleSessions retires it as discarded when it has no line either.
func hasRecordingFiles(audioDir, sessionID string) bool {
	if strings.TrimSpace(audioDir) == "" {
		return false
	}
	entries, err := os.ReadDir(audioDir)
	if err != nil {
		slog.Warn("the audio directory could not be read, so the session is ended as a meeting, not discarded", "session_id", sessionID, "audio_dir", audioDir, "error", err)
		return true
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), sessionID+".") {
			return true
		}
	}
	return false
}

// lastRawWrite returns when session sessionID's raw recording in audioDir was
// last written, and false if it has none there.
func lastRawWrite(audioDir, sessionID string) (time.Time, bool) {
	if strings.TrimSpace(audioDir) == "" {
		return time.Time{}, false
	}
	info, err := os.Stat(recording.RawPath(audioDir, sessionID))
	if err != nil || !info.Mode().IsRegular() {
		return time.Time{}, false
	}
	return info.ModTime().UTC(), true
}

// owedEmptySummary is the SQL condition of a completed summary with no text
// that no summarizer made of the session's current transcript: one completed
// while summaries were off, or one made of text a refinement has replaced
// since the summarizer read it (summarized_revision, the revision read with
// the text). A summarizer's empty summary of the current text, too short to
// summarize, is that text's summary.
const owedEmptySummary = `summary_status = 'completed' AND (summary IS NULL OR summary = '') AND summarized_revision != refined_revision`

// backfillable is the SQL condition of a session whose summary a backfill
// makes: an ended session whose summary is pending, failed, or completed
// with no text that is still owed (owedEmptySummary). A running summary is
// being made now, by this run of the app (one the last run left running is
// pending again from the start, RecoverInterruptedSummaries), so a backfill
// leaves it to that run. A test session is never summarized
// (CreateTestSession).
const backfillable = `status = 'ended' AND test_session = 0
	AND (summary_status IN ('failed', 'pending') OR (` + owedEmptySummary + `))`

// GetSessionsForBackfill returns the sessions whose summary a backfill
// makes (backfillable), oldest first: the start's backlog, and POST
// /api/sessions/backfill and /api/sessions/batch-backfill.
func (s *SQLiteStore) GetSessionsForBackfill() ([]string, error) {
	rows, err := s.db.Query(`SELECT id FROM sessions WHERE ` + backfillable + ` ORDER BY started_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("query sessions for backfill: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan session id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sessions: %w", err)
	}
	return ids, nil
}

// RecoverInterruptedSummaries makes every summary an earlier run of the app
// left running (it stopped during it, so no run makes it now) pending again,
// and returns their sessions. The app calls it as it starts, before any
// summary, and its backlog then takes them (GetSessionsForBackfill); after
// it, a running summary is one this run makes now.
func (s *SQLiteStore) RecoverInterruptedSummaries() ([]string, error) {
	rows, err := s.db.Query(`UPDATE sessions SET summary_status = ? WHERE summary_status = ? AND test_session = 0 RETURNING id`, SummaryPending, SummaryRunning)
	if err != nil {
		return nil, fmt.Errorf("recover interrupted summaries: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan recovered summary: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("recover interrupted summaries: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close recovered summaries: %w", err)
	}
	return ids, nil
}

// StartBackfillSummary starts session id's summary as StartSummary does, for
// a backfill, only while a backfill makes it (backfillable); otherwise it
// starts nothing and returns sql.ErrNoRows: the summary is being made now,
// or was made since the backlog listed the session. A backlog starts each
// session through it, so two backlogs that list one session (the start's and
// POST /api/sessions/batch-backfill) make its summary once.
func (s *SQLiteStore) StartBackfillSummary(id string) (attempt int, err error) {
	return s.StartBatchSummary(id)
}

// StartBatchSummary is StartBackfillSummary for a summary batch job, and
// returns the summary attempt it started: the job's claim of the session's
// summary, which it keeps with the job (RecordSummaryBatch). The job's
// result or failure applies only while that is still the session's attempt
// (UpdateSummaryAtClaim, FailSummaryAtClaim): a summary started since, as by
// the start's backlog after a restart, is the session's.
func (s *SQLiteStore) StartBatchSummary(id string) (int, error) {
	return s.startSummary(id, ` AND `+backfillable)
}

// GetSessionsNeedingSync returns the sessions the sync sweep syncs now: the
// ended sessions waiting for a sync, every session that still owes Drive
// a replacement after a segment deletion and that no sync holds, whatever its
// status (ended, merged, or discarded: the consent to delete covers them all)
// once it is no longer recording, and every merged source whose own Drive
// folder still holds documents "Delete text" changed (DriveDocumentsOwed).
// An ordinary sync leaves a FAILED or REMOTE_DELETED session to a manual
// retry, and syncs no merged or discarded one; a replacement asks Drive
// whether a deleted folder is back each time, so a deletion never waits on a
// click. (A scheduled retry is read separately, by GetSessionsBySyncState,
// when due.)
func (s *SQLiteStore) GetSessionsNeedingSync() ([]string, error) {
	rows, err := s.db.Query(
		`SELECT id FROM sessions WHERE test_session = 0 AND ((status = 'ended' AND sync_state = ?)
		 OR (drive_replace_pending = 1 AND status != ? AND sync_state != ?)
		 OR (status = ? AND drive_documents_pending = 1 AND gdrive_folder_id != ''))`,
		SyncStatePending, SessionActive, SyncStateSyncing, SessionMerged,
	)
	if err != nil {
		return nil, fmt.Errorf("query sessions needing sync: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sessions: %w", err)
	}
	return ids, nil
}

// GetSessionsNeedingEnvoyPublish returns the ended sessions with a completed
// summary that Envoy has not had: neither published nor skipped (a summary
// with no text, which is not announced).
func (s *SQLiteStore) GetSessionsNeedingEnvoyPublish() ([]string, error) {
	rows, err := s.db.Query(
		`SELECT id FROM sessions WHERE status = 'ended' AND test_session = 0 AND summary_status = ? AND envoy_publish_status NOT IN (?, ?) ORDER BY started_at ASC`,
		SummaryCompleted,
		EnvoyPublishPublished,
		EnvoyPublishSkipped,
	)
	if err != nil {
		return nil, fmt.Errorf("query sessions needing envoy publish: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sessions: %w", err)
	}
	return ids, nil
}

func (s *SQLiteStore) GetSessionsBySyncState(syncState string) ([]Session, error) {
	rows, err := s.db.Query(
		`SELECT id, title, started_at, ended_at, status, summary, summary_model, summary_version, summary_status, summary_preset, speaker_names, refined_transcript, refinement_status, refinement_model, refined_revision, audio_path, sync_status, envoy_publish_status, sync_state, retry_count, last_sync_attempt, error_message, gdrive_folder_id, merged_into, canonical_transcript, transcript_source, audio_removed_at, restored_at, summary_error, drive_replace_pending, test_session
		 FROM sessions
		 WHERE status = 'ended' AND test_session = 0 AND sync_state = ?
		 ORDER BY started_at ASC`,
		syncState,
	)
	if err != nil {
		return nil, fmt.Errorf("query sessions by sync state %s: %w", syncState, err)
	}
	defer func() { _ = rows.Close() }()

	return scanSessions(rows)
}

// ageCutoff returns the time before which a session started (or was restored)
// is older than maxAgeDays days at now, and false when no session can be:
// with no limit (maxAgeDays <= 0), or a limit reaching back past year 1.
// Counting in days, not in a time.Duration (which overflows past 106,751
// days), keeps any limit from wrapping round into the future.
func ageCutoff(now time.Time, maxAgeDays int) (time.Time, bool) {
	daysSinceYear1 := (now.Unix() - time.Time{}.Unix()) / (24 * 60 * 60)
	if maxAgeDays <= 0 || int64(maxAgeDays) >= daysSinceYear1 {
		return time.Time{}, false
	}
	return now.AddDate(0, 0, -maxAgeDays), true
}

// GetGCEligibleSessions returns the sessions age-based GC deletes, oldest
// first: ended, with a completed summary, synced, with documents not marked
// unverified on Drive (documents_unverified), never one whose Drive folder is
// in the trash or gone (REMOTE_DELETED), and older than maxAgeDays days. A
// session's age runs from when it started or, if it was restored from Drive,
// from its restore, so the pass after a restore keeps it. maxAgeDays <= 0 is
// no age limit: it returns none.
func (s *SQLiteStore) GetGCEligibleSessions(maxAgeDays int) ([]string, error) {
	cutoff, ok := ageCutoff(time.Now().UTC(), maxAgeDays)
	if !ok {
		return nil, nil
	}
	at := cutoff.Format(time.RFC3339Nano)
	// restored_at is '' for a session recorded here, which is before any time.
	// A session whose documents are unverified on Drive is never deleted.
	rows, err := s.db.Query(
		`SELECT id FROM sessions WHERE summary_status = 'completed' AND started_at < ? AND restored_at < ? AND documents_unverified = 0 AND `+removableCondition+` ORDER BY started_at ASC`,
		at, at,
	)
	if err != nil {
		return nil, fmt.Errorf("query gc eligible sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sessions: %w", err)
	}
	return ids, nil
}

// SessionRecording is a session's saved recording: its audio path, which may
// name several files (a merged session), and whether disk pressure may remove
// it.
type SessionRecording struct {
	ID        string
	AudioPath string
	Removable bool
}

// removableCondition identifies a session whose recording GC may remove under
// disk pressure or with the session under the age policy (which also requires
// documents_unverified = 0): it ended, no refinement is reading the file, it
// owes Drive no replacement after a segment deletion and its folder is owed
// none (noOwedDriveReplacement: the replacement needs the row and the spliced
// recording), no segment deletion's splice of its recording is unfinished,
// its Drive folder is not in the trash or gone (REMOTE_DELETED: the device
// then holds its only lasting copy), and it is synced. A session whose
// documents are unverified on Drive (synced by an earlier version) has its
// audio on Drive: GC removes it once Drive answers that the session's folder
// is there. Any other sync state, a failure included, keeps the recording.
const removableCondition = `status = 'ended'` +
	` AND refinement_status != '` + RefinementRunning + `'` +
	` AND sync_state != '` + SyncStateRemoteDeleted + `'` +
	` AND sync_status = '` + SyncSynced + `'` +
	` AND ` + noOwedDriveReplacement +
	` AND NOT EXISTS (SELECT 1 FROM deleted_segments WHERE deleted_segments.session_id = sessions.id AND splice_complete = 0)`

// CountUnverifiedSessions returns how many sessions GC keeps until a sync
// verifies their documents on Drive (documents_unverified), for the status
// the app reports.
func (s *SQLiteStore) CountUnverifiedSessions() (int, error) {
	var n int
	// A REMOTE_DELETED session is never synced again, so it is not waiting
	// for a re-check.
	if err := s.db.QueryRow(`SELECT count(*) FROM sessions WHERE documents_unverified = 1 AND sync_state != ?`, SyncStateRemoteDeleted).Scan(&n); err != nil {
		return 0, fmt.Errorf("count unverified sessions: %w", err)
	}
	return n, nil
}

// CountUnitOnlySessions returns how many sessions are kept on this unit
// only: REMOTE_DELETED (their Drive folder is in the trash, gone, or cannot
// be read) with their audio still named here, for the status the app
// reports. No GC path deletes such a session or removes its audio.
func (s *SQLiteStore) CountUnitOnlySessions() (int, error) {
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM sessions WHERE sync_state = ? AND audio_path != ''`, SyncStateRemoteDeleted).Scan(&n); err != nil {
		return 0, fmt.Errorf("count sessions kept on this unit only: %w", err)
	}
	return n, nil
}

// Recordings lists, oldest first, every session that names audio, and whether
// disk pressure may remove its recording (see removableCondition).
func (s *SQLiteStore) Recordings() ([]SessionRecording, error) {
	rows, err := s.db.Query(`SELECT id, audio_path, (` + removableCondition + `) FROM sessions WHERE audio_path != '' ORDER BY started_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("query recordings: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var recordings []SessionRecording
	for rows.Next() {
		var rec SessionRecording
		if err := rows.Scan(&rec.ID, &rec.AudioPath, &rec.Removable); err != nil {
			return nil, fmt.Errorf("scan recording: %w", err)
		}
		recordings = append(recordings, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate recordings: %w", err)
	}
	return recordings, nil
}

// AudioRemoval is what MarkAudioRemoved changed in a session's row: its audio
// path before and after, and its marker and refinement status before, so
// RestoreAudio can put back the part whose files stayed on disk.
type AudioRemoval struct {
	ID               string
	Before, Left     string
	RemovedAtBefore  string
	RefinementBefore string
}

// MarkAudioRemoved records that disk pressure is about to remove part or all
// of session id's audio, before it removes any file, so the session never
// names a file GC has removed. The audio path becomes left, what will be left
// of before; the marker the UI shows is set to removedAt; and a pending or
// failed refinement becomes no_audio when no recording is left on disk
// (audioLeft false; left may still name a file GC could not see, on a disk not
// mounted for the moment). It does this only while the session's audio path is
// still before and disk pressure may still remove it (see removableCondition),
// so a refinement that started reading the file since GC listed it keeps it.
// It reports whether it did, and returns the row as it was, for RestoreAudio.
func (s *SQLiteStore) MarkAudioRemoved(id, before, left string, audioLeft bool, removedAt time.Time) (AudioRemoval, bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return AudioRemoval{}, false, fmt.Errorf("begin marking audio removed for session %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()

	removal := AudioRemoval{ID: id, Before: before, Left: left}
	err = tx.QueryRow(
		`SELECT audio_removed_at, refinement_status FROM sessions WHERE id = ? AND audio_path = ? AND `+removableCondition,
		id, before,
	).Scan(&removal.RemovedAtBefore, &removal.RefinementBefore)
	if errors.Is(err, sql.ErrNoRows) {
		return AudioRemoval{}, false, nil
	}
	if err != nil {
		return AudioRemoval{}, false, fmt.Errorf("read session %s to mark its audio removed: %w", id, err)
	}
	if _, err := tx.Exec(
		`UPDATE sessions SET audio_path = ?, audio_removed_at = ?,
			refinement_status = CASE WHEN ? AND refinement_status IN (?, ?) THEN ? ELSE refinement_status END
		 WHERE id = ?`,
		left, removedAt.UTC().Format(time.RFC3339Nano),
		!audioLeft, RefinementPending, RefinementFailed, RefinementNoAudio,
		id,
	); err != nil {
		return AudioRemoval{}, false, fmt.Errorf("mark audio removed for session %s: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return AudioRemoval{}, false, fmt.Errorf("commit marking audio removed for session %s: %w", id, err)
	}
	return removal, true, nil
}

// RestoreAudio puts back the part of removal whose files GC could not remove
// after all: the session's audio path becomes restored, what is still on disk
// of removal.Before. With all of it back, the marker and refinement status
// are as they were before the mark; with part of it, the marker stays and a
// refinement the mark moved to no_audio goes back. A sync may have finished
// since the mark and uploaded the row as marked, so the recordings put back
// may not be on Drive: a synced session goes back to pending sync, keeping its
// folder. GC marks only synced sessions, so the state before the mark cannot
// tell whether a sync ran since. It refuses a row whose audio path is no
// longer what the mark left.
func (s *SQLiteStore) RestoreAudio(removal *AudioRemoval, restored string) error {
	res, err := s.db.Exec(
		`UPDATE sessions SET audio_path = ?,
			audio_removed_at = CASE WHEN ? = ? THEN ? ELSE audio_removed_at END,
			refinement_status = CASE WHEN ? != '' AND refinement_status = ? THEN ? ELSE refinement_status END,
			sync_status = CASE WHEN sync_state = ? THEN ? ELSE sync_status END,
			sync_state = CASE WHEN sync_state = ? THEN ? ELSE sync_state END
		 WHERE id = ? AND audio_path = ? AND status = 'ended'`,
		restored,
		restored, removal.Before, removal.RemovedAtBefore,
		restored, RefinementNoAudio, removal.RefinementBefore,
		SyncStateSynced, SyncPending,
		SyncStateSynced, SyncStatePending,
		removal.ID, removal.Left,
	)
	if err != nil {
		return fmt.Errorf("restore audio of session %s: %w", removal.ID, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("restore audio rows affected: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("restore audio of session %s: its audio path is no longer %q", removal.ID, removal.Left)
	}
	return nil
}

// ErrDeleteReplacementPending is the error DeleteSession returns, deleting
// nothing, for a session or source that still owes Google Drive a replacement
// after a segment deletion, or whose Drive folder one still owes: with its row
// would go the replacement, its warning, or the folder the replacement must
// reach, and the Drive folder would keep the deleted words.
var ErrDeleteReplacementPending = errors.New("this session still has a deleted segment on Google Drive; delete it after its Drive files are replaced")

// ErrDeleteMergeActive is the error DeleteSession returns when the target is
// already part of a later merge, or a source it would recursively delete is
// active. The later merge or recorder would lose its source.
var ErrDeleteMergeActive = errors.New("this session is part of another merge or has an active merged source")

// GCSessionBlockError identifies the session that prevents an age GC deletion.
type GCSessionBlockError struct {
	BlockingSessionID       string
	BlockingSessionIsTarget bool
	Reason                  string
}

func (e *GCSessionBlockError) Error() string {
	role := "source"
	if e.BlockingSessionIsTarget {
		role = "target"
	}
	return fmt.Sprintf("%s session %s blocks age GC: %s", role, e.BlockingSessionID, e.Reason)
}

// noOwedDriveReplacement is the condition, on a sessions row, that it owes
// Google Drive no replacement and its folder is owed none. GC
// (removableCondition) and MergeSessions check it; DeleteSession applies it
// to its full merged-source set.
const noOwedDriveReplacement = `sessions.drive_replace_pending = 0 AND NOT EXISTS (
	SELECT 1 FROM drive_replacement_folders
	WHERE drive_replacement_folders.folder_session_id = sessions.id AND drive_replacement_folders.state = '` + DriveReplacementFolderOwed + `')`

// MarkRemoteDeleted records that synced session id's Drive folder, folderID,
// is in the trash or gone, as GC found before deleting it or removing its
// audio: the session becomes REMOTE_DELETED, keeping its folder, so no GC
// path deletes it (the device then holds its only lasting copy) and no sync
// uploads it again. It does this only while the session is still synced in
// that folder (a session restored from Drive is synced with no sync state),
// so a sync that started since is left as it is, and reports whether it did.
func (s *SQLiteStore) MarkRemoteDeleted(id, folderID, errorMessage string) (bool, error) {
	res, err := s.db.Exec(
		`UPDATE sessions SET sync_state = ?, sync_status = ?, error_message = ?
		 WHERE id = ? AND sync_status = ? AND gdrive_folder_id = ?`,
		SyncStateRemoteDeleted, syncStatusFromState(SyncStateRemoteDeleted), errorMessage,
		id, SyncSynced, folderID,
	)
	if err != nil {
		return false, fmt.Errorf("mark session %s remote deleted: %w", id, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("mark remote deleted rows affected: %w", err)
	}
	return rows == 1, nil
}

// ImportSession inserts a fully-formed session restored from a backup, its
// segments, and the file names of the recordings its Drive folder holds
// (restored_recordings), in a single transaction: a session is never
// imported without its recording names. The names are names, not
// provenance: a later merge or retry reads them to name the session's
// recordings, whose audio is not on this unit. The session keeps the time it
// started, but its age for the retention policy runs from now, its restore.
// Returns an error containing "already exists" if the session ID is already
// present, and ErrSessionAudioPending while a recorded delete of the id waits
// for the kept recordings pass.
func (s *SQLiteStore) ImportSession(sess *Session, segments []transcribe.Segment, recordingPaths []string) error {
	// Check for existing session first.
	var exists int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE id = ?`, sess.ID).Scan(&exists); err != nil {
		return fmt.Errorf("check existing session %s: %w", sess.ID, err)
	}
	if exists > 0 {
		return fmt.Errorf("session %s already exists", sess.ID)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin import tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if pending, err := deletedAudioPending(tx, sess.ID); err != nil {
		return err
	} else if pending {
		return fmt.Errorf("import session %s: %w", sess.ID, ErrSessionAudioPending)
	}

	endedAt := ""
	if sess.EndedAt != nil {
		endedAt = sess.EndedAt.UTC().Format(time.RFC3339Nano)
	}

	_, err = tx.Exec(
		`INSERT INTO sessions(id, title, started_at, ended_at, status, summary, summary_status, summary_preset, speaker_names, refined_transcript, refinement_status, audio_path, sync_status, envoy_publish_status, sync_state, retry_count, last_sync_attempt, error_message, gdrive_folder_id, canonical_transcript, transcript_source, audio_removed_at, restored_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sess.ID,
		sess.Title,
		sess.StartedAt.UTC().Format(time.RFC3339Nano),
		endedAt,
		sess.Status,
		sess.Summary,
		sess.SummaryStatus,
		sess.SummaryPreset,
		sess.SpeakerNames,
		sess.RefinedTranscript,
		sess.RefinementStatus,
		sess.AudioPath,
		sess.SyncStatus,
		sess.EnvoyPublishStatus,
		func() string {
			// A session restored synced, with no sync state given, is SYNCED.
			if sess.SyncState == "" && sess.SyncStatus == SyncSynced {
				return SyncStateSynced
			}
			return sess.SyncState
		}(),
		sess.RetryCount,
		func() any {
			if sess.LastSyncAttempt == nil {
				return nil
			}
			return sess.LastSyncAttempt.UTC().Format(time.RFC3339Nano)
		}(),
		sess.ErrorMessage,
		sess.GDriveFolderID,
		sess.CanonicalTranscript,
		sess.TranscriptSource,
		sess.AudioRemovedAt,
		time.Now().UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return fmt.Errorf("insert session %s: %w", sess.ID, err)
	}

	for i := range segments {
		_, err = tx.Exec(
			`INSERT INTO segments(session_id, speaker, text, start_time, end_time, timestamp) VALUES(?, ?, ?, ?, ?, ?)`,
			sess.ID,
			segments[i].Speaker,
			strings.TrimSpace(segments[i].Text),
			segments[i].StartTime,
			segments[i].EndTime,
			segments[i].Timestamp.UTC().Format(time.RFC3339Nano),
		)
		if err != nil {
			return fmt.Errorf("insert segment for session %s: %w", sess.ID, err)
		}
	}
	for _, path := range recordingPaths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO restored_recordings(session_id, recording_path) VALUES(?, ?)`, sess.ID, path); err != nil {
			return fmt.Errorf("record restored recording for session %s: %w", sess.ID, err)
		}
	}

	return tx.Commit()
}

// Ping checks if the database is accessible.
func (s *SQLiteStore) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

func (s *SQLiteStore) Search(query string, opts SearchOptions) ([]SearchResult, error) {
	matchQuery := buildFTS5MatchQuery(query)
	if matchQuery == "" {
		return []SearchResult{}, nil
	}

	// Build WHERE clause with optional filters
	whereConditions := []string{
		"sessions_fts MATCH ?",
		"sessions.status NOT IN ('discarded', 'merged')",
	}
	args := []any{matchQuery}

	// Add date_from filter if provided
	if opts.DateFrom != "" {
		whereConditions = append(whereConditions, "sessions.started_at >= ?")
		args = append(args, opts.DateFrom)
	}

	// Add date_to filter if provided
	if opts.DateTo != "" {
		whereConditions = append(whereConditions, "sessions.started_at <= ?")
		args = append(args, opts.DateTo)
	}

	// Add preset filter if provided
	if opts.Preset != "" {
		whereConditions = append(whereConditions, "sessions.summary_preset = ?")
		args = append(args, opts.Preset)
	}

	whereClause := strings.Join(whereConditions, " AND ")

	sqlQuery := fmt.Sprintf(`SELECT sessions.id,
	        sessions.title,
	        COALESCE(
	          NULLIF(snippet(sessions_fts, 2, '<mark>', '</mark>', ' … ', 24), ''),
	          NULLIF(snippet(sessions_fts, 1, '<mark>', '</mark>', ' … ', 24), ''),
	          sessions.title
	        ) AS snippet,
	        bm25(sessions_fts) AS rank
	 FROM sessions_fts
	 JOIN sessions ON sessions.rowid = sessions_fts.rowid
	 WHERE %s
	 ORDER BY rank ASC
	 LIMIT 50`, whereClause)

	rows, err := s.db.Query(sqlQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("search sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	results := make([]SearchResult, 0, 16)
	for rows.Next() {
		var result SearchResult
		if err := rows.Scan(&result.SessionID, &result.Title, &result.Snippet, &result.Rank); err != nil {
			return nil, fmt.Errorf("scan search result: %w", err)
		}
		results = append(results, result)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate search results: %w", err)
	}

	return results, nil
}

func buildFTS5MatchQuery(query string) string {
	return buildFTS5MatchQueryWithOperators(query, false)
}

func buildLiteralFTS5MatchQuery(query string) string {
	return buildFTS5MatchQueryWithOperators(query, true)
}

func buildFTS5MatchQueryWithOperators(query string, literalOperators bool) string {
	tokens := ftsQueryTokenPattern.FindAllString(query, -1)
	if len(tokens) == 0 {
		return ""
	}

	quoted := make([]string, 0, len(tokens))
	for _, token := range tokens {
		clean := strings.TrimSpace(token)
		if strings.HasPrefix(clean, "-") {
			if !literalOperators {
				continue
			}
			clean = strings.TrimPrefix(clean, "-")
		}
		clean = strings.TrimPrefix(clean, "+")
		if !literalOperators {
			upper := strings.ToUpper(clean)
			if upper == "AND" || upper == "OR" || upper == "NOT" || upper == "NEAR" {
				continue
			}
		}
		if clean == "" {
			continue
		}
		clean = strings.ReplaceAll(clean, `"`, `""`)
		quoted = append(quoted, `"`+clean+`"`)
	}

	return strings.Join(quoted, " AND ")
}

// AggregateSessions returns cross-session statistics grouped by date or preset.
func (s *SQLiteStore) AggregateSessions(opts AggregateOptions) (AggregateResult, error) {
	query := `SELECT id, title, started_at, summary_preset FROM sessions WHERE status NOT IN ('discarded', 'merged')`
	var args []any

	if opts.DateFrom != "" {
		query += ` AND started_at >= ?`
		args = append(args, opts.DateFrom)
	}
	if opts.DateTo != "" {
		query += ` AND started_at <= ?`
		args = append(args, opts.DateTo)
	}
	if opts.Preset != "" {
		query += ` AND summary_preset = ?`
		args = append(args, opts.Preset)
	}
	query += ` ORDER BY started_at DESC`

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return AggregateResult{}, fmt.Errorf("aggregate sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	groupBy := opts.GroupBy
	if groupBy == "" {
		groupBy = "date"
	}

	groupMap := make(map[string]*AggregateGroup)
	var groupOrder []string
	var totalCount int

	for rows.Next() {
		var id, title, startedAtStr, preset string
		if err := rows.Scan(&id, &title, &startedAtStr, &preset); err != nil {
			return AggregateResult{}, fmt.Errorf("scan aggregate session: %w", err)
		}

		parsedStart, err := time.Parse(time.RFC3339Nano, startedAtStr)
		if err != nil {
			return AggregateResult{}, fmt.Errorf("parse aggregate started_at: %w", err)
		}

		var key string
		if groupBy == "preset" {
			key = preset
		} else {
			key = parsedStart.Format("2006-01-02")
		}

		g, ok := groupMap[key]
		if !ok {
			g = &AggregateGroup{Key: key}
			groupMap[key] = g
			groupOrder = append(groupOrder, key)
		}
		g.Count++
		g.Sessions = append(g.Sessions, SessionSummary{
			ID:            id,
			Title:         title,
			StartedAt:     parsedStart,
			SummaryPreset: preset,
		})
		totalCount++
	}
	if err := rows.Err(); err != nil {
		return AggregateResult{}, fmt.Errorf("iterate aggregate rows: %w", err)
	}

	groups := make([]AggregateGroup, 0, len(groupOrder))
	for _, key := range groupOrder {
		groups = append(groups, *groupMap[key])
	}

	return AggregateResult{
		SessionCount: totalCount,
		Groups:       groups,
	}, nil
}

// StoreEmbedding stores an embedding vector for a session chunk.
func (s *SQLiteStore) StoreEmbedding(sessionID string, chunkIndex int, vector []float32, textHash, model string) error {
	// Serialize vector to BLOB
	buf := new(bytes.Buffer)
	if err := binary.Write(buf, binary.LittleEndian, vector); err != nil {
		return fmt.Errorf("serialize embedding vector: %w", err)
	}

	_, err := s.db.Exec(
		`INSERT INTO embeddings(session_id, chunk_index, embedding, text_hash, model)
		 VALUES(?, ?, ?, ?, ?)
		 ON CONFLICT(session_id, chunk_index)
		 DO UPDATE SET embedding = excluded.embedding, text_hash = excluded.text_hash, model = excluded.model, created_at = CURRENT_TIMESTAMP`,
		sessionID, chunkIndex, buf.Bytes(), textHash, model,
	)
	if err != nil {
		return fmt.Errorf("store embedding for session %s chunk %d: %w", sessionID, chunkIndex, err)
	}
	return nil
}

// StoreEmbeddingAtGeneration writes a chunk only while the transcript
// generation that produced it remains current.
func (s *SQLiteStore) StoreEmbeddingAtGeneration(sessionID string, chunkIndex int, vector []float32, textHash, model string, generation int) error {
	buf := new(bytes.Buffer)
	if err := binary.Write(buf, binary.LittleEndian, vector); err != nil {
		return fmt.Errorf("serialize embedding vector: %w", err)
	}
	res, err := s.db.Exec(`
		INSERT INTO embeddings(session_id, chunk_index, embedding, text_hash, model)
		SELECT ?, ?, ?, ?, ?
		WHERE EXISTS (SELECT 1 FROM sessions WHERE id = ? AND deletion_generation = ?)
		ON CONFLICT(session_id, chunk_index)
		DO UPDATE SET embedding = excluded.embedding, text_hash = excluded.text_hash, model = excluded.model, created_at = CURRENT_TIMESTAMP`,
		sessionID, chunkIndex, buf.Bytes(), textHash, model, sessionID, generation)
	if err != nil {
		return fmt.Errorf("store embedding for session %s chunk %d: %w", sessionID, chunkIndex, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("count embedding write for session %s: %w", sessionID, err)
	}
	if rows == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// DeleteEmbeddingChunksAtOrAfterGeneration removes stale trailing chunks only
// while the indexer's transcript generation remains current.
func (s *SQLiteStore) DeleteEmbeddingChunksAtOrAfterGeneration(sessionID string, chunkIndex, generation int) error {
	_, err := s.db.Exec(`
		DELETE FROM embeddings
		WHERE session_id = ? AND chunk_index >= ?
		  AND EXISTS (SELECT 1 FROM sessions WHERE id = ? AND deletion_generation = ?)`,
		sessionID, chunkIndex, sessionID, generation)
	if err != nil {
		return fmt.Errorf("delete trailing embeddings for session %s: %w", sessionID, err)
	}
	return nil
}

// GetEmbeddings retrieves all embeddings for a session.
func (s *SQLiteStore) GetEmbeddings(sessionID string) ([]StoredEmbedding, error) {
	rows, err := s.db.Query(
		`SELECT session_id, chunk_index, embedding, text_hash, model, created_at FROM embeddings WHERE session_id = ? ORDER BY chunk_index ASC`,
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("query embeddings for session %s: %w", sessionID, err)
	}
	defer func() { _ = rows.Close() }()

	var embeddings []StoredEmbedding
	for rows.Next() {
		var emb StoredEmbedding
		var embeddingBlob []byte
		var createdAtStr string

		if err := rows.Scan(&emb.SessionID, &emb.ChunkIndex, &embeddingBlob, &emb.TextHash, &emb.Model, &createdAtStr); err != nil {
			return nil, fmt.Errorf("scan embedding for session %s: %w", sessionID, err)
		}

		// Deserialize vector from BLOB
		buf := bytes.NewReader(embeddingBlob)
		var vector []float32
		for {
			var f float32
			if err := binary.Read(buf, binary.LittleEndian, &f); err != nil {
				if err == io.EOF {
					break
				}
				return nil, fmt.Errorf("deserialize embedding vector for session %s: %w", sessionID, err)
			}
			vector = append(vector, f)
		}
		emb.Vector = vector

		// Parse timestamp
		parsedTime, err := time.Parse(time.RFC3339Nano, createdAtStr)
		if err != nil {
			// Fallback to parsing as SQLite datetime format
			parsedTime, err = time.Parse("2006-01-02 15:04:05", createdAtStr)
			if err != nil {
				return nil, fmt.Errorf("parse created_at for session %s: %w", sessionID, err)
			}
		}
		emb.CreatedAt = parsedTime

		embeddings = append(embeddings, emb)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate embeddings for session %s: %w", sessionID, err)
	}

	return embeddings, nil
}

// GetAllEmbeddings retrieves all embeddings across all sessions.
func (s *SQLiteStore) GetAllEmbeddings() ([]StoredEmbedding, error) {
	rows, err := s.db.Query(
		`SELECT session_id, chunk_index, embedding, text_hash, model, created_at FROM embeddings ORDER BY session_id ASC, chunk_index ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("query all embeddings: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var embeddings []StoredEmbedding
	for rows.Next() {
		var emb StoredEmbedding
		var embeddingBlob []byte
		var createdAtStr string

		if err := rows.Scan(&emb.SessionID, &emb.ChunkIndex, &embeddingBlob, &emb.TextHash, &emb.Model, &createdAtStr); err != nil {
			return nil, fmt.Errorf("scan embedding: %w", err)
		}

		// Deserialize vector from BLOB
		buf := bytes.NewReader(embeddingBlob)
		var vector []float32
		for {
			var f float32
			if err := binary.Read(buf, binary.LittleEndian, &f); err != nil {
				if err == io.EOF {
					break
				}
				return nil, fmt.Errorf("deserialize embedding vector: %w", err)
			}
			vector = append(vector, f)
		}
		emb.Vector = vector

		// Parse timestamp
		parsedTime, err := time.Parse(time.RFC3339Nano, createdAtStr)
		if err != nil {
			// Fallback to parsing as SQLite datetime format
			parsedTime, err = time.Parse("2006-01-02 15:04:05", createdAtStr)
			if err != nil {
				return nil, fmt.Errorf("parse created_at: %w", err)
			}
		}
		emb.CreatedAt = parsedTime

		embeddings = append(embeddings, emb)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate all embeddings: %w", err)
	}

	return embeddings, nil
}

func (s *SQLiteStore) GetSessionsWithoutEmbeddings() ([]string, error) {
	rows, err := s.db.Query(
		`SELECT s.id
		 FROM sessions s
		 LEFT JOIN embeddings e ON e.session_id = s.id
		 WHERE s.status = 'ended'
		   AND s.canonical_transcript IS NOT NULL
		   AND TRIM(s.canonical_transcript) != ''
		   AND s.test_session = 0
		 GROUP BY s.id
		 HAVING COUNT(e.session_id) = 0
		 ORDER BY s.started_at ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("query sessions without embeddings: %w", err)
	}
	defer func() { _ = rows.Close() }()

	ids := make([]string, 0, 16)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan session without embeddings: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sessions without embeddings: %w", err)
	}

	return ids, nil
}

// DeleteEmbeddings deletes all embeddings for a session.
func (s *SQLiteStore) DeleteEmbeddings(sessionID string) error {
	_, err := s.db.Exec(`DELETE FROM embeddings WHERE session_id = ?`, sessionID)
	if err != nil {
		return fmt.Errorf("delete embeddings for session %s: %w", sessionID, err)
	}
	return nil
}

// busyTimeoutMillis is how long a write waits for another connection's write
// lock (SQLite's busy_timeout), on every connection the store opens.
const busyTimeoutMillis = 5000

// StoreEvent inserts an event into the mcp_events table. An event that names
// a session is stored only while that session exists, checked in the insert
// itself: a summary is committed before the hub stores its event, and a
// whole-conversation delete that commits between the two must not leave the
// summary behind in an event (DeleteSession deletes the events it finds). An
// event that names no session, or is not JSON, is stored.
//
// It gives up when ctx ends, except while another connection (the sqlite3
// command, a backup) holds the write lock: SQLite's busy handler sleeps
// without heeding the driver's interrupt, so such a wait ends, stored or
// failed, within busy_timeout (busyTimeoutMillis).
func (s *SQLiteStore) StoreEvent(ctx context.Context, eventType, payload string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO mcp_events(event_type, payload) SELECT ?1, ?2
		WHERE CASE WHEN json_valid(?2) THEN
			COALESCE(json_extract(?2, '$.session_id'), '') = ''
			OR EXISTS (SELECT 1 FROM sessions WHERE sessions.id = json_extract(?2, '$.session_id'))
		ELSE 1 END`,
		eventType, payload,
	)
	if err != nil {
		return fmt.Errorf("store event %s: %w", eventType, err)
	}
	return nil
}

// GetEventsSince returns events with id > cursor, ordered by id ASC, limited to limit.
func (s *SQLiteStore) GetEventsSince(cursor int64, limit int) ([]StoredEvent, error) {
	rows, err := s.db.Query(
		`SELECT id, event_type, payload, created_at FROM mcp_events WHERE id > ? ORDER BY id ASC LIMIT ?`,
		cursor, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("get events since %d: %w", cursor, err)
	}
	defer func() { _ = rows.Close() }()

	var events []StoredEvent
	for rows.Next() {
		var ev StoredEvent
		var createdAtStr string
		if err := rows.Scan(&ev.ID, &ev.EventType, &ev.Payload, &createdAtStr); err != nil {
			return nil, fmt.Errorf("scan event: %w", err)
		}
		parsedTime, err := time.Parse("2006-01-02 15:04:05", createdAtStr)
		if err != nil {
			parsedTime, err = time.Parse(time.RFC3339Nano, createdAtStr)
			if err != nil {
				return nil, fmt.Errorf("parse event created_at: %w", err)
			}
		}
		ev.CreatedAt = parsedTime
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate events: %w", err)
	}
	return events, nil
}

// PurgeOldEvents deletes events older than maxAge.
func (s *SQLiteStore) PurgeOldEvents(maxAge time.Duration) error {
	cutoff := time.Now().UTC().Add(-maxAge).Format("2006-01-02 15:04:05")
	_, err := s.db.Exec(`DELETE FROM mcp_events WHERE created_at < ?`, cutoff)
	if err != nil {
		return fmt.Errorf("purge old events: %w", err)
	}
	return nil
}
