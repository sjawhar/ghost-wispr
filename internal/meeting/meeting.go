// Package meeting names which meeting owns the words the voice hears, and the facts the
// session manager sends, in order, as those owners are decided.
//
// The manager places each result's words when it takes them. Words whose meeting is not
// fixed yet are Undecided with an epoch; exactly one fact later decides that epoch (Started
// or Settled), in the same lock hold where the words leave the manager's buffer. A consumer
// that switches over Kind names both cases, each returning, and panics after the switch.
//
// The package is a leaf: it imports only the standard library, so the voice does not
// import the session manager.
package meeting

import "time"

// Kind says whether an owner is known yet. The zero value is no kind, so an Owner that was
// never set is caught by the switch's panic.
type Kind int

const (
	// Decided: Session stores the words. Session "" means no meeting stores them.
	Decided Kind = iota + 1
	// Undecided: the one fact for Epoch decides. Session is the ending meeting that may
	// still take the words, or "".
	Undecided
)

// Owner is the meeting that stores some words, or the epoch whose fact will say which.
type Owner struct {
	Kind    Kind
	Session string
	Epoch   uint64 // Undecided only
}

// Placement is where one result's words go.
type Placement struct {
	// Meeting is the meeting whose exchange a wake in this result opens or joins.
	Meeting Owner
	// Before owns words[:Split]; After owns words[Split:].
	Before, After Owner
	Split         int
}

// Why says how a Settled fact decided its epoch. The zero value is no reason.
type Why int

const (
	// SettleFailed: an end of Session failed, and the buffer is queued for Session.
	SettleFailed Why = iota + 1
	// SettlePaused: a pause gave the buffer to Session.
	SettlePaused
	// SettleDropped: no meeting stores the words; Session is "".
	SettleDropped
)

// Started says a meeting's recording started. It decides every epoch in Epochs for Session.
type Started struct {
	Session   string
	Seq       uint64
	SettledAt time.Time // on the manager's clock
	Epochs    []uint64  // every epoch still undecided, up to the current one
}

// Settled decides one epoch without a start.
type Settled struct {
	Session string
	Epoch   uint64
	Why     Why
}

// Ended says the end cleared Session: it is no longer the recording meeting.
type Ended struct{ Session string }

// Closed says the end of Session returned: no word can go to Session after this.
type Closed struct{ Session string }

// Deleted says the end discarded Session as too short.
type Deleted struct{ Session string }

// Span is a stretch of the capture clock, the clock the voice times words on.
type Span struct{ From, To time.Time }

// Lost says a store of Session's words failed: Spans hold the words it did not store.
type Lost struct {
	Session string
	Spans   []Span
}

// Barrier runs Run in its place in the stream, after every fact sent before it.
type Barrier struct{ Run func() }
