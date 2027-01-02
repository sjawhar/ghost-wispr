package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	gwstatus "github.com/sjawhar/ghost-wispr/internal/status"
)

// JoinedAgent is one agent's join of a meeting. The row stays after the join
// ends, so a past recorder session's page lists every agent that listened to
// it.
type JoinedAgent struct {
	ID          int64
	Agent       string // the agent's Envoy session id
	Title       string // its Envoy session title; "" until a lookup reads one
	SessionID   string // the recorder session it listens to; "" while it waits for the next
	JoinedAt    time.Time
	LeftAt      time.Time      // zero while the join is open
	LeaveReason string         // LeaveMessage, LeaveMeetingEnded or LeaveSessionGone
	SinceMs     int64          // the to_ms of its last pointer in SessionID; 0 before its first
	Owed        *OwedPointer   // the last pointer the unit still owes it; nil when none
	Flight      *PointerFlight // the pointer whose send is out; nil when none is
}

// PointerFlight is the pointer one send has out for a join, written on the
// join's row before the send and cleared when its answer lands it. The row
// is the only record of a flight: the sender that runs next for the agent
// rebuilds the same idempotency key and the same message from it, and sends
// it again before anything newer, however the first send ended. It holds the
// fields of that key which the row does not hold already — the agent, the
// meeting and the join itself are the row's own columns — beside the line
// count, which the key leaves out and which no later read can find again
// once a refinement has rewritten the lines' times.
type PointerFlight struct {
	SinceMs int64
	ToMs    int64
	Lines   int
	Ended   bool // the pointer is the one that says the join is over
}

// OwedPointer is the range of a last pointer whose send has not reached Envoy
// yet. The range is fixed when the join ends, so a refinement that rewrites
// the lines' times later cannot move it.
type OwedPointer struct {
	SinceMs int64
	ToMs    int64
	Lines   int
}

const (
	LeaveMessage      = gwstatus.LeaveMessage
	LeaveMeetingEnded = gwstatus.LeaveMeetingEnded
	LeaveSessionGone  = gwstatus.LeaveSessionGone
)

// leaveReasons are the reasons a join ends, as a row keeps them.
var leaveReasons = []string{LeaveMessage, LeaveMeetingEnded, LeaveSessionGone}

// SetJoinedAgentsChanged installs the notification sent after a write that
// changes what a recorder session's page lists commits: a join of a meeting
// (AddJoinedAgent), a binding (BindJoinedAgent), a title
// (SetJoinedAgentTitle), an end (EndJoinedAgent), an unbind
// (UnbindJoinedAgent) and a LEAVE (LeaveJoinedAgent). It is told the id of
// each page that lists the row: the row's recorder session and, once that
// session was merged, the session it was merged into. A write that changes
// no row, or a row no page lists (a waiting join, a pointer's flight, a
// check), tells it nothing.
func (s *SQLiteStore) SetJoinedAgentsChanged(notify func(sessionID string)) {
	s.joinedChangedMu.Lock()
	defer s.joinedChangedMu.Unlock()
	s.joinedChanged = notify
}

// maxMergeHops bounds the walk from a merged session to the page it is
// part of (notifyJoinedAgentsChanged), so no chain the table holds can hold
// a write.
const maxMergeHops = 8

// notifyJoinedAgentsChanged tells the installed notification, if any, that
// the agents listed on the page of sessionID changed, and on the page of
// each session it was merged into. An empty sessionID is a waiting join,
// which no page lists.
func (s *SQLiteStore) notifyJoinedAgentsChanged(sessionID string) {
	s.joinedChangedMu.RLock()
	notify := s.joinedChanged
	s.joinedChangedMu.RUnlock()
	if notify == nil {
		return
	}
	seen := map[string]bool{}
	for id := sessionID; id != "" && !seen[id] && len(seen) <= maxMergeHops; {
		seen[id] = true
		notify(id)
		var into string
		if err := s.db.QueryRow(`SELECT merged_into FROM sessions WHERE id = ? AND status = ?`, id, SessionMerged).Scan(&into); err != nil {
			return
		}
		id = into
	}
}

const joinedAgentColumns = `id, agent, title, session_id, joined_at, left_at, leave_reason, since_ms, owed, owed_since_ms, owed_to_ms, owed_lines, flight, flight_since_ms, flight_to_ms, flight_lines, flight_ended`

// MessageOrder is where a JOIN or LEAVE stands in the Envoy listener's
// stream: on one StreamID a higher Seq was sent later. The zero value is a
// message with no place, which is neither read against nor written.
type MessageOrder struct {
	StreamID string
	Seq      uint64
}

