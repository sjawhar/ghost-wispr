package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	gwstatus "github.com/sjawhar/ghost-wispr/internal/status"
)

// Why a meeting ended (meetings.end_reason).
const (
	MeetingEndWrapup   = "wrapup"
	MeetingEndSilence  = "silence"
	MeetingEndCallLeft = "call_left"
)

// How a meeting came to name an issue (meeting_issues.source).
const (
	MeetingIssueEvent   = "event"
	MeetingIssueSpoken  = "spoken"
	MeetingIssueWritten = "written"
)

// The kinds of a meeting's items (meeting_items.kind).
const (
	ItemDecision = "decision"
	ItemAction   = "action"
	ItemQuestion = "question"
)

// A decision's status, one of R8's six (meeting_items.status, and the notes'
// decisions[].status).
const (
	DecisionDecided         = "decided"
	DecisionAgreedDirection = "agreed direction"
	DecisionProposed        = "proposed"
	DecisionDisputed        = "disputed"
	DecisionSetAside        = "set aside"
	DecisionOpen            = "open"
)

// DecisionStatuses lists R8's six statuses.
var DecisionStatuses = []string{DecisionDecided, DecisionAgreedDirection, DecisionProposed, DecisionDisputed, DecisionSetAside, DecisionOpen}

// Where a meeting's notes stand (meetings.notes_status).
const (
	NotesPending   = gwstatus.SummaryPending
	NotesRunning   = gwstatus.SummaryRunning
	NotesCompleted = gwstatus.SummaryCompleted
	NotesFailed    = gwstatus.SummaryFailed
)

// ErrMeetingClosed refuses to close a meeting that has already ended.
var ErrMeetingClosed = errors.New("the meeting has already ended")

// ErrMergeAcrossMeetings refuses a merge of sessions of two meetings: the
// merged session can belong to one meeting, and the other would lose that
// speech. It wraps ErrMergeSourceUnavailable, so the merge route answers it
// with 409, as it does each refusal of a source.
var ErrMergeAcrossMeetings = fmt.Errorf("%w: its sessions belong to different meetings", ErrMergeSourceUnavailable)

// Meeting is one meeting: the recording sessions from its start to its end,
// and the notes made of them. EndAt is nil while it is open. Generation
// moves with each deletion in, merge of, refinement of or delete of a member
// session, and when a session joins it after it ended (AddWakeSession); notes
// made at an older generation are stale. NotesJSON is the
// current notes (the C2 object), "" before the first version.
type Meeting struct {
	ID                 string     `json:"id"`
	EventID            string     `json:"event_id"`
	Title              string     `json:"title"`
	Description        string     `json:"description"`
	StartAt            time.Time  `json:"start_at"`
	EndAt              *time.Time `json:"end_at,omitempty"`
	EndReason          string     `json:"end_reason"`
	Generation         int        `json:"generation"`
	NotesVersion       int        `json:"notes_version"`
	NotesStatus        string     `json:"notes_status"`
	NotesJSON          string     `json:"-"`
	EnvoyPublishStatus string     `json:"envoy_publish_status"`
	GDriveFolderID     string     `json:"gdrive_folder_id"`
	SyncState          string     `json:"sync_state"`
	// GDriveNotesFileID is the Drive file the sync uploaded for notes
	// version GDriveNotesVersion, recorded before that file is verified.
	GDriveNotesFileID  string         `json:"-"`
	GDriveNotesVersion int            `json:"-"`
	CreatedAt          time.Time      `json:"created_at"`
	UpdatedAt          time.Time      `json:"updated_at"`
	SessionIDs         []string       `json:"session_ids"` // its sessions, by start
	Issues             []MeetingIssue `json:"issues"`      // in the order named
}

// MeetingIssue is an issue a meeting is about, and how the meeting named it.
type MeetingIssue struct {
	Key    string `json:"key"`
	Source string `json:"source"`
}

// Item is one decision, action item or open question of a meeting. Status
// is a decision's status (DecisionStatuses), "" for the other kinds.
// SettledAt is when its owner said yes and it had a date (R7); FiledKey the
// Dispatch issue filed for it.
type Item struct {
	ID         int64      `json:"id"`
	MeetingID  string     `json:"meeting_id"`
	Generation int        `json:"generation"`
	Kind       string     `json:"kind"`
	Text       string     `json:"text"`
	Status     string     `json:"status"`
	Owner      string     `json:"owner"`
	Due        string     `json:"due"`
	SaidAt     *time.Time `json:"said_at,omitempty"`
	SettledAt  *time.Time `json:"settled_at,omitempty"`
	FiledKey   string     `json:"filed_key"`
}

// NoteTarget is an issue someone asked to hold a meeting's notes, as the
// document ArtifactSlug; WrittenVersion is the highest notes version
// written there, 0 before the first.
type NoteTarget struct {
	MeetingID      string    `json:"meeting_id"`
	Key            string    `json:"key"`
	ArtifactSlug   string    `json:"artifact_slug"`
	Requester      string    `json:"requester"`
	RequestedAt    time.Time `json:"requested_at"`
	WrittenVersion int       `json:"written_version"`
	// WithdrawnAt is when WithdrawnBy asked to take the notes off the issue
	// (RemoveNoteTarget); nil while they stay. A withdrawn issue gets no
	// further version of the notes; one that had a version gets one last
	// version saying they were withdrawn, and WithdrawalWritten records it
	// written (MarkNoteWithdrawalWritten).
	WithdrawnAt       *time.Time `json:"withdrawn_at,omitempty"`
	WithdrawnBy       string     `json:"withdrawn_by,omitempty"`
	WithdrawalWritten bool       `json:"withdrawal_written"`
}

// meetingTime is the text form of a meeting's times: fixed width, so text
// order is time order.
const meetingTime = "2006-01-02T15:04:05.000000000Z07:00"

func formatMeetingTime(t time.Time) string { return t.UTC().Format(meetingTime) }

var issueKeyPattern = regexp.MustCompile(`^[A-Z][A-Z0-9]*-[0-9]+$`)

