package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// MemoryStore keeps a conversation's write record without a recording.
// Its zero value is ready for use.
type MemoryStore struct {
	mu   sync.Mutex
	rows []storage.VoiceItem
}

//nolint:gocritic // Store takes VoiceItem by value.
func (m *MemoryStore) AddVoiceItem(row storage.VoiceItem) (int64, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	row.ID = int64(len(m.rows)) + 1
	m.rows = append(m.rows, row)
	return row.ID, true, nil
}

func (m *MemoryStore) SetVoiceItem(id int64, u *storage.VoiceItemUpdate) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id <= 0 || id > int64(len(m.rows)) || u == nil {
		return fmt.Errorf("cannot update voice record row %d", id)
	}
	r := &m.rows[id-1]
	r.Status = cmp.Or(u.Status, r.Status)
	r.Link = cmp.Or(u.Link, r.Link)
	r.Reason = cmp.Or(u.Reason, r.Reason)
	r.Text = cmp.Or(u.Text, r.Text)
	r.Target = cmp.Or(u.Target, r.Target)
	r.EventID = cmp.Or(u.EventID, r.EventID)
	return nil
}

func (m *MemoryStore) VoiceItems(session string) ([]storage.VoiceItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var rows []storage.VoiceItem
	for i := range m.rows {
		if m.rows[i].SessionID == session {
			rows = append(rows, m.rows[i])
		}
	}
	return rows, nil
}

func actKind(name string) string {
	if name == "ask_agent" || name == "tell_agent" {
		return "message"
	}
	return "write"
}

// addActRow records the attempted act before a writer may run. A missing
// recording is rejected here by the recording store's foreign key.
func (s *Set) addActRow(call *Call, update *storage.VoiceItemUpdate) (int64, error) {
	if s.actConfig.Store == nil {
		return 0, errors.New("the voice record is unavailable; nothing was written")
	}
	at := call.At
	if at.IsZero() {
		at = s.clock()
	}
	arguments := string(call.Args)
	id, inserted, err := s.actConfig.Store.AddVoiceItem(storage.VoiceItem{
		SessionID: call.SessionID, Exchange: call.Exchange, At: at, Kind: actKind(call.Name),
		Name: call.Name, Act: call.act, Status: update.Status, Reason: update.Reason,
		Text: update.Text, Target: update.Target, Arguments: &arguments,
	})
	if err == nil && !inserted {
		err = errors.New("the act was not recorded; nothing was sent")
	}
	return id, err
}

// ReserveWrite records an own-line write in request order before it runs in
// a goroutine. An immediate undo can then see it even during target lookup.
func (s *Set) ReserveWrite(call *Call) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if call.rowID != 0 {
		return nil
	}
	s.actNumbers[call.SessionID]++
	call.act = fmt.Sprintf("w%d", s.actNumbers[call.SessionID])
	u := storage.VoiceItemUpdate{Status: string(StatusHeld)}
	if call.Name == "undo" && s.actConfig.UndoLastWrite {
		var args actArgs
		if len(call.Args) == 0 || decodeArgs(call, &args) == nil {
			row, err := s.undoTarget(call.SessionID, strings.ToLower(strings.TrimSpace(args.Act)), s.liveActsLocked(call.SessionID, ""), call.act)
			if err != nil {
				r := undoRefused(err)
				call.undoRefused = &r
			} else {
				call.undoClaim = row.Act
				u.Target = row.Act
			}
		}
	}
	id, err := s.addActRow(call, &u)
	call.rowID = id
	return err
}

func (s *Set) heldActRow(call *Call, target, text string) (int64, error) {
	u := storage.VoiceItemUpdate{Status: string(StatusHeld), Target: target, Text: text}
	if call.rowID != 0 {
		return call.rowID, s.actConfig.Store.SetVoiceItem(call.rowID, &u)
	}
	return s.addActRow(call, &u)
}

// RecordWrite runs a write specific to the phone and settles the reserved row.
func (s *Set) RecordWrite(ctx context.Context, call *Call, run func(context.Context) Result) Result {
	if err := s.ReserveWrite(call); err != nil {
		return errorResult(err)
	}
	if s.actConfig.KeepWrites {
		ctx = context.WithoutCancel(ctx)
	}
	r := run(ctx)
	if err := s.actConfig.Store.SetVoiceItem(call.rowID, &storage.VoiceItemUpdate{Status: string(r.Status)}); err != nil {
		s.logError("voice: recording act status", call.act, err)
	}
	return r
}