// AddJoinedAgent adds a join unless the agent already has an open one, and
// reports whether it added a row. A JOIN that adds no row is applied all the
// same, so its order is written either way, in the same transaction.
func (s *SQLiteStore) AddJoinedAgent(agent, title, sessionID string, at time.Time, order MessageOrder) (bool, error) {
	var added int64
	err := s.withJoinOrder(agent, order, func(tx *sql.Tx) error {
		// One statement, not a read and then a write: two JOIN messages from
		// one agent can arrive together, and only the first may add a row.
		result, err := tx.Exec(`INSERT INTO joined_agents(agent, title, session_id, joined_at)
			SELECT ?, ?, ?, ?
			WHERE NOT EXISTS (SELECT 1 FROM joined_agents WHERE agent = ? AND left_at IS NULL)`,
			agent, title, sessionID, at.UTC().Format(time.RFC3339Nano), agent)
		if err != nil {
			return err
		}
		added, err = result.RowsAffected()
		return err
	})
	if err != nil {
		return false, fmt.Errorf("add the join of agent %s: %w", agent, err)
	}
	if added > 0 {
		s.notifyJoinedAgentsChanged(sessionID)
	}
	return added > 0, nil
}

// AddJoinedAgentBeside adds a waiting join of agent, as AddJoinedAgent adds
// one, beside the agent's open join of the meeting beside, which it leaves
// open: the JOIN came after the end of that meeting began or failed, so it
// listens to the next meeting, while the open join keeps hearing beside's
// lines until that end is written and is then owed its last pointer as
// before. It adds none while the agent has an open join of any other
// meeting or a waiting one, as AddJoinedAgent adds none beside an open join;
// with no open join at all it adds the waiting join AddJoinedAgent would.
// The order is written either way, in the same transaction.
func (s *SQLiteStore) AddJoinedAgentBeside(agent, title, beside string, at time.Time, order MessageOrder) (bool, error) {
	if beside == "" {
		return false, fmt.Errorf("add the join of agent %s beside a meeting: no meeting is named", agent)
	}
	var added int64
	err := s.withJoinOrder(agent, order, func(tx *sql.Tx) error {
		result, err := tx.Exec(`INSERT INTO joined_agents(agent, title, session_id, joined_at)
			SELECT ?, ?, '', ?
			WHERE NOT EXISTS (SELECT 1 FROM joined_agents WHERE agent = ? AND left_at IS NULL AND session_id != ?)`,
			agent, title, at.UTC().Format(time.RFC3339Nano), agent, beside)
		if err != nil {
			return err
		}
		added, err = result.RowsAffected()
		return err
	})
	if err != nil {
		return false, fmt.Errorf("add the join of agent %s beside the meeting %s: %w", agent, beside, err)
	}
	return added > 0, nil
}

// JoinOrderOf is the order of the newest JOIN or LEAVE applied for agent; the
// zero MessageOrder when none with a place was.
func (s *SQLiteStore) JoinOrderOf(agent string) (MessageOrder, error) {
	var order MessageOrder
	var seq int64
	err := s.db.QueryRow(`SELECT stream_id, seq FROM joined_agent_order WHERE agent = ?`, agent).Scan(&order.StreamID, &seq)
	if errors.Is(err, sql.ErrNoRows) {
		return MessageOrder{}, nil
	}
	if err != nil {
		return MessageOrder{}, fmt.Errorf("read the order of agent %s's joins: %w", agent, err)
	}
	if seq < 0 {
		return MessageOrder{}, fmt.Errorf("read the order of agent %s's joins: sequence %d is negative", agent, seq)
	}
	order.Seq = uint64(seq)
	return order, nil
}

