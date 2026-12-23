package storage

import "time"

// MeetingDay is the day, YYYY-MM-DD, of a meeting that started at start, in
// zone, the office's time zone (meetings.time_zone): a meeting late on the
// office's evening starts on the next UTC day, and every text and name that
// dates a meeting uses this one day. A nil zone reads UTC.
func MeetingDay(start time.Time, zone *time.Location) string {
	if zone == nil {
		zone = time.UTC
	}
	return start.In(zone).Format(time.DateOnly)
}
