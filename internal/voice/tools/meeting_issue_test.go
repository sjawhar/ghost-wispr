package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// The sessions of meetingRecord: inMeeting records in its open meeting, and
// outsideMeeting ended before the meeting opened.
const (
	outsideMeeting = "20261222150000"
	inMeeting      = "20261222150200"
)

var meetingStart = time.Date(2026, 12, 22, 15, 3, 0, 0, time.UTC)

// meetingRecord is a unit's record with session outsideMeeting in no meeting
// and session inMeeting in the open meeting, whose id it returns.
func meetingRecord(t *testing.T) (store *storage.SQLiteStore, meetingID string) {
	t.Helper()
	store = recordWithSessions(t, outsideMeeting)
	if err := store.EndSession(outsideMeeting, meetingStart.Add(-2*time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession(inMeeting, meetingStart.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	return store, openMeeting(t, store)
}

// recordWithSessions is a unit's record holding recording sessions ids, each
// started at its id's time, and no meeting.
func recordWithSessions(t *testing.T, ids ...string) *storage.SQLiteStore {
	t.Helper()
	store, err := storage.NewSQLiteStore(t.TempDir() + "/voice.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for _, id := range ids {
		started, err := time.Parse("20060102150405", id)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CreateSession(id, started); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

// openMeeting opens a meeting at meetingStart, which holds each session
// recording then, and returns its id.
func openMeeting(t *testing.T, store *storage.SQLiteStore) string {
	t.Helper()
	m, err := store.OpenMeeting(t.Context(), meetingStart, "")
	if err != nil {
		t.Fatal(err)
	}
	return m.ID
}

// meetingIssues reads the issues meeting id names, in the order it named them.
func meetingIssues(t *testing.T, store *storage.SQLiteStore, id string) []storage.MeetingIssue {
	t.Helper()
	m, err := store.Meeting(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return m.Issues
}

func callMeetingIssue(set *Set, session, issue string) Result {
	args, _ := json.Marshal(map[string]string{"issue": issue})
	return set.Run(context.Background(), Call{ID: "meeting-issue", Name: "meeting_issue", Args: args, SessionID: session, Exchange: 1})
}

// currentProjects is a snapshot of Dispatch's project keys.
func currentProjects() []string { return []string{"INFRA", "LINUX"} }

// TestMeetingIssueNamesTheIssueOfTheSessionsMeetingAsSpoken fails if
// meeting_issue does not record the key it was given, in the form Dispatch
// writes, as a spoken issue of the meeting its recording session is in, or
// does not tell the voice that key.
func TestMeetingIssueNamesTheIssueOfTheSessionsMeetingAsSpoken(t *testing.T) {
	store, meeting := meetingRecord(t)
	set := New(&Config{Store: store, ProjectKeys: currentProjects})
	got := callMeetingIssue(set, inMeeting, "linux 2718")
	if got.Status != StatusOK || !strings.Contains(got.Output, `"LINUX-2718"`) {
		t.Fatalf("meeting_issue: %+v, want ok, naming LINUX-2718", got)
	}
	want := []storage.MeetingIssue{{Key: "LINUX-2718", Source: storage.MeetingIssueSpoken}}
	if issues := meetingIssues(t, store, meeting); !slices.Equal(issues, want) {
		t.Fatalf("the meeting names %+v, want %+v", issues, want)
	}
}

// TestMeetingIssueOfASessionInNoMeetingIsRefused fails if meeting_issue,
// called from a recording session that is in no meeting, does not refuse, or
// names the issue in a meeting that session is not in.
func TestMeetingIssueOfASessionInNoMeetingIsRefused(t *testing.T) {
	store, meeting := meetingRecord(t)
	set := New(&Config{Store: store, ProjectKeys: currentProjects})
	if got := callMeetingIssue(set, outsideMeeting, "LINUX-2718"); got.Status != StatusRefused {
		t.Fatalf("meeting_issue from a session in no meeting: %+v, want refused", got)
	}
	if issues := meetingIssues(t, store, meeting); len(issues) != 0 {
		t.Fatalf("the open meeting names %+v, want none", issues)
	}
}

// TestMeetingIssueWaitsForTheWakesMeeting fails if meeting_issue, called
// before the wake's background open has put its recording in a meeting, is
// refused rather than naming the issue in the meeting that open makes.
func TestMeetingIssueWaitsForTheWakesMeeting(t *testing.T) {
	store := recordWithSessions(t)
	if err := store.CreateSession(inMeeting, meetingStart.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	set := New(&Config{Store: store, ProjectKeys: currentProjects})
	got := make(chan Result, 1)
	go func() { got <- callMeetingIssue(set, inMeeting, "LINUX-2718") }()
	time.Sleep(300 * time.Millisecond)
	meeting := openMeeting(t, store)
	if result := <-got; result.Status != StatusOK {
		t.Fatalf("meeting_issue called %s before the wake's meeting opened: %+v, want ok", 300*time.Millisecond, result)
	}
	if issues := meetingIssues(t, store, meeting); len(issues) != 1 || issues[0].Key != "LINUX-2718" {
		t.Fatalf("the meeting names %+v, want LINUX-2718", issues)
	}
}

// TestMeetingIssueRefusesWhatIsNotOneIssueKey fails if meeting_issue records
// anything but one issue key of a current Dispatch project.
func TestMeetingIssueRefusesWhatIsNotOneIssueKey(t *testing.T) {
	for _, issue := range []string{"", "INFRA", "3416", "INFRA-34a", "ROOM-12", "INFRA-3416 and LINUX-2718"} {
		t.Run(issue, func(t *testing.T) {
			store, meeting := meetingRecord(t)
			set := New(&Config{Store: store, ProjectKeys: currentProjects})
			if got := callMeetingIssue(set, inMeeting, issue); got.Status != StatusRefused {
				t.Fatalf("meeting_issue %q: %+v, want refused", issue, got)
			}
			if issues := meetingIssues(t, store, meeting); len(issues) != 0 {
				t.Fatalf("the meeting names %+v, want none", issues)
			}
		})
	}
}

// refusingCommentWriter is actWriter whose comments on issue refused Dispatch
// refuses.
type refusingCommentWriter struct {
	actWriter
	refused string
}

func (w *refusingCommentWriter) Comment(ctx context.Context, key, body string) (dispatch.Created, error) {
	if key == w.refused {
		return dispatch.Created{}, &dispatch.Refusal{Status: 404, Code: "NOT_FOUND"}
	}
	return w.actWriter.Comment(ctx, key, body)
}

// runWrite runs Dispatch write kind with args from session inMeeting, as
// exchange's call, and returns its result.
func runWrite(set *Set, kind, args string, exchange int) Result {
	return set.Run(context.Background(), Call{ID: fmt.Sprintf("call-%d", exchange), Name: kind, Args: json.RawMessage(args), SessionID: inMeeting, Exchange: exchange, At: meetingStart.Add(time.Minute)})
}

// TestASuccessfulWriteNamesItsIssueAsWritten fails if a comment or a
// file_issue that Dispatch made does not add the issue it wrote on or created
// to its session's meeting as written, or if a comment Dispatch refused adds
// its issue.
func TestASuccessfulWriteNamesItsIssueAsWritten(t *testing.T) {
	store, meeting := meetingRecord(t)
	set := New(&Config{Store: store, Writer: &refusingCommentWriter{refused: "LINUX-1"}})
	for i, write := range []struct {
		kind, args string
		status     Status
	}{
		{"comment", `{"issue":"INFRA-3416","body":"The fixture is local."}`, StatusOK},
		{"file_issue", `{"project":"TEST","title":"paper bridge","body":"Check the bridge."}`, StatusOK},
		{"comment", `{"issue":"LINUX-1","body":"Refused."}`, StatusError},
	} {
		if got := runWrite(set, write.kind, write.args, i+1); got.Status != write.status {
			t.Fatalf("%s %s: %+v, want %s", write.kind, write.args, got, write.status)
		}
	}
	want := []storage.MeetingIssue{{Key: "INFRA-3416", Source: storage.MeetingIssueWritten}, {Key: "TEST-9", Source: storage.MeetingIssueWritten}}
	if issues := meetingIssues(t, store, meeting); !slices.Equal(issues, want) {
		t.Fatalf("the meeting names %+v, want %+v", issues, want)
	}
}

// TestAnUndoNamesNoIssue fails if an undo that Dispatch made adds the issue
// it took a write back from to its session's meeting. The comment is written
// before the meeting opens, so only the undo could name its issue.
func TestAnUndoNamesNoIssue(t *testing.T) {
	store := recordWithSessions(t, inMeeting)
	set := New(&Config{Store: store, Writer: &actWriter{}})
	if got := runWrite(set, "comment", `{"issue":"INFRA-3416","body":"The fixture is local."}`, 1); got.Status != StatusOK {
		t.Fatalf("comment: %+v", got)
	}
	meeting := openMeeting(t, store)
	if got := runWrite(set, "undo", `{"act":"a1"}`, 2); got.Status != StatusOK {
		t.Fatalf("undo: %+v", got)
	}
	if issues := meetingIssues(t, store, meeting); len(issues) != 0 {
		t.Fatalf("the meeting names %+v after an undo, want none", issues)
	}
}

// issueRefusingStore is a unit's record that cannot name a meeting's issue.
type issueRefusingStore struct{ *storage.SQLiteStore }

func (issueRefusingStore) AddMeetingIssue(context.Context, string, string, string) error {
	return errors.New("disk I/O error")
}

// TestAWriteWhoseIssueCannotBeNamedStillSucceeds fails if a comment Dispatch
// made is not reported made when its issue cannot be added to the meeting, or
// if that failure is not logged.
func TestAWriteWhoseIssueCannotBeNamedStillSucceeds(t *testing.T) {
	store, _ := meetingRecord(t)
	var logs []string
	set := New(&Config{Store: issueRefusingStore{store}, Writer: &actWriter{}, Logf: func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}})
	if got := runWrite(set, "comment", `{"issue":"INFRA-3416","body":"The fixture is local."}`, 1); got.Status != StatusOK {
		t.Fatalf("comment: %+v, want ok", got)
	}
	rows, err := store.VoiceItems(inMeeting)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Status != string(StatusOK) {
		t.Fatalf("record %+v, want the comment ok", rows)
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "a1") || !strings.Contains(logs[0], "disk I/O error") {
		t.Fatalf("logs %q, want the failure to name act a1's issue", logs)
	}
}

// TestRoutingNamesMeetingIssueOnlyWhenDeclared fails if a voice's
// instructions do not route "this meeting is about KEY" to meeting_issue when
// it is declared, or name it when it is not.
func TestRoutingNamesMeetingIssueOnlyWhenDeclared(t *testing.T) {
	routes := func(functions ...Function) bool {
		return slices.ContainsFunc(Routing(functions), func(line string) bool { return strings.Contains(line, "meeting_issue") })
	}
	if !routes(Function{Name: "transcript"}, Function{Name: "meeting_issue"}) {
		t.Errorf("with meeting_issue declared, the routes %q do not name it", Routing([]Function{{Name: "meeting_issue"}}))
	}
	if routes(Function{Name: "transcript"}) {
		t.Errorf("without meeting_issue, the routes %q name it", Routing([]Function{{Name: "transcript"}}))
	}
}
