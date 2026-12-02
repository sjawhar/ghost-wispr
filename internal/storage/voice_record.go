package storage

import "time"

// VoiceItem is one row of the meeting voice record.
type VoiceItem struct {
	ID        int64
	SessionID string
	Exchange  int
	At        time.Time
	HeardFrom *time.Time
	HeardTo   *time.Time
	Kind      string
	Name      string
	Act       string
	Status    string
	Target    string
	Link      string
	Text      string
	EventID   string
	ReplyTo   *int64
	Held      bool
}