// withJoinOrder runs change and writes order as agent's newest in one
// transaction, so a JOIN or LEAVE and its place are kept together or not at
// all. A zero order writes none.
func (s *SQLiteStore) withJoinOrder(agent string, order MessageOrder, change func(*sql.Tx) error) error {
	if order.Seq > math.MaxInt64 {
		return fmt.Errorf("sequence %d does not fit the table", order.Seq)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := change(tx); err != nil {
		return err
	}
	if order.StreamID != "" {
		if _, err := tx.Exec(`INSERT INTO joined_agent_order(agent, stream_id, seq) VALUES (?, ?, ?)
			ON CONFLICT(agent) DO UPDATE SET stream_id = excluded.stream_id, seq = excluded.seq`,
			agent, order.StreamID, int64(order.Seq)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// OpenJoinedAgents are the joins that have not ended, oldest first.
func (s *SQLiteStore) OpenJoinedAgents() ([]JoinedAgent, error) {
	return s.joinedAgents(`left_at IS NULL`)
}

// JoinedAgentsOwedAPointer are the joins whose last pointer Envoy has not
// stored, oldest first. Every one of them has ended: EndJoinedAgent is the only
// write that owes a pointer, and it ends the join in the same statement.
func (s *SQLiteStore) JoinedAgentsOwedAPointer() ([]JoinedAgent, error) {
	return s.joinedAgents(`owed != 0`)
}

// JoinedAgentsOf are the agents that listen or listened to recorder session
// sessionID, oldest join first.
func (s *SQLiteStore) JoinedAgentsOf(sessionID string) ([]JoinedAgent, error) {
	return s.joinedAgents(`session_id = ?`, sessionID)
}

// joinedAgents are the joins that meet the SQL condition where, with its
// arguments, oldest first. They are ordered by id, the order they were
// added: RFC3339Nano leaves a time's trailing zeros out, so the text of
// joined_at does not sort in time order.
func (s *SQLiteStore) joinedAgents(where string, args ...any) ([]JoinedAgent, error) {
	rows, err := s.db.Query(`SELECT `+joinedAgentColumns+` FROM joined_agents WHERE `+where+` ORDER BY id`, args...)
	if err != nil {
		return nil, fmt.Errorf("list joined agents: %w", err)
	}
	defer func() { _ = rows.Close() }()
	agents := []JoinedAgent{}
	for rows.Next() {
		agent, err := scanJoinedAgent(rows)
		if err != nil {
			return nil, err
		}
		agents = append(agents, agent)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list joined agents: %w", err)
	}
	return agents, nil
}

// BindJoinedAgent binds an open, unbound join to the recorder session it
// listens to, starts its pointers at 0, and reports whether it bound one. It
// changes nothing once the join has ended or is already bound, and reports
// false then: the caller holds a row that is no longer what it read, and a
// caller that wrote the binding into its own copy anyway would start that
// join's next range at 0 and name the meeting's lines again.
func (s *SQLiteStore) BindJoinedAgent(id int64, sessionID string) (bool, error) {
	result, err := s.db.Exec(`UPDATE joined_agents SET session_id = ?, since_ms = 0
		WHERE id = ? AND left_at IS NULL AND session_id = ''`, sessionID, id)
	if err != nil {
		return false, fmt.Errorf("bind join %d to recorder session %s: %w", id, sessionID, err)
	}
	bound, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("bind join %d to recorder session %s: %w", id, sessionID, err)
	}
	if bound > 0 {
		s.notifyJoinedAgentsChanged(sessionID)
	}
	return bound > 0, nil
}

// SetJoinedAgentTitle writes the Envoy session title a lookup read. It writes
// it whatever the join's state: a page lists an ended join's title too. A
// title the join already has changes no row, so it tells no page.
func (s *SQLiteStore) SetJoinedAgentTitle(id int64, title string) error {
	var sessionID string
	err := s.db.QueryRow(`UPDATE joined_agents SET title = ? WHERE id = ? AND title != ? RETURNING session_id`, title, id, title).Scan(&sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("set the title of join %d: %w", id, err)
	}
	s.notifyJoinedAgentsChanged(sessionID)
	return nil
}

// clearedFlight is the SET of an UPDATE that drops a join's flight: no
// pointer of it goes anywhere, and whatever its send did reaches nobody.
const clearedFlight = `flight = 0, flight_since_ms = 0, flight_to_ms = 0, flight_lines = 0, flight_ended = 0`

// clearedOwed is the SET of an UPDATE that forgets the last pointer a join
// is owed: Envoy stored it, or nobody is listening for it.
const clearedOwed = `owed = 0, owed_since_ms = 0, owed_to_ms = 0, owed_lines = 0`

// ClearJoinedAgentFlight drops the flight of join id. Its callers are the
// ends that leave no listener: a LEAVE message, an unbind and an agent Envoy
// reports gone clear the flight of a join that had already ended, which
// their own writes do not reach.
func (s *SQLiteStore) ClearJoinedAgentFlight(id int64) error {
	if _, err := s.db.Exec(`UPDATE joined_agents SET `+clearedFlight+` WHERE id = ?`, id); err != nil {
		return fmt.Errorf("clear the flight of join %d: %w", id, err)
	}
	return nil
}

// StoreJoinedAgentFlight writes on join id the pointer whose send is about to
// go, and reports whether the join still listens to recorder session
// sessionID. The flight names its meeting through the row, so one written
// for a meeting the row no longer names could be neither landed nor cleared;
// a caller that is told false sends nothing. It writes the flight whether
// the join is open or over: the last pointer goes after the join ended.
func (s *SQLiteStore) StoreJoinedAgentFlight(id int64, sessionID string, flight PointerFlight) (bool, error) {
	result, err := s.db.Exec(`UPDATE joined_agents
		SET flight = 1, flight_since_ms = ?, flight_to_ms = ?, flight_lines = ?, flight_ended = ?
		WHERE id = ? AND session_id = ? AND session_id != ''`,
		flight.SinceMs, flight.ToMs, flight.Lines, flight.Ended, id, sessionID)
	if err != nil {
		return false, fmt.Errorf("store the flight of join %d in recorder session %s: %w", id, sessionID, err)
	}
	stored, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store the flight of join %d in recorder session %s: %w", id, sessionID, err)
	}
	return stored > 0, nil
}

// LandJoinedAgentPointer records that Envoy stored the pointer the join's
// flight names, from sinceMs to toMs of recorder session sessionID: in one
// statement it moves the join's cursor to where that range ends and clears
// the flight, and it reports whether it matched the stored flight.
//
// It matches the flight, not an open join (ruling V1): a join that ended
// while its send was out — its meeting ended, and an end for the meeting
// keeps the flight — would otherwise keep that flight for ever, and the
// sender that runs next would send its pointer again before the last one. An
// answer that names another range, another meeting, or a flight that is
// already over lands nothing, so no cursor moves past a range nobody sent.
func (s *SQLiteStore) LandJoinedAgentPointer(id int64, sessionID string, sinceMs, toMs int64) (bool, error) {
	result, err := s.db.Exec(`UPDATE joined_agents SET since_ms = ?, `+clearedFlight+`
		WHERE id = ? AND session_id = ? AND flight != 0 AND flight_since_ms = ? AND flight_to_ms = ?`,
		toMs, id, sessionID, sinceMs, toMs)
	if err != nil {
		return false, fmt.Errorf("land the pointer of join %d in recorder session %s: %w", id, sessionID, err)
	}
	landed, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("land the pointer of join %d in recorder session %s: %w", id, sessionID, err)
	}
	return landed > 0, nil
}

// EndJoinedAgent ends an open join at at, with reason, and owes it the last
// pointer owed, unless nil. It changes nothing once the join has ended, so
// two ends of one join leave one leave time and one owed pointer.
//
// An end for a meeting that ended keeps the join's flight: the pointer whose
// send was out when the meeting ended goes again, under its own key, before
// the last pointer. For the other two reasons nobody is listening any more,
// so the flight goes, in a statement of its own and with no left_at IS NULL:
// an agent read as gone after its join had ended ends nothing here, and its
// flight must go all the same. The two statements are one transaction, so a
// join is never ended with a flight that belongs to neither state.
func (s *SQLiteStore) EndJoinedAgent(id int64, at time.Time, reason string, owed *OwedPointer) error {
	if !slices.Contains(leaveReasons, reason) {
		return fmt.Errorf("end join %d: %q is no reason a join ends", id, reason)
	}
	var sinceMs, toMs int64
	var lines int
	if owed != nil {
		sinceMs, toMs, lines = owed.SinceMs, owed.ToMs, owed.Lines
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("end join %d: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()
	var sessionID string
	err = tx.QueryRow(`UPDATE joined_agents
		SET left_at = ?, leave_reason = ?, owed = ?, owed_since_ms = ?, owed_to_ms = ?, owed_lines = ?
		WHERE id = ? AND left_at IS NULL
		RETURNING session_id`,
		at.UTC().Format(time.RFC3339Nano), reason, owed != nil, sinceMs, toMs, lines, id).Scan(&sessionID)
	ended := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("end join %d: %w", id, err)
	}
	if reason != LeaveMeetingEnded {
		if _, err := tx.Exec(`UPDATE joined_agents SET `+clearedFlight+` WHERE id = ?`, id); err != nil {
			return fmt.Errorf("end join %d: %w", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("end join %d: %w", id, err)
	}
	if ended {
		s.notifyJoinedAgentsChanged(sessionID)
	}
	return nil
}

// UncheckedJoinedAgents are the joins bound to a meeting whose binding no
// answer from Envoy has checked yet, oldest first.
func (s *SQLiteStore) UncheckedJoinedAgents() ([]JoinedAgent, error) {
	return s.joinedAgents(`session_id != '' AND checked = 0`)
}

// CheckJoinedAgent marks join id's binding to sessionID checked. It changes
// nothing once the join is no longer bound to sessionID.
func (s *SQLiteStore) CheckJoinedAgent(id int64, sessionID string) error {
	if _, err := s.db.Exec(`UPDATE joined_agents SET checked = 1 WHERE id = ? AND session_id = ?`, id, sessionID); err != nil {
		return fmt.Errorf("mark join %d to recorder session %s checked: %w", id, sessionID, err)
	}
	return nil
}

// UnbindJoinedAgent ends join id as one that heard no meeting, at at with
// LeaveSessionGone, unless it is no longer bound to sessionID: its agent went
// away before that meeting began, so no page may list it there. It clears the
// binding, the cursor, any owed last pointer and any flight, and reports
// whether it changed the row.
func (s *SQLiteStore) UnbindJoinedAgent(id int64, sessionID string, at time.Time) (bool, error) {
	result, err := s.db.Exec(`UPDATE joined_agents
		SET session_id = '', since_ms = 0, left_at = ?, leave_reason = ?, `+clearedOwed+`, `+clearedFlight+`
		WHERE id = ? AND session_id = ? AND session_id != ''`,
		at.UTC().Format(time.RFC3339Nano), LeaveSessionGone, id, sessionID)
	if err != nil {
		return false, fmt.Errorf("unbind join %d from recorder session %s: %w", id, sessionID, err)
	}
	unbound, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("unbind join %d from recorder session %s: %w", id, sessionID, err)
	}
	if unbound > 0 {
		s.notifyJoinedAgentsChanged(sessionID)
	}
	return unbound > 0, nil
}

// LeaveJoinedAgent ends agent's open join at at with LeaveMessage, clears
// any flight of it, writes order as its newest in the same transaction, and
// reports whether it ended one. It owes no last pointer, and the pointer
// whose send was out reaches the agent or does not: the agent asked to
// leave, so it needs no word of the lines it did not wait for.
func (s *SQLiteStore) LeaveJoinedAgent(agent string, at time.Time, order MessageOrder) (bool, error) {
	var ended []string
	err := s.withJoinOrder(agent, order, func(tx *sql.Tx) error {
		rows, err := tx.Query(`UPDATE joined_agents SET left_at = ?, leave_reason = ?, `+clearedFlight+`
			WHERE agent = ? AND left_at IS NULL
			RETURNING session_id`,
			at.UTC().Format(time.RFC3339Nano), LeaveMessage, agent)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var sessionID string
			if err := rows.Scan(&sessionID); err != nil {
				return err
			}
			ended = append(ended, sessionID)
		}
		return rows.Err()
	})
	if err != nil {
		return false, fmt.Errorf("end the join of agent %s: %w", agent, err)
	}
	for _, sessionID := range ended {
		s.notifyJoinedAgentsChanged(sessionID)
	}
	return len(ended) > 0, nil
}

// ForgetOwedPointer drops the owed last pointer: Envoy stored it, or the
// agent is gone.
func (s *SQLiteStore) ForgetOwedPointer(id int64) error {
	if _, err := s.db.Exec(`UPDATE joined_agents SET `+clearedOwed+` WHERE id = ?`, id); err != nil {
		return fmt.Errorf("forget the last pointer join %d is owed: %w", id, err)
	}
	return nil
}

func scanJoinedAgent(row interface{ Scan(...any) error }) (JoinedAgent, error) {
	var agent JoinedAgent
	var joinedAt string
	var leftAt sql.NullString
	var owed bool
	var pointer OwedPointer
	var out bool
	var flight PointerFlight
	if err := row.Scan(&agent.ID, &agent.Agent, &agent.Title, &agent.SessionID, &joinedAt, &leftAt, &agent.LeaveReason,
		&agent.SinceMs, &owed, &pointer.SinceMs, &pointer.ToMs, &pointer.Lines,
		&out, &flight.SinceMs, &flight.ToMs, &flight.Lines, &flight.Ended); err != nil {
		return JoinedAgent{}, fmt.Errorf("read a joined agent: %w", err)
	}
	var err error
	if agent.JoinedAt, err = time.Parse(time.RFC3339Nano, joinedAt); err != nil {
		return JoinedAgent{}, fmt.Errorf("read join %d's join time: %w", agent.ID, err)
	}
	if leftAt.Valid {
		if agent.LeftAt, err = time.Parse(time.RFC3339Nano, leftAt.String); err != nil {
			return JoinedAgent{}, fmt.Errorf("read join %d's leave time: %w", agent.ID, err)
		}
	}
	if owed {
		agent.Owed = &pointer
	}
	if out {
		agent.Flight = &flight
	}
	return agent, nil
}
