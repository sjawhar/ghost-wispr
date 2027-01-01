package phone

import (
	"encoding/json"
	"maps"
	"os"
	"sync"
	"time"
)

// AuditEvent is one line of the audit log.
type AuditEvent struct {
	At     time.Time      `json:"at"`
	Call   string         `json:"call,omitempty"`
	Event  string         `json:"event"`
	Fields map[string]any `json:"fields,omitempty"`
}

// Audit is the phone voice's audit log: one JSON line for each function
// call, write, undo, send, failure, false claim and echo, appended to a file
// on the devbox and kept in memory for the tests and the status page.
type Audit struct {
	mu     sync.Mutex
	file   *os.File
	now    func() time.Time
	events []AuditEvent
	logf   func(string, ...any)
}

// auditKept is how many events the log keeps in memory.
const auditKept = 2000

// OpenAudit appends to the file at path; "" keeps the log in memory only.
func OpenAudit(path string, logf func(string, ...any)) (*Audit, error) {
	a := &Audit{now: time.Now, logf: logf}
	if path != "" {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		a.file = f
	}
	return a, nil
}

// Write appends an event of call (a call's id, or "" for the program's own).
func (a *Audit) Write(call, event string, fields map[string]any) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	e := AuditEvent{At: a.now().UTC(), Call: call, Event: event, Fields: maps.Clone(fields)}
	a.events = append(a.events, e)
	if len(a.events) > auditKept {
		a.events = a.events[len(a.events)-auditKept:]
	}
	if a.file == nil {
		return
	}
	line, err := json.Marshal(e)
	if err != nil {
		return
	}
	if _, err := a.file.Write(append(line, '\n')); err != nil && a.logf != nil {
		a.logf("audit: write: %v", err)
	}
}

// Events returns a copy of the events kept in memory, oldest first.
func (a *Audit) Events() []AuditEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]AuditEvent, len(a.events))
	copy(out, a.events)
	return out
}

// Close closes the file.
func (a *Audit) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.file == nil {
		return nil
	}
	err := a.file.Close()
	a.file = nil
	return err
}
