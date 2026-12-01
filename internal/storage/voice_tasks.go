package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// VoiceTaskState is where a question the voice sent an agent stands.
type VoiceTaskState string

const (
	// VoiceTaskWorking: sent, no answer yet.
	VoiceTaskWorking VoiceTaskState = "working"
	// VoiceTaskDone: the agent's answer landed.
	VoiceTaskDone VoiceTaskState = "done"
	// VoiceTaskCancelled: the exchange that asked ended before an answer.
	VoiceTaskCancelled VoiceTaskState = "cancelled"
	// VoiceTaskReplaced: a later question to the same agent took its place.
	VoiceTaskReplaced VoiceTaskState = "replaced"
)

// VoiceTaskKind is what a task sent an agent (R7): a question, which asks a
// reply, or a notice, which tells the agent something and takes a reply
// when the agent sends one.
type VoiceTaskKind string

const (
	VoiceTaskQuestion VoiceTaskKind = "question"
	VoiceTaskNotice   VoiceTaskKind = "notice"
)

// VoiceTask is one row of the voice_tasks ledger. It holds no words of the
// room: the asker's words went only in the message sent to the agent. Its ID
// is the Envoy event id of that message once it is sent (RekeyVoiceTask), so
// an answer that arrives after a restart still finds it by in_reply_to.
// Kind is a question or a notice; a task made with none is a question.
// Target is what the message was sent to, "session:<id>" or "role:<name>";
// Holder is the session that got it, whose reply is the task's answer. A
// task made with no target, and one from before the column existed, is
// aimed at its holder.
// AnswerWritten is the agent's answer as written, which the session's page
// shows; it is erased with its session. AnsweredAt is when that answer came,
// and DroppedAt when the room dropped it unheard ("Wispr, never mind", or
// the Concierge's model on a person's word); nil before either, and for a row
// from before those columns. AskedNumber is the question's place among the
// questions asked, which orders a never mind among them whatever the wall
// clock does; 0 for a task from before the column existed, which counts as
// asked first.
type VoiceTask struct {
	ID            string
	SessionID     string
	AskedAt       time.Time
	IssueKey      string
	Holder        string
	Kind          VoiceTaskKind
	Target        string
	State         VoiceTaskState
	AnswerWritten string
	SpokenAt      *time.Time
	AskedNumber   uint64
	AnsweredAt    *time.Time
	DroppedAt     *time.Time
}

const voiceTaskColumns = `id, session_id, asked_at, issue_key, holder, kind, target, state, answer_written, spoken_at, asked_number, answered_at, dropped_at`

// CancelWorkingVoiceTasks cancels the tasks of session sessionID still
// waiting for an answer, as its meeting ends, and returns them, so their
// holders can be told.
func (s *SQLiteStore) CancelWorkingVoiceTasks(sessionID string) ([]VoiceTask, error) {
	return s.cancelWorkingVoiceTasksWhere(" of session "+sessionID, ` AND session_id = ?`, sessionID)
}

// CancelAllWorkingVoiceTasks cancels the working tasks of every session, of
// one still recording too, as the voice is turned off, and returns them.
func (s *SQLiteStore) CancelAllWorkingVoiceTasks() ([]VoiceTask, error) {
	return s.cancelWorkingVoiceTasksWhere("", "")
}

// CancelWorkingVoiceTasksOfEndedSessions cancels the working tasks of every
// session no longer recording, as each session's end would have, and returns
// them. It is for a start: a session that ended while no one was told keeps
// no working question.
func (s *SQLiteStore) CancelWorkingVoiceTasksOfEndedSessions() ([]VoiceTask, error) {
	return s.cancelWorkingVoiceTasksWhere(" of ended sessions", ` AND session_id IN (SELECT id FROM sessions WHERE status != 'active')`)
}

