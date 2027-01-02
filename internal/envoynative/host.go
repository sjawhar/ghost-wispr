package envoynative

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sjawhar/envoy/nativeclient"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// The kinds of item the host records (Store.RecordEnvoyNativeAnswer).
const (
	kindMessage    = "message"
	kindUnreadable = "unreadable"
	kindGap        = "gap"
)

// The answers the host records, as the store spells them.
const (
	answerHandled = "handled"
	answerNever   = "never"
)

// deliverTimeout bounds one Deliver, as the legacy session bounds one relay
// frame's.
const deliverTimeout = 2 * time.Minute

// keepHandled is how long the host keeps the record of an item it answered
// Handled: the 72 hours the library asks for, and a day for the clocks'
// margin, since a unit with no clock of its own can start with a wrong time.
// A Never stays for good.
const keepHandled = 96 * time.Hour

// pruneEvery is how often the host deletes the Handled records older than
// keepHandled, at most.
const pruneEvery = time.Hour

// errTakesNoRoleMail is the host's answer to an item of a role: the unit
// names none, so none comes.
var errTakesNoRoleMail = errors.New("envoynative: the unit takes no role's mail")

// host is the unit's nativeclient.SessionMailHost for one Session: it hands
// each message to Deliver, one at a time in the order given, records what it
// answered before it answers Handled, and stores the session's mail state.
// A new Session gets a new host, which so forgets the number of "not now"s.
type host struct {
	session  string
	store    Store
	deliver  func(context.Context, *envoy.Message) error
	log      *slog.Logger
	now      func() time.Time
	tell     func(nativeclient.Word)
	current  atomic.Pointer[nativeclient.Session]
	shutdown context.CancelFunc
	life     context.Context
	worked   sync.WaitGroup

	mu       sync.Mutex
	queue    []given
	wake     chan struct{}
	putOffs  uint64
	pruned   time.Time
	gone     map[string]bool
	told     map[string]bool
	recordMu sync.Mutex
	record   mailRecord
}

type given struct {
	ctx    context.Context
	item   nativeclient.Item
	answer func(nativeclient.Answer) uint64
}

func newHost(session string, store Store, record mailRecord, deliver func(context.Context, *envoy.Message) error, log *slog.Logger, now func() time.Time, tell func(nativeclient.Word)) *host {
	life, shutdown := context.WithCancel(context.Background())
	h := &host{
		session: session, store: store, deliver: deliver, log: log, now: now, tell: tell, life: life, shutdown: shutdown,
		wake: make(chan struct{}, 1), gone: map[string]bool{}, told: map[string]bool{}, record: record,
	}
	h.prune()
	h.worked.Add(1)
	go h.work()
	return h
}

// started gives the host its Session, whose mail status each record of an
// answer stores.
func (h *host) started(s *nativeclient.Session) { h.current.Store(s) }

// close ends the worker once the Session has stopped: an item still queued
// gets NotNow, which the session, over by then, no longer reads.
func (h *host) close() {
	h.shutdown()
	h.worked.Wait()
}

// Give queues item for the worker and returns at once.
func (h *host) Give(ctx context.Context, item nativeclient.Item, answer func(nativeclient.Answer) uint64) error {
	if item.Mail == nil {
		return errTakesNoRoleMail
	}
	h.mu.Lock()
	h.queue = append(h.queue, given{ctx: ctx, item: item, answer: answer})
	h.mu.Unlock()
	select {
	case h.wake <- struct{}{}:
	default:
	}
	return nil
}

func (h *host) work() {
	defer h.worked.Done()
	for {
		h.mu.Lock()
		if len(h.queue) == 0 {
			h.mu.Unlock()
			select {
			case <-h.life.Done():
				return
			case <-h.wake:
			}
			continue
		}
		g := h.queue[0]
		h.queue = h.queue[1:]
		h.mu.Unlock()
		if h.life.Err() != nil {
			g.answer(nativeclient.NotNow)
			continue
		}
		h.take(g)
		h.prune()
	}
}

// take answers one item as the library's documentation has a host answer it.
func (h *host) take(g given) {
	m := g.item.Mail
	switch {
	case m.Message != nil:
		h.takeMessage(g, m.Message)
	case m.Unreadable != nil:
		h.takeNotice(g, kindUnreadable, m.Unreadable.MessageID, func() {
			h.log.Warn("envoy native: a message of the unit's session cannot be read; it is answered handled and lost",
				"message_id", m.Unreadable.MessageID, "newer_format", m.Unreadable.NewerFormat, "format", m.Unreadable.Format)
		})
	case m.Gap != nil:
		gap := m.Gap.Gap
		h.takeNotice(g, kindGap, gap.Session+" "+gap.GapID, func() {
			h.log.Warn("envoy native: mail of the unit's session can have been lost", "gap", gap.GapID, "kind", gap.Kind,
				"mailbox_session", gap.Session, "last_lost", gap.LastLost, "since", gap.Since, "follows_slept", m.Gap.FollowsSlept)
		})
	default:
		h.putOff(g, false)
	}
}

