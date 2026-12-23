package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Notes is a meeting's notes, the object meetings.notes_json holds and the
// API serves. It quotes nobody. Each Time is an offset into the meeting
// (FormatNotesTime) from its MeetingText's Origin. An action item's ItemID is
// its row in meeting_items; its Owner, Due, Settled and FiledKey are that
// row's, never the model's. Speakers are the names the run that made the
// notes proposes for the meeting's voices, which StoreMeetingNotes writes
// into each session's speaker map and onto its lines; they are per-voice
// data, which R6 deletes 7 days after the meeting while the notes stay, so
// the notes' JSON never holds them.
type Notes struct {
	Attendees     []NotesAttendee   `json:"attendees"`
	BottomLine    []string          `json:"bottom_line"`
	Decisions     []NotesDecision   `json:"decisions"`
	ActionItems   []NotesActionItem `json:"action_items"`
	OpenQuestions []NotesQuestion   `json:"open_questions"`
	Topics        []NotesTopic      `json:"topics"`
	Issues        []string          `json:"issues"`
	Speakers      []SpeakerProposal `json:"-"`
}

// How a name was come by (NotesAttendee.HowNamed, and a speaker map entry's
// Confidence): said in the meeting, taken from its context, or taken from a
// note an attendee wrote on one of its issues (AttendeeNote).
const (
	NamedMentioned     = "mentioned"
	NamedInferred      = "inferred"
	NamedAttendeeNotes = "attendee_notes"
)

// HowNamedValues lists the ways a name is come by, each of which the notes'
// schema asks for and their check takes.
var HowNamedValues = []string{NamedMentioned, NamedInferred, NamedAttendeeNotes}

// NotesAttendee is one person at a meeting, and how the notes came by the
// name (NamedMentioned, NamedInferred or NamedAttendeeNotes).
type NotesAttendee struct {
	Name     string `json:"name"`
	HowNamed string `json:"how_named"`
}

// NotesDecision is one decision, with one of DecisionStatuses.
type NotesDecision struct {
	Text   string `json:"text"`
	Status string `json:"status"`
	Time   string `json:"time"`
}

// NotesActionItem is one action item.
type NotesActionItem struct {
	ItemID   int64  `json:"item_id"`
	Text     string `json:"text"`
	Owner    string `json:"owner"`
	Due      string `json:"due"`
	Time     string `json:"time"`
	Settled  bool   `json:"settled"`
	FiledKey string `json:"filed_key"`
}

// NotesQuestion is one open question, and who finds out.
type NotesQuestion struct {
	Text  string `json:"text"`
	Owner string `json:"owner"`
	Time  string `json:"time"`
}

// NotesTopic is the notes' section on one topic.
type NotesTopic struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

// ParseNotes reads notes_json; "" (no notes yet, or notes a deletion
// emptied) is nil.
func ParseNotes(text string) (*Notes, error) {
	if text == "" {
		return nil, nil
	}
	var n Notes
	if err := json.Unmarshal([]byte(text), &n); err != nil {
		return nil, fmt.Errorf("read meeting notes: %w", err)
	}
	return &n, nil
}

// FormatNotesTime writes offset d into a meeting as the notes write a time,
// H:MM:SS; a negative offset is 0:00:00.
func FormatNotesTime(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	seconds := int64(d / time.Second)
	return fmt.Sprintf("%d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
}

// ParseNotesTime reads a time FormatNotesTime wrote; false for anything else.
func ParseNotesTime(text string) (time.Duration, bool) {
	parts := strings.Split(text, ":")
	if len(parts) != 3 || parts[0] == "" || len(parts[1]) != 2 || len(parts[2]) != 2 {
		return 0, false
	}
	var fields [3]int
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 || (i > 0 && n > 59) {
			return 0, false
		}
		fields[i] = n
	}
	return time.Duration(fields[0])*time.Hour + time.Duration(fields[1])*time.Minute + time.Duration(fields[2])*time.Second, true
}

// ErrMeetingNotesStale refuses to store notes made at a generation the
// meeting has left: a deletion or a merge changed its text since.
var ErrMeetingNotesStale = errors.New("the meeting's text changed since its notes were made")

// ErrMeetingOverlap refuses a meeting whose time overlaps another's.
var ErrMeetingOverlap = errors.New("the time overlaps another meeting")

// ErrNoSessionsInBounds refuses a meeting that would hold no session.
var ErrNoSessionsInBounds = errors.New("no recording session that is in no meeting started in that time")

