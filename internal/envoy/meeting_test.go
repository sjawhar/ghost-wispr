package envoy

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

const (
	plantedSentence = "Aditya says the launch slips to March because the vendor failed."
	plantedTitle    = "Vendor slip planning"
	testMeetingID   = "meeting-20261110T114500Z"
	notesModel      = "notes-model-1"
)

// plantedWords are the words of the test meeting: no byte sent to Envoy may
// hold one.
var plantedWords = []string{plantedSentence, plantedTitle, "Aditya", "Jason", "launch", "March", "vendor", "Vendor", "slip"}

var meetingStart = time.Date(2026, 11, 10, 11, 45, 0, 0, time.UTC)

func meetingStore(t *testing.T) *storage.SQLiteStore {
	t.Helper()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// meetingWithNotes records the meeting testMeetingID for calendar event
// eventID ("" for an office meeting), from meetingStart to 55 minutes later.
// It holds session session-1, whose transcript and summary are
// plantedSentence, and names issue LINUX-2718. Its first notes version,
// made by notesModel, holds plantedSentence or plantedTitle in each field of
// words, and names LINUX-2717 as well.
func meetingWithNotes(t *testing.T, store *storage.SQLiteStore, eventID string) {
	t.Helper()
	ctx := t.Context()
	m, err := store.OpenMeeting(ctx, meetingStart, eventID)
	if err != nil {
		t.Fatalf("OpenMeeting: %v", err)
	}
	if m.ID != testMeetingID {
		t.Fatalf("meeting id = %q, want %q", m.ID, testMeetingID)
	}
	if err := store.CreateSession("session-1", meetingStart.Add(30*time.Second)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := store.AppendSegment("session-1", transcribe.Segment{Text: plantedSentence, EndTime: 5, Timestamp: meetingStart.Add(time.Minute)}); err != nil {
		t.Fatalf("AppendSegment: %v", err)
	}
	if err := store.EndSession("session-1", meetingStart.Add(45*time.Minute), "", ""); err != nil {
		t.Fatalf("EndSession: %v", err)
	}
	if err := store.UpdateSummaryAtGeneration("session-1", plantedTitle, plantedSentence, storage.SummaryCompleted, "default", "{}", "", 0); err != nil {
		t.Fatalf("UpdateSummaryAtGeneration: %v", err)
	}
	if err := store.CloseMeeting(ctx, m.ID, meetingStart.Add(55*time.Minute), storage.MeetingEndSilence); err != nil {
		t.Fatalf("CloseMeeting: %v", err)
	}
	if err := store.AddMeetingIssue(ctx, m.ID, "LINUX-2718", storage.MeetingIssueSpoken); err != nil {
		t.Fatalf("AddMeetingIssue: %v", err)
	}
	generation, err := store.StartMeetingNotes(ctx, m.ID)
	if err != nil {
		t.Fatalf("StartMeetingNotes: %v", err)
	}
	notes := &storage.Notes{
		Attendees:     []storage.NotesAttendee{{Name: "Aditya", HowNamed: storage.NamedMentioned}, {Name: "Jason", HowNamed: storage.NamedInferred}},
		BottomLine:    []string{plantedSentence, plantedSentence, plantedSentence},
		Decisions:     []storage.NotesDecision{{Text: plantedSentence, Status: storage.DecisionDecided, Time: "0:01:00"}},
		ActionItems:   []storage.NotesActionItem{{Text: plantedSentence, Owner: "Aditya", Due: "2026-11-20", Time: "0:01:00"}},
		OpenQuestions: []storage.NotesQuestion{{Text: plantedSentence, Owner: "Jason", Time: "0:01:00"}},
		Topics:        []storage.NotesTopic{{Title: plantedTitle, Body: plantedSentence}},
		Issues:        []string{"LINUX-2717"},
	}
	if version, err := store.StoreMeetingNotesMadeBy(ctx, m.ID, generation, plantedTitle, notesModel, notes); err != nil || version != 1 {
		t.Fatalf("StoreMeetingNotes = %d, %v; want version 1", version, err)
	}
}

// deleteInSession stands in for a deletion in session id ("Delete text"),
// which moves the session's deletion generation. It returns an error rather
// than failing the test, since the hub's handler runs it too.
func deleteInSession(store *storage.SQLiteStore, id string) error {
	if _, err := store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete in session %s: %w", id, err)
	}
	return nil
}

func meetingStatus(t *testing.T, store *storage.SQLiteStore) (version int, status string) {
	t.Helper()
	m, err := store.Meeting(t.Context(), testMeetingID)
	if err != nil {
		t.Fatalf("Meeting: %v", err)
	}
	return m.NotesVersion, m.EnvoyPublishStatus
}

// meetingKey is the idempotency key of version of the test meeting's notes,
// named by C3's delivery key.
func meetingKey(version string) string {
	return uuid.NewSHA1(keyNamespace, []byte("meeting:"+testMeetingID+".summary_ready."+version)).String()
}

// assertNoMeetingWords fails t if any field of publish body, the payload
// included, holds a word of the test meeting.
func assertNoMeetingWords(t *testing.T, body map[string]any) {
	t.Helper()
	for field, value := range body {
		text, _ := value.(string)
		for _, words := range plantedWords {
			if strings.Contains(text, words) {
				t.Errorf("publish %s carries the meeting's words %q: %s", field, words, text)
			}
		}
	}
}

// TestAMeetingVersionIsAnnouncedOnceWithItsFieldsAndNoWords fails if a
// version of a meeting's notes is not sent as summary_ready under the
// delivery key meeting:<id>.summary_ready.<version>, with the meeting's first
// session and its link, its notes version, the meeting_notes preset and the
// model that made it, its times, its id, its link, its calendar event and
// the issues the notes name; if any byte sent holds a word of the meeting
// (its notes, its title, or its session's transcript or summary); if it is
// not recorded published; or if a second publish of the version, direct or
// by the sweep, sends it again.
func TestAMeetingVersionIsAnnouncedOnceWithItsFieldsAndNoWords(t *testing.T) {
	for _, tc := range []struct{ name, eventID string }{{"office", ""}, {"calendar event", "evt0001_20261110T114500Z"}} {
		t.Run(tc.name, func(t *testing.T) {
			store := meetingStore(t)
			meetingWithNotes(t, store, tc.eventID)
			listener := newHubListener(t)
			publisher := testPublisher(t, listener, store, WithPublicURL("https://ghost-wispr.example.ts.net/"))
			publisher.client.now = func() time.Time { return meetingStart.Add(time.Hour) }
			ctx := context.Background()

			if err := publisher.PublishMeetingNotes(ctx, testMeetingID); err != nil {
				t.Fatalf("PublishMeetingNotes: %v", err)
			}
			if err := publisher.PublishMeetingNotes(ctx, testMeetingID); err != nil {
				t.Fatalf("PublishMeetingNotes again: %v", err)
			}
			if err := publisher.PublishPendingMeetingNotes(ctx); err != nil {
				t.Fatalf("PublishPendingMeetingNotes: %v", err)
			}
			sent := listener.requests()
			if len(sent) != 1 {
				t.Fatalf("publishes of version 1 = %d, want 1", len(sent))
			}
			body := sent[0]
			assertNoMeetingWords(t, body)
			if got, want := body["idempotency_key"], meetingKey("1"); got != want {
				t.Errorf("idempotency_key = %v, want %s, named by meeting:%s.summary_ready.1", got, want, testMeetingID)
			}
			want := map[string]string{
				"event_type":     "summary_ready",
				"payload_type":   "summary_ready",
				"session_id":     "session-1",
				"session_url":    "https://ghost-wispr.example.ts.net/api/sessions/session-1",
				"started_at":     "2026-11-10T11:45:00Z",
				"ended_at":       "2026-11-10T12:40:00Z",
				"duration":       "3300",
				"created_at":     "2026-11-10T12:45:00Z",
				"version":        "1",
				"summary_model":  notesModel,
				"summary_preset": "meeting_notes",
				"meeting_id":     testMeetingID,
				"meeting_url":    "https://ghost-wispr.example.ts.net/api/meetings/" + testMeetingID,
				"issues":         "LINUX-2718,LINUX-2717",
			}
			if tc.eventID != "" {
				want["event_id"] = tc.eventID
			}
			if payload := payloadOf(t, body); !reflect.DeepEqual(payload, want) {
				t.Errorf("payload = %#v, want %#v", payload, want)
			}
			if version, status := meetingStatus(t, store); version != 1 || status != storage.EnvoyPublishPublished {
				t.Errorf("meeting announcement = version %d %q, want version 1 %q", version, status, storage.EnvoyPublishPublished)
			}
		})
	}
}

// TestAnEmptiedVersionIsAnnounced fails if the version a deletion makes by
// emptying a meeting's notes is not announced, or is announced twice, or
// without its own key, its version, the meeting's issues, the meeting_notes
// preset and its first session's link, or with a model, since no model made
// it; or if a meeting with no session left (each one deleted) cannot
// announce it: its session_id then holds the meeting's id, and it has no
// session link.
func TestAnEmptiedVersionIsAnnounced(t *testing.T) {
	for _, tc := range []struct {
		name       string
		delete     func(t *testing.T, store *storage.SQLiteStore)
		sessionID  string
		sessionURL string
	}{
		{"a deletion in a session", func(t *testing.T, store *storage.SQLiteStore) {
			if err := deleteInSession(store, "session-1"); err != nil {
				t.Fatal(err)
			}
		}, "session-1", "https://ghost-wispr.example.ts.net/api/sessions/session-1"},
		{"each session deleted", func(t *testing.T, store *storage.SQLiteStore) {
			if _, err := store.DeleteSession("session-1", t.TempDir()); err != nil {
				t.Fatalf("DeleteSession: %v", err)
			}
		}, testMeetingID, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := meetingStore(t)
			meetingWithNotes(t, store, "")
			listener := newHubListener(t)
			publisher := testPublisher(t, listener, store, WithPublicURL("https://ghost-wispr.example.ts.net"))
			ctx := context.Background()
			if err := publisher.PublishMeetingNotes(ctx, testMeetingID); err != nil {
				t.Fatalf("control: PublishMeetingNotes of version 1: %v", err)
			}

			tc.delete(t, store)
			if version, status := meetingStatus(t, store); version != 2 || status != storage.EnvoyPublishPending {
				t.Fatalf("control: meeting after the deletion = version %d %q, want version 2 pending", version, status)
			}
			for range 2 {
				if err := publisher.PublishPendingMeetingNotes(ctx); err != nil {
					t.Fatalf("PublishPendingMeetingNotes: %v", err)
				}
			}
			sent := listener.requests()
			if len(sent) != 2 {
				t.Fatalf("publishes = %d, want version 1 and the emptied version 2 once each", len(sent))
			}
			body := sent[1]
			assertNoMeetingWords(t, body)
			if got, want := body["idempotency_key"], meetingKey("2"); got != want {
				t.Errorf("idempotency_key = %v, want %s, named by meeting:%s.summary_ready.2", got, want, testMeetingID)
			}
			payload := payloadOf(t, body)
			for key, want := range map[string]string{
				"session_id":     tc.sessionID,
				"session_url":    tc.sessionURL,
				"version":        "2",
				"meeting_id":     testMeetingID,
				"issues":         "LINUX-2718",
				"started_at":     "2026-11-10T11:45:00Z",
				"summary_model":  "",
				"summary_preset": "meeting_notes",
			} {
				if got := payload[key]; got != want {
					t.Errorf("emptied version's payload %s = %q, want %q", key, got, want)
				}
			}
			if version, status := meetingStatus(t, store); version != 2 || status != storage.EnvoyPublishPublished {
				t.Errorf("meeting announcement = version %d %q, want version 2 %q", version, status, storage.EnvoyPublishPublished)
			}
		})
	}
}

