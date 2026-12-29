package storage

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// capturedLogs is a slog handler that keeps each record it is given.
type capturedLogs struct {
	mu      sync.Mutex
	records []slog.Record
}

func (*capturedLogs) Enabled(context.Context, slog.Level) bool { return true }

//nolint:gocritic // slog.Handler passes the record by value.
func (c *capturedLogs) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.records = append(c.records, r.Clone())
	return nil
}

func (c *capturedLogs) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *capturedLogs) WithGroup(string) slog.Handler      { return c }

// warnings are the attributes of each warning logged, as text.
func (c *capturedLogs) warnings() []map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []map[string]string
	for i := range c.records {
		r := &c.records[i]
		if r.Level != slog.LevelWarn {
			continue
		}
		attrs := map[string]string{}
		r.Attrs(func(a slog.Attr) bool {
			attrs[a.Key] = a.Value.String()
			return true
		})
		out = append(out, attrs)
	}
	return out
}

// TestTheEndLogsATimeItCannotRead fails if the end's write compares a held
// message whose stored time it cannot read, or counts a said row whose
// stored time it cannot read, without a warning in the log that names the
// session, and for a message its event id. The warning holds no words of the
// message. The control is the same end with every time readable, which logs
// no such warning.
//
// It swaps the process's default logger, so it does not run in parallel: Go
// runs it before any parallel test of the package resumes.
func TestTheEndLogsATimeItCannotRead(t *testing.T) {
	for _, c := range []struct {
		name                  string
		messageTime, saidTime bool // the stored time can be read
		wantMessage, wantRows bool
	}{
		{"control: every time can be read", true, true, false, false},
		{"a message whose time cannot be read", false, true, true, false},
		{"a said row whose time cannot be read", true, false, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			logs := &capturedLogs{}
			was := slog.Default()
			slog.SetDefault(slog.New(logs))
			t.Cleanup(func() { slog.SetDefault(was) })
			store := newTestSQLiteStore(t)
			recordSessions(t, store, "sess-1")
			message := addVoiceItem(t, store, VoiceItem{SessionID: "sess-1", Kind: "reply", At: recordStarted, Text: "The bridge is ready.",
				EventID: "evt-1", Target: "agent-1", Held: true})
			if !c.messageTime {
				unreadableTime(t, store, message)
			}
			words := addVoiceItem(t, store, saidRow("sess-1", "The review moved to Friday.", VoiceDeliveryUnknown, 7, recordStarted.Add(time.Second)))
			if !c.saidTime {
				unreadableTime(t, store, words)
			}
			endRecorded(t, store, "sess-1")
			var gotMessage, gotRows bool
			for _, attrs := range logs.warnings() {
				if attrs["session_id"] != "sess-1" {
					continue
				}
				for key, value := range attrs {
					if strings.Contains(strings.ToLower(value), "bridge") {
						t.Errorf("a warning of the end holds the message's words: %s=%q", key, value)
					}
				}
				switch {
				case attrs["event_id"] == "evt-1":
					gotMessage = true
				case attrs["rows"] == "1":
					gotRows = true
				}
			}
			if gotMessage != c.wantMessage {
				t.Errorf("the end logged a warning naming session sess-1 and message evt-1: %v, want %v (warnings %v)", gotMessage, c.wantMessage, logs.warnings())
			}
			if gotRows != c.wantRows {
				t.Errorf("the end logged a warning naming session sess-1 and 1 said row: %v, want %v (warnings %v)", gotRows, c.wantRows, logs.warnings())
			}
		})
	}
}
