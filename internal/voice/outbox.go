package voice

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// QueuedMessage is one message the unit owes an Envoy session: the key that
// names each send of it, the session it goes to, the message it answers, its
// words, and when the unit took it on. A message that answers a Dispatch
// delivery names no session and goes to the delivery instead (Dispatch), as
// the unit's Envoy session.
type QueuedMessage struct {
	Key       string
	Target    string
	InReplyTo string
	Text      string
	QueuedAt  time.Time
	Dispatch  *envoy.DispatchDelivery
}

// to names where the message goes, for the log.
func (m *QueuedMessage) to() string {
	switch {
	case m.Dispatch == nil:
		return m.Target
	case m.Dispatch.Comment:
		return "the Dispatch comment " + m.Dispatch.ID
	default:
		return "the Dispatch message " + m.Dispatch.ID
	}
}

// MessageQueue is a store of the messages the unit owes. An Outbox reads it
// at each round and forgets a message it owes no more. Its methods run
// inside a round, so they must not call Outbox.Send: the round holds the
// outbox's turn, which is not re-entrant, and the call would wait for its
// own round.
type MessageQueue interface {
	PendingMessages() ([]QueuedMessage, error)
	ForgetMessage(key string) error
}

// MessageSender sends one message to the Envoy session to, as a reply to
// inReplyTo that expects no answer. key names the send: Envoy stores one
// message for every send under one key. It runs inside a round, so it must
// not call Outbox.Send: the round holds the outbox's turn, which is not
// re-entrant, and the call would wait for its own round.
type MessageSender func(ctx context.Context, to, inReplyTo, text, key string) error

// DispatchAnswer answers, in Dispatch, the delivery to: as the unit's Envoy
// session, on the delivery's own reply route (internal/dispatch,
// Client.Answer), where Dispatch keeps the first answer to an attempt, so a
// caller may send it again. It returns an error only for a failure that can
// pass. Inside a round it must not call Outbox.Send, as a MessageSender must
// not.
type DispatchAnswer func(ctx context.Context, to *envoy.DispatchDelivery, text string) error

// SendAttempt is what one send of a queued message came to. Err is nil when
// Envoy stored it, or when Dispatch stored it or will never take it
// (DispatchAnswer). Trying is how long the unit has been sending this
// message, measured from its first attempt in this run, so a message queued
// while the Envoy session was closed has spent none of it. At is when the
// attempt ended, on the outbox's clock.
type SendAttempt struct {
	Err    error
	Trying time.Duration
	At     time.Time
}

// Retention decides what becomes of a message after an attempt: true keeps
// it for a later round, false means the unit owes it no more. Each user of
// an Outbox writes its own rule, so one queue retires by age and another by
// what Envoy answered. It runs inside a round, so it must not call
// Outbox.Send: the round holds the outbox's turn, which is not re-entrant,
// and the call would wait for its own round.
type Retention func(message *QueuedMessage, attempt SendAttempt) bool

// OutboxConfig wires an Outbox.
type OutboxConfig struct {
	Queue MessageQueue
	Send  MessageSender
	// Answer sends each message that answers a Dispatch delivery
	// (QueuedMessage.Dispatch), which Send cannot: it names no Envoy
	// session. Dispatch takes it only from the unit's open Envoy session,
	// so it too waits for the open. Nil drops such a message, with a log
	// line.
	Answer DispatchAnswer
	// Keep decides what becomes of each message; nil keeps a message whose
	// send failed and forgets one Envoy stored.
	Keep Retention
	// Retry is how long a round with messages left waits before it tries
	// them again, while the Envoy session stays open; zero tries again only
	// at the next open or the next round its caller asks for.
	Retry time.Duration
	// Clock supplies the time and the retry timer; nil uses the wall clock.
	// A rule that compares a message's QueuedAt, which a store writes on the
	// wall clock, with SendAttempt.At assumes this clock reads the same.
	Clock LoopTime
	// Go runs each retry as a piece of work, which gives the retry's Send
	// the work's own context: the unit gives work its stop waits for and
	// refuses once it has run (session.Manager.Go). Nil runs the retry on
	// the timer's goroutine, with the context of the run that armed it.
	Go func(func(context.Context))
	// Logf is where the outbox logs; nil logs through the log package.
	Logf func(format string, args ...any)
}