// TestASessionInAMeetingDoesNotAnnounceItself fails if a session that
// belongs to a meeting sends its own summary_ready (its meeting announces the
// notes), or is not recorded skipped, so that the session sweep selects it
// again. Its control, a session in no meeting, fails if that session is not
// announced as before, under its own key, with no meeting field.
func TestASessionInAMeetingDoesNotAnnounceItself(t *testing.T) {
	store := meetingStore(t)
	meetingWithNotes(t, store, "")
	outside := meetingStart.Add(2 * time.Hour)
	if err := store.CreateSession("session-2", outside); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := store.EndSession("session-2", outside.Add(10*time.Minute), "", ""); err != nil {
		t.Fatalf("EndSession: %v", err)
	}
	if err := store.UpdateSummaryAtGeneration("session-2", "Title", "A summary.", storage.SummaryCompleted, "default", "{}", "", 0); err != nil {
		t.Fatalf("UpdateSummaryAtGeneration: %v", err)
	}
	ids, err := store.GetSessionsNeedingEnvoyPublish()
	if err != nil || !slices.Equal(ids, []string{"session-1", "session-2"}) {
		t.Fatalf("control: sessions needing an Envoy publish = %v, %v; want both", ids, err)
	}
	listener := newHubListener(t)
	publisher := testPublisher(t, listener, store)
	ctx := context.Background()
	for _, id := range ids {
		if err := publisher.PublishSummaryReady(ctx, id); err != nil {
			t.Fatalf("PublishSummaryReady(%s): %v", id, err)
		}
	}

	sent := listener.requests()
	if len(sent) != 1 {
		t.Fatalf("summary_ready publishes = %d, want the one of session-2, outside the meeting", len(sent))
	}
	payload := payloadOf(t, sent[0])
	if payload["session_id"] != "session-2" {
		t.Fatalf("the publish is of session %q, want session-2", payload["session_id"])
	}
	for _, key := range []string{"meeting_id", "meeting_url", "event_id", "issues"} {
		if value, ok := payload[key]; ok {
			t.Errorf("the summary_ready of a session in no meeting has %s = %q, want it absent", key, value)
		}
	}
	session2, err := store.GetSession("session-2")
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	version := strconv.Itoa(session2.SummaryVersion)
	if payload["version"] != version {
		t.Errorf("session-2's version = %q, want its summary version %s", payload["version"], version)
	}
	if got, want := sent[0]["idempotency_key"], uuid.NewSHA1(keyNamespace, []byte("session-2.summary_ready."+version)).String(); got != want {
		t.Errorf("session-2's idempotency_key = %v, want %s, named by session-2.summary_ready.%s", got, want, version)
	}
	if sess, err := store.GetSession("session-1"); err != nil || sess.EnvoyPublishStatus != storage.EnvoyPublishSkipped {
		t.Errorf("session-1's envoy_publish_status = %q, %v; want %q", sess.EnvoyPublishStatus, err, storage.EnvoyPublishSkipped)
	}
	if ids, err := store.GetSessionsNeedingEnvoyPublish(); err != nil || len(ids) != 0 {
		t.Errorf("sessions needing an Envoy publish after the sweep = %v, %v; want none", ids, err)
	}
}