// issueKey is key as Dispatch writes it, or an error when it is no issue key.
func issueKey(key string) (string, error) {
	key = strings.ToUpper(strings.TrimSpace(key))
	if !issueKeyPattern.MatchString(key) {
		return "", fmt.Errorf("%q is not an issue key", key)
	}
	return key, nil
}

// newMeetingGeneration is the change a new generation makes to a meeting:
// its notes are owed again, and the notes it has are emptied at once, as a
// deletion empties a session's summary, which makes a new notes version
// that is announced and synced like any other. An office meeting's title
// came from the emptied notes, so it goes with them; a calendar event's
// title stays.
const newMeetingGeneration = `generation = generation + 1,
	notes_status = '` + NotesPending + `',
	notes_version = CASE WHEN notes_json != '' THEN notes_version + 1 ELSE notes_version END,
	envoy_publish_status = CASE WHEN notes_json != '' THEN '` + EnvoyPublishPending + `' ELSE envoy_publish_status END,
	sync_state = CASE WHEN notes_json != '' THEN '` + SyncStatePending + `' ELSE sync_state END,
	title = CASE WHEN event_id = '' THEN '' ELSE title END,
	notes_json = '',
	notes_model = '',
	updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')`

// textRemoved is the part of a new generation a deletion in a member
// session, or a member leaving the meeting, adds: each item recorded before
// it may hold words that are gone (text_removed_generation). The next notes
// are made without those items' text but a settled or filed item's, and a
// settled or filed item that the version does not give takes
// ItemTextRemoved (reconcileItems).
const textRemoved = `, text_removed_generation = generation + 1`

// ItemTextRemoved is the text of a settled or filed item that a notes
// version made after a deletion does not give, as its words may be the
// deleted ones. Its id, owner, date and filed key stay: its owner settled
// it, or an issue holds it.
const ItemTextRemoved = "The words this item came from were deleted."

// announcementOf is the announcement record (meeting_announcements) of the
// notes version that meetings row row holds, but its status and time: the
// issue keys the version names (its notes' issues, or the meeting's for a
// version a new generation emptied), its model, and whether a new
// generation emptied it. It holds no word of the meeting.
func announcementOf(row string) string {
	return row + `.id, ` + row + `.notes_version,
		CASE WHEN ` + row + `.notes_json = ''
			THEN COALESCE((SELECT group_concat(key, ',' ORDER BY rowid) FROM meeting_issues WHERE meeting_id = ` + row + `.id), '')
			ELSE COALESCE((SELECT group_concat(value, ',' ORDER BY key) FROM json_each(` + row + `.notes_json, '$.issues')), '')
		END,
		` + row + `.notes_model, ` + row + `.notes_json = ''`
}

const announcementColumns = `meeting_announcements(meeting_id, notes_version, issues, summary_model, emptied, status, created_at)`

// recordNotesVersion records the notes version new.notes_version that an
// UPDATE of meetings made for its announcement, in the same transaction.
var recordNotesVersion = `INSERT INTO ` + announcementColumns + `
	SELECT ` + announcementOf("new") + `, '` + EnvoyPublishPending + `', strftime('%Y-%m-%dT%H:%M:%fZ', 'now');`

// meetingColumnsAdded are the columns an earlier head of this branch made
// the meeting tables without.
var meetingColumnsAdded = []string{
	`ALTER TABLE meetings ADD COLUMN notes_model TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE meetings ADD COLUMN gdrive_notes_version INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE meetings ADD COLUMN text_removed_generation INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE meeting_note_targets ADD COLUMN withdrawn_at TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE meeting_note_targets ADD COLUMN withdrawn_by TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE meeting_note_targets ADD COLUMN withdrawal_written INTEGER NOT NULL DEFAULT 0`,
}

// addColumn runs ALTER TABLE ... ADD COLUMN stmt in tx, and reports whether
// it added the column: false when the table has it already.
func addColumn(tx *sql.Tx, stmt string) (bool, error) {
	if _, err := tx.Exec(stmt); err != nil {
		if strings.Contains(err.Error(), "duplicate column") {
			return false, nil
		}
		return false, fmt.Errorf("migrate the meeting tables: %s: %w", stmt, err)
	}
	return true, nil
}

