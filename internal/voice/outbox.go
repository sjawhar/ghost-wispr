package voice

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// QueuedMessage is one message the unit owes an Envoy session: the key that
// names each send of it, the session it goes to, the message it answers, its
// words, and when the unit took it on.
type QueuedMessage struct {
	Key       string
	Target    string
	InReplyTo string
	Text      string
	QueuedAt  time.Time
}

// MessageQueue is a store of the messages the unit owes. An Outbox reads it
// at each round and forgets a message it owes no more.
type MessageQueue interface {
	PendingMessages() ([]QueuedMessage, error)
	ForgetMessage(key string) error
}

// MessageSender sends one message to the Envoy session to, as a reply to
// inReplyTo that expects no answer. key names the send: Envoy stores one
// message for every send under one key.
type MessageSender func(ctx context.Context, to, inReplyTo, text, key string) error

// SendAttempt is what one send of a queued message came to. Err is nil when
// Envoy stored it. Trying is how long the unit has been sending this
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
// what Envoy answered.
type Retention func(message *QueuedMessage, attempt SendAttempt) bool

// OutboxConfig wires an Outbox.
type OutboxConfig struct {
	Queue MessageQueue
	Send  MessageSender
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
	// Logf is where the outbox logs; nil logs through the log package.
	Logf func(format string, args ...any)
}

// Outbox sends the messages a queue holds while the unit's Envoy session is
// open, and holds them while it is closed. A message queued before the
// session opens — the start queues a notice for a meeting a crash left open,
// before the voice has a session to send it with — waits for it, as a
// recovered session's lifecycle event waits for its publisher
// (cmd/ghost-wispr, publishRecoveredEnds).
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
	logf  func(format string, args ...any)

	// sending admits one round at a time, so no message is sent twice. Each
	// caller asks for a round (asked) before it bids for one, and the round
	// in flight runs once more for an ask that arrives while it runs, under
	// the context of the caller that asked.
	sending atomic.Bool
	asked   atomic.Pointer[roundAsk]
	// competing, when set, runs in each caller between its ask and its bid;
	// only a test sets it, to hold a caller there while a round ends.
	competing func()

	// mu guards what follows, and is never held across a send.
	mu sync.Mutex
	// generation is the newest run of the Envoy session the outbox has
	// heard of, and open says whether that run's session is open.
	generation uint64
	open       bool
	// firstTry is when the unit first sent each message it still owes, and
	// timer is the round it has pending.
	firstTry map[string]time.Time
	timer    interface{ Stop() bool }
}

// NewOutbox builds the outbox cfg describes.
func NewOutbox(cfg OutboxConfig) *Outbox {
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
	return &Outbox{queue: cfg.Queue, send: cfg.Send, keep: keep, retry: cfg.Retry, clock: clock, logf: logf,
		firstTry: map[string]time.Time{}}
}

// EnvoyOpened sends what is queued, and lets every later round send: the
// unit's Envoy session is open under run generation, which counts from one
// (cmd/ghost-wispr, envoyLifetime). An open of a run the outbox has left
// behind, or of one it has already seen closed, changes nothing.
func (o *Outbox) EnvoyOpened(ctx context.Context, generation uint64) {
	if o == nil {
		return
	}
	o.mu.Lock()
	if generation < o.generation || (generation == o.generation && !o.open) {
		o.mu.Unlock()
		return
	}
	o.generation, o.open = generation, true
	o.mu.Unlock()
	o.Send(ctx)
}

// EnvoyClosed holds every later round until a session opens again: the run
// generation's Envoy session is closed, and no send can reach Envoy. A close
// of a run the outbox has left behind changes nothing. It never waits for a
// send, so the stop of the Envoy session keeps its deadline.
func (o *Outbox) EnvoyClosed(generation uint64) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if generation < o.generation {
		return
	}
	o.generation, o.open = generation, false
	o.stopTimerLocked()
}

