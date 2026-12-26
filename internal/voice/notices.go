package voice

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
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

// EnvoyClosed holds every later round until the session opens again: the
// unit's Envoy session is closed, and no send can reach Envoy. The voice
// turned off closes it (cmd/ghost-wispr, envoyLifetime.followEnabled).
func (n *UnheardNotices) EnvoyClosed() {
	if n == nil {
		return
	}
	n.mu.Lock()
	n.open = false
	n.mu.Unlock()
}

// Send sends each queued notice and forgets it. While the Envoy session is
// closed it sends nothing, and the queue keeps every notice for the round
// after it opens. A send that fails keeps its notice for the next round,
// which sends it under the same key, so Envoy stores it once however often
// it is sent; a notice no send can ever place is dropped (noSuchAgent).
func (n *UnheardNotices) Send(ctx context.Context) {
	if n == nil {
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
		switch err := n.sendOne(ctx, notice); {
		case err == nil:
		case noSuchAgent(err):
			n.logf("voice: Envoy has no session %q, so the notice of its message %q is dropped: %v", notice.Target, notice.EventID, err)
		default:
			n.logf("voice: tell %q that nobody heard its message %q: %v", notice.Target, notice.EventID, err)
			continue
		}
		if err := n.queue.MarkUnheardNoticeSent(notice.Key); err != nil {
			n.logf("voice: forget the notice sent to %q for message %q: %v", notice.Target, notice.EventID, err)
		}
	}
}

func (n *UnheardNotices) sendOne(ctx context.Context, notice *storage.UnheardNotice) error {
	if err := envoy.ValidSessionID(notice.Target); err != nil {
		return fmt.Errorf("%w: %w", errNoSessionID, err)
	}
	return n.send(ctx, notice.Target, notice.EventID, notice.Text, notice.Key)
}

// noSuchAgent reports whether err says Envoy has no session to take the
// notice, which no later send can undo: the agent's id is one Envoy carries
// in no address (ValidSessionID), or Envoy answers the send 404 with the
// state gone, which it reports an hour after that session last registered.
// A session that is only unresponsive is none of those: Envoy stores the
// message for it, and the send succeeds.
func noSuchAgent(err error) bool {
	var refusal *envoy.ListenerError
	if errors.As(err, &refusal) {
		return refusal.Status == http.StatusNotFound && refusal.State == string(envoy.StateGone)
	}
	return errors.Is(err, errNoSessionID)
}

// errNoSessionID marks a target Envoy carries in no address, so ValidSessionID's
// refusal of one is told from a send that failed on the way.
var errNoSessionID = errors.New("voice: the notice names no Envoy session")