// Outbox sends the messages a queue holds while the unit's Envoy session is
// open, and holds them while it is closed. A message queued before the
// session opens — the start queues a notice for a meeting a crash left open,
// before the voice has a session to send it with — waits for it, as a
// recovered session's lifecycle event waits for its publisher
// (cmd/ghost-wispr, publishRecoveredEnds). A message that answers a Dispatch
// delivery waits for it too: Dispatch takes the answer only as the unit's
// Envoy session (OutboxConfig.Answer).
//
// Each open and close names the Envoy session's run (cmd/ghost-wispr,
// envoyLifetime): an open or a close of a run the outbox has left behind
// changes nothing, so a close that arrives late cannot shut the session that
// replaced it.
type Outbox struct {
	queue MessageQueue
	send  MessageSender
	keep  Retention
	retry time.Duration
	clock LoopTime
	work  func(func(context.Context))
	logf  func(format string, args ...any)
	// answer sends each message send cannot (OutboxConfig.Answer).
	answer DispatchAnswer

	// turn admits one round at a time, so no message is sent twice: a
	// caller holds it for its own round, and a caller that finds it taken
	// waits for it. It is a one-slot channel, so a waiter can stop waiting
	// when its context ends, and it is apart from mu.
	turn chan struct{}
	// roundInFlight, when set, runs in a caller that found the turn taken,
	// before it waits; only a test sets it, to hold the round in flight
	// until a caller has found it.
	roundInFlight func()

	// mu guards what follows, and is never held across a send.
	mu sync.Mutex
	// generation is the newest run of the Envoy session the outbox has
	// heard of, and open says whether that run's session is open.
	generation uint64
	open       bool
	// run is the context every round of the open run runs under, and
	// stopRun cancels it: the run's close or a newer run's open.
	run     context.Context
	stopRun context.CancelFunc
	// firstTry is when the unit first sent each message it still owes, and
	// timer is the round it has pending.
	firstTry map[string]time.Time
	timer    interface{ Stop() bool }
}

// NewOutbox builds the outbox cfg describes. It only reads cfg.
func NewOutbox(cfg *OutboxConfig) *Outbox {
	logf := cfg.Logf
	if logf == nil {
		logf = log.Printf
	}
	var clock LoopTime = WallClock{}
	if cfg.Clock != nil {
		clock = cfg.Clock
	}
	keep := cfg.Keep
	if keep == nil {
		keep = func(_ *QueuedMessage, attempt SendAttempt) bool { return attempt.Err != nil }
	}
	return &Outbox{queue: cfg.Queue, send: cfg.Send, answer: cfg.Answer, keep: keep, retry: cfg.Retry, clock: clock, work: cfg.Go, logf: logf,
		turn: make(chan struct{}, 1), firstTry: map[string]time.Time{}}
}

// EnvoyOpened sends what is queued, and lets every later round send: the
// unit's Envoy session is open under run generation, which counts from one
// (cmd/ghost-wispr, envoyLifetime). The run gets a context of its own, made
// from ctx without its cancel, and every round runs under it until the run
// closes (EnvoyClosed); ctx decides only whether this call waits for its
// round (Send). The open of a newer run cancels the older run's context, so
// a round of the older run that is still sending is cut off. An open of the
// run already open keeps its context and only sends; the unit opens each run
// once (cmd/ghost-wispr, envoyLifetime.start). An open of a run the outbox
// has left behind, or of one it has already seen closed, changes nothing.
func (o *Outbox) EnvoyOpened(ctx context.Context, generation uint64) {
	o.mu.Lock()
	if generation < o.generation || (generation == o.generation && !o.open) {
		o.mu.Unlock()
		return
	}
	if generation > o.generation {
		if o.stopRun != nil {
			o.stopRun()
		}
		o.run, o.stopRun = context.WithCancel(context.WithoutCancel(ctx))
	}
	o.generation, o.open = generation, true
	o.mu.Unlock()
	o.Send(ctx)
}

// EnvoyClosed holds every later round until a session opens again: the run
// generation's Envoy session is closed, and no send can reach Envoy. It
// stops the retry timer and cancels the run's context, so a round still
// sending is cut off and keeps what it did not send (Send). A close of a run
// the outbox has left behind changes nothing. It never takes the turn and
// never waits for a send, so the stop of the Envoy session keeps its
// deadline.
func (o *Outbox) EnvoyClosed(generation uint64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if generation < o.generation {
		return
	}
	o.generation, o.open = generation, false
	o.stopTimerLocked()
	if o.stopRun != nil {
		o.stopRun()
	}
}

