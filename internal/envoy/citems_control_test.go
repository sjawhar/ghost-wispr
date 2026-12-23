//go:build citemscontrol

package envoy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestTheCItemsControlBuildDropsTheEmptiedVersion fails if the citemscontrol
// build sends the version a deletion made by emptying a meeting's notes; if
// it does not record that version published, so that a later sweep would
// send it; if it does not log the line the acceptance driver reads, with the
// meeting and the version; or if it drops a version that holds notes.
func TestTheCItemsControlBuildDropsTheEmptiedVersion(t *testing.T) {
	store := meetingStore(t)
	meetingWithNotes(t, store, "")
	if err := deleteInSession(store, "session-1"); err != nil {
		t.Fatal(err)
	}
	listener := newHubListener(t)
	var logged bytes.Buffer
	publisher := testPublisher(t, listener, store, WithLogger(slog.New(slog.NewJSONHandler(&logged, nil))))
	ctx := context.Background()
	for range 2 {
		if err := publisher.PublishPendingMeetingNotes(ctx); err != nil {
			t.Fatalf("PublishPendingMeetingNotes: %v", err)
		}
	}

	sent := listener.requests()
	if len(sent) != 1 || payloadOf(t, sent[0])["version"] != "1" {
		t.Fatalf("publishes = %d, want version 1 alone", len(sent))
	}
	if version, status := meetingStatus(t, store); version != 2 || status != storage.EnvoyPublishPublished {
		t.Errorf("meeting announcement = version %d %q, want the dropped version 2 recorded %q", version, status, storage.EnvoyPublishPublished)
	}
	if pending, err := store.PendingMeetingAnnouncements(ctx); err != nil || len(pending) != 0 {
		t.Errorf("pending announcements = %+v, %v; want none", pending, err)
	}
	var lines []map[string]any
	scanner := bufio.NewScanner(&logged)
	for scanner.Scan() {
		var line map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			t.Fatalf("log line %q: %v", scanner.Text(), err)
		}
		if line["msg"] == "citemscontrol: meeting notes announcement not sent" {
			lines = append(lines, line)
		}
	}
	if len(lines) != 1 || lines[0]["meeting_id"] != testMeetingID || lines[0]["version"] != float64(2) {
		t.Errorf("control log lines = %v, want one for %s version 2", lines, testMeetingID)
	}
}