// TestAFailedMeetingAnnouncementIsSentAgainBySweep fails if an announcement
// the hub refused is not recorded failed at its version, or if the sweep
// does not send it again under the same key and record it published.
func TestAFailedMeetingAnnouncementIsSentAgainBySweep(t *testing.T) {
	store := meetingStore(t)
	meetingWithNotes(t, store, "")
	listener := newHubListener(t, http.StatusBadRequest)
	publisher := testPublisher(t, listener, store)
	ctx := context.Background()

	if err := publisher.PublishMeetingNotes(ctx, testMeetingID); err == nil {
		t.Fatal("PublishMeetingNotes succeeded, want the hub's 400")
	}
	if version, status := meetingStatus(t, store); version != 1 || status != storage.EnvoyPublishFailed {
		t.Fatalf("meeting after the refusal = version %d %q, want version 1 %q", version, status, storage.EnvoyPublishFailed)
	}
	for range 2 {
		if err := publisher.PublishPendingMeetingNotes(ctx); err != nil {
			t.Fatalf("PublishPendingMeetingNotes: %v", err)
		}
	}
	sent := listener.requests()
	if len(sent) != 2 {
		t.Fatalf("publishes = %d, want the refused one and the sweep's", len(sent))
	}
	if sent[0]["idempotency_key"] != meetingKey("1") || sent[1]["idempotency_key"] != meetingKey("1") {
		t.Errorf("keys = %v then %v, want %s for both", sent[0]["idempotency_key"], sent[1]["idempotency_key"], meetingKey("1"))
	}
	if version, status := meetingStatus(t, store); version != 1 || status != storage.EnvoyPublishPublished {
		t.Errorf("meeting after the sweep = version %d %q, want version 1 %q", version, status, storage.EnvoyPublishPublished)
	}
}