// migrateMeetings makes the meeting tables (C1), and adds to tables an
// earlier head of this branch made the columns they lack
// (meetingColumnsAdded); when the meetings table lacked the Drive notes file,
// each meeting's notes in Drive are owed again, since that code updated
// notes.md in place and its revisions can hold words a deletion took out.
// It gives each meeting's current notes version that has no announcement
// record one, with the publish status the meeting holds, since earlier code
// kept only that status. Then it makes the triggers that make a new
// generation of a meeting (newMeetingGeneration) with its sessions: a
// deletion in or merge of a member session (each moves the session's
// deletion_generation), a refinement of one (its refined_revision), and a
// member session leaving it (a delete of the session, or a merge, which puts
// the merged session in its sources' place); and the trigger that records
// each notes version for its announcement (recordNotesVersion).
func migrateMeetings(db *sql.DB) error {
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS meetings (
			id TEXT PRIMARY KEY,
			event_id TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL DEFAULT '',
			description TEXT NOT NULL DEFAULT '',
			start_at TEXT NOT NULL,
			end_at TEXT NOT NULL DEFAULT '',
			end_reason TEXT NOT NULL DEFAULT '' CHECK (end_reason IN ('', 'wrapup', 'silence', 'call_left')),
			generation INTEGER NOT NULL DEFAULT 0,
			text_removed_generation INTEGER NOT NULL DEFAULT 0,
			notes_version INTEGER NOT NULL DEFAULT 0,
			notes_status TEXT NOT NULL DEFAULT 'pending',
			notes_json TEXT NOT NULL DEFAULT '',
			notes_model TEXT NOT NULL DEFAULT '',
			envoy_publish_status TEXT NOT NULL DEFAULT '',
			gdrive_folder_id TEXT NOT NULL DEFAULT '',
			sync_state TEXT NOT NULL DEFAULT '',
			gdrive_notes_file_id TEXT NOT NULL DEFAULT '',
			gdrive_notes_version INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		);
		CREATE UNIQUE INDEX IF NOT EXISTS idx_meetings_open ON meetings((end_at = '')) WHERE end_at = '';
		CREATE INDEX IF NOT EXISTS idx_meetings_start_at ON meetings(start_at);
		CREATE TABLE IF NOT EXISTS meeting_sessions (
			meeting_id TEXT NOT NULL REFERENCES meetings(id) ON DELETE CASCADE,
			session_id TEXT NOT NULL UNIQUE REFERENCES sessions(id) ON DELETE CASCADE,
			PRIMARY KEY (meeting_id, session_id)
		);
		CREATE TABLE IF NOT EXISTS meeting_issues (
			meeting_id TEXT NOT NULL REFERENCES meetings(id) ON DELETE CASCADE,
			key TEXT NOT NULL,
			source TEXT NOT NULL CHECK (source IN ('event', 'spoken', 'written')),
			PRIMARY KEY (meeting_id, key)
		);
		CREATE TABLE IF NOT EXISTS meeting_items (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			meeting_id TEXT NOT NULL REFERENCES meetings(id) ON DELETE CASCADE,
			generation INTEGER NOT NULL,
			kind TEXT NOT NULL CHECK (kind IN ('decision', 'action', 'question')),
			text TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT '',
			owner TEXT NOT NULL DEFAULT '',
			due TEXT NOT NULL DEFAULT '',
			said_at TEXT NOT NULL DEFAULT '',
			settled_at TEXT NOT NULL DEFAULT '',
			filed_key TEXT NOT NULL DEFAULT ''
		);
		CREATE INDEX IF NOT EXISTS idx_meeting_items_meeting_id ON meeting_items(meeting_id);
		CREATE TABLE IF NOT EXISTS meeting_note_targets (
			meeting_id TEXT NOT NULL REFERENCES meetings(id) ON DELETE CASCADE,
			key TEXT NOT NULL,
			artifact_slug TEXT NOT NULL,
			requester TEXT NOT NULL,
			requested_at TEXT NOT NULL,
			written_version INTEGER NOT NULL DEFAULT 0,
			withdrawn_at TEXT NOT NULL DEFAULT '',
			withdrawn_by TEXT NOT NULL DEFAULT '',
			withdrawal_written INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (meeting_id, key)
		);
		CREATE TABLE IF NOT EXISTS meeting_announcements (
			meeting_id TEXT NOT NULL REFERENCES meetings(id) ON DELETE CASCADE,
			notes_version INTEGER NOT NULL,
			issues TEXT NOT NULL DEFAULT '',
			summary_model TEXT NOT NULL DEFAULT '',
			emptied INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL CHECK (status IN ('pending', 'published', 'failed')),
			created_at TEXT NOT NULL,
			PRIMARY KEY (meeting_id, notes_version)
		);
	`); err != nil {
		return fmt.Errorf("create meeting tables: %w", err)
	}
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin migrating the meeting tables: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range meetingColumnsAdded {
		if _, err := addColumn(tx, stmt); err != nil {
			return err
		}
	}
	if added, err := addColumn(tx, `ALTER TABLE meetings ADD COLUMN gdrive_notes_file_id TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	} else if added {
		if _, err := tx.Exec(`UPDATE meetings SET sync_state = ? WHERE gdrive_folder_id != '' AND notes_version > 0`, SyncStatePending); err != nil {
			return fmt.Errorf("owe Drive the notes earlier code updated in place: %w", err)
		}
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO `+announcementColumns+`
		SELECT `+announcementOf("meetings")+`,
			CASE WHEN envoy_publish_status IN (?, ?) THEN envoy_publish_status ELSE ? END,
			strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
		FROM meetings WHERE notes_version > 0`, EnvoyPublishPublished, EnvoyPublishFailed, EnvoyPublishPending); err != nil {
		return fmt.Errorf("record the current notes versions for their announcement: %w", err)
	}
	for _, stmt := range []string{
		`DROP TRIGGER IF EXISTS meetings_member_deletion`,
		`CREATE TRIGGER meetings_member_deletion AFTER UPDATE OF deletion_generation ON sessions
		WHEN new.deletion_generation IS NOT old.deletion_generation
		BEGIN
			UPDATE meetings SET ` + newMeetingGeneration + textRemoved + `
			WHERE id IN (SELECT meeting_id FROM meeting_sessions WHERE session_id = new.id);
		END;`,
		// A refinement numbers a session's voices anew, so names proposed for
		// the old numbers, and notes made from the old words, are stale. A
		// deletion moves refined_revision too, beside its own generation.
		`DROP TRIGGER IF EXISTS meetings_member_refined`,
		`CREATE TRIGGER meetings_member_refined AFTER UPDATE OF refined_revision ON sessions
		WHEN new.refined_revision IS NOT old.refined_revision AND new.deletion_generation IS old.deletion_generation
			AND EXISTS (SELECT 1 FROM meeting_sessions WHERE session_id = new.id)
		BEGIN
			UPDATE sessions SET speaker_names = '{}' WHERE id = new.id AND speaker_names != '{}';
			UPDATE meetings SET ` + newMeetingGeneration + ` WHERE id IN (SELECT meeting_id FROM meeting_sessions WHERE session_id = new.id);
		END;`,
		`DROP TRIGGER IF EXISTS meetings_member_left`,
		`CREATE TRIGGER meetings_member_left AFTER DELETE ON meeting_sessions
		BEGIN
			UPDATE meetings SET ` + newMeetingGeneration + textRemoved + `
			WHERE id = old.meeting_id;
		END;`,
		`DROP TRIGGER IF EXISTS meetings_notes_version`,
		`CREATE TRIGGER meetings_notes_version AFTER UPDATE OF notes_version ON meetings
		WHEN new.notes_version > old.notes_version
		BEGIN
			` + recordNotesVersion + `
		END;`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("create meeting trigger: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migrating the meeting tables: %w", err)
	}
	return migrateMeetingNames(db)
}

// joinOpenMeeting puts session id in the open meeting, if one is open: a
// meeting holds every session recorded while it is open.
func joinOpenMeeting(q execer, id string) error {
	if _, err := q.Exec(`INSERT INTO meeting_sessions(meeting_id, session_id) SELECT id, ? FROM meetings WHERE end_at = ''`, id); err != nil {
		return fmt.Errorf("put session %s in the open meeting: %w", id, err)
	}
	return nil
}

// moveMeetingSessions puts merged session newID in the meeting of its
// sources, in place of the sources. Sources of two meetings are refused
// with ErrMergeAcrossMeetings.
func moveMeetingSessions(tx *sql.Tx, newID string, sources []string) error {
	placeholders, args := placeholderList(sources)
	rows, err := tx.Query(`SELECT ms.session_id, ms.meeting_id FROM meeting_sessions AS ms JOIN sessions ON sessions.id = ms.session_id
		WHERE ms.session_id IN (`+placeholders+`) ORDER BY sessions.started_at, ms.session_id`, args...)
	if err != nil {
		return fmt.Errorf("find the meetings of the merged sources: %w", err)
	}
	var first, meetingID string
	var refusal error
	for rows.Next() && refusal == nil {
		var sessionID, sessionMeeting string
		if err := rows.Scan(&sessionID, &sessionMeeting); err != nil {
			_ = rows.Close()
			return fmt.Errorf("find the meetings of the merged sources: %w", err)
		}
		switch {
		case meetingID == "":
			first, meetingID = sessionID, sessionMeeting
		case sessionMeeting != meetingID:
			refusal = &sessionRefusal{action: "merge", sessionID: sessionID, sentinel: ErrMergeAcrossMeetings,
				reason: fmt.Sprintf("it belongs to meeting %s, and session %s to meeting %s", sessionMeeting, first, meetingID)}
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("find the meetings of the merged sources: %w", err)
	}
	if refusal != nil {
		return refusal
	}
	if meetingID == "" {
		return nil
	}
	if _, err := tx.Exec(`INSERT INTO meeting_sessions(meeting_id, session_id) VALUES(?, ?)`, meetingID, newID); err != nil {
		return fmt.Errorf("put merged session %s in its sources' meeting %s: %w", newID, meetingID, err)
	}
	if _, err := tx.Exec(`DELETE FROM meeting_sessions WHERE session_id IN (`+placeholders+`)`, args...); err != nil {
		return fmt.Errorf("take merged sources out of their meeting: %w", err)
	}
	return nil
}

// OpenMeeting returns the open meeting, or opens one at at, for calendar
// event eventID ("" for an office meeting), holding each session recording
// then. Only one meeting is open at a time.
func (s *SQLiteStore) OpenMeeting(ctx context.Context, at time.Time, eventID string) (Meeting, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Meeting{}, fmt.Errorf("begin opening a meeting: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var id string
	err = tx.QueryRowContext(ctx, `SELECT id FROM meetings WHERE end_at = ''`).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if id, err = newMeetingID(ctx, tx, at); err != nil {
			return Meeting{}, err
		}
		now := formatMeetingTime(time.Now())
		if _, err := tx.ExecContext(ctx, `INSERT INTO meetings(id, event_id, start_at, created_at, updated_at) VALUES(?, ?, ?, ?, ?)`,
			id, eventID, formatMeetingTime(at), now, now); err != nil {
			return Meeting{}, fmt.Errorf("open meeting %s: %w", id, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO meeting_sessions(meeting_id, session_id)
			SELECT ?, id FROM sessions WHERE status = ? AND test_session = 0 AND id NOT IN (SELECT session_id FROM meeting_sessions)`,
			id, SessionActive); err != nil {
			return Meeting{}, fmt.Errorf("put the sessions recording in meeting %s: %w", id, err)
		}
	case err != nil:
		return Meeting{}, fmt.Errorf("find the open meeting: %w", err)
	}
	m, err := readMeetingTx(ctx, tx, id)
	if err != nil {
		return Meeting{}, err
	}
	if err := tx.Commit(); err != nil {
		return Meeting{}, fmt.Errorf("commit opening meeting %s: %w", id, err)
	}
	return m, nil
}