func (h *host) takeMessage(g given, m *nativeclient.SessionMessage) {
	id, givenAt := m.Mail.MessageID, m.GivenAt
	said, known, err := h.store.EnvoyNativeAnswer(kindMessage, id, givenAt)
	if err == nil && !known && g.item.RecordOnly && givenAt != 0 {
		said, known, err = h.store.EnvoyNativeAnswer(kindMessage, id, 0)
	}
	switch {
	case err != nil:
		h.log.Warn("envoy native: cannot read the record of a message; it comes again", "message_id", id, "error", err)
		h.putOff(g, givenAt != 0)
		return
	case known:
		g.answer(answerOf(said))
		return
	case g.item.RecordOnly:
		// The message asks for a delivery mode the unit does not take, so the
		// unit's record alone answers it, and it has none.
		h.answerRecorded(g, kindMessage, id, givenAt, answerNever, givenAt != 0)
		return
	case givenAt == 0 && (g.item.PutOffs < h.lastPutOffs() || h.isGone(m.Mail.OriginProject)):
		h.putOff(g, false)
		return
	}
	message, ok := envoy.MessageFromEnvelope([]byte(m.Mail.Body))
	if !ok && m.Envelope.EventID != "" {
		if raw, err := json.Marshal(m.Envelope); err == nil {
			message, ok = envoy.MessageFromEnvelope(raw)
		}
	}
	if !ok {
		h.log.Warn("envoy native: a message of the unit's session carries no envelope; it is answered handled and dropped", "message_id", id)
		h.answerRecorded(g, kindMessage, id, givenAt, answerHandled, givenAt != 0)
		return
	}
	ctx, cancel := context.WithTimeout(g.ctx, deliverTimeout)
	err = h.deliver(ctx, &message)
	cancel()
	if err != nil {
		h.log.Warn("envoy native: the unit could not take a message; it comes again", "event_id", message.EventID, "error", err)
		h.putOff(g, givenAt != 0)
		return
	}
	h.answerRecorded(g, kindMessage, id, givenAt, answerHandled, givenAt != 0)
}

// takeNotice answers a message that cannot be read or a gap: logged by say,
// recorded, then Handled.
func (h *host) takeNotice(g given, kind, item string, say func()) {
	said, known, err := h.store.EnvoyNativeAnswer(kind, item, 0)
	switch {
	case err != nil:
		h.log.Warn("envoy native: cannot read the record of an item; it comes again", "kind", kind, "error", err)
		h.putOff(g, false)
		return
	case known:
		g.answer(answerOf(said))
		return
	case g.item.PutOffs < h.lastPutOffs():
		h.putOff(g, false)
		return
	}
	say()
	h.answerRecorded(g, kind, item, 0, answerHandled, false)
}

// answerRecorded records answer for the item, then gives it: a record that
// does not write puts the item off.
func (h *host) answerRecorded(g given, kind, item string, givenAt uint64, answer string, alone bool) {
	var confirmed time.Time
	if s := h.current.Load(); s != nil {
		confirmed = s.MailStatus().ListConfirmedAt
	}
	if err := h.store.RecordEnvoyNativeAnswer(h.session, kind, item, givenAt, answer, h.now(), confirmed); err != nil {
		h.log.Warn("envoy native: cannot record an answer; the item comes again", "kind", kind, "error", err)
		h.putOff(g, alone)
		return
	}
	g.answer(answerOf(answer))
}

// putOff answers NotNow. The number it gives back puts off each later item
// that was given before it, but for a message given again (alone), which
// stands outside that order.
func (h *host) putOff(g given, alone bool) {
	n := g.answer(nativeclient.NotNow)
	if alone {
		return
	}
	h.mu.Lock()
	h.putOffs = max(h.putOffs, n)
	h.mu.Unlock()
}

func (h *host) lastPutOffs() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.putOffs
}

func answerOf(said string) nativeclient.Answer {
	if said == answerNever {
		return nativeclient.Never
	}
	return nativeclient.Handled
}

func (h *host) isGone(project string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return project != "" && h.gone[project]
}

// rights tells the host the projects of the session's new rights: a project
// that WordProjectGone took away and that they hold is back.
func (h *host) rights(projects []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, project := range projects {
		delete(h.gone, project)
	}
}

// prune deletes the Handled records older than keepHandled, at most once per
// pruneEvery.
func (h *host) prune() {
	now := h.now()
	h.mu.Lock()
	due := h.pruned.IsZero() || now.Sub(h.pruned) >= pruneEvery
	if due {
		h.pruned = now
	}
	h.mu.Unlock()
	if !due {
		return
	}
	if n, err := h.store.PruneEnvoyNativeAnswers(now.Add(-keepHandled)); err != nil {
		h.log.Warn("envoy native: cannot delete the old records of handled mail", "error", err)
	} else if n > 0 {
		h.log.Info("envoy native: deleted the old records of handled mail", "records", n)
	}
}

