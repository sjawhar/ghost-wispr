package envoy

import "time"

// ListedSession is one session in the listener's list.
type ListedSession struct {
	SessionID string
	State     SessionState
	Title     string
	Dir       string
	Roles     []string
	LastSeen  time.Time
}

// RoleHolder is the listener's view of a role and its holder.
type RoleHolder struct {
	Role        string
	Holder      string
	HolderState SessionState
	Title       string
	Reason      string
	LastSeen    time.Time
}

// Reply is what a message asks of its recipient.
type Reply int

const (
	ReplyRequired Reply = iota
	ReplyOptional
	ReplyNone
)

// PublishRequest is a message to the session holding a role.
type PublishRequest struct {
	Role           string
	Message        string
	Reply          Reply
	IdempotencyKey string
	Supersedes     string
}

// PublishResult is the listener's answer to a role publish.
type PublishResult struct {
	EventID     string
	Holder      string
	HolderState SessionState
	Duplicate   bool
}