// DescribeWrite gives a phone-specific write its display text and act ID.
func (s *Set) DescribeWrite(call *Call, on, text string) (string, error) {
	return call.act, s.actConfig.Store.SetVoiceItem(call.rowID, &storage.VoiceItemUpdate{Target: on, Text: text})
}

// RecordedWrite finds the row reserved for call and its display target.
func (s *Set) RecordedWrite(call *Call) (storage.VoiceItem, string, bool) {
	rows, err := s.actConfig.Store.VoiceItems(call.SessionID)
	if err == nil {
		for i := range rows {
			if rows[i].ID == call.rowID {
				row := &rows[i]
				target := row
				if row.Name == "undo" {
					target = recordedActs(rows)[row.Target]
				}
				return *row, s.displayWriteTarget(target), true
			}
		}
	}
	return storage.VoiceItem{}, "", false
}

func recordedActs(rows []storage.VoiceItem) map[string]*storage.VoiceItem {
	byAct := make(map[string]*storage.VoiceItem, len(rows))
	for i := range rows {
		if r := &rows[i]; r.Kind == "write" || r.Kind == "message" {
			byAct[r.Act] = r
		}
	}
	return byAct
}

func (s *Set) displayWriteTarget(row *storage.VoiceItem) string {
	if row == nil {
		return ""
	}
	if person, ok := s.actConfig.Agents.(PersonAgents); ok && row.Kind == "message" && row.Target != "" {
		return person.Title(row.Target)
	}
	if row.Name == "file_issue" && row.Link != "" {
		return strings.TrimPrefix(row.Link, "dispatch://")
	}
	return row.Target
}

func registerSent(s *Set, cfg *Config) {
	_, personWriter := cfg.Writer.(ThreadWriter)
	_, personAgents := cfg.Agents.(PersonAgents)
	if cfg.Store != nil && (personWriter || personAgents) {
		s.handlers["sent"] = handler{function: Function{Name: "sent", Description: "Read the conversation's writes in order and how each ended. Use it when asked what was sent, answered or changed.", Parameters: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)}, run: s.sent}
	}
}

func (s *Set) sent(_ context.Context, c *Call) Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.actConfig.Store.VoiceItems(c.SessionID)
	if err != nil {
		return errorResult(err)
	}
	live := s.liveActsLocked(c.SessionID, "")
	if s.actConfig.UndoLastWrite {
		pendingUndos(rows, &live, c.SessionID, "")
	}
	undone := recordedUndos(rows, c.SessionID)
	byAct := recordedActs(rows)
	writes := make([]map[string]string, 0, len(byAct))
	for i := range rows {
		r := &rows[i]
		if r.Kind != "write" && r.Kind != "message" {
			continue
		}
		target := r
		if r.Name == "undo" {
			target = byAct[r.Target]
		}
		on := s.displayWriteTarget(target)
		state := r.Status
		switch state {
		case string(StatusOK):
			state = "done"
		case string(StatusRefused):
			if r.Name == "file_issue" && r.Link != "" {
				state = "already filed"
			}
		case string(StatusHeld):
			state = "still being made"
		case string(StatusError):
			state = "failed"
		}
		switch {
		case byAct[cmp.Or(undone[r.Act], live.undone[r.Act])] != nil:
			state = "taken back"
			if reason := byAct[cmp.Or(undone[r.Act], live.undone[r.Act])].Reason; strings.HasPrefix(reason, waitingPrefix) {
				state += ", but the agent did not have the word of it when it was sent: " + strings.TrimPrefix(reason, waitingPrefix)
			}
		case live.undoing[r.Act] != "":
			state = "being taken back"
		case strings.HasPrefix(r.Reason, waitingPrefix):
			state += ", but the agent did not have it when it was sent: " + strings.TrimPrefix(r.Reason, waitingPrefix)
		}
		text := undoText(r)
		if s.actConfig.Signature != "" {
			text = strings.TrimSuffix(text, "\n\n"+s.actConfig.Signature)
		}
		what := []rune(text)
		if len(what) > 200 {
			what = append(what[:200:200], '…')
		}
		writes = append(writes, map[string]string{"act": r.Act, "function": r.Name, "on": on, "what": string(what), "state": state, "link": r.Link})
	}
	return jsonResult(map[string]any{"writes": writes})
}

const waitingPrefix = "Waiting for delivery: "

// pendingUndos reports own-line undos reserved before their goroutines start.
func pendingUndos(rows []storage.VoiceItem, live *liveActs, session, self string) {
	for i := range rows {
		r := &rows[i]
		if r.SessionID == session && r.Kind == "write" && r.Name == "undo" &&
			r.Status == string(StatusHeld) && r.Target != "" && r.Act != self {
			live.undoing[r.Target] = r.Act
		}
	}
}
