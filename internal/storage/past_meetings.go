package storage

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// PastMeeting is an ended session as the meeting voice's past_meetings gives
// it: its id, when it began, its title and its summary.
type PastMeeting struct {
	ID, Title, Summary string
	StartedAt          time.Time
}

// PastMeetings lists the ended sessions, newest first by when they began, at
// most limit: those whose title or summary holds every word of query, by the
// search index, each word matched literally (buildFTS5MatchQuery); every one
// when query holds no word. A session that records now, one discarded and
// one merged into another are none.
func (s *SQLiteStore) PastMeetings(query string, limit int) ([]PastMeeting, error) {
	if limit <= 0 {
		return nil, nil
	}
	from, where, args := `sessions`, `sessions.status = 'ended'`, []any{}
	if match := buildFTS5MatchQuery(query); match != "" {
		from = `sessions_fts JOIN sessions ON sessions.rowid = sessions_fts.rowid`
		where += ` AND sessions_fts MATCH ?`
		args = append(args, "{title summary} : ("+match+")")
	}
	// The newest by time, not by the text of started_at: RFC 3339 drops a
	// whole second's fraction, so "09:00:00Z" sorts after "09:00:00.5Z".
	// Only the ids and starts are read for every match.
	starts, err := s.meetingStarts(`SELECT sessions.id, sessions.started_at FROM `+from+` WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(starts, func(a, b PastMeeting) int { return b.StartedAt.Compare(a.StartedAt) })
	starts = starts[:min(limit, len(starts))]
	if len(starts) == 0 {
		return nil, nil
	}
	ids := make([]any, len(starts))
	for i := range starts {
		ids[i] = starts[i].ID
	}
	rows, err := s.db.Query(`SELECT id, title, summary FROM sessions WHERE id IN (?`+strings.Repeat(", ?", len(ids)-1)+`)`, ids...)
	if err != nil {
		return nil, fmt.Errorf("read past meetings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	byID := make(map[string]int, len(starts))
	for i := range starts {
		byID[starts[i].ID] = i
	}
	for rows.Next() {
		var id, title, summary string
		if err := rows.Scan(&id, &title, &summary); err != nil {
			return nil, fmt.Errorf("scan a past meeting: %w", err)
		}
		if i, ok := byID[id]; ok {
			starts[i].Title, starts[i].Summary = title, summary
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read past meetings: %w", err)
	}
	return starts, nil
}

// meetingStarts runs query, which selects sessions' ids and starts, and
// gives each with its start parsed.
func (s *SQLiteStore) meetingStarts(query string, args ...any) ([]PastMeeting, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("search past meetings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var meetings []PastMeeting
	for rows.Next() {
		var m PastMeeting
		var startedAt string
		if err := rows.Scan(&m.ID, &startedAt); err != nil {
			return nil, fmt.Errorf("scan a past meeting: %w", err)
		}
		if m.StartedAt, err = time.Parse(time.RFC3339Nano, startedAt); err != nil {
			return nil, fmt.Errorf("parse the start of past meeting %s: %w", m.ID, err)
		}
		meetings = append(meetings, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search past meetings: %w", err)
	}
	return meetings, nil
}