// AddWakeSession puts session sessionID, the one a wake heard at at was in,
// in meeting meetingID, the meeting that wake opened or found open: the open
// takes only the sessions recording when it runs, and the session can stop
// before then. A test session, a session that was not recording at at, one
// in a meeting already, and an unknown one stay as they are. A meeting that
// has ended takes a new generation, since its notes left the session out.
func (s *SQLiteStore) AddWakeSession(ctx context.Context, meetingID, sessionID string, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin putting session %s in meeting %s: %w", sessionID, meetingID, err)
	}
	defer func() { _ = tx.Rollback() }()
	sess, err := getSession(tx, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return fmt.Errorf("put session %s in meeting %s: %w", sessionID, meetingID, err)
	}
	if sess.TestSession || sess.Status == SessionMerged || sess.StartedAt.After(at) || (sess.EndedAt != nil && sess.EndedAt.Before(at)) {
		return nil
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO meeting_sessions(meeting_id, session_id)
		SELECT id, ? FROM meetings WHERE id = ? AND NOT EXISTS (SELECT 1 FROM meeting_sessions WHERE session_id = ?)`, sessionID, meetingID, sessionID)
	if err != nil {
		return fmt.Errorf("put session %s in meeting %s: %w", sessionID, meetingID, err)
	}
	if added, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("put session %s in meeting %s: %w", sessionID, meetingID, err)
	} else if added == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE meetings SET `+newMeetingGeneration+` WHERE id = ? AND end_at != ''`, meetingID); err != nil {
		return fmt.Errorf("put session %s in ended meeting %s: %w", sessionID, meetingID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit putting session %s in meeting %s: %w", sessionID, meetingID, err)
	}
	return nil
}