// cancelWorkingVoiceTasksWhere cancels the working tasks that also meet
// where, an SQL condition on args that is empty or begins with AND, and
// returns them, cancelled, by session and then as asked. what names those
// tasks in an error.
func (s *SQLiteStore) cancelWorkingVoiceTasksWhere(what, where string, args ...any) ([]VoiceTask, error) {
	fail := func(step string, err error) ([]VoiceTask, error) {
		return nil, fmt.Errorf("%s the working voice tasks%s: %w", step, what, err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fail("cancel", err)
	}
	defer func() { _ = tx.Rollback() }()
	selectArgs := append([]any{VoiceTaskWorking}, args...)
	rows, err := tx.Query(`SELECT `+voiceTaskColumns+` FROM voice_tasks WHERE state = ?`+where+` ORDER BY session_id, asked_at, id`, selectArgs...)
	if err != nil {
		return fail("list", err)
	}
	var tasks []VoiceTask
	for rows.Next() {
		task, err := scanVoiceTask(rows)
		if err != nil {
			_ = rows.Close()
			return fail("list", err)
		}
		task.State = VoiceTaskCancelled
		tasks = append(tasks, task)
	}
	if err := rows.Close(); err != nil {
		return fail("list", err)
	}
	if len(tasks) == 0 {
		return nil, nil
	}
	if _, err := tx.Exec(`UPDATE voice_tasks SET state = ? WHERE state = ?`+where, append([]any{VoiceTaskCancelled}, selectArgs...)...); err != nil {
		return fail("cancel", err)
	}
	if err := tx.Commit(); err != nil {
		return fail("cancel", err)
	}
	return tasks, nil
}

// voiceTaskTime is the text form of a task's times: fixed width, so text
// order is time order ("…00.500000000Z" before "…00.550000000Z").
const voiceTaskTime = "2006-01-02T15:04:05.000000000Z07:00"

// CreateVoiceTask records a working task, with its asked number, kind and
// target, in one statement: a task with no kind is a question, and one with
// no target is aimed at its holder. Its session must exist.
func (s *SQLiteStore) CreateVoiceTask(task *VoiceTask) error {
	kind, target := task.Kind, task.Target
	if kind == "" {
		kind = VoiceTaskQuestion
	}
	if target == "" {
		target = task.Holder
	}
	if _, err := s.db.Exec(`INSERT INTO voice_tasks(id, session_id, asked_at, issue_key, holder, kind, target, state, asked_number) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		task.ID, task.SessionID, task.AskedAt.UTC().Format(voiceTaskTime), task.IssueKey, task.Holder, kind, target, VoiceTaskWorking, int64(task.AskedNumber)); err != nil {
		return fmt.Errorf("record voice task %s of session %s: %w", task.ID, task.SessionID, err)
	}
	return nil
}

// MaxVoiceTaskNumber is the highest asked number any task holds, 0 with none.
func (s *SQLiteStore) MaxVoiceTaskNumber() (uint64, error) {
	var highest int64
	if err := s.db.QueryRow(`SELECT COALESCE(MAX(asked_number), 0) FROM voice_tasks`).Scan(&highest); err != nil {
		return 0, fmt.Errorf("read the highest voice task number: %w", err)
	}
	return uint64(highest), nil
}

// RekeyVoiceTask gives task id its new id: the event id Envoy gave the
// question it carried. The row keeps its asked number in the same statement.
func (s *SQLiteStore) RekeyVoiceTask(id, newID string) error {
	result, err := s.db.Exec(`UPDATE voice_tasks SET id = ? WHERE id = ?`, newID, id)
	if err != nil {
		return fmt.Errorf("rekey voice task %s: %w", id, err)
	}
	return oneRow(result, "rekey voice task "+id)
}

// SetVoiceTaskHolder gives task id the holder its message reached, when that
// is another session than the one it was recorded for: a role's holder can
// change between the role's read and the publish.
func (s *SQLiteStore) SetVoiceTaskHolder(id, holder string) error {
	result, err := s.db.Exec(`UPDATE voice_tasks SET holder = ? WHERE id = ?`, holder, id)
	if err != nil {
		return fmt.Errorf("set the holder of voice task %s: %w", id, err)
	}
	return oneRow(result, "set the holder of voice task "+id)
}

// DeleteVoiceTask removes a task whose question was never sent.
func (s *SQLiteStore) DeleteVoiceTask(id string) error {
	if _, err := s.db.Exec(`DELETE FROM voice_tasks WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete voice task %s: %w", id, err)
	}
	return nil
}

// VoiceTask reads one task; sql.ErrNoRows when there is none.
func (s *SQLiteStore) VoiceTask(id string) (VoiceTask, error) {
	return scanVoiceTask(s.db.QueryRow(`SELECT `+voiceTaskColumns+` FROM voice_tasks WHERE id = ?`, id))
}

// VoiceTasks lists a session's tasks, oldest first.
func (s *SQLiteStore) VoiceTasks(sessionID string) ([]VoiceTask, error) {
	rows, err := s.db.Query(`SELECT `+voiceTaskColumns+` FROM voice_tasks WHERE session_id = ? ORDER BY asked_at, id`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list voice tasks of session %s: %w", sessionID, err)
	}
	defer func() { _ = rows.Close() }()
	tasks := []VoiceTask{}
	for rows.Next() {
		task, err := scanVoiceTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list voice tasks of session %s: %w", sessionID, err)
	}
	return tasks, nil
}

// AnswerVoiceTask keeps the agent's written answer, which came at at. It
// reports true when the task was working and is now done. A task that already
// has an answer keeps it, and when it came. A replaced or cancelled task
// keeps the answer for the session's page and stays as it is, so nobody is
// told of it again.
func (s *SQLiteStore) AnswerVoiceTask(id, written string, at time.Time) (bool, error) {
	result, err := s.db.Exec(`UPDATE voice_tasks
		SET answer_written = ?, answered_at = ?, state = CASE WHEN state = ? THEN ? ELSE state END
		WHERE id = ? AND answer_written = ''`,
		written, at.UTC().Format(voiceTaskTime), VoiceTaskWorking, VoiceTaskDone, id)
	if err != nil {
		return false, fmt.Errorf("answer voice task %s: %w", id, err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("answer voice task %s: %w", id, err)
	}
	task, err := s.VoiceTask(id)
	if err != nil {
		return false, err
	}
	return changed == 1 && task.State == VoiceTaskDone, nil
}

// DropVoiceTask records that the room dropped the task's answer unheard, at
// at. The answer stays, for the session's page.
func (s *SQLiteStore) DropVoiceTask(id string, at time.Time) error {
	result, err := s.db.Exec(`UPDATE voice_tasks SET dropped_at = ? WHERE id = ?`, at.UTC().Format(voiceTaskTime), id)
	if err != nil {
		return fmt.Errorf("drop voice task %s: %w", id, err)
	}
	return oneRow(result, "drop voice task "+id)
}

// EndVoiceTask moves a working task to replaced or cancelled, and reports
// whether it was working.
func (s *SQLiteStore) EndVoiceTask(id string, state VoiceTaskState) (bool, error) {
	if state != VoiceTaskReplaced && state != VoiceTaskCancelled {
		return false, fmt.Errorf("end voice task %s: %q is not replaced or cancelled", id, state)
	}
	result, err := s.db.Exec(`UPDATE voice_tasks SET state = ? WHERE id = ? AND state = ?`, state, id, VoiceTaskWorking)
	if err != nil {
		return false, fmt.Errorf("end voice task %s: %w", id, err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("end voice task %s: %w", id, err)
	}
	return changed == 1, nil
}

// MarkVoiceTaskSpoken records when the task's answer was first spoken: a
// task spoken already keeps that time, in the same statement, so two records
// of it at once keep the first. A task that does not exist is sql.ErrNoRows.
func (s *SQLiteStore) MarkVoiceTaskSpoken(id string, at time.Time) error {
	result, err := s.db.Exec(`UPDATE voice_tasks SET spoken_at = ? WHERE id = ? AND spoken_at IS NULL`, at.UTC().Format(voiceTaskTime), id)
	if err != nil {
		return fmt.Errorf("mark voice task %s spoken: %w", id, err)
	}
	if changed, err := result.RowsAffected(); err != nil || changed > 0 {
		return oneRow(result, "mark voice task "+id+" spoken")
	}
	var exists bool
	if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM voice_tasks WHERE id = ?)`, id).Scan(&exists); err != nil {
		return fmt.Errorf("mark voice task %s spoken: %w", id, err)
	}
	if !exists {
		return fmt.Errorf("mark voice task %s spoken: %w", id, sql.ErrNoRows)
	}
	return nil
}

func oneRow(result sql.Result, what string) error {
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if changed == 0 {
		return fmt.Errorf("%s: %w", what, sql.ErrNoRows)
	}
	return nil
}

func scanVoiceTask(row interface{ Scan(...any) error }) (VoiceTask, error) {
	var task VoiceTask
	var askedAt, state, kind string
	var spokenAt, answeredAt, droppedAt sql.NullString
	var askedNumber int64
	if err := row.Scan(&task.ID, &task.SessionID, &askedAt, &task.IssueKey, &task.Holder, &kind, &task.Target, &state, &task.AnswerWritten, &spokenAt, &askedNumber, &answeredAt, &droppedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return VoiceTask{}, err
		}
		return VoiceTask{}, fmt.Errorf("read voice task: %w", err)
	}
	task.AskedNumber = uint64(askedNumber)
	task.Kind, task.State = VoiceTaskKind(kind), VoiceTaskState(state)
	if task.Target == "" {
		task.Target = task.Holder // a row from before the column
	}
	var err error
	if task.AskedAt, err = time.Parse(time.RFC3339Nano, askedAt); err != nil {
		return VoiceTask{}, fmt.Errorf("read voice task %s asked_at: %w", task.ID, err)
	}
	for _, column := range []struct {
		name string
		text sql.NullString
		into **time.Time
	}{{"spoken_at", spokenAt, &task.SpokenAt}, {"answered_at", answeredAt, &task.AnsweredAt}, {"dropped_at", droppedAt, &task.DroppedAt}} {
		if !column.text.Valid {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, column.text.String)
		if err != nil {
			return VoiceTask{}, fmt.Errorf("read voice task %s %s: %w", task.ID, column.name, err)
		}
		*column.into = &at
	}
	return task, nil
}
