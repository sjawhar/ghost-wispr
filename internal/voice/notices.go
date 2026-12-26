package voice

import (
	"context"
	"log"
	"sync"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// NoticeQueue is the store's queue of the notices the unit owes the agents
// whose held messages the room never heard. A recorder session's end and the
// start's recovery of one a crash left open queue them in the write that
// clears those held rows (storage.SQLiteStore.EndSession).
type NoticeQueue interface {
	PendingUnheardNotices() ([]storage.UnheardNotice, error)
	MarkUnheardNoticeSent(key string) error
}

// NoticeSender sends one notice to the Envoy session to, as a reply to the
// message inReplyTo that expects no answer. key names the send: Envoy stores
// one message for every send under one key.
type NoticeSender func(ctx context.Context, to, inReplyTo, text, key string) error

// UnheardNotices sends each queued notice once the unit's Envoy session is
// open. A notice queued before it opens — the start queues one for a meeting
// a crash left open, before the voice has a session to send it with — waits
// for it, as a recovered session's lifecycle event waits for its publisher
// (cmd/ghost-wispr, publishRecoveredEnds).
type UnheardNotices struct {
	queue NoticeQueue
	send  NoticeSender
	logf  func(format string, args ...any)

	// mu holds one round at a time, so two rounds never send one notice
	// twice, and guards open.
	mu   sync.Mutex
	open bool
}

// NewUnheardNotices sends the notices queue holds through send. A nil logf
// logs through the log package, as the loop does.
func NewUnheardNotices(queue NoticeQueue, send NoticeSender, logf func(format string, args ...any)) *UnheardNotices {
	if logf == nil {
		logf = log.Printf
	}
	return &UnheardNotices{queue: queue, send: send, logf: logf}
}

// EnvoyOpened sends what is queued, and lets every later round send: the
// unit's Envoy session is open.
func (n *UnheardNotices) EnvoyOpened(ctx context.Context) {
	if n == nil {
		return
	}
	n.mu.Lock()
	n.open = true
	n.mu.Unlock()
	n.Send(ctx)
}

// Send sends each queued notice and forgets it. Until the Envoy session has
// opened (EnvoyOpened) it sends nothing, and the queue keeps every notice
// for the round after it opens. A send that fails keeps its notice for the
// next round, which sends it under the same key, so Envoy stores it once
// however often it is sent.
func (n *UnheardNotices) Send(ctx context.Context) {
	if n == nil || n.queue == nil || n.send == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.open {
		return
	}
	notices, err := n.queue.PendingUnheardNotices()
	if err != nil {
		n.logf("voice: read the notices of the messages the room never heard: %v", err)
		return
	}
	for i := range notices {
		notice := &notices[i]
		if ctx.Err() != nil {
			return
		}
		if err := n.send(ctx, notice.Target, notice.EventID, notice.Text, notice.Key); err != nil {
			n.logf("voice: tell %s that nobody heard its message %s: %v", notice.Target, notice.EventID, err)
			continue
		}
		if err := n.queue.MarkUnheardNoticeSent(notice.Key); err != nil {
			n.logf("voice: forget the notice sent to %s for message %s: %v", notice.Target, notice.EventID, err)
		}
	}
}
