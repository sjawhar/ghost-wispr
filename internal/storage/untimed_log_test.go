package storage

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/logtest"
)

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
			logs := logtest.Capture(t)
			store := newTestSQLiteStore(t)
			recordSessions(t, store, "sess-1")
			message := holdReply(t, store, "sess-1", "agent-1", "evt-1")
			if !c.messageTime {
				unreadableTime(t, store, message)
			}
			words := addVoiceItem(t, store, saidRow("sess-1", "The review moved to Friday.", VoiceDeliveryUnknown, 7, recordStarted.Add(time.Second)))
			if !c.saidTime {
				unreadableTime(t, store, words)
			}
			endRecorded(t, store, "sess-1")
			var gotMessage, gotRows bool
			warnings := logs.At(slog.LevelWarn)
			for _, warning := range warnings {
				if warning.Attrs["session_id"] != "sess-1" {
					continue
				}
				for key, value := range warning.Attrs {
					if strings.Contains(strings.ToLower(fmt.Sprint(value)), "bridge") {
						t.Errorf("a warning of the end holds the message's words: %s=%q", key, value)
					}
				}
				// A number arrives as JSON's, so rows is compared as text.
				switch {
				case warning.Attrs["event_id"] == "evt-1":
					gotMessage = true
				case fmt.Sprint(warning.Attrs["rows"]) == "1":
					gotRows = true
				}
			}
			if gotMessage != c.wantMessage {
				t.Errorf("the end logged a warning naming session sess-1 and message evt-1: %v, want %v (warnings %+v)", gotMessage, c.wantMessage, warnings)
			}
			if gotRows != c.wantRows {
				t.Errorf("the end logged a warning naming session sess-1 and 1 said row: %v, want %v (warnings %+v)", gotRows, c.wantRows, warnings)
			}
		})
	}
}