// newMeetingID names a meeting that starts at at by that time, and takes
// the next free name when a meeting has it (a clock set back).
func newMeetingID(ctx context.Context, tx *sql.Tx, at time.Time) (string, error) {
	base := "meeting-" + at.UTC().Format("20060102T150405Z")
	for n := 1; ; n++ {
		id := base
		if n > 1 {
			id = fmt.Sprintf("%s-%d", base, n)
		}
		var taken int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM meetings WHERE id = ?`, id).Scan(&taken); err != nil {
			return "", fmt.Errorf("check meeting id %s: %w", id, err)
		}
		if taken == 0 {
			return id, nil
		}
	}
}

// CloseMeeting ends open meeting meetingID at at, for reason, one of
// MeetingEndWrapup, MeetingEndSilence and MeetingEndCallLeft. A meeting that
// has ended keeps its end, and is refused with ErrMeetingClosed; an unknown
// one with sql.ErrNoRows.
func (s *SQLiteStore) CloseMeeting(ctx context.Context, meetingID string, at time.Time, reason string) error {
	if reason != MeetingEndWrapup && reason != MeetingEndSilence && reason != MeetingEndCallLeft {
		return fmt.Errorf("close meeting %s: %q is not a reason a meeting ends", meetingID, reason)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE meetings SET end_at = MAX(?, start_at), end_reason = ?, updated_at = ? WHERE id = ? AND end_at = ''`,
		formatMeetingTime(at), reason, formatMeetingTime(time.Now()), meetingID)
	if err != nil {
		return fmt.Errorf("close meeting %s: %w", meetingID, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("close meeting %s: %w", meetingID, err)
	} else if n == 1 {
		return nil
	}
	if _, err := s.Meeting(ctx, meetingID); err != nil {
		return err
	}
	return fmt.Errorf("close meeting %s: %w", meetingID, ErrMeetingClosed)
}

// Meeting reads meeting id, with its sessions and issues; sql.ErrNoRows
// when there is none.
func (s *SQLiteStore) Meeting(ctx context.Context, id string) (Meeting, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Meeting{}, fmt.Errorf("begin reading meeting %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()
	return readMeetingTx(ctx, tx, id)
}

// MeetingForSession reads the meeting that holds session sessionID;
// sql.ErrNoRows when none does.
func (s *SQLiteStore) MeetingForSession(ctx context.Context, sessionID string) (Meeting, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Meeting{}, fmt.Errorf("begin reading the meeting of session %s: %w", sessionID, err)
	}
	defer func() { _ = tx.Rollback() }()
	var id string
	if err := tx.QueryRowContext(ctx, `SELECT meeting_id FROM meeting_sessions WHERE session_id = ?`, sessionID).Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Meeting{}, sql.ErrNoRows
		}
		return Meeting{}, fmt.Errorf("find the meeting of session %s: %w", sessionID, err)
	}
	return readMeetingTx(ctx, tx, id)
}

const meetingColumns = `id, event_id, title, description, start_at, end_at, end_reason, generation, notes_version, notes_status, notes_json, envoy_publish_status, gdrive_folder_id, sync_state, gdrive_notes_file_id, gdrive_notes_version, created_at, updated_at`