// Tell logs each word once for each reason, and hands on to the follower
// what it acts on. It returns at once.
func (h *host) Tell(w nativeclient.Word) {
	key := string(w.Kind) + " " + w.Reason + " " + w.Project
	h.mu.Lock()
	first := !h.told[key]
	h.told[key] = true
	if w.Kind == nativeclient.WordProjectGone && w.Project != "" {
		h.gone[w.Project] = true
	}
	if w.Kind == nativeclient.WordMailMoves {
		delete(h.told, string(nativeclient.WordMailStill)+"  ")
	}
	h.mu.Unlock()
	if first {
		h.say(w)
	}
	if w.Kind == nativeclient.WordLastHandled && w.MessageID != "" {
		go h.checkLastHandled(w.MessageID)
	}
	if h.tell != nil {
		h.tell(w)
	}
}

func (h *host) say(w nativeclient.Word) {
	args := []any{"word", string(w.Kind)}
	if w.Reason != "" {
		args = append(args, "reason", w.Reason)
	}
	if !w.Since.IsZero() {
		args = append(args, "since", w.Since)
	}
	if w.Project != "" {
		args = append(args, "project", w.Project)
	}
	switch w.Kind {
	case nativeclient.WordHeartbeatRefused, nativeclient.WordCallRefused, nativeclient.WordSignInRefused, nativeclient.WordPathUnknown,
		nativeclient.WordNoRights, nativeclient.WordMailStill, nativeclient.WordProjectGone:
		h.log.Warn("envoy native: the unit's session on the native path", args...)
	default:
		h.log.Info("envoy native: the unit's session on the native path", args...)
	}
}

// checkLastHandled warns where the service names a last handled message that
// the unit's record lacks: the record has gone back to an older state, so
// mail after it can come again.
func (h *host) checkLastHandled(id string) {
	_, known, err := h.store.EnvoyNativeAnswer(kindMessage, id, 0)
	switch {
	case err != nil:
		h.log.Warn("envoy native: cannot read the record of the last handled message", "error", err)
	case !known:
		h.log.Warn("envoy native: the service names a last handled message that the unit's record lacks; the record is older than the service's, and mail can come again", "message_id", id)
	}
}

// Save stores news in one write, in its own goroutine, and returns at once.
func (h *host) Save(_ context.Context, news nativeclient.SessionNews, stored func(error)) {
	go func() {
		h.recordMu.Lock()
		next := h.record.with(news)
		err := h.write(next)
		if err == nil {
			h.record = next
		}
		h.recordMu.Unlock()
		if err != nil {
			h.log.Warn("envoy native: cannot store the session's mail state; it comes again", "error", err)
		} else {
			h.tellNews(news)
		}
		stored(err)
	}()
}

// WholeList stores a change for each topic the session follows, then answers
// with them, in its own goroutine.
func (h *host) WholeList(_ context.Context, answer func(changes []nativeclient.TopicChange, known bool, err error)) {
	go func() {
		h.recordMu.Lock()
		next, changes := h.record.wholeList()
		var err error
		if len(changes) > 0 {
			err = h.write(next)
		}
		if err == nil {
			h.record = next
		}
		known := !h.record.lost
		h.recordMu.Unlock()
		if err != nil {
			h.log.Warn("envoy native: cannot store the topics the session follows", "error", err)
			answer(nil, false, err)
			return
		}
		answer(changes, known, nil)
	}()
}

// write stores r whole, with the session's confirmed list when it has one.
func (h *host) write(r mailRecord) error {
	text, err := r.encode()
	if err != nil {
		return err
	}
	var confirmed time.Time
	if s := h.current.Load(); s != nil {
		confirmed = s.MailStatus().ListConfirmedAt
	}
	if err := h.store.SaveEnvoyNativeMail(h.session, text, confirmed); err != nil {
		return fmt.Errorf("envoynative: %w", err)
	}
	return nil
}

// tellNews logs what the stored news has the host tell its agent: the unit
// has none to tell, so its log says it.
func (h *host) tellNews(news nativeclient.SessionNews) {
	if g := news.Gap; g != nil {
		h.log.Warn("envoy native: mail of the unit's session can have been lost", "gap", g.Gap.GapID, "kind", g.Gap.Kind, "follows_slept", g.FollowsSlept)
	}
	for _, m := range news.Missing {
		h.mu.Lock()
		key := fmt.Sprint("missing ", m.Project, " ", m.Since.UnixMilli(), " ", m.Until.UnixMilli())
		first := !h.told[key]
		h.told[key] = true
		h.mu.Unlock()
		if first {
			h.log.Warn("envoy native: mail of the unit's session can be missing", "project", m.Project, "since", m.Since, "until", m.Until)
		}
	}
	for _, r := range news.Refused {
		h.log.Warn("envoy native: the service refuses a topic of the unit's session", "topic", r.Topic, "reason", r.Reason, "instead", r.Instead)
	}
	for _, r := range news.Replaced {
		if slices.Contains([]nativeclient.ReplacedAnswer{nativeclient.ReplacedHeld, nativeclient.ReplacedUnknown}, r.Answer) {
			h.log.Warn("envoy native: mail of a replaced session", "session", r.Session, "answer", string(r.Answer), "by", r.By)
		}
	}
	if l := news.LeftOut; l != nil {
		h.log.Warn("envoy native: the service no longer follows replaced sessions of the unit's", "count", l.Count, "since", l.Since)
	}
}
