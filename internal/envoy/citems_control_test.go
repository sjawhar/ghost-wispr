//go:build citemscontrol

package envoy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// driverMeetingFileVariable is the variable the acceptance driver names the
// control meeting's file by (deploy/pi/accept-meeting.sh).
const driverMeetingFileVariable = "GHOST_WISPR_CITEMS_CONTROL_MEETING_FILE"

// otherMeetingEmptied records a second meeting, three hours after the test
// meeting, with session session-2 and a first notes version, then empties
// its notes by a deletion in session-2, so that its version 2 waits to be
// announced. It returns the meeting's id.
func otherMeetingEmptied(t *testing.T, store *storage.SQLiteStore) string {
	t.Helper()
	ctx := t.Context()
	start := meetingStart.Add(3 * time.Hour)
	m, err := store.OpenMeeting(ctx, start, "")
	if err != nil {
		t.Fatalf("OpenMeeting: %v", err)
	}
	if err := store.CreateSession("session-2", start.Add(10*time.Second)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := store.EndSession("session-2", start.Add(20*time.Minute), "", ""); err != nil {
		t.Fatalf("EndSession: %v", err)
	}
	if err := store.CloseMeeting(ctx, m.ID, start.Add(25*time.Minute), storage.MeetingEndSilence); err != nil {
		t.Fatalf("CloseMeeting: %v", err)
	}
	generation, err := store.StartMeetingNotes(ctx, m.ID)
	if err != nil {
		t.Fatalf("StartMeetingNotes: %v", err)
	}
	notes := &storage.Notes{BottomLine: []string{"Priya moves the billing review to Thursday."}}
	if version, err := store.StoreMeetingNotesMadeBy(ctx, m.ID, generation, "Billing review", notesModel, notes); err != nil || version != 1 {
		t.Fatalf("StoreMeetingNotes = %d, %v; want version 1", version, err)
	}
	if err := deleteInSession(store, "session-2"); err != nil {
		t.Fatal(err)
	}
	return m.ID
}

// controlLogLines are the lines of logged that say the control build did not
// send an announcement.
func controlLogLines(t *testing.T, logged *bytes.Buffer) []map[string]any {
	t.Helper()
	var lines []map[string]any
	scanner := bufio.NewScanner(logged)
	for scanner.Scan() {
		var line map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			t.Fatalf("log line %q: %v", scanner.Text(), err)
		}
		if line["msg"] == "citemscontrol: meeting notes announcement not sent" {
			lines = append(lines, line)
		}
	}
	return lines
}

// sentVersions lists each publish of sent as its meeting and version.
func sentVersions(t *testing.T, sent []map[string]any) [][2]string {
	t.Helper()
	var versions [][2]string
	for _, body := range sent {
		payload := payloadOf(t, body)
		versions = append(versions, [2]string{payload["meeting_id"], payload["version"]})
	}
	return versions
}

// TestTheCItemsControlBuildDropsOnlyTheNamedMeetingsEmptiedVersion fails if
// the citemscontrol build sends the version a deletion made by emptying the
// notes of the meeting its control file names; if it does not record that
// version published, so that a later sweep would send it; if it does not log
// the line the acceptance driver reads, with the meeting and the version; if
// it drops a version that holds notes; or if it drops another meeting's
// emptied version, which must be sent and recorded as in any build. The file
// is written after the publisher starts, as the driver writes it once its
// meeting has an id.
func TestTheCItemsControlBuildDropsOnlyTheNamedMeetingsEmptiedVersion(t *testing.T) {
	store := meetingStore(t)
	meetingWithNotes(t, store, "")
	if err := deleteInSession(store, "session-1"); err != nil {
		t.Fatal(err)
	}
	other := otherMeetingEmptied(t, store)
	file := filepath.Join(t.TempDir(), "control-meeting")
	t.Setenv(driverMeetingFileVariable, file)
	listener := newHubListener(t)
	var logged bytes.Buffer
	publisher := testPublisher(t, listener, store, WithLogger(slog.New(slog.NewJSONHandler(&logged, nil))))
	if err := os.WriteFile(file, []byte(testMeetingID+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for range 2 {
		if err := publisher.PublishPendingMeetingNotes(ctx); err != nil {
			t.Fatalf("PublishPendingMeetingNotes: %v", err)
		}
	}

	got := sentVersions(t, listener.requests())
	want := [][2]string{{testMeetingID, "1"}, {other, "1"}, {other, "2"}}
	if !slices.Equal(got, want) {
		t.Fatalf("publishes = %v, want %v: the named meeting's emptied version 2 alone dropped", got, want)
	}
	if version, status := meetingStatus(t, store); version != 2 || status != storage.EnvoyPublishPublished {
		t.Errorf("meeting announcement = version %d %q, want the dropped version 2 recorded %q", version, status, storage.EnvoyPublishPublished)
	}
	if m, err := store.Meeting(ctx, other); err != nil || m.NotesVersion != 2 || m.EnvoyPublishStatus != storage.EnvoyPublishPublished {
		t.Errorf("other meeting = version %d %q, %v; want its sent version 2 recorded %q", m.NotesVersion, m.EnvoyPublishStatus, err, storage.EnvoyPublishPublished)
	}
	if pending, err := store.PendingMeetingAnnouncements(ctx); err != nil || len(pending) != 0 {
		t.Errorf("pending announcements = %+v, %v; want none", pending, err)
	}
	lines := controlLogLines(t, &logged)
	if len(lines) != 1 || lines[0]["meeting_id"] != testMeetingID || lines[0]["version"] != float64(2) {
		t.Errorf("control log lines = %v, want one for %s version 2", lines, testMeetingID)
	}
}

// TestTheCItemsControlBuildDropsNothingWithoutAMeeting fails if the
// citemscontrol build drops an emptied version of a meeting its control file
// does not name: the variable unset, its file missing, the file empty, or
// the file naming another meeting.
func TestTheCItemsControlBuildDropsNothingWithoutAMeeting(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T)
	}{
		{"variable unset", func(t *testing.T) {
			t.Setenv(driverMeetingFileVariable, "")
			if err := os.Unsetenv(driverMeetingFileVariable); err != nil {
				t.Fatal(err)
			}
		}},
		{"file missing", func(t *testing.T) {
			t.Setenv(driverMeetingFileVariable, filepath.Join(t.TempDir(), "control-meeting"))
		}},
		{"file empty", func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "control-meeting")
			if err := os.WriteFile(file, []byte(" \n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv(driverMeetingFileVariable, file)
		}},
		{"file names another meeting", func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "control-meeting")
			if err := os.WriteFile(file, []byte("meeting-20261231T090000Z\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv(driverMeetingFileVariable, file)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := meetingStore(t)
			meetingWithNotes(t, store, "")
			if err := deleteInSession(store, "session-1"); err != nil {
				t.Fatal(err)
			}
			tc.setup(t)
			listener := newHubListener(t)
			var logged bytes.Buffer
			publisher := testPublisher(t, listener, store, WithLogger(slog.New(slog.NewJSONHandler(&logged, nil))))
			if err := publisher.PublishPendingMeetingNotes(context.Background()); err != nil {
				t.Fatalf("PublishPendingMeetingNotes: %v", err)
			}
			got := sentVersions(t, listener.requests())
			if len(got) != 2 || got[1] != [2]string{testMeetingID, "2"} {
				t.Errorf("publishes = %v, want versions 1 and 2 of %s", got, testMeetingID)
			}
			if lines := controlLogLines(t, &logged); len(lines) != 0 {
				t.Errorf("control log lines = %v, want none", lines)
			}
		})
	}
}