func readMeetingTx(ctx context.Context, tx *sql.Tx, id string) (Meeting, error) {
	m, err := scanMeeting(tx.QueryRowContext(ctx, `SELECT `+meetingColumns+` FROM meetings WHERE id = ?`, id))
	if err != nil {
		return Meeting{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT ms.session_id FROM meeting_sessions AS ms JOIN sessions ON sessions.id = ms.session_id
		WHERE ms.meeting_id = ? ORDER BY sessions.started_at, sessions.id`, id)
	if err != nil {
		return Meeting{}, fmt.Errorf("list the sessions of meeting %s: %w", id, err)
	}
	m.SessionIDs = []string{}
	for rows.Next() {
		var sessionID string
		if err := rows.Scan(&sessionID); err != nil {
			_ = rows.Close()
			return Meeting{}, fmt.Errorf("list the sessions of meeting %s: %w", id, err)
		}
		m.SessionIDs = append(m.SessionIDs, sessionID)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return Meeting{}, fmt.Errorf("list the sessions of meeting %s: %w", id, err)
	}
	rows, err = tx.QueryContext(ctx, `SELECT key, source FROM meeting_issues WHERE meeting_id = ? ORDER BY rowid`, id)
	if err != nil {
		return Meeting{}, fmt.Errorf("list the issues of meeting %s: %w", id, err)
	}
	m.Issues = []MeetingIssue{}
	for rows.Next() {
		var issue MeetingIssue
		if err := rows.Scan(&issue.Key, &issue.Source); err != nil {
			_ = rows.Close()
			return Meeting{}, fmt.Errorf("list the issues of meeting %s: %w", id, err)
		}
		m.Issues = append(m.Issues, issue)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return Meeting{}, fmt.Errorf("list the issues of meeting %s: %w", id, err)
	}
	return m, nil
}

func scanMeeting(row interface{ Scan(...any) error }) (Meeting, error) {
	var m Meeting
	var startAt, endAt, createdAt, updatedAt string
	if err := row.Scan(&m.ID, &m.EventID, &m.Title, &m.Description, &startAt, &endAt, &m.EndReason, &m.Generation, &m.NotesVersion,
		&m.NotesStatus, &m.NotesJSON, &m.EnvoyPublishStatus, &m.GDriveFolderID, &m.SyncState, &m.GDriveNotesFileID, &m.GDriveNotesVersion, &createdAt, &updatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Meeting{}, sql.ErrNoRows
		}
		return Meeting{}, fmt.Errorf("read meeting: %w", err)
	}
	var err error
	if m.StartAt, err = time.Parse(time.RFC3339Nano, startAt); err != nil {
		return Meeting{}, fmt.Errorf("read meeting %s start_at: %w", m.ID, err)
	}
	if endAt != "" {
		end, err := time.Parse(time.RFC3339Nano, endAt)
		if err != nil {
			return Meeting{}, fmt.Errorf("read meeting %s end_at: %w", m.ID, err)
		}
		m.EndAt = &end
	}
	if m.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt); err != nil {
		return Meeting{}, fmt.Errorf("read meeting %s created_at: %w", m.ID, err)
	}
	if m.UpdatedAt, err = time.Parse(time.RFC3339Nano, updatedAt); err != nil {
		return Meeting{}, fmt.Errorf("read meeting %s updated_at: %w", m.ID, err)
	}
	return m, nil
}

// AddMeetingIssue records that meeting meetingID is about issue key, named
// by source (MeetingIssueEvent, MeetingIssueSpoken or MeetingIssueWritten).
// An issue the meeting already names keeps the source that named it first.
func (s *SQLiteStore) AddMeetingIssue(ctx context.Context, meetingID, key, source string) error {
	key, err := issueKey(key)
	if err != nil {
		return fmt.Errorf("name an issue of meeting %s: %w", meetingID, err)
	}
	if source != MeetingIssueEvent && source != MeetingIssueSpoken && source != MeetingIssueWritten {
		return fmt.Errorf("name issue %s of meeting %s: %q is not how a meeting names an issue", key, meetingID, source)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO meeting_issues(meeting_id, key, source) VALUES(?, ?, ?) ON CONFLICT DO NOTHING`, meetingID, key, source); err != nil {
		return fmt.Errorf("name issue %s of meeting %s: %w", key, meetingID, err)
	}
	return nil
}

// RecordItem records item it of meeting meetingID at the meeting's
// generation, and returns its row: the row it.ID names when it is set, else
// the row of the same kind whose text is it.Text up to case, spacing and
// the punctuation at its ends, else a new one. A row it changes takes
// it.Text, and the status, owner, date and time it gives; a settled or filed
// row takes only the text, since its owner settled the rest.
//
//nolint:gocritic // Item is the C1 contract's value parameter.
func (s *SQLiteStore) RecordItem(ctx context.Context, meetingID string, it Item) (int64, error) {
	if err := checkItem(&it); err != nil {
		return 0, fmt.Errorf("record an item of meeting %s: %w", meetingID, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin recording an item of meeting %s: %w", meetingID, err)
	}
	defer func() { _ = tx.Rollback() }()
	id, err := recordItem(ctx, tx, meetingID, &it, false)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit an item of meeting %s: %w", meetingID, err)
	}
	return id, nil
}

func checkItem(it *Item) error {
	it.Text = strings.TrimSpace(it.Text)
	if it.Text == "" {
		return errors.New("an item needs its text")
	}
	switch it.Kind {
	case ItemDecision:
		if !slices.Contains(DecisionStatuses, it.Status) {
			return fmt.Errorf("%q is not a decision's status", it.Status)
		}
	case ItemAction, ItemQuestion:
		if it.Status != "" {
			return fmt.Errorf("only a decision has a status, not an item of kind %s", it.Kind)
		}
	default:
		return fmt.Errorf("%q is not a kind of item", it.Kind)
	}
	return nil
}

// recordItem records it in tx (RecordItem). With wholeOwnerAndDate, a row
// neither settled nor filed takes it.Owner and it.Due even when they are
// empty, as a notes version gives them; else only the ones it gives, as a
// live record that names part of an item does.
func recordItem(ctx context.Context, tx *sql.Tx, meetingID string, it *Item, wholeOwnerAndDate bool) (int64, error) {
	var generation int
	if err := tx.QueryRowContext(ctx, `SELECT generation FROM meetings WHERE id = ?`, meetingID).Scan(&generation); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("record an item of meeting %s: %w", meetingID, sql.ErrNoRows)
		}
		return 0, fmt.Errorf("read the generation of meeting %s: %w", meetingID, err)
	}
	id, err := matchItem(ctx, tx, meetingID, it)
	if err != nil {
		return 0, err
	}
	saidAt := ""
	if it.SaidAt != nil {
		saidAt = formatMeetingTime(*it.SaidAt)
	}
	if id == 0 {
		res, err := tx.ExecContext(ctx, `INSERT INTO meeting_items(meeting_id, generation, kind, text, status, owner, due, said_at) VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
			meetingID, generation, it.Kind, it.Text, it.Status, strings.TrimSpace(it.Owner), strings.TrimSpace(it.Due), saidAt)
		if err != nil {
			return 0, fmt.Errorf("add an item to meeting %s: %w", meetingID, err)
		}
		return res.LastInsertId()
	}
	if _, err := tx.ExecContext(ctx, `UPDATE meeting_items
		SET text = ?, generation = ?,
		    status = CASE WHEN settled_at = '' AND filed_key = '' AND ? != '' THEN ? ELSE status END,
		    owner = CASE WHEN settled_at = '' AND filed_key = '' AND (? OR ? != '') THEN ? ELSE owner END,
		    due = CASE WHEN settled_at = '' AND filed_key = '' AND (? OR ? != '') THEN ? ELSE due END,
		    said_at = CASE WHEN settled_at = '' AND filed_key = '' AND ? != '' THEN ? ELSE said_at END
		WHERE id = ?`,
		it.Text, generation, it.Status, it.Status,
		wholeOwnerAndDate, strings.TrimSpace(it.Owner), strings.TrimSpace(it.Owner),
		wholeOwnerAndDate, strings.TrimSpace(it.Due), strings.TrimSpace(it.Due), saidAt, saidAt, id); err != nil {
		return 0, fmt.Errorf("change item %d of meeting %s: %w", id, meetingID, err)
	}
	return id, nil
}

// matchItem returns the row of meeting meetingID that it is (RecordItem), 0
// when it is new.
func matchItem(ctx context.Context, tx *sql.Tx, meetingID string, it *Item) (int64, error) {
	if it.ID != 0 {
		var kind string
		if err := tx.QueryRowContext(ctx, `SELECT kind FROM meeting_items WHERE id = ? AND meeting_id = ?`, it.ID, meetingID).Scan(&kind); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return 0, fmt.Errorf("meeting %s has no item %d: %w", meetingID, it.ID, sql.ErrNoRows)
			}
			return 0, fmt.Errorf("read item %d of meeting %s: %w", it.ID, meetingID, err)
		}
		if kind != it.Kind {
			return 0, fmt.Errorf("item %d of meeting %s is of kind %s, not %s", it.ID, meetingID, kind, it.Kind)
		}
		return it.ID, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, text FROM meeting_items WHERE meeting_id = ? AND kind = ? ORDER BY id`, meetingID, it.Kind)
	if err != nil {
		return 0, fmt.Errorf("list the items of meeting %s: %w", meetingID, err)
	}
	defer func() { _ = rows.Close() }()
	want := normalizedItemText(it.Text)
	for rows.Next() {
		var id int64
		var text string
		if err := rows.Scan(&id, &text); err != nil {
			return 0, fmt.Errorf("list the items of meeting %s: %w", meetingID, err)
		}
		if normalizedItemText(text) == want {
			return id, nil
		}
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("list the items of meeting %s: %w", meetingID, err)
	}
	return 0, nil
}

