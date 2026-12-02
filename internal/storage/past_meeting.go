package storage

import "time"

// PastMeeting is an ended session as the meeting voice reads it.
type PastMeeting struct {
	ID, Title, Summary string
	StartedAt          time.Time
}