// Send runs a round: it sends each queued message and forgets what the
// retention rule no longer keeps. While the Envoy session is closed it sends
// nothing, and the queue keeps every message for the round after it opens.
// A send that fails keeps its message, and each round sends it under the
// same key, so Envoy stores it once however often it is sent. A send its
// context cut off keeps its message whatever the rule says: the unit is
// stopping, not giving up.
//
// One round runs at a time, under the open run's context (EnvoyOpened), not
// ctx. A caller that finds a round in flight waits for it, then runs its own
// round. So when Send returns, a round that read the queue after the call
// began has ended, unless ctx ended first or the session is closed. ctx
// decides only whether the caller waits: a caller whose ctx is done when it
// calls runs no round, and one whose ctx ends while it waits for the turn
// stops waiting.
//
// Send can therefore wait for the rounds ahead of it, then runs its own.
// Each round sends up to k owed messages, and each send is bounded by the
// sender's own timeout: 10 s for the unit's Envoy client (cmd/ghost-wispr,
// newEnvoyHTTP). The turn serves its waiters in no set order, so a call can
// take (rounds ahead + 1) × k × 10 s. The rounds ahead can be the open's
// round and the retry timer's, so with Envoy unreachable the stop can spend
// its whole wait on them even when no meeting ends. A meeting's end at the
// unit's stop calls Send as work the stop waits for, within the stop's 30 s
// (cmd/ghost-wispr, shutdownWait): past it the stop goes on, and the end's
// message stays queued for the next start. The stop then closes the Envoy
// session, whose close cuts off every round, before it closes the store.
//
// A MessageSender, a Retention rule and a MessageQueue's methods run inside
// a round and must not call Send: the turn is not re-entrant, and the call
// would wait for its own round.
func (o *Outbox) Send(ctx context.Context) {
	if o == nil || o.queue == nil || o.send == nil || ctx.Err() != nil {
		return
	}
	select {
	case o.turn <- struct{}{}:
	default:
		if o.roundInFlight != nil {
			o.roundInFlight()
		}
		select {
		case o.turn <- struct{}{}:
			// Both cases can be ready at once, and select picks either: a
			// caller whose context ended before the turn came free still
			// runs no round.
			if ctx.Err() != nil {
				<-o.turn
				return
			}
		case <-ctx.Done():
			return
		}
	}
	defer func() { <-o.turn }()
	o.mu.Lock()
	run, open := o.run, o.open
	o.mu.Unlock()
	if open {
		o.round(run)
	}
}

// SendSoon starts a round as the outbox's work (OutboxConfig.Go), or on a
// goroutine of its own when Go is nil, and returns at once; it does nothing
// while no Envoy run is open, whose open sends the queue, or on a nil
// outbox, as Send. The round is a Send under the open run's context, as the
// retry timer's is, so it waits for a round in flight and the caller does
// not. It never takes the turn itself, so a caller inside a round may call
// it; Send's rule stands.
func (o *Outbox) SendSoon() {
	if o == nil {
		return
	}
	o.mu.Lock()
	run, open := o.run, o.open
	o.mu.Unlock()
	if !open {
		return
	}
	if o.work != nil {
		o.work(o.Send)
		return
	}
	go o.Send(run)
}

// round sends what the queue holds now, once, under ctx, the open run's
// context. While the session is open, a round ends with the queue read and
// every message it sent or retired deleted from the queue, or with a retry
// armed (armRetry): a queue it cannot read, and a message it cannot delete,
// count as owed. The store that failed once can answer the next round, and
// the next meeting's end or open can be days away.
func (o *Outbox) round(ctx context.Context) {
	messages, err := o.queue.PendingMessages()
	if err != nil {
		o.logf("voice: read the messages the unit owes: %v", err)
		o.armRetry(ctx, 1)
		return
	}
	o.keepOnly(messages)
	left := 0
	for i := range messages {
		message := &messages[i]
		// EnvoyClosed cancels the run's context in the same hold of o.mu
		// that marks the run closed, so ctx alone tells a round of the close.
		if ctx.Err() != nil {
			left += len(messages) - i
			break
		}
		if o.unaddressed(message) {
			if !o.forget(message) {
				left++
			}
			continue
		}
		attempt := o.attempt(ctx, message)
		if attempt.Err != nil {
			o.logf("voice: send %q to %q: %v", message.Key, message.to(), attempt.Err)
			if ctx.Err() != nil || errors.Is(attempt.Err, context.Canceled) {
				left++
				continue
			}
		}
		if o.keep(message, attempt) {
			left++
			continue
		}
		if attempt.Err != nil {
			o.logf("voice: the unit stops sending %q to %q after %s of trying", message.Key, message.to(), attempt.Trying.Round(time.Minute))
		}
		if !o.forget(message) {
			left++
		}
	}
	o.armRetry(ctx, left)
}

