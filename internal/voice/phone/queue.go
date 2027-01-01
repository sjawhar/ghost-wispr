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

// QueueWait is how long a write waits in at-once mode (PostAtOnce) after
// Sami heard its proposal to its end. Dispatch cannot take an answer, an
// approval or a decline back (an answer can only be replaced, a replaced
// approval is 409 ASK_APPROVAL_REVIEW, and no route reopens a declined
// ask), so "undo" in this time cancels it before anything is sent (design
// v3, "Departures from INFRA-4592", 2). In confirm mode Sami's yes sends
// a write at once: the yes is his consent.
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

// Pending is one write the queue holds, bound when it was proposed to its
// target and to what it sends.
type Pending struct {
	Act     string // its act (w1, …), or q1, q2, … in the order queued
	Kind    string // the function that proposed it
	Verdict string // a review's: verdictApprove or verdictChanges
	AskID   string
	Title   string // the target's issue title
	Summary string // what it sends, in words
	Call    string // the function call that proposed it
	At      time.Time
	// Due is when it is sent: the wait Add was given after it was added.
	Due   time.Time
	State string
	Err   error
	send  func(context.Context) error
	timer stopper
	gen   int // the timer's generation: a timer of an older one does nothing
	key   string
	// publishing is set from its send's start until done returned: its
	// outcome is not published before then (settling).
	publishing bool
}

// errNotSent marks a send's error as one from before any request went out,
// such as a check that the ask did not change.
var errNotSent = errors.New("not sent")

// ErrQueueClosed is Add's refusal once Flush has begun: the program stops.
var ErrQueueClosed = errors.New("the voice is stopping, so no write is queued now")

// stopper stops a timer: time.Timer, or a test's.
type stopper interface{ Stop() bool }

// Queue holds each write committed for the wait it was given, then sends
// it, once.
type Queue struct {
	mu    sync.Mutex
	wait  time.Duration
	after func(time.Duration, func()) stopper
	now   func() time.Time
	items []*Pending
	n     int
	// closed is set by Flush: Add refuses from then on.
	closed bool
	// done is told each send's end (sent or failed), outside the lock;
	// ending counts the sends begun whose done has not returned yet: their
	// outcome is not published (Flush waits for them).
	done   func(*Pending)
	ending int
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

// startTimer times p to fire after d, in a new generation. q.mu is held.
func (q *Queue) startTimer(p *Pending, d time.Duration) {
	p.gen++
	gen := p.gen
	p.Due = q.now().Add(d)
	p.timer = q.after(d, func() { q.fire(p, gen) })
}

// Add queues send as write act (q1, q2, … when act is "") and returns what
// was queued. send runs once, wait after Add (at once for 0), unless Undo
// cancels it before. After Flush has begun, Add refuses.
func (q *Queue) Add(act, kind, askID, title, summary, call string, wait time.Duration, send func(context.Context) error) (Pending, error) {
	return q.add(&Pending{Act: act, Kind: kind, AskID: askID, Title: title, Summary: summary, Call: call}, wait, send)
}

// add queues send as the write seed describes (its act, kind, verdict,
// ask, title, summary and call), as Add does.
func (q *Queue) add(seed *Pending, wait time.Duration, send func(context.Context) error) (Pending, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return Pending{}, ErrQueueClosed
	}
	q.n++
	act := seed.Act
	if act == "" {
		act = "q" + strconv.Itoa(q.n)
	}
	p := &Pending{Act: act, Kind: seed.Kind, Verdict: seed.Verdict, AskID: seed.AskID, Title: seed.Title, Summary: seed.Summary,
		Call: seed.Call, At: q.now(), State: StateQueued, send: send, key: uuid.NewString()}
	q.items = append(q.items, p)
	q.startTimer(p, max(wait, 0))
	return *p, nil
}

// fire sends p, once, if its timer of generation gen is still its own.
func (q *Queue) fire(p *Pending, gen int) {
	q.mu.Lock()
	if p.State != StateQueued || gen != p.gen {
		q.mu.Unlock()
		return
	}
	p.State = StateSending
	p.publishing = true
	q.ending++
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
	q.mu.Lock()
	q.ending--
	p.publishing = false
	q.mu.Unlock()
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

// stopAll cancels each write of acts that is still queued, in one hold of
// the queue's lock, and returns those it cancelled. A due timer decides
// under the same lock (fire), so no write queued when the stop took the
// lock is sent after it: an undo that names no write exactly stops them
// all as one step (Sol's eleventh review, finding 7: one write was
// cancelled, then another's timer sent it before the stop reached it).
func (q *Queue) stopAll(acts []string) []Pending {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []Pending
	for _, act := range acts {
		for _, p := range q.items {
			if p.Act != act || p.State != StateQueued {
				continue
			}
			if h := modelHook; h != nil {
				h("words.stop.undo")
			}
			p.State = StateCancelled
			p.timer.Stop()
			out = append(out, *p)
		}
	}
	return out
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

// settling reports whether write act is still on its way: queued, being
// sent, or sent with its outcome not yet published (done has not returned).
// Its outcome line answers the turn that made it (Call.onWay), and the
// engine's audio stays held for it in at-once mode (Call.holdingFor).
func (q *Queue) settling(act string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, item := range q.items {
		if item.Act == act {
			return item.State == StateQueued || item.State == StateSending || item.publishing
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

// Flush drains the queue as the program stops, and returns the writes it
// cancelled. Admission closes first: Add refuses from its start. A write
// whose undo time has not ended (its Due is still to come) is cancelled,
// never sent: Sami was told he could stop it until then, and the stop
// must not take that time from him. A write already due is sent now, if
// its timer has not started its send. Flush returns when every send has
// ended and published its outcome (done returned: the audit, the note and
// the notes file), its own and those a timer started, or after
// flushWaitAll.
func (q *Queue) Flush() []Pending {
	q.mu.Lock()
	q.closed = true
	type due struct {
		p   *Pending
		gen int
	}
	var all []due
	var cancelled []Pending
	now := q.now()
	for _, item := range q.items {
		switch {
		case item.State != StateQueued:
		case item.Due.After(now):
			item.timer.Stop()
			item.State = StateCancelled
			cancelled = append(cancelled, *item)
		case item.timer.Stop():
			all = append(all, due{item, item.gen})
		}
	}
	q.mu.Unlock()
	var wg sync.WaitGroup
	for _, d := range all {
		wg.Add(1)
		go func() {
			defer wg.Done()
			q.fire(d.p, d.gen)
		}()
	}
	wg.Wait()
	// A timer that fired before the Stop above runs its send on its own.
	end := time.Now().Add(flushWaitAll)
	for q.inFlight() && time.Now().Before(end) {
		time.Sleep(20 * time.Millisecond)
	}
	return cancelled
}

// inFlight reports whether a write is still queued or being sent, or a
// send that ended has not published its outcome yet (ending).
func (q *Queue) inFlight() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ending > 0 {
		return true
	}
	for _, item := range q.items {
		if item.State == StateQueued || item.State == StateSending {
			return true
		}
	}
	return false
}