// TestAVersionSupersededWhileSentIsNotRecordedPublished fails if a publish
// records published for the version a deletion made while the publish of
// the version before it was on its way, so the newer one would never be
// announced; or if the sweep does not then announce it.
func TestAVersionSupersededWhileSentIsNotRecordedPublished(t *testing.T) {
	store := meetingStore(t)
	meetingWithNotes(t, store, "")
	listener := newHubListener(t)
	listener.onPublish(func(n int) {
		if n == 1 {
			if err := deleteInSession(store, "session-1"); err != nil {
				t.Error(err)
			}
		}
	})
	publisher := testPublisher(t, listener, store)
	ctx := context.Background()

	if err := publisher.PublishMeetingNotes(ctx, testMeetingID); err != nil {
		t.Fatalf("PublishMeetingNotes: %v", err)
	}
	if version, status := meetingStatus(t, store); version != 2 || status != storage.EnvoyPublishPending {
		t.Fatalf("meeting after version 1's publish = version %d %q, want version 2 still pending", version, status)
	}
	if err := publisher.PublishPendingMeetingNotes(ctx); err != nil {
		t.Fatalf("PublishPendingMeetingNotes: %v", err)
	}
	sent := listener.requests()
	if len(sent) != 2 || payloadOf(t, sent[0])["version"] != "1" || payloadOf(t, sent[1])["version"] != "2" {
		t.Fatalf("publishes = %d, want version 1, then version 2 from the sweep", len(sent))
	}
	if version, status := meetingStatus(t, store); version != 2 || status != storage.EnvoyPublishPublished {
		t.Errorf("meeting after the sweep = version %d %q, want version 2 %q", version, status, storage.EnvoyPublishPublished)
	}
}

