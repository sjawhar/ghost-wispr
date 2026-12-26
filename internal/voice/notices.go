package voice

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// NoticeQueue is the store's queue of the notices the unit owes the agents
// whose held messages the room never heard. A recorder session's end and the
// start's recovery of one a crash left open queue them in the write that
// clears those held rows (storage.SQLiteStore.EndSession).
type NoticeQueue interface {
	PendingUnheardNotices() ([]storage.UnheardNotice, error)
	ForgetUnheardNotice(key string) error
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
// it is sent, and an agent that comes back is still told. A notice no send
// can ever place (noSuchAgent) is dropped, and so is one older than
// unheardNoticeKept, which bounds what the queue can grow to.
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
		if kept := time.Since(notice.QueuedAt); kept > unheardNoticeKept {
			n.logf("voice: %q did not take the notice of its message %q in %s, so it is dropped", notice.Target, notice.EventID, kept.Round(time.Hour))
		} else {
			switch err := n.sendOne(ctx, notice); {
			case err == nil:
			case noSuchAgent(err):
				n.logf("voice: Envoy carries no address %q, so the notice of its message %q is dropped: %v", notice.Target, notice.EventID, err)
			default:
				n.logf("voice: tell %q that nobody heard its message %q: %v", notice.Target, notice.EventID, err)
				continue
			}
		}
		if err := n.queue.ForgetUnheardNotice(notice.Key); err != nil {
			n.logf("voice: forget the notice of %q for message %q: %v", notice.Target, notice.EventID, err)
		}
	}
}

func (n *UnheardNotices) sendOne(ctx context.Context, notice *storage.UnheardNotice) error {
	if err := envoy.ValidSessionID(notice.Target); err != nil {
		return fmt.Errorf("%w: %w", errNoSessionID, err)
	}
	return n.send(ctx, notice.Target, notice.EventID, notice.Text, notice.Key)
}

// unheardNoticeKept bounds how long the unit keeps sending a notice its
// agent does not take: after three days it stops trying, so the queue holds
// no row for an agent that never comes back. The span is Envoy's own
// retention of a stored message, which is as long as a notice placed now
// would wait to be read. Envoy's "gone" is no bound: it reports a session
// gone an hour after its last registration, and a session resumed under
// that id registers again (legion-envoy, the registry's gone horizon), so a
// notice dropped on a gone answer would be lost to an agent that comes back.
const unheardNoticeKept = 72 * time.Hour

// noSuchAgent reports whether err says the notice names an address Envoy
// carries in none of its sends (ValidSessionID), which no later send can
// undo.
func noSuchAgent(err error) bool {
	return errors.Is(err, errNoSessionID)
}

// errNoSessionID marks a target Envoy carries in no address, so ValidSessionID's
// refusal of one is told from a send that failed on the way.
var errNoSessionID = errors.New("voice: the notice names no Envoy session")