// Send sends each queued message and forgets what the retention rule no
// longer keeps. While the Envoy session is closed it sends nothing, and the
// queue keeps every message for the round after it opens. A send that fails
// keeps its message, and each round sends it under the same key, so Envoy
// stores it once however often it is sent. A send its context cut off keeps
// its message whatever the rule says: the unit is stopping, not giving up.
//
// One round runs at a time. A caller that finds a round in flight leaves it
// to that round, which reads the queue once more before it ends, under that
// caller's context: a message queued while it ran waits for no later
// trigger, even when the stop has cut off the round in flight.
func (o *Outbox) Send(ctx context.Context) {
	if o == nil || o.queue == nil || o.send == nil {
		return
	}
	// Every caller asks before it bids. A caller that loses the bid has then
	// asked before the round in flight gives up its turn
	// (sending.Store(false)) and reads asked again: atomic operations happen
	// in one order, and the lost bid saw the round still holding its turn.
	o.ask(ctx)
	if o.competing != nil {
		o.competing()
	}
	if !o.sending.CompareAndSwap(false, true) {
		return
	}
	for {
		// No ask left means a round that ran after this caller asked has
		// served it, so this caller runs none.
		if ask := o.asked.Swap(nil); ask != nil {
			o.round(ask.ctx)
		}
		o.sending.Store(false)
		if o.asked.Load() == nil || !o.sending.CompareAndSwap(false, true) {
			return
		}
	}
}

// roundAsk is one caller's request for a round, with the context that round
// runs under.
type roundAsk struct{ ctx context.Context }

// ask records a caller's request for a round. A request whose context is
// already done replaces no pending request whose context is not: the round
// would then run under the dead context, break before it sent, and the live
// caller's message would wait for a later trigger.
func (o *Outbox) ask(ctx context.Context) {
	next := &roundAsk{ctx: ctx}
	for {
		pending := o.asked.Load()
		if pending != nil && ctx.Err() != nil && pending.ctx.Err() == nil {
			return
		}
		if o.asked.CompareAndSwap(pending, next) {
			return
		}
	}
}

// round sends what the queue holds now, once.
func (o *Outbox) round(ctx context.Context) {
	if !o.isOpen() {
		return
	}
	messages, err := o.queue.PendingMessages()
	if err != nil {
		o.logf("voice: read the messages the unit owes: %v", err)
		return
	}
	o.keepOnly(messages)
	left := 0
	for i := range messages {
		message := &messages[i]
		if ctx.Err() != nil || !o.isOpen() {
			left += len(messages) - i
			break
		}
		if err := envoy.ValidSessionID(message.Target); err != nil {
			o.logf("voice: Envoy carries no address %q, so the message %q is dropped: %v", message.Target, message.Key, err)
			o.forget(message)
			continue
		}
		attempt := o.attempt(ctx, message)
		if attempt.Err != nil {
			o.logf("voice: send %q to %q: %v", message.Key, message.Target, attempt.Err)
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
			o.logf("voice: the unit stops sending %q to %q after %s of trying", message.Key, message.Target, attempt.Trying.Round(time.Minute))
		}
		o.forget(message)
	}
	o.armRetry(ctx, left)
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
	attempt.Err = o.send(ctx, message.Target, message.InReplyTo, message.Text, message.Key)
	return attempt
}

func (o *Outbox) isOpen() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.open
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

func (o *Outbox) forget(message *QueuedMessage) {
	o.mu.Lock()
	delete(o.firstTry, message.Key)
	o.mu.Unlock()
	if err := o.queue.ForgetMessage(message.Key); err != nil {
		o.logf("voice: forget the message %q to %q: %v", message.Key, message.Target, err)
	}
}

// armRetry has the outbox try again after Retry when a round left messages
// owed: the next meeting's end or the next open would otherwise be the only
// trigger, and a send that failed once would wait for one. A round that
// leaves nothing stops the timer, and a round the stop cut off arms none:
// the next start sends what is still owed.
func (o *Outbox) armRetry(ctx context.Context, left int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.stopTimerLocked()
	if left == 0 || o.retry <= 0 || !o.open || ctx.Err() != nil {
		return
	}
	o.timer = o.clock.AfterFunc(o.retry, func() { o.Send(ctx) })
}

func (o *Outbox) stopTimerLocked() {
	if o.timer != nil {
		o.timer.Stop()
		o.timer = nil
	}
}