// TestEachVersionMadeWhileEnvoyRefusesIsAnnouncedInOrder fails if a version
// of a meeting's notes made while the hub refused an earlier one is lost
// (the next version taking its place) rather than announced; if the sweep
// sends a meeting's later version before an earlier one it could not send;
// if a version is sent without its own key, its own issues and its own
// model; or if a version is sent again once the hub took it.
func TestEachVersionMadeWhileEnvoyRefusesIsAnnouncedInOrder(t *testing.T) {
	store := meetingStore(t)
	meetingWithNotes(t, store, "")
	listener := newHubListener(t, http.StatusBadRequest, http.StatusBadRequest)
	publisher := testPublisher(t, listener, store)
	ctx := context.Background()

	if err := publisher.PublishMeetingNotes(ctx, testMeetingID); err == nil {
		t.Fatal("control: PublishMeetingNotes of version 1 succeeded, want the hub's 400")
	}
	if err := deleteInSession(store, "session-1"); err != nil {
		t.Fatal(err)
	}
	generation, err := store.StartMeetingNotes(ctx, testMeetingID)
	if err != nil {
		t.Fatalf("StartMeetingNotes: %v", err)
	}
	if version, err := store.StoreMeetingNotesMadeBy(ctx, testMeetingID, generation, "", "notes-model-2", &storage.Notes{BottomLine: []string{"a", "b", "c"}}); err != nil || version != 3 {
		t.Fatalf("StoreMeetingNotesMadeBy = %d, %v; want version 3", version, err)
	}
	if err := publisher.PublishPendingMeetingNotes(ctx); err == nil {
		t.Fatal("the first sweep succeeded, want the hub's second 400")
	}
	if sent := listener.requests(); len(sent) != 2 || payloadOf(t, sent[1])["version"] != "1" {
		t.Fatalf("publishes after the refused sweep = %d, want version 1 twice and nothing after it", len(sent))
	}

	for range 2 {
		if err := publisher.PublishPendingMeetingNotes(ctx); err != nil {
			t.Fatalf("PublishPendingMeetingNotes: %v", err)
		}
	}
	sent := listener.requests()
	if len(sent) != 5 {
		t.Fatalf("publishes = %d, want version 1 refused twice, then versions 1, 2 and 3 once each", len(sent))
	}
	for i, want := range []struct{ version, issues, model string }{
		{"1", "LINUX-2718,LINUX-2717", notesModel},
		{"2", "LINUX-2718", ""},
		{"3", "LINUX-2718", "notes-model-2"},
	} {
		body := sent[2+i]
		assertNoMeetingWords(t, body)
		payload := payloadOf(t, body)
		if payload["version"] != want.version || payload["issues"] != want.issues || payload["summary_model"] != want.model || body["idempotency_key"] != meetingKey(want.version) {
			t.Errorf("publish %d = version %q, issues %q, model %q, key %v; want version %s, issues %q, model %q under its own key",
				3+i, payload["version"], payload["issues"], payload["summary_model"], body["idempotency_key"], want.version, want.issues, want.model)
		}
	}
	if version, status := meetingStatus(t, store); version != 3 || status != storage.EnvoyPublishPublished {
		t.Errorf("meeting announcement = version %d %q, want version 3 %q", version, status, storage.EnvoyPublishPublished)
	}
}
