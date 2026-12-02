package storage

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// TestPastMeetingsSearchesTheEndedSessionsTitlesAndSummaries fails if
// PastMeetings, which the Concierge's past_meetings reads (R24), gives a
// session that has not ended (the one that records, a discarded one), finds
// a meeting by words only its transcript holds, misses one by its title or
// its summary, or does not give the newest first, at most limit; or if with
// no words it does not list the newest ended meetings.
func TestPastMeetingsSearchesTheEndedSessionsTitlesAndSummaries(t *testing.T) {
	store := newTestSQLiteStore(t)
	day := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	for i, m := range []struct {
		id, title, summary, transcript, status string
	}{
		{"old", "Budget review", "We cut the travel budget.", "", "ended"},
		{"mid", "Voice planning", "The tap needs a budget line.", "", "ended"},
		{"words", "Standup", "Short standup.", "the budget came up in passing", "ended"},
		{"thrown", "Budget draft", "A budget draft.", "", "discarded"},
		{"new", "Release", "The release ships on Friday.", "", "ended"},
		{"now", "Budget now", "Still recording the budget.", "", "active"},
	} {
		if err := store.CreateSession(m.id, day.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if m.status != "active" {
			if err := store.EndSession(m.id, day.Add(time.Duration(i)*time.Hour+30*time.Minute), "", ""); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.UpdateSummaryAtGeneration(m.id, m.title, m.summary, SummaryCompleted, "default", "{}", "", 0); err != nil {
			t.Fatal(err)
		}
		if m.transcript != "" {
			if _, err := store.DB().Exec(`UPDATE sessions SET canonical_transcript = ? WHERE id = ?`, m.transcript, m.id); err != nil {
				t.Fatal(err)
			}
		}
		if m.status == "discarded" {
			if err := store.DiscardSession(m.id); err != nil {
				t.Fatal(err)
			}
		}
	}
	ids := func(t *testing.T, query string, limit int) []string {
		t.Helper()
		meetings, err := store.PastMeetings(query, limit)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, m := range meetings {
			if m.ID == "" || m.Title == "" || m.Summary == "" || m.StartedAt.IsZero() {
				t.Errorf("meeting %+v lacks its id, title, summary or start", m)
			}
			got = append(got, m.ID)
		}
		return got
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
		if got := ids(t, tc.query, tc.limit); !slices.Equal(got, tc.want) {
			t.Errorf("PastMeetings(%q, %d) = %q, want %q", tc.query, tc.limit, got, tc.want)
		}
	}
	meetings, err := store.PastMeetings("release", 10)
	if err != nil || len(meetings) != 1 || !strings.Contains(meetings[0].Summary, "Friday") || !meetings[0].StartedAt.Equal(day.Add(4*time.Hour)) {
		t.Fatalf("PastMeetings(release) = %+v, %v; want the release meeting's summary and start", meetings, err)
	}
}

// endedMeeting stores an ended session id, begun at, with its title and
// summary.
func endedMeeting(t *testing.T, store *SQLiteStore, id, title, summary string, at time.Time) {
	t.Helper()
	if err := store.CreateSession(id, at); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession(id, at.Add(time.Hour), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateSummaryAtGeneration(id, title, summary, SummaryCompleted, "default", "{}", "", 0); err != nil {
		t.Fatal(err)
	}
}

// meetingIDs is PastMeetings(query, limit), by id.
func meetingIDs(t *testing.T, store *SQLiteStore, query string, limit int) []string {
	t.Helper()
	meetings, err := store.PastMeetings(query, limit)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range meetings {
		ids = append(ids, m.ID)
	}
	return ids
}

// TestAMeetingQueryMatchesEveryWordLiterally fails if a word of a query
// that FTS5 reads as an operator ("near", "not", "and", "or") is dropped
// instead of matched like any other, by past_meetings or by the page's
// search (Search, /api/search), which share the query's quoting: someone who
// searches "not approved" loses the word "not" (Sol's second review of #225,
// finding 9). The control: a plain word.
func TestAMeetingQueryMatchesEveryWordLiterally(t *testing.T) {
	store := newTestSQLiteStore(t)
	day := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	endedMeeting(t, store, "near", "Office planning", "The new desk is near reception.", day)
	endedMeeting(t, store, "approved", "Office budget", "The budget is approved, and the hall is booked.", day.Add(time.Hour))
	endedMeeting(t, store, "refused", "Budget planning", "The budget is not approved, or the hall.", day.Add(2*time.Hour))
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"reception", []string{"near"}}, // the control
		{"near", []string{"near"}},
		{"office near", []string{"near"}},
		{"budget not approved", []string{"refused"}},
		{"approved and hall", []string{"approved"}},
		{"approved or hall", []string{"refused"}},
	} {
		if got := meetingIDs(t, store, tc.query, 8); !slices.Equal(got, tc.want) {
			t.Errorf("PastMeetings(%q) = %q, want %q", tc.query, got, tc.want)
		}
		found, err := store.Search(tc.query, SearchOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range found {
			got = append(got, r.SessionID)
		}
		slices.Sort(got)
		if want := slices.Sorted(slices.Values(tc.want)); !slices.Equal(got, want) {
			t.Errorf("Search(%q) = %q, want %q", tc.query, got, want)
		}
	}
}

// TestPastMeetingsAreNewestFirstByTime fails if meetings that began in one
// second are ordered by the text of their start, where "09:00:00Z" sorts
// after "09:00:00.5Z", not by when they began (Sol's second review of #225,
// finding 11). The control: a meeting a second later is first.
func TestPastMeetingsAreNewestFirstByTime(t *testing.T) {
	store := newTestSQLiteStore(t)
	day := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	for _, m := range []struct {
		id string
		at time.Time
	}{
		{"whole-second", day},
		{"one-nanosecond", day.Add(time.Nanosecond)},
		{"half-second", day.Add(500 * time.Millisecond)},
		{"next-second", day.Add(time.Second)},
	} {
		endedMeeting(t, store, m.id, "Chronology", "Ordering.", m.at)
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
