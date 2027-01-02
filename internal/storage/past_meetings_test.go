package storage

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// pastMeetings calls the planned reader through its public contract so this
// test fails as behavior, rather than failing to compile before the method is
// introduced.
func pastMeetings(t *testing.T, store *SQLiteStore, query string, limit int) []PastMeeting {
	t.Helper()
	reader, ok := any(store).(interface {
		PastMeetings(string, int) ([]PastMeeting, error)
	})
	if !ok {
		t.Fatal("PastMeetings is not implemented")
	}
	meetings, err := reader.PastMeetings(query, limit)
	if err != nil {
		t.Fatal(err)
	}
	return meetings
}

func endedMeeting(t *testing.T, store *SQLiteStore, id, title, summary string, at time.Time) {
	t.Helper()
	if err := store.CreateSession(id, at); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession(id, at.Add(time.Hour), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := storeSummaryForTest(store, id, SummaryFields{Title: title, Summary: summary, Preset: "default", SpeakerNames: "{}", Model: ""}); err != nil {
		t.Fatal(err)
	}
}

func meetingIDs(t *testing.T, store *SQLiteStore, query string, limit int) []string {
	t.Helper()
	meetings := pastMeetings(t, store, query, limit)
	ids := make([]string, 0, len(meetings))
	for _, meeting := range meetings {
		ids = append(ids, meeting.ID)
	}
	return ids
}

func TestPastMeetingsSearchesEndedSessions(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	day := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	for i, meeting := range []struct {
		id, title, summary, transcript, status string
	}{
		{"old", "Budget review", "We cut the travel budget.", "", "ended"},
		{"mid", "Voice planning", "The tap needs a budget line.", "", "ended"},
		{"words", "Standup", "Short standup.", "the budget came up in passing", "ended"},
		{"discarded", "Budget draft", "A budget draft.", "", "discarded"},
		{"new", "Release", "The release ships on Friday.", "", "ended"},
		{"active", "Budget now", "Still recording the budget.", "", "active"},
	} {
		at := day.Add(time.Duration(i) * time.Hour)
		if err := store.CreateSession(meeting.id, at); err != nil {
			t.Fatal(err)
		}
		if meeting.status != SessionActive {
			if err := store.EndSession(meeting.id, at.Add(30*time.Minute), "", ""); err != nil {
				t.Fatal(err)
			}
		}
		if err := storeSummaryForTest(store, meeting.id, SummaryFields{Title: meeting.title, Summary: meeting.summary, Preset: "default", SpeakerNames: "{}", Model: ""}); err != nil {
			t.Fatal(err)
		}
		if meeting.transcript != "" {
			if _, err := store.DB().Exec(`UPDATE sessions SET canonical_transcript = ? WHERE id = ?`, meeting.transcript, meeting.id); err != nil {
				t.Fatal(err)
			}
		}
		if meeting.status == SessionDiscarded {
			if err := store.DiscardSession(meeting.id); err != nil {
				t.Fatal(err)
			}
		}
	}

	for _, tc := range []struct {
		query string
		limit int
		want  []string
	}{
		{"budget", 10, []string{"mid", "old"}},
		{"BUDGET travel", 10, []string{"old"}},
		{"release", 10, []string{"new"}},
		{"passing", 10, nil},
		{"", 2, []string{"new", "words"}},
		{"", 10, []string{"new", "words", "mid", "old"}},
	} {
		if got := meetingIDs(t, store, tc.query, tc.limit); !slices.Equal(got, tc.want) {
			t.Errorf("PastMeetings(%q, %d) = %q, want %q", tc.query, tc.limit, got, tc.want)
		}
	}
	meetings := pastMeetings(t, store, "release", 10)
	if len(meetings) != 1 || !strings.Contains(meetings[0].Summary, "Friday") || !meetings[0].StartedAt.Equal(day.Add(4*time.Hour)) {
		t.Fatalf("PastMeetings(release) = %+v, want the release meeting's summary and start", meetings)
	}
}

func TestAMeetingQueryMatchesEveryWordLiterally(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	day := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	endedMeeting(t, store, "near", "Office planning", "The new desk is near reception.", day)
	endedMeeting(t, store, "approved", "Office budget", "The budget is approved, and the hall is booked.", day.Add(time.Hour))
	endedMeeting(t, store, "refused", "Budget planning", "The budget is not approved, or the hall.", day.Add(2*time.Hour))

	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"reception", []string{"near"}},
		{"near", []string{"near"}},
		{"office near", []string{"near"}},
		{"budget not approved", []string{"refused"}},
		{"approved and hall", []string{"approved"}},
		{"budget -not approved", []string{"refused"}},
		{"approved or hall", []string{"refused"}},
	} {
		if got := meetingIDs(t, store, tc.query, 8); !slices.Equal(got, tc.want) {
			t.Errorf("PastMeetings(%q) = %q, want %q", tc.query, got, tc.want)
		}
	}
}

func TestPastMeetingsAreNewestFirstByTime(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	day := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	for _, meeting := range []struct {
		id string
		at time.Time
	}{
		{"whole-second", day},
		{"one-nanosecond", day.Add(time.Nanosecond)},
		{"half-second", day.Add(500 * time.Millisecond)},
		{"next-second", day.Add(time.Second)},
	} {
		endedMeeting(t, store, meeting.id, "Chronology", "Ordering.", meeting.at)
	}
	want := []string{"next-second", "half-second", "one-nanosecond", "whole-second"}
	for _, query := range []string{"", "chronology"} {
		if got := meetingIDs(t, store, query, 8); !slices.Equal(got, want) {
			t.Errorf("PastMeetings(%q) = %q, want %q", query, got, want)
		}
	}
	if got := meetingIDs(t, store, "", 2); !slices.Equal(got, want[:2]) {
		t.Errorf("PastMeetings with a limit of 2 = %q, want %q", got, want[:2])
	}
}

func TestTranscriptKeepsTheLastTenMinutesAcrossASocketRotation(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	now := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)
	if err := store.CreateSession("meeting", now.Add(-20*time.Minute)); err != nil {
		t.Fatal(err)
	}
	for _, segment := range []transcribe.Segment{
		{Speaker: 1, Text: "before rotation", StartTime: 320, EndTime: 321, Timestamp: now.Add(-11 * time.Minute)},
		{Speaker: 2, Text: "after rotation", StartTime: 1, EndTime: 2, Timestamp: now.Add(-9 * time.Minute)},
	} {
		if err := store.AppendSegment("meeting", segment); err != nil {
			t.Fatal(err)
		}
	}
	reader, ok := any(store).(interface {
		SegmentsBetween(string, time.Time, time.Time) ([]transcribe.Segment, error)
	})
	if !ok {
		t.Fatal("SegmentsBetween is not implemented")
	}
	segments, err := reader.SegmentsBetween("meeting", now.Add(-10*time.Minute), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(segments) != 1 || segments[0].Text != "after rotation" {
		t.Fatalf("SegmentsBetween last ten minutes = %+v, want only the segment after socket rotation", segments)
	}
}