// normalizedItemText is text in lower case, its spaces each one space and
// the punctuation at its ends gone: two items with the same such text are
// one item.
func normalizedItemText(text string) string {
	text = strings.Join(strings.Fields(strings.ToLower(text)), " ")
	return strings.TrimFunc(text, func(r rune) bool { return unicode.IsPunct(r) || unicode.IsSpace(r) })
}

// MeetingItems lists the items of meeting meetingID, as they were recorded.
func (s *SQLiteStore) MeetingItems(ctx context.Context, meetingID string) ([]Item, error) {
	return meetingItems(ctx, s.db, meetingID)
}

// contextQuerier is what listing rows within a context needs: the database,
// or a transaction.
type contextQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func meetingItems(ctx context.Context, q contextQuerier, meetingID string) ([]Item, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, meeting_id, generation, kind, text, status, owner, due, said_at, settled_at, filed_key
		FROM meeting_items WHERE meeting_id = ? ORDER BY id`, meetingID)
	if err != nil {
		return nil, fmt.Errorf("list the items of meeting %s: %w", meetingID, err)
	}
	defer func() { _ = rows.Close() }()
	items := []Item{}
	for rows.Next() {
		var it Item
		var saidAt, settledAt string
		if err := rows.Scan(&it.ID, &it.MeetingID, &it.Generation, &it.Kind, &it.Text, &it.Status, &it.Owner, &it.Due, &saidAt, &settledAt, &it.FiledKey); err != nil {
			return nil, fmt.Errorf("list the items of meeting %s: %w", meetingID, err)
		}
		if it.SaidAt, err = optionalMeetingTime(saidAt); err != nil {
			return nil, fmt.Errorf("read item %d said_at: %w", it.ID, err)
		}
		if it.SettledAt, err = optionalMeetingTime(settledAt); err != nil {
			return nil, fmt.Errorf("read item %d settled_at: %w", it.ID, err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the items of meeting %s: %w", meetingID, err)
	}
	return items, nil
}

func optionalMeetingTime(text string) (*time.Time, error) {
	if text == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// quotationMarks are the marks that set off a quote, as meetingnotes.Check
// knows them; an apostrophe is not one, since it is in words.
const quotationMarks = "\"“”„‟«»‹›「」『』"

// SettleItem records that item itemID's owner said yes to it, with its date
// due, at at (R7). An item is settled only with an owner and a date, and
// neither may hold a quotation mark: the notes take both from the row after
// their quote check, and the notes quote nobody.
func (s *SQLiteStore) SettleItem(ctx context.Context, itemID int64, owner, due string, at time.Time) error {
	owner, due = strings.TrimSpace(owner), strings.TrimSpace(due)
	if owner == "" || due == "" {
		return fmt.Errorf("settle item %d: an item is settled only with its owner and a date", itemID)
	}
	if strings.ContainsAny(owner, quotationMarks) || strings.ContainsAny(due, quotationMarks) {
		return fmt.Errorf("settle item %d: an owner or a date with a quotation mark would quote in the notes", itemID)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE meeting_items SET owner = ?, due = ?, settled_at = ? WHERE id = ?`, owner, due, formatMeetingTime(at), itemID)
	if err != nil {
		return fmt.Errorf("settle item %d: %w", itemID, err)
	}
	return oneRow(res, fmt.Sprintf("settle item %d", itemID))
}

