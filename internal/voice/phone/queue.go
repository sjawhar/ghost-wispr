package phone

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
)

// QueueWait is how long an answer, an approval or a decline waits before it
// leaves. Dispatch cannot take any of the three back (an answer can only be
// replaced, a replaced approval is 409 ASK_APPROVAL_REVIEW, and no route
// reopens a declined ask), so "undo" in this time cancels it before anything
// is sent (design v3, "Departures from INFRA-4592", 2).
const QueueWait = 8 * time.Second

// queueSendWait bounds one send.
const queueSendWait = 20 * time.Second

// The states of a queued write.
const (
	StateQueued    = "queued"
	StateCancelled = "cancelled"
	StateSending   = "sending"
	StateSent      = "sent"
	StateFailed    = "failed"
	// StateUnknown is a send whose answer never came: Dispatch may have
	// made it.
	StateUnknown = "unknown"
)

// Pending is one queued write: an answer, an approval or a decline, bound
// when it was queued to its ask and to what it sends.
type Pending struct {
	Act     string // q1, q2, … in the order queued
	Kind    string // the function that queued it
	AskID   string
	Title   string // the ask's issue title
	Summary string // what it sends, in words
	Call    string // the function call that queued it
	At      time.Time
	// Due is when it is sent: QueueWait after the voice finished telling
	// Sami of it (Arm), or the fallback before that.
	Due   time.Time
	State string
	Err   error
	send  func(context.Context) error
	timer stopper
	key   string
	armed bool
}

// errNotSent marks a send's error as one from before any request went out,
// such as a check that the ask did not change.
var errNotSent = errors.New("not sent")

// stopper stops a timer: time.Timer, or a test's.
type stopper interface{ Stop() bool }

// Queue holds answers, approvals and declines for QueueWait before it sends
// each one, once.
type Queue struct {
	mu    sync.Mutex
	wait  time.Duration
	after func(time.Duration, func()) stopper
	now   func() time.Time
	items []*Pending
	n     int
	// done is told each send's end (sent or failed), outside the lock.
	done func(*Pending)
}

// NewQueue returns a queue that waits wait (QueueWait when 0) and tells done
// each send's end.
func NewQueue(wait time.Duration, done func(*Pending)) *Queue {
	if wait == 0 {
		wait = QueueWait
	}
	return &Queue{
		wait:  wait,
		after: func(d time.Duration, f func()) stopper { return time.AfterFunc(d, f) },
		now:   time.Now,
		done:  done,
	}
}

// Wait is how long a queued write waits.
func (q *Queue) Wait() time.Duration { return q.wait }

// fallback is how long a queued write waits with no Arm: two and a half
// times the wait (20 s for 8 s), for a voice that never ends a speech that
// tells Sami of it.
func (q *Queue) fallback() time.Duration { return q.wait * 5 / 2 }

// Add queues send and returns what was queued. send runs once, QueueWait
// after Arm (the voice finished telling Sami of it), or fallback after Add
// with no Arm, unless Undo cancels it first.
func (q *Queue) Add(kind, askID, title, summary, call string, send func(context.Context) error) Pending {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.n++
	now := q.now()
	p := &Pending{Act: "q" + strconv.Itoa(q.n), Kind: kind, AskID: askID, Title: title, Summary: summary, Call: call, At: now,
		Due: now.Add(q.fallback()), State: StateQueued, send: send, key: uuid.NewString()}
	q.items = append(q.items, p)
	p.timer = q.after(q.fallback(), func() { q.fire(p) })
	return *p
}

// Arm starts QueueWait, once, for each write still queued that was queued
// before toldAt: when the last words of a speech that has now ended came,
// words that can tell Sami of the write. His time to undo starts when the
// voice stops, not while it speaks. A write whose fallback timer already
// fired, or that Undo cancelled, is left as it is.
func (q *Queue) Arm(toldAt time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, p := range q.items {
		if p.State != StateQueued || p.armed || !p.At.Before(toldAt) {
			continue
		}
		if !p.timer.Stop() {
			continue // the fallback fired: the send is on its way
		}
		p.armed = true
		p.Due = q.now().Add(q.wait)
		p.timer = q.after(q.wait, func() { q.fire(p) })
	}
}

func (q *Queue) fire(p *Pending) {
	q.mu.Lock()
	if p.State != StateQueued {
		q.mu.Unlock()
		return
	}
	p.State = StateSending
	q.mu.Unlock()
	// One key for the act: a send Dispatch took but whose answer was lost
	// is made once if it is ever sent again.
	ctx, cancel := context.WithTimeout(WithIdempotencyKey(context.Background(), p.key), queueSendWait)
	err := p.send(ctx)
	cancel()
	q.mu.Lock()
	var refusal *HTTPError
	switch {
	case err == nil:
		p.State = StateSent
	case errors.As(err, &refusal) || errors.Is(err, errNotSent):
		p.State, p.Err = StateFailed, err
	default:
		p.State, p.Err = StateUnknown, err
	}
	done := *p
	q.mu.Unlock()
	if q.done != nil {
		q.done(&done)
	}
}

// ErrNotQueued is Undo's answer for an act the queue does not hold.
var ErrNotQueued = errors.New("no queued write has that act")

// Undo cancels the queued write act, or the newest one still queued when
// act is "". It fails when the write is no longer queued: being sent, sent,
// failed or cancelled.
func (q *Queue) Undo(act string) (Pending, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var p *Pending
	if act == "" {
		for i := len(q.items) - 1; i >= 0; i-- {
			if q.items[i].State == StateQueued {
				p = q.items[i]
				break
			}
		}
		if p == nil {
			return Pending{}, ErrNotQueued
		}
	} else {
		for _, item := range q.items {
			if item.Act == act {
				p = item
				break
			}
		}
		if p == nil {
			return Pending{}, ErrNotQueued
		}
	}
	switch p.State {
	case StateQueued:
		p.State = StateCancelled
		p.timer.Stop()
		return *p, nil
	case StateSending:
		return *p, fmt.Errorf("%s is being sent now and cannot be taken back", p.Act)
	case StateSent:
		return *p, fmt.Errorf("%s was already sent to Dispatch, which cannot take it back", p.Act)
	case StateFailed:
		return *p, fmt.Errorf("%s failed, so nothing was sent", p.Act)
	case StateUnknown:
		return *p, fmt.Errorf("%s was sent but Dispatch's answer never came, so it may have been made; check the ask in Dispatch", p.Act)
	default:
		return *p, fmt.Errorf("%s was already cancelled, so nothing was sent", p.Act)
	}
}

// Holds reports whether act names a write the queue holds, in any state.
func (q *Queue) Holds(act string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, item := range q.items {
		if item.Act == act {
			return true
		}
	}
	return false
}

// Queued reports whether any write is still queued.
func (q *Queue) Queued() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, item := range q.items {
		if item.State == StateQueued {
			return true
		}
	}
	return false
}

// Items returns the queue's writes, oldest first.
func (q *Queue) Items() []Pending {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]Pending, len(q.items))
	for i, item := range q.items {
		out[i] = *item
	}
	return out
}

// Flush sends every write still queued now, as at shutdown: Sami was told
// each would be sent, and only his undo cancels one.
func (q *Queue) Flush() {
	q.mu.Lock()
	var due []*Pending
	for _, item := range q.items {
		if item.State == StateQueued && item.timer.Stop() {
			due = append(due, item)
		}
	}
	q.mu.Unlock()
	for _, p := range due {
		q.fire(p)
	}
}
