package session

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/meeting"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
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

//nolint:gocritic // The fact keeps the placement by value, fixed when it is appended.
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

// placeLocked decides the owner of the words of a result the manager takes,
// and the meeting whose exchange a wake among them opens or joins, in the
// hold that takes them: a switch over the meeting's phase, with no default
// (TestEveryPhaseSwitchNamesEveryPhase). Words whose meeting is not fixed yet
// are Undecided in the current epoch, whose one fact decides them where they
// leave the buffer. A result has at most one split point: while an end is
// under way, the words captured before its recording closed are its
// session's, and the words captured after wait (splitLocked). m.mu is held.
func (m *Manager) placeLocked(words []transcribe.Word) meeting.Placement {
	phase := m.phaseLocked()
	switch phase {
	case PhaseNone:
		// The latest session ended whose end has not returned takes the
		// words while capture is paused (givePausedLocked), and may take
		// them once a pause comes; a start under way takes them instead.
		if len(m.closings) == 0 || m.sessionStarts > 0 {
			return placedAll(m.undecidedLocked(""))
		}
		closing := m.closings[len(m.closings)-1].id
		if m.capturePaused {
			return placedAll(decidedOwner(closing))
		}
		return placedAll(m.undecidedLocked(closing))
	case PhaseStarting:
		// The start may fail: only the start that settles decides.
		return placedAll(m.undecidedLocked(""))
	case PhaseRecording, PhaseEndFailedRecording:
		// Every exit gives the words to the current session: a flush's
		// claim returns it, a resume gives them to it, and an end, or a
		// failed end's retry, takes them.
		return placedAll(decidedOwner(m.currentSessionID))
	case PhaseEnding:
		ending := decidedOwner(m.currentSessionID)
		split, closed := m.splitLocked()
		if m.capturePaused || !closed {
			// While paused, every exit gives the buffer to the ending
			// session; while its recording is open, the end takes them.
			return placedAll(ending)
		}
		at := len(words)
		for i := range words {
			if words[i].CapturedStart >= split {
				at = i
				break
			}
		}
		if at == len(words) {
			return placedAll(ending)
		}
		// A wake said while the meeting is saved is the meeting's (S1);
		// the words after its close wait for its end's outcome or the
		// next start.
		return meeting.Placement{Meeting: ending, Before: ending, After: m.undecidedLocked(m.currentSessionID), Split: at}
	case PhaseEndFailedSealed:
		// The sealed session stores no word: they wait for the next one.
		return meeting.Placement{Meeting: decidedOwner(m.currentSessionID), Before: m.undecidedLocked(""), After: m.undecidedLocked(""), Split: 0}
	}
	panic(fmt.Sprintf("session: no owner for the words heard in %s", phase))
}

// decidedOwner is the owner of words session stores.
func decidedOwner(session string) meeting.Owner {
	return meeting.Owner{Kind: meeting.Decided, Session: session}
}

// placedAll places every word of a result, and its wake, with owner.
func placedAll(owner meeting.Owner) meeting.Placement {
	return meeting.Placement{Meeting: owner, Before: owner, After: owner}
}

// undecidedLocked is an owner the one fact of the current epoch decides,
// with the ending session that may still take the words, or "". m.mu is
// held.
func (m *Manager) undecidedLocked(ending string) meeting.Owner {
	m.epochUsed = true
	return meeting.Owner{Kind: meeting.Undecided, Session: ending, Epoch: m.epoch}
}

// splitLocked is the close the end under way splits the words at, on the
// live stream's count: read once, in the first hold after the end's claim
// that finds the recording closed, or set by a retry's claim; false while
// the recording is open. Every take, placement and floor of the attempt uses
// it, so a word is placed where it is stored. m.mu is held; the recorder and
// the live stream never take it.
func (m *Manager) splitLocked() (time.Duration, bool) {
	if m.splitSet {
		return m.split, true
	}
	since, closed := m.sinceCloseLocked()
	if !closed {
		return 0, false
	}
	var captured time.Duration
	if m.stream != nil {
		captured = m.stream.Captured()
	}
	m.split, m.splitSet = captured-since, true
	return m.split, true
}

// sinceCloseLocked is how much audio the recorder has taken since the
// recording that closed last closed; false while a recording is open, or
// with no recorder. m.mu is held; the recorder never takes it.
func (m *Manager) sinceCloseLocked() (time.Duration, bool) {
	if m.recorder == nil {
		return 0, false
	}
	return m.recorder.SinceClose()
}

// decideEpochLocked appends settled, with the current epoch, as the one fact
// that decides it, and opens the next, when an Undecided owner was placed in
// it: the words of the buffer are leaving it where settled says. m.mu is
// held.
func (m *Manager) decideEpochLocked(settled meeting.Settled) {
	if !m.epochUsed {
		return
	}
	settled.Epoch = m.epoch
	m.appendFactLocked(settled)
	m.epoch++
	m.epochUsed = false
}

// sealedEpoch is the epoch a flush's take sealed into its words, if ok.
type sealedEpoch struct {
	epoch uint64
	ok    bool
}

// sealEpochLocked seals the current epoch into words a flush takes and
// claims a session for, when an Undecided owner was placed in it, and opens
// the next: the claim decides it (claimSessionLocked, finishSessionStart).
// m.mu is held.
func (m *Manager) sealEpochLocked() sealedEpoch {
	if !m.epochUsed {
		return sealedEpoch{}
	}
	sealed := sealedEpoch{epoch: m.epoch, ok: true}
	m.sealed = append(m.sealed, m.epoch)
	m.epoch++
	m.epochUsed = false
	return sealed
}

// dropSealedLocked decides sealed, an epoch a flush sealed, as no meeting's:
// its words are stored nowhere (a claim while paused, a failed or panicking
// start). m.mu is held.
func (m *Manager) dropSealedLocked(sealed sealedEpoch) {
	if !sealed.ok {
		return
	}
	if !m.unsealLocked(sealed.epoch) {
		epochFault(m, fmt.Sprintf("epoch %d is decided twice: its words are dropped after another fact decided them", sealed.epoch))
		return
	}
	m.appendFactLocked(meeting.Settled{Session: "", Epoch: sealed.epoch, Why: meeting.SettleDropped})
}

// unsealLocked takes epoch from the sealed epochs still to decide, and
// reports whether it was one. m.mu is held.
func (m *Manager) unsealLocked(epoch uint64) bool {
	i := slices.Index(m.sealed, epoch)
	if i < 0 {
		return false
	}
	m.sealed = slices.Delete(m.sealed, i, i+1)
	return true
}

// epochFault reports a broken rule of the epochs: an epoch decided twice, or
// words stored in a session with no fact that decides them. Tests make it
// panic; the app logs it, and the voice keeps what it got.
var epochFault = func(m *Manager, fault string) {
	m.logger.Error("the meeting voice was told the wrong owner of some words", "operation", "meeting_facts", "fault", fault)
}