// MarkFiled records issue key as the one filed for item itemID.
func (s *SQLiteStore) MarkFiled(ctx context.Context, itemID int64, key string) error {
	key, err := issueKey(key)
	if err != nil {
		return fmt.Errorf("mark item %d filed: %w", itemID, err)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE meeting_items SET filed_key = ? WHERE id = ?`, key, itemID)
	if err != nil {
		return fmt.Errorf("mark item %d filed: %w", itemID, err)
	}
	return oneRow(res, fmt.Sprintf("mark item %d filed", itemID))
}

// AddNoteTarget records that requester ("" when no name was heard) asked at
// at for meeting meetingID's notes on issue key. Its document is
// meeting-YYYY-MM-DD, by the meeting's start, with -2, -3 … after it when an
// earlier meeting of that day already has that document on the issue. An
// issue already asked for keeps its first request. One whose notes were
// withdrawn (RemoveNoteTarget) takes this request and holds the notes
// again; when its last version said they were withdrawn, it is owed the
// current notes at once.
func (s *SQLiteStore) AddNoteTarget(ctx context.Context, meetingID, key, requester string, at time.Time) error {
	key, err := issueKey(key)
	if err != nil {
		return fmt.Errorf("put the notes of meeting %s on an issue: %w", meetingID, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin putting the notes of meeting %s on %s: %w", meetingID, key, err)
	}
	defer func() { _ = tx.Rollback() }()
	var startAt string
	if err := tx.QueryRowContext(ctx, `SELECT start_at FROM meetings WHERE id = ?`, meetingID).Scan(&startAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("put the notes of meeting %s on %s: %w", meetingID, key, sql.ErrNoRows)
		}
		return fmt.Errorf("read the start of meeting %s: %w", meetingID, err)
	}
	base := "meeting-" + startAt[:len("2006-01-02")]
	slug := base
	for n := 2; ; n++ {
		var taken int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM meeting_note_targets WHERE key = ? AND artifact_slug = ? AND meeting_id != ?`, key, slug, meetingID).Scan(&taken); err != nil {
			return fmt.Errorf("check document %s on %s: %w", slug, key, err)
		}
		if taken == 0 {
			break
		}
		slug = fmt.Sprintf("%s-%d", base, n)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO meeting_note_targets(meeting_id, key, artifact_slug, requester, requested_at) VALUES(?, ?, ?, ?, ?)
		ON CONFLICT (meeting_id, key) DO UPDATE SET requester = excluded.requester, requested_at = excluded.requested_at,
			written_version = CASE WHEN withdrawal_written = 1 THEN 0 ELSE written_version END,
			withdrawn_at = '', withdrawn_by = '', withdrawal_written = 0
		WHERE meeting_note_targets.withdrawn_at != ''`,
		meetingID, key, slug, strings.TrimSpace(requester), formatMeetingTime(at)); err != nil {
		return fmt.Errorf("put the notes of meeting %s on %s: %w", meetingID, key, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit the notes of meeting %s on %s: %w", meetingID, key, err)
	}
	return nil
}

// NoteTargets lists the issues asked to hold meeting meetingID's notes, as
// they were asked for.
func (s *SQLiteStore) NoteTargets(ctx context.Context, meetingID string) ([]NoteTarget, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT meeting_id, key, artifact_slug, requester, requested_at, written_version, withdrawn_at, withdrawn_by, withdrawal_written
		FROM meeting_note_targets WHERE meeting_id = ? ORDER BY rowid`, meetingID)
	if err != nil {
		return nil, fmt.Errorf("list the note targets of meeting %s: %w", meetingID, err)
	}
	defer func() { _ = rows.Close() }()
	targets := []NoteTarget{}
	for rows.Next() {
		var target NoteTarget
		var requestedAt, withdrawnAt string
		if err := rows.Scan(&target.MeetingID, &target.Key, &target.ArtifactSlug, &target.Requester, &requestedAt, &target.WrittenVersion, &withdrawnAt, &target.WithdrawnBy, &target.WithdrawalWritten); err != nil {
			return nil, fmt.Errorf("list the note targets of meeting %s: %w", meetingID, err)
		}
		if target.WithdrawnAt, err = optionalMeetingTime(withdrawnAt); err != nil {
			return nil, fmt.Errorf("read the note target %s of meeting %s: %w", target.Key, meetingID, err)
		}
		if target.RequestedAt, err = time.Parse(time.RFC3339Nano, requestedAt); err != nil {
			return nil, fmt.Errorf("read the note target %s of meeting %s: %w", target.Key, meetingID, err)
		}
		targets = append(targets, target)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the note targets of meeting %s: %w", meetingID, err)
	}
	return targets, nil
}

// RemoveNoteTarget records that requester ("" when no name was heard)
// asked at at to take meeting meetingID's notes off issue key: the issue
// gets no further version of them. A target withdrawn already keeps its
// first withdrawal; an issue never asked for is sql.ErrNoRows.
func (s *SQLiteStore) RemoveNoteTarget(ctx context.Context, meetingID, key, requester string, at time.Time) error {
	key, err := issueKey(key)
	if err != nil {
		return fmt.Errorf("take the notes of meeting %s off an issue: %w", meetingID, err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE meeting_note_targets SET withdrawn_at = ?, withdrawn_by = ? WHERE meeting_id = ? AND key = ? AND withdrawn_at = ''`,
		formatMeetingTime(at), strings.TrimSpace(requester), meetingID, key); err != nil {
		return fmt.Errorf("take the notes of meeting %s off %s: %w", meetingID, key, err)
	}
	var known int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM meeting_note_targets WHERE meeting_id = ? AND key = ?`, meetingID, key).Scan(&known); err != nil {
		return fmt.Errorf("take the notes of meeting %s off %s: %w", meetingID, key, err)
	}
	if known == 0 {
		return fmt.Errorf("take the notes of meeting %s off %s: %w", meetingID, key, sql.ErrNoRows)
	}
	return nil
}

// MarkNoteWritten records that version of meeting meetingID's notes is the
// document slug on issue key. A lower version than one already written
// leaves the record as it is.
func (s *SQLiteStore) MarkNoteWritten(ctx context.Context, meetingID, key, slug string, version int) error {
	res, err := s.db.ExecContext(ctx, `UPDATE meeting_note_targets SET written_version = MAX(written_version, ?) WHERE meeting_id = ? AND key = ? AND artifact_slug = ?`,
		version, meetingID, strings.ToUpper(strings.TrimSpace(key)), slug)
	if err != nil {
		return fmt.Errorf("mark version %d of meeting %s's notes written on %s: %w", version, meetingID, key, err)
	}
	return oneRow(res, fmt.Sprintf("mark version %d of meeting %s's notes written on %s as %s", version, meetingID, key, slug))
}

// MarkNoteWithdrawalWritten records that the last version of meeting
// meetingID's notes document slug on issue key, which says the notes were
// withdrawn, is written; sql.ErrNoRows when no withdrawn target matches.
func (s *SQLiteStore) MarkNoteWithdrawalWritten(ctx context.Context, meetingID, key, slug string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE meeting_note_targets SET withdrawal_written = 1 WHERE meeting_id = ? AND key = ? AND artifact_slug = ? AND withdrawn_at != ''`,
		meetingID, strings.ToUpper(strings.TrimSpace(key)), slug)
	if err != nil {
		return fmt.Errorf("mark the withdrawal of meeting %s's notes written on %s: %w", meetingID, key, err)
	}
	return oneRow(res, fmt.Sprintf("mark the withdrawal of meeting %s's notes written on %s as %s", meetingID, key, slug))
}
