package session

import (
	"context"
	"sync"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/meeting"
)

// Fact is one entry of the stream the manager tells the meeting voice what it
// decided through, in the order it decided it (SetMeetingSink): a
// *ResultFact, or a meeting.Started, meeting.Settled, meeting.Ended,
// meeting.Closed, meeting.Deleted, meeting.Barrier or LostFact value.
type Fact any

// ResultFact is a live result's place in the stream. The manager appends it
// in the hold where it takes the result's words and places them, and keeps or
// withdraws it before MessageKeptOn returns (main's rule: a result taken while
// capture was paused or resumed reaches no one). Its placement and carry are
// fixed when it is appended.
type ResultFact struct {
	placement meeting.Placement
	carry     any
	done      chan struct{} // closed when the result is kept or withdrawn

	mu    sync.Mutex
	kept  *api.MessageResponse
	ready bool
}

func newResultFact(p meeting.Placement, carry any) *ResultFact {
	return &ResultFact{placement: p, carry: carry, done: make(chan struct{})}
}

// Result returns what the manager kept of the result (nil when it withdrew
// it, and while it has not decided), where it placed the result's words, the
// carry MessageKeptOn was given, and whether the manager has decided.
func (f *ResultFact) Result() (kept *api.MessageResponse, p meeting.Placement, carry any, ready bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.kept, f.placement, f.carry, f.ready
}

// settle keeps kept as the result, or withdraws it when kept is nil. The first
// settle stands: MessageKeptOn's last hold decides, and the withdraw it defers
// for every other exit, panics included, then changes nothing.
func (f *ResultFact) settle(kept *api.MessageResponse) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ready {
		return
	}
	f.kept, f.ready = kept, true
	close(f.done)
}

// LostFact says a store of Session's words failed: Words are those the store
// did not store, which no meeting has.
type LostFact struct {
	Session string
	Words   []LostWord
}

// LostWord is a word a store lost.
type LostWord struct {
	Start, End float64 // Deepgram's times on the word's live stream
	Carry      any     // the carry of the result the word came in
}

// FactPump hands the facts a manager appends (Append, the sink) to deliver,
// in the order appended, from one goroutine (Run), outside the manager's
// lock. It waits at a result slot until the manager keeps or withdraws it,
// and skips a withdrawn one.
type FactPump struct {
	deliver func(Fact)

	mu    sync.Mutex
	more  *sync.Cond // signalled, with mu, when a fact is appended or Run's context ends
	queue []Fact
	stop  context.Context // Run's context, once Run has begun
}

// NewFactPump returns a pump that hands each fact to deliver.
func NewFactPump(deliver func(Fact)) *FactPump {
	p := &FactPump{deliver: deliver}
	p.more = sync.NewCond(&p.mu)
	return p
}

// Append queues f to be handed on. It never blocks and never calls out, so
// the manager calls it under its lock (SetMeetingSink). A fact appended once
// Run's context has ended is dropped.
func (p *FactPump) Append(f Fact) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stop != nil && p.stop.Err() != nil {
		return
	}
	p.queue = append(p.queue, f)
	p.more.Signal()
}

// Run hands the facts on, in order, until ctx ends. It then hands on every
// fact appended before ctx ended, waiting at a result not kept yet, and
// returns; it hands on none appended after. A manager runs it as background
// work (Go), so StopBackground waits for it, up to its own limit.
func (p *FactPump) Run(ctx context.Context) {
	p.mu.Lock()
	p.stop = ctx
	p.mu.Unlock()
	defer context.AfterFunc(ctx, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.more.Broadcast()
	})()
	for {
		f, ok := p.next(ctx)
		if !ok {
			return
		}
		if slot, isSlot := f.(*ResultFact); isSlot {
			<-slot.done
			if kept, _, _, _ := slot.Result(); kept == nil {
				continue
			}
		}
		p.deliver(f)
	}
}

// next takes the oldest fact not handed on, waiting for one while ctx has
// not ended, and reports false once ctx has ended and none is left.
func (p *FactPump) next(ctx context.Context) (Fact, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.queue) == 0 {
		if ctx.Err() != nil {
			return nil, false
		}
		p.more.Wait()
	}
	f := p.queue[0]
	p.queue[0] = nil
	p.queue = p.queue[1:]
	return f, true
}

// SetMeetingSink sets where the manager appends its facts for the meeting
// voice: each in the hold of the manager's lock where the manager does what
// the fact reports, so their order is the order it decided. sink is called
// with that lock held: it must not block, and must not call the manager or
// the voice (FactPump.Append). Once StopBackground has begun, no fact is
// appended. With no sink, the facts go nowhere.
func (m *Manager) SetMeetingSink(sink func(Fact)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.meetingSink = sink
}

// SetClock sets the clock a start's settle time is read from
// (meeting.Started.SettledAt): time.Now unless set.
func (m *Manager) SetClock(now func() time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clock = now
}

// nowLocked reads the manager's clock (SetClock). m.mu is held.
func (m *Manager) nowLocked() time.Time {
	if m.clock == nil {
		return time.Now()
	}
	return m.clock()
}

// Barrier appends a meeting.Barrier that runs run in its place in the
// stream, after every fact appended before it.
func (m *Manager) Barrier(run func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.appendFactLocked(meeting.Barrier{Run: run})
}

// appendFactLocked appends f to the meeting sink, unless StopBackground has
// begun: the voice then hears nothing more, as main ran no session-ended
// hook after the stop. m.mu is held.
func (m *Manager) appendFactLocked(f Fact) {
	if m.meetingSink == nil || m.backgroundStopped {
		return
	}
	m.meetingSink(f)
}