// unaddressed reports, with a log line, a message that no send can place:
// one to an address Envoy does not carry, or one that answers a Dispatch
// delivery while the outbox has no Dispatch answer (OutboxConfig.Answer).
func (o *Outbox) unaddressed(message *QueuedMessage) bool {
	if message.Dispatch != nil {
		if o.answer == nil {
			o.logf("voice: the unit has no Dispatch answer, so the message %q to %s is dropped", message.Key, message.to())
			return true
		}
		return false
	}
	if err := envoy.ValidSessionID(message.Target); err != nil {
		o.logf("voice: Envoy carries no address %q, so the message %q is dropped: %v", message.Target, message.Key, err)
		return true
	}
	return false
}

// attempt sends one message, and reports how long the unit has been sending
// it. A sender that panics ends that message's attempt alone: the rest of
// the round goes on, and the rule decides what becomes of this one.
func (o *Outbox) attempt(ctx context.Context, message *QueuedMessage) (attempt SendAttempt) {
	first := o.firstAttempt(message.Key)
	defer func() {
		if r := recover(); r != nil {
			attempt.Err = fmt.Errorf("the sender panicked: %v", r)
		}
		attempt.At = o.clock.Now()
		attempt.Trying = attempt.At.Sub(first)
	}()
	if message.Dispatch != nil {
		attempt.Err = o.answer(ctx, message.Dispatch, message.Text)
		return attempt
	}
	attempt.Err = o.send(ctx, message.Target, message.InReplyTo, message.Text, message.Key)
	return attempt
}

// firstAttempt is when the unit first sent the message key names, set to now
// when this is its first send.
func (o *Outbox) firstAttempt(key string) time.Time {
	o.mu.Lock()
	defer o.mu.Unlock()
	first, found := o.firstTry[key]
	if !found {
		first = o.clock.Now()
		o.firstTry[key] = first
	}
	return first
}

// keepOnly forgets what the outbox remembers of messages the queue no longer
// holds.
func (o *Outbox) keepOnly(messages []QueuedMessage) {
	o.mu.Lock()
	defer o.mu.Unlock()
	maps.DeleteFunc(o.firstTry, func(key string, _ time.Time) bool {
		for i := range messages {
			if messages[i].Key == key {
				return false
			}
		}
		return true
	})
}

// forget deletes the message from the queue, and reports whether the queue
// deleted it: a message it could not delete is still owed (round). The
// outbox forgets when it first sent the message only once the queue has
// deleted it, so a message it could not delete keeps its trying time: one
// the rule retired is retired again by the next round's attempt, and is not
// tried afresh.
func (o *Outbox) forget(message *QueuedMessage) bool {
	if err := o.queue.ForgetMessage(message.Key); err != nil {
		o.logf("voice: forget the message %q to %q: %v", message.Key, message.to(), err)
		return false
	}
	o.mu.Lock()
	delete(o.firstTry, message.Key)
	o.mu.Unlock()
	return true
}

// armRetry has the outbox try again after Retry when a round left messages
// owed: the next meeting's end or the next open would otherwise be the only
// trigger, and a send that failed once would wait for one. A round that
// leaves nothing stops the timer and arms none, and so does a round that
// ends while the session is closed. The retry calls Send as the given work
// (OutboxConfig.Go), or else on the timer's goroutine with run, the context
// of the run that armed it. The run's close stops the timer; a timer that
// fires after it passes run, now done, to Send, which then sends nothing,
// and as given work its Send runs a round only while a session is open.
func (o *Outbox) armRetry(run context.Context, left int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.stopTimerLocked()
	if left == 0 || o.retry <= 0 || !o.open {
		return
	}
	o.timer = o.clock.AfterFunc(o.retry, func() {
		if o.work != nil {
			o.work(o.Send)
			return
		}
		o.Send(run)
	})
}

func (o *Outbox) stopTimerLocked() {
	if o.timer != nil {
		o.timer.Stop()
		o.timer = nil
	}
}