// MeetingText is what a meeting's notes are made from, read at one
// generation (Meeting.Generation): its transcript, each line
// "[H:MM:SS] label: text" at its offset from Origin; the speaker names each
// session proposes; its items, but those recorded before a deletion in
// or departure of a member session (text_removed_generation) that are
// neither settled nor filed: their words may be gone (a settled or filed
// one is there for the notes to match); and the notes attendees wrote on
// its issues, which the caller reads from Dispatch (MeetingTranscript
// leaves them out).
type MeetingText struct {
	Meeting       Meeting
	Origin        time.Time
	Lines         []string
	Speakers      []string
	Items         []Item
	AttendeeNotes []AttendeeNote
}

// MeetingTranscript reads what meeting id's notes are made from
// (MeetingText); sql.ErrNoRows for an unknown meeting. Origin is the
// meeting's start, or its first session's start when that is earlier (a
// session recording at the wake, or merged with an earlier one). In a
// meeting of several sessions each label names its part, "Part 2, Speaker
// 1", since speaker numbers are each session's own. A line whose speaker
// still has a number is labelled by it even when a name is proposed for
// that voice: the proposal is in Speakers, and the run proposes again.
func (s *SQLiteStore) MeetingTranscript(ctx context.Context, id string) (MeetingText, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return MeetingText{}, fmt.Errorf("begin reading the transcript of meeting %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()
	m, err := readMeetingTx(ctx, tx, id)
	if err != nil {
		return MeetingText{}, err
	}
	sessions, origin, err := meetingSessions(tx, &m)
	if err != nil {
		return MeetingText{}, err
	}
	text := MeetingText{Meeting: m, Origin: origin, Lines: []string{}, Speakers: []string{}}
	for i := range sessions {
		part := ""
		if len(sessions) > 1 {
			part = fmt.Sprintf("Part %d, ", i+1)
		}
		if names := proposedSpeakerNames(sessions[i].SpeakerNames); names != "" {
			if part != "" {
				names = fmt.Sprintf("Part %d: %s", i+1, names)
			}
			text.Speakers = append(text.Speakers, names)
		}
		segments, err := getSegments(tx, sessions[i].ID)
		if err != nil {
			return MeetingText{}, err
		}
		for j := range segments {
			if strings.TrimSpace(segments[j].Text) == "" {
				continue
			}
			line := segments[j].Segment
			if line.Speaker >= 0 && line.SpeakerNameProposed {
				line.SpeakerName = ""
			}
			text.Lines = append(text.Lines, "["+FormatNotesTime(segments[j].Timestamp.Sub(origin))+"] "+part+line.SpeakerLine())
		}
	}
	items, err := meetingItems(ctx, tx, id)
	if err != nil {
		return MeetingText{}, err
	}
	var textRemoved int
	if err := tx.QueryRowContext(ctx, `SELECT text_removed_generation FROM meetings WHERE id = ?`, id).Scan(&textRemoved); err != nil {
		return MeetingText{}, fmt.Errorf("read the transcript of meeting %s: %w", id, err)
	}
	text.Items = []Item{}
	for i := range items {
		if items[i].Generation >= textRemoved || items[i].SettledAt != nil || items[i].FiledKey != "" {
			text.Items = append(text.Items, items[i])
		}
	}
	return text, nil
}

// meetingSessions reads m's sessions, by start, and the meeting's time
// origin (MeetingTranscript).
func meetingSessions(q querier, m *Meeting) ([]Session, time.Time, error) {
	origin := m.StartAt
	sessions := make([]Session, 0, len(m.SessionIDs))
	for _, sessionID := range m.SessionIDs {
		sess, err := getSession(q, sessionID)
		if err != nil {
			return nil, time.Time{}, fmt.Errorf("read session %s of meeting %s: %w", sessionID, m.ID, err)
		}
		if sess.StartedAt.Before(origin) {
			origin = sess.StartedAt
		}
		sessions = append(sessions, sess)
	}
	return sessions, origin, nil
}

// proposedSpeakerNames writes a session's speaker map (speaker_names) as
// "Speaker 1 may be Sami (mentioned); Speaker 2 may be Priya
// (attendee_notes, from dispatch://OPS-41/comment/c-1: why)", "" when it
// names nobody.
func proposedSpeakerNames(raw string) string {
	var names map[string]SpeakerMapEntry
	if json.Unmarshal([]byte(raw), &names) != nil {
		return ""
	}
	ids := make([]int, 0, len(names))
	for id, entry := range names {
		if n, err := strconv.Atoi(id); err == nil && strings.TrimSpace(entry.Name) != "" {
			ids = append(ids, n)
		}
	}
	slices.Sort(ids)
	parts := make([]string, 0, len(ids))
	for _, n := range ids {
		entry := names[strconv.Itoa(n)]
		why := entry.Confidence
		if entry.Source != "" {
			why += ", from " + entry.Source
		}
		if entry.Evidence != "" {
			why += ": " + entry.Evidence
		}
		part := "Speaker " + strconv.Itoa(n) + " may be " + strings.TrimSpace(entry.Name)
		if why != "" {
			part += " (" + why + ")"
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "; ")
}

// CurrentMeeting reads the open meeting; sql.ErrNoRows when none is open.
func (s *SQLiteStore) CurrentMeeting(ctx context.Context) (Meeting, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Meeting{}, fmt.Errorf("begin reading the open meeting: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var id string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM meetings WHERE end_at = ''`).Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Meeting{}, sql.ErrNoRows
		}
		return Meeting{}, fmt.Errorf("find the open meeting: %w", err)
	}
	return readMeetingTx(ctx, tx, id)
}

// MeetingLastSpeech returns when meeting id last heard speech: the time of
// its sessions' last segment, or its start when that is later or it has
// none. sql.ErrNoRows for an unknown meeting.
func (s *SQLiteStore) MeetingLastSpeech(ctx context.Context, id string) (time.Time, error) {
	var startAt string
	var last sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT start_at,
		(SELECT strftime('%Y-%m-%dT%H:%M:%fZ', MAX(julianday(segments.timestamp))) FROM segments
		 JOIN meeting_sessions ON meeting_sessions.session_id = segments.session_id WHERE meeting_sessions.meeting_id = meetings.id)
		FROM meetings WHERE id = ?`, id).Scan(&startAt, &last); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, sql.ErrNoRows
		}
		return time.Time{}, fmt.Errorf("read when meeting %s last heard speech: %w", id, err)
	}
	start, err := time.Parse(time.RFC3339Nano, startAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("read meeting %s start_at: %w", id, err)
	}
	if !last.Valid {
		return start, nil
	}
	spoken, err := time.Parse(time.RFC3339Nano, last.String)
	if err != nil {
		return time.Time{}, fmt.Errorf("read meeting %s last speech: %w", id, err)
	}
	if spoken.After(start) {
		return spoken, nil
	}
	return start, nil
}

// MeetingsByDate lists the meetings that started on date (YYYY-MM-DD, UTC,
// as GetSessionsByDate reads a date), by start.
func (s *SQLiteStore) MeetingsByDate(ctx context.Context, date string) ([]Meeting, error) {
	return s.meetingsWhere(ctx, "on "+date, `substr(start_at, 1, 10) = ?`, date)
}

// meetingsWhere reads the meetings that meet the SQL condition where, by
// start; what names them in an error.
func (s *SQLiteStore) meetingsWhere(ctx context.Context, what, where string, args ...any) ([]Meeting, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin listing meetings %s: %w", what, err)
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT id FROM meetings WHERE `+where+` ORDER BY start_at, id`, args...)
	if err != nil {
		return nil, fmt.Errorf("list meetings %s: %w", what, err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("list meetings %s: %w", what, err)
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("list meetings %s: %w", what, err)
	}
	meetings := make([]Meeting, 0, len(ids))
	for _, id := range ids {
		m, err := readMeetingTx(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		meetings = append(meetings, m)
	}
	return meetings, nil
}

// CreateMeetingOver makes an ended meeting from start to end over the
// ended sessions that started in that time and are in no meeting: a
// recording replayed for a quality check, or a meeting held without
// "Wispr". Its end_reason is "". Bounds that overlap another meeting's are
// refused with ErrMeetingOverlap, and bounds that would hold no session
// with ErrNoSessionsInBounds.
func (s *SQLiteStore) CreateMeetingOver(ctx context.Context, start, end time.Time) (Meeting, error) {
	if !end.After(start) {
		return Meeting{}, fmt.Errorf("make a meeting from %s to %s: its end must come after its start", start.UTC().Format(time.RFC3339), end.UTC().Format(time.RFC3339))
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Meeting{}, fmt.Errorf("begin making a meeting: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var other string
	err = tx.QueryRowContext(ctx, `SELECT id FROM meetings WHERE start_at < ? AND (end_at = '' OR end_at > ?) LIMIT 1`,
		formatMeetingTime(end), formatMeetingTime(start)).Scan(&other)
	switch {
	case err == nil:
		return Meeting{}, fmt.Errorf("make a meeting from %s to %s: meeting %s: %w", start.UTC().Format(time.RFC3339), end.UTC().Format(time.RFC3339), other, ErrMeetingOverlap)
	case !errors.Is(err, sql.ErrNoRows):
		return Meeting{}, fmt.Errorf("check meetings for an overlap: %w", err)
	}
	id, err := newMeetingID(ctx, tx, start)
	if err != nil {
		return Meeting{}, err
	}
	now := formatMeetingTime(time.Now())
	if _, err := tx.ExecContext(ctx, `INSERT INTO meetings(id, start_at, end_at, created_at, updated_at) VALUES(?, ?, ?, ?, ?)`,
		id, formatMeetingTime(start), formatMeetingTime(end), now, now); err != nil {
		return Meeting{}, fmt.Errorf("make meeting %s: %w", id, err)
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO meeting_sessions(meeting_id, session_id)
		SELECT ?, id FROM sessions
		WHERE status = ? AND test_session = 0 AND julianday(started_at) >= julianday(?) AND julianday(started_at) < julianday(?)
		  AND id NOT IN (SELECT session_id FROM meeting_sessions)`,
		id, SessionEnded, start.UTC().Format(time.RFC3339Nano), end.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return Meeting{}, fmt.Errorf("put sessions in meeting %s: %w", id, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return Meeting{}, fmt.Errorf("put sessions in meeting %s: %w", id, err)
	} else if n == 0 {
		return Meeting{}, fmt.Errorf("make a meeting from %s to %s: %w", start.UTC().Format(time.RFC3339), end.UTC().Format(time.RFC3339), ErrNoSessionsInBounds)
	}
	m, err := readMeetingTx(ctx, tx, id)
	if err != nil {
		return Meeting{}, err
	}
	if err := tx.Commit(); err != nil {
		return Meeting{}, fmt.Errorf("commit meeting %s: %w", id, err)
	}
	return m, nil
}

// MeetingsOwingNotes lists the ended meetings whose notes are owed at now,
// oldest first: never made, or made at a generation the meeting has left,
// or failed more than meetingNotesRetry ago; and whose transcripts are
// final (each session ended and its refinement completed, or it has no
// recording to refine), or that ended meetingNotesWait or more ago.
func (s *SQLiteStore) MeetingsOwingNotes(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM meetings
		WHERE end_at != ''
		  AND (notes_status = ? OR (notes_status = ? AND updated_at <= ?))
		  AND (end_at <= ? OR NOT EXISTS (
			SELECT 1 FROM meeting_sessions JOIN sessions ON sessions.id = meeting_sessions.session_id
			WHERE meeting_sessions.meeting_id = meetings.id
			  AND (sessions.status = ? OR sessions.refinement_status NOT IN (?, ?))))
		ORDER BY start_at, id`,
		NotesPending, NotesFailed, formatMeetingTime(now.Add(-meetingNotesRetry)), formatMeetingTime(now.Add(-meetingNotesWait)),
		SessionActive, RefinementCompleted, RefinementNoAudio)
	if err != nil {
		return nil, fmt.Errorf("list meetings owing notes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("list meetings owing notes: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list meetings owing notes: %w", err)
	}
	return ids, nil
}

// meetingNotesWait is how long after its end a meeting's notes wait for
// its transcripts to be final (R8: "or 2 hours after the end").
const meetingNotesWait = 2 * time.Hour

// meetingNotesRetry is how long after notes failed they are made again.
const meetingNotesRetry = 30 * time.Minute

// RecoverInterruptedMeetingNotes puts back to pending the notes a stop
// left running, so they are made again.
func (s *SQLiteStore) RecoverInterruptedMeetingNotes(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE meetings SET notes_status = ? WHERE notes_status = ?`, NotesPending, NotesRunning); err != nil {
		return fmt.Errorf("recover interrupted meeting notes: %w", err)
	}
	return nil
}

// StartMeetingNotes marks ended meeting id's notes running and returns the
// generation they are made at; sql.ErrNoRows when the meeting is unknown,
// open, or its notes are running already.
func (s *SQLiteStore) StartMeetingNotes(ctx context.Context, id string) (int, error) {
	var generation int
	err := s.db.QueryRowContext(ctx, `UPDATE meetings SET notes_status = ?, updated_at = ? WHERE id = ? AND end_at != '' AND notes_status != ? RETURNING generation`,
		NotesRunning, formatMeetingTime(time.Now()), id, NotesRunning).Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, sql.ErrNoRows
	}
	if err != nil {
		return 0, fmt.Errorf("start the notes of meeting %s: %w", id, err)
	}
	return generation, nil
}

// FailMeetingNotes records that the notes of meeting id made at generation
// failed; notes owed at a newer generation stay owed.
func (s *SQLiteStore) FailMeetingNotes(ctx context.Context, id string, generation int) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE meetings SET notes_status = ?, updated_at = ? WHERE id = ? AND generation = ? AND notes_status = ?`,
		NotesFailed, formatMeetingTime(time.Now()), id, generation, NotesRunning); err != nil {
		return fmt.Errorf("fail the notes of meeting %s: %w", id, err)
	}
	return nil
}

// CompleteMeetingWithoutNotes records that meeting id, at generation, has
// no words to make notes of: its notes are done, with no new version. In
// the same transaction it reconciles the items as a version that gives none
// (reconcileItems): a meeting with no words left keeps no item's text from
// before a deletion, and keeps a settled or filed item's id, owner, date
// and key.
func (s *SQLiteStore) CompleteMeetingWithoutNotes(ctx context.Context, id string, generation int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin completing meeting %s with no notes: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE meetings SET notes_status = ?, updated_at = ? WHERE id = ? AND generation = ?`,
		NotesCompleted, formatMeetingTime(time.Now()), id, generation)
	if err != nil {
		return fmt.Errorf("complete meeting %s with no notes: %w", id, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("complete meeting %s with no notes: %w", id, err)
	} else if n == 0 {
		return fmt.Errorf("complete meeting %s with no notes: %w", id, ErrMeetingNotesStale)
	}
	if err := reconcileItems(ctx, tx, id, generation); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit meeting %s with no notes: %w", id, err)
	}
	return nil
}

// reconcileItems settles, in tx, the items of meeting id that a notes version
// made at generation did not give (each it gave is at generation now): one
// that is neither settled nor filed is deleted; a settled or filed one that
// was recorded before a deletion in or departure of a member session takes
// ItemTextRemoved, as its words may be the deleted ones, and keeps its id,
// owner, date and key.
func reconcileItems(ctx context.Context, tx *sql.Tx, id string, generation int) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM meeting_items WHERE meeting_id = ? AND generation < ? AND settled_at = '' AND filed_key = ''`, id, generation); err != nil {
		return fmt.Errorf("drop the items of meeting %s that its text no longer holds: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE meeting_items SET text = ?
		WHERE meeting_id = ? AND generation < (SELECT text_removed_generation FROM meetings WHERE id = ?) AND (settled_at != '' OR filed_key != '')`,
		ItemTextRemoved, id, id); err != nil {
		return fmt.Errorf("remove the text of the settled items of meeting %s that its text no longer holds: %w", id, err)
	}
	return nil
}

// StoreMeetingNotes stores n, made at generation, as meeting id's next notes
// version, titled title unless the meeting has a calendar event, and
// returns the version (StoreMeetingNotesMadeBy, with no model named).
func (s *SQLiteStore) StoreMeetingNotes(ctx context.Context, id string, generation int, title string, n *Notes) (int, error) {
	return s.StoreMeetingNotesMadeBy(ctx, id, generation, title, "", n)
}

// StoreMeetingNotesMadeBy stores n, made at generation by model, as meeting
// id's next notes version, titled title unless the meeting has a calendar
// event, and returns the version; the version's announcement record
// (MeetingAnnouncement) is made with it. In the same transaction it records
// each decision, action item and open question as an item (RecordItem's
// rules, except that an action item neither settled nor filed takes the
// version's owner and date even when they are empty; an action item's ItemID
// names its row when it is one of the meeting's action items), reconciles
// the items the new version did not match (reconcileItems: one neither
// settled nor filed is deleted, one from before a deletion that is settled
// or filed takes ItemTextRemoved), and fills n from the rows: each action item's
// ItemID, Owner, Due, Settled and FiledKey. n's Issues become the meeting's
// issues, then the issue keys n named. n's Speakers become its sessions'
// speaker maps and their lines' proposed names (proposeSpeakers). Notes made
// at a generation the meeting has left are refused with ErrMeetingNotesStale.
func (s *SQLiteStore) StoreMeetingNotesMadeBy(ctx context.Context, id string, generation int, title, model string, n *Notes) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin storing the notes of meeting %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()
	m, err := readMeetingTx(ctx, tx, id)
	if err != nil {
		return 0, err
	}
	if m.Generation != generation {
		return 0, fmt.Errorf("store the notes of meeting %s made at generation %d, now %d: %w", id, generation, m.Generation, ErrMeetingNotesStale)
	}
	_, origin, err := meetingSessions(tx, &m)
	if err != nil {
		return 0, err
	}
	saidAt := func(offset string) *time.Time {
		d, ok := ParseNotesTime(offset)
		if !ok {
			return nil
		}
		at := origin.Add(d)
		return &at
	}
	for i := range n.Decisions {
		d := &n.Decisions[i]
		if _, err := recordNotesItem(ctx, tx, id, &Item{Kind: ItemDecision, Text: d.Text, Status: d.Status, SaidAt: saidAt(d.Time)}, false); err != nil {
			return 0, err
		}
	}
	actions := make([]NotesActionItem, 0, len(n.ActionItems))
	seen := map[int64]bool{}
	for i := range n.ActionItems {
		a := n.ActionItems[i]
		it := Item{ID: a.ItemID, Kind: ItemAction, Text: a.Text, Owner: a.Owner, Due: a.Due, SaidAt: saidAt(a.Time)}
		if it.ID != 0 {
			var kind string
			if err := tx.QueryRowContext(ctx, `SELECT kind FROM meeting_items WHERE id = ? AND meeting_id = ?`, it.ID, id).Scan(&kind); err != nil || kind != ItemAction {
				it.ID = 0
			}
		}
		// The version is the whole account of the meeting: an owner or a date
		// it no longer gives may have been in words a deletion removed.
		rowID, err := recordNotesItem(ctx, tx, id, &it, true)
		if err != nil {
			return 0, err
		}
		if seen[rowID] {
			continue
		}
		seen[rowID] = true
		var settledAt string
		if err := tx.QueryRowContext(ctx, `SELECT owner, due, settled_at, filed_key FROM meeting_items WHERE id = ?`, rowID).Scan(&a.Owner, &a.Due, &settledAt, &a.FiledKey); err != nil {
			return 0, fmt.Errorf("read item %d of meeting %s: %w", rowID, id, err)
		}
		a.ItemID, a.Settled = rowID, settledAt != ""
		actions = append(actions, a)
	}
	n.ActionItems = actions
	for i := range n.OpenQuestions {
		q := &n.OpenQuestions[i]
		if _, err := recordNotesItem(ctx, tx, id, &Item{Kind: ItemQuestion, Text: q.Text, Owner: q.Owner, SaidAt: saidAt(q.Time)}, true); err != nil {
			return 0, err
		}
	}
	if err := reconcileItems(ctx, tx, id, generation); err != nil {
		return 0, err
	}
	if err := proposeSpeakers(ctx, tx, &m, n.Speakers); err != nil {
		return 0, err
	}
	keys := make([]string, 0, len(m.Issues)+len(n.Issues))
	for _, issue := range m.Issues {
		keys = append(keys, issue.Key)
	}
	for _, key := range n.Issues {
		if key, err := issueKey(key); err == nil && !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	n.Issues = keys
	data, err := json.Marshal(withEmptyLists(n))
	if err != nil {
		return 0, fmt.Errorf("write the notes of meeting %s: %w", id, err)
	}
	var version int
	if err := tx.QueryRowContext(ctx, `UPDATE meetings
		SET notes_json = ?, notes_model = ?, notes_version = notes_version + 1, notes_status = ?, envoy_publish_status = ?, sync_state = ?,
		    title = CASE WHEN event_id = '' AND ? != '' THEN ? ELSE title END, updated_at = ?
		WHERE id = ? AND generation = ? RETURNING notes_version`,
		string(data), strings.TrimSpace(model), NotesCompleted, EnvoyPublishPending, SyncStatePending, title, title, formatMeetingTime(time.Now()), id, generation).Scan(&version); err != nil {
		return 0, fmt.Errorf("store the notes of meeting %s: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit the notes of meeting %s: %w", id, err)
	}
	return version, nil
}

// recordNotesItem records one item of new notes (recordItem), after
// checkItem.
func recordNotesItem(ctx context.Context, tx *sql.Tx, meetingID string, it *Item, wholeOwnerAndDate bool) (int64, error) {
	if err := checkItem(it); err != nil {
		return 0, fmt.Errorf("record an item of meeting %s's notes: %w", meetingID, err)
	}
	return recordItem(ctx, tx, meetingID, it, wholeOwnerAndDate)
}

// withEmptyLists is n with each list it lacks empty, so its JSON holds an
// array where it holds nothing.
func withEmptyLists(n *Notes) *Notes {
	c := *n
	if c.Attendees == nil {
		c.Attendees = []NotesAttendee{}
	}
	if c.BottomLine == nil {
		c.BottomLine = []string{}
	}
	if c.Decisions == nil {
		c.Decisions = []NotesDecision{}
	}
	if c.ActionItems == nil {
		c.ActionItems = []NotesActionItem{}
	}
	if c.OpenQuestions == nil {
		c.OpenQuestions = []NotesQuestion{}
	}
	if c.Topics == nil {
		c.Topics = []NotesTopic{}
	}
	if c.Issues == nil {
		c.Issues = []string{}
	}
	return &c
}

// MeetingAnnouncement is the record of one version of a meeting's notes for
// its announcement on Envoy as summary_ready, made in the transaction that
// made the version. It holds no word of the meeting.
type MeetingAnnouncement struct {
	MeetingID    string
	NotesVersion int
	Issues       []string // the issue keys the version names
	SummaryModel string   // the model that made the version; "" for an emptied one
	// Emptied is a version a new generation made by emptying the notes: a
	// deletion in, merge of, refinement of or delete of a member session.
	Emptied   bool
	Status    string // EnvoyPublishPending, EnvoyPublishPublished or EnvoyPublishFailed
	CreatedAt time.Time
}

// PendingMeetingAnnouncements lists the notes versions Envoy has not had
// (pending, or failed), meeting by meeting by the meetings' starts, each
// meeting's in version order.
func (s *SQLiteStore) PendingMeetingAnnouncements(ctx context.Context) ([]MeetingAnnouncement, error) {
	return s.pendingAnnouncements(ctx, "")
}

// PendingAnnouncementsOfMeeting lists the versions of meeting meetingID's
// notes Envoy has not had, in version order.
func (s *SQLiteStore) PendingAnnouncementsOfMeeting(ctx context.Context, meetingID string) ([]MeetingAnnouncement, error) {
	return s.pendingAnnouncements(ctx, `AND a.meeting_id = ?`, meetingID)
}

// pendingAnnouncements lists the announcement records owing a publish that
// also meet the SQL condition where, on a (meeting_announcements).
func (s *SQLiteStore) pendingAnnouncements(ctx context.Context, where string, args ...any) ([]MeetingAnnouncement, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT a.meeting_id, a.notes_version, a.issues, a.summary_model, a.emptied, a.status, a.created_at
		FROM meeting_announcements AS a JOIN meetings AS m ON m.id = a.meeting_id
		WHERE a.status IN (?, ?) `+where+`
		ORDER BY m.start_at, a.meeting_id, a.notes_version`, append([]any{EnvoyPublishPending, EnvoyPublishFailed}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("list the meetings' notes versions owing an announcement: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var list []MeetingAnnouncement
	for rows.Next() {
		var a MeetingAnnouncement
		var issues, createdAt string
		if err := rows.Scan(&a.MeetingID, &a.NotesVersion, &issues, &a.SummaryModel, &a.Emptied, &a.Status, &createdAt); err != nil {
			return nil, fmt.Errorf("list the meetings' notes versions owing an announcement: %w", err)
		}
		if issues != "" {
			a.Issues = strings.Split(issues, ",")
		}
		if a.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt); err != nil {
			return nil, fmt.Errorf("read the announcement of version %d of meeting %s's notes: %w", a.NotesVersion, a.MeetingID, err)
		}
		list = append(list, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the meetings' notes versions owing an announcement: %w", err)
	}
	return list, nil
}

// SetMeetingAnnouncementStatus records status (EnvoyPublishPublished, or
// EnvoyPublishFailed) for the announcement of version of meeting
// meetingID's notes, and, when that version is the current one, as the
// meeting's envoy_publish_status; sql.ErrNoRows for a version with no
// record. Published is final: two publishers can send one version at once,
// and a failure the second records after the hub took it from the first
// changes nothing.
func (s *SQLiteStore) SetMeetingAnnouncementStatus(ctx context.Context, meetingID string, version int, status string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin recording the announcement of version %d of meeting %s's notes: %w", version, meetingID, err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE meeting_announcements SET status = ? WHERE meeting_id = ? AND notes_version = ? AND status != ?`,
		status, meetingID, version, EnvoyPublishPublished)
	if err != nil {
		return fmt.Errorf("record the announcement of version %d of meeting %s's notes: %w", version, meetingID, err)
	}
	if changed, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("record the announcement of version %d of meeting %s's notes: %w", version, meetingID, err)
	} else if changed == 0 {
		// Unchanged: published already, or no such record (sql.ErrNoRows).
		var known int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM meeting_announcements WHERE meeting_id = ? AND notes_version = ?`, meetingID, version).Scan(&known); err != nil {
			return fmt.Errorf("record the announcement of version %d of meeting %s's notes: %w", version, meetingID, err)
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE meetings SET envoy_publish_status = ? WHERE id = ? AND notes_version = ?`, status, meetingID, version); err != nil {
		return fmt.Errorf("record the announcement of version %d of meeting %s's notes: %w", version, meetingID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit the announcement of version %d of meeting %s's notes: %w", version, meetingID, err)
	}
	return nil
}

// MeetingsOwingSync lists the meetings whose current notes version is not
// on Drive: pending, or failed, by start.
func (s *SQLiteStore) MeetingsOwingSync(ctx context.Context) ([]Meeting, error) {
	return s.meetingsWhere(ctx, "owing a Drive sync", `notes_version > 0 AND sync_state IN (?, ?)`, SyncStatePending, SyncStateFailed)
}

// MarkMeetingSynced records that version of meeting id's notes is on Drive,
// in folder folderID, and reports false, changing nothing, when the meeting
// has a newer version since.
func (s *SQLiteStore) MarkMeetingSynced(ctx context.Context, id string, version int, folderID string) (bool, error) {
	return s.setMeetingSync(ctx, id, version, SyncStateSynced, folderID)
}

// MarkMeetingSyncFailed records that the sync of version of meeting id's
// notes to Drive failed; false when the meeting has a newer version since.
func (s *SQLiteStore) MarkMeetingSyncFailed(ctx context.Context, id string, version int) (bool, error) {
	return s.setMeetingSync(ctx, id, version, SyncStateFailed, "")
}

func (s *SQLiteStore) setMeetingSync(ctx context.Context, id string, version int, state, folderID string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE meetings SET sync_state = ?, gdrive_folder_id = CASE WHEN ? != '' THEN ? ELSE gdrive_folder_id END
		WHERE id = ? AND notes_version = ?`, state, folderID, folderID, id, version)
	if err != nil {
		return false, fmt.Errorf("record the Drive sync of version %d of meeting %s's notes: %w", version, id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("record the Drive sync of version %d of meeting %s's notes: %w", version, id, err)
	}
	return n == 1, nil
}

// RecordMeetingFolder records Drive folder folderID as meeting id's, before
// the first upload into it, so a sync that fails after making the folder
// uses it the next time rather than making another; a meeting that has a
// folder keeps it. sql.ErrNoRows for an unknown meeting.
func (s *SQLiteStore) RecordMeetingFolder(ctx context.Context, id, folderID string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE meetings SET gdrive_folder_id = ? WHERE id = ? AND gdrive_folder_id = ''`, folderID, id); err != nil {
		return fmt.Errorf("record the Drive folder of meeting %s: %w", id, err)
	}
	var known int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM meetings WHERE id = ?`, id).Scan(&known); err != nil {
		return fmt.Errorf("record the Drive folder of meeting %s: %w", id, err)
	}
	if known == 0 {
		return fmt.Errorf("record the Drive folder of meeting %s: %w", id, sql.ErrNoRows)
	}
	return nil
}

// RecordMeetingNotesFile records Drive file fileID as the notes.md the sync
// uploaded for version of meeting id's notes, before it verifies that file
// and deletes the older ones, so a sync cut off between the two resumes
// from the file it made rather than from one found by its content.
// sql.ErrNoRows for an unknown meeting.
func (s *SQLiteStore) RecordMeetingNotesFile(ctx context.Context, id string, version int, fileID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE meetings SET gdrive_notes_file_id = ?, gdrive_notes_version = ? WHERE id = ?`, fileID, version, id)
	if err != nil {
		return fmt.Errorf("record the Drive notes file of meeting %s: %w", id, err)
	}
	return oneRow(res, fmt.Sprintf("record the Drive notes file of meeting %s", id))
}

// MeetingsOwingNoteTargets lists the meetings that owe an issue someone
// asked to hold their notes a document version, by start: their current
// notes, not yet written there, or, for an issue whose notes were withdrawn
// after a version was written, the last version saying so. Notes a
// deletion emptied are written to no issue: the next version is. A
// withdrawn issue gets no further notes.
func (s *SQLiteStore) MeetingsOwingNoteTargets(ctx context.Context) ([]Meeting, error) {
	return s.meetingsWhere(ctx, "owing their notes to an issue", `EXISTS (
		SELECT 1 FROM meeting_note_targets AS t WHERE t.meeting_id = meetings.id AND (
			(t.withdrawn_at = '' AND meetings.notes_json != '' AND t.written_version < meetings.notes_version)
			OR (t.withdrawn_at != '' AND t.written_version > 0 AND t.withdrawal_written = 0)))`)
}
