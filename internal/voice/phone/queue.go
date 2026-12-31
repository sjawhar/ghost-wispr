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
	// Due is when it is sent: QueueWait after the voice finished the speech
	// that told Sami of it (Arm), or the fallback after At, or, while that
	// speech still holds it then, one QueueWait after the fallback.
	Due   time.Time
	State string
	Err   error
	send  func(context.Context) error
	timer stopper
	gen   int  // the timer's generation: a timer of an older one does nothing
	armed bool // Arm started its wait: it is never started again
	held  bool // a speech that tells of it plays (Hold): the fallback waits
	late  bool // the fallback came while held: it fires on Release, or one QueueWait later
	key   string
}

// errNotSent marks a send's error as one from before any request went out,
// such as a check that the ask did not change.
var errNotSent = errors.New("not sent")

// ErrQueueClosed is Add's refusal once Flush has begun: the program stops.
var ErrQueueClosed = errors.New("the voice is stopping, so no write is queued now")

// ErrCallCancelled is Add's refusal for a call the engine cancelled.
var ErrCallCancelled = errors.New("the call was cancelled before its write was queued")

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
	// closed is set by Flush: Add refuses from then on.
	closed bool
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

// fallback is how long a queued write waits for the speech that tells Sami
// of it: two and a half times the wait (20 s for 8 s) after it was queued,
// for a voice that never says it.
func (q *Queue) fallback() time.Duration { return q.wait * 5 / 2 }

// startTimer times p to fire after d, in a new generation. q.mu is held.
func (q *Queue) startTimer(p *Pending, d time.Duration, fallback bool) {
	p.gen++
	gen := p.gen
	p.Due = q.now().Add(d)
	p.timer = q.after(d, func() { q.fire(p, gen, fallback) })
}

// Add queues send and returns what was queued. admit, when set, runs under
// the queue's lock with the new act's name and refuses it by returning
// false (the call was cancelled), so a cancel is never lost between its
// check and the queueing. send runs once: QueueWait after the speech that
// tells Sami of it ends (Arm), or the fallback after Add, unless Undo
// cancels it before. After Flush has begun, Add refuses.
func (q *Queue) Add(kind, askID, title, summary, call string, admit func(act string) bool, send func(context.Context) error) (Pending, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return Pending{}, ErrQueueClosed
	}
	act := "q" + strconv.Itoa(q.n+1)
	if admit != nil && !admit(act) {
		return Pending{}, ErrCallCancelled
	}
	q.n++
	p := &Pending{Act: act, Kind: kind, AskID: askID, Title: title, Summary: summary, Call: call, At: q.now(),
		State: StateQueued, send: send, key: uuid.NewString()}
	q.items = append(q.items, p)
	q.startTimer(p, q.fallback(), true)
	return *p, nil
}

// find is the item act. q.mu is held.
func (q *Queue) find(act string) *Pending {
	for _, item := range q.items {
		if item.Act == act {
			return item
		}
	}
	return nil
}

// Arm starts act's QueueWait now, when Sami has heard to its end the
// speech that tells him of it (its receipt), once: a later speech never
// starts it again. The wait is the whole QueueWait even past the fallback,
// as long as the fallback has not sent it. A write sent, being sent or
// cancelled is left as it is.
func (q *Queue) Arm(act string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	p := q.find(act)
	if p == nil || p.State != StateQueued || p.armed {
		return
	}
	if !p.timer.Stop() && !p.late {
		return // the fallback fired: the send is on its way
	}
	p.armed, p.held, p.late = true, false, false
	q.startTimer(p, q.wait, false)
}

// Hold keeps act's fallback from sending it while a speech that tells Sami
// of it plays: a fallback that comes meanwhile waits for Release, Arm, or
// one more QueueWait (fire), whichever comes first.
func (q *Queue) Hold(act string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if p := q.find(act); p != nil && p.State == StateQueued && !p.armed {
		p.held = true
	}
}

// Release ends Hold: the speech was cut, ended with no word of its
// delivery, or the call ended. A fallback that came meanwhile sends it now.
func (q *Queue) Release(act string) {
	q.mu.Lock()
	p := q.find(act)
	if p == nil || !p.held {
		q.mu.Unlock()
		return
	}
	p.held = false
	late, gen := p.late, p.gen
	q.mu.Unlock()
	if late {
		go q.fire(p, gen, false)
	}
}

// fire sends p, once, if its timer of generation gen is still its own. A
// fallback that comes while a speech that tells of it plays (Hold) waits
// for Release or Arm, but for one QueueWait at most: an engine that says
// the receipt and then never says whether it was heard holds no write past
// the fallback and one wait (28 s for 8 s) after it was queued.
func (q *Queue) fire(p *Pending, gen int, fallback bool) {
	q.mu.Lock()
	if p.State != StateQueued || gen != p.gen {
		q.mu.Unlock()
		return
	}
	if fallback && p.held {
		p.late = true
		q.startTimer(p, q.wait, false)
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
	case errors.Is(err, errNotSent) || (errors.As(err, &refusal) && refusal.Status < 500):
		// Refused before anything was made: a check, a refusal, a redirect.
		p.State, p.Err = StateFailed, err
	default:
		// No answer, a server error, or an answer that holds no receipt:
		// Dispatch may have made it.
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

// flushWaitAll bounds Flush's wait for the sends in flight.
const flushWaitAll = queueSendWait + 2*time.Second

// Flush sends every write still queued now, as at shutdown: Sami was told
// each would be sent, and only his undo cancels one. It returns when every
// send has ended, its own and those a timer already started, or after
// flushWaitAll. Add refuses from its start: admission is closed before the
// queue drains.
func (q *Queue) Flush() {
	q.mu.Lock()
	q.closed = true
	type due struct {
		p   *Pending
		gen int
	}
	var all []due
	for _, item := range q.items {
		if item.State != StateQueued {
			continue
		}
		// A speech that tells of it no longer holds it: the program stops.
		item.held = false
		if item.timer.Stop() || item.late {
			all = append(all, due{item, item.gen})
		}
	}
	q.mu.Unlock()
	var wg sync.WaitGroup
	for _, d := range all {
		wg.Add(1)
		go func() {
			defer wg.Done()
			q.fire(d.p, d.gen, false)
		}()
	}
	wg.Wait()
	// A timer that fired before the Stop above runs its send on its own.
	end := time.Now().Add(flushWaitAll)
	for q.inFlight() && time.Now().Before(end) {
		time.Sleep(20 * time.Millisecond)
	}
}

// inFlight reports whether a write is still queued or being sent.
func (q *Queue) inFlight() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, item := range q.items {
		if item.State == StateQueued || item.State == StateSending {
			return true
		}
	}
	return false
}
