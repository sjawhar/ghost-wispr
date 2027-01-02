package nativeclient

import (
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/sjawhar/envoy/listenerwire/native"
)

const refusalOf = native.SessionCallVerbRefuse + " "

type mailWatch struct {
	silent  map[string]time.Time
	delayed map[string]time.Time
	opened  map[string]time.Time
	unfit   map[string]bool
	topics  map[string]bool
	reached map[string]uint64

	noRights        bool
	still           bool
	hostStill       bool
	next            time.Time
	answeredMovedAt map[string]time.Time
}

func newMailWatch() mailWatch {
	return mailWatch{silent: map[string]time.Time{}, delayed: map[string]time.Time{}, opened: map[string]time.Time{}, unfit: map[string]bool{}, topics: map[string]bool{}, reached: map[string]uint64{}, answeredMovedAt: map[string]time.Time{}}
}

func (w *mailWatch) waits(what string, now time.Time) {
	if _, known := w.silent[what]; !known {
		w.silent[what] = now
	}
}

func (w *mailWatch) moves(what string) { delete(w.silent, what) }

func (w *mailWatch) opens(key string, now time.Time) { w.opened[key] = now }

func (w *mailWatch) putsOff(key string, now time.Time) {
	delete(w.opened, key)
	if _, known := w.delayed[key]; !known {
		w.delayed[key] = now
	}
}

func (w *mailWatch) ends(key string) {
	delete(w.opened, key)
	delete(w.delayed, key)
}

func (w *mailWatch) hasMoved(m *mailbox) bool { return m.number.Seq > w.reached[m.store] }

func oldest(times map[string]time.Time) (what string, since time.Time) {
	for key, at := range times {
		if since.IsZero() || at.Before(since) || at.Equal(since) && key < what {
			what, since = key, at
		}
	}
	return what, since
}

func (m *ownMail) given(rights bool) {
	m.watched.noRights = !rights
	if !m.watched.still {
		clear(m.watched.silent)
	}
}

func (m *ownMail) watch(now time.Time) {
	w, b := &m.watched, m.core.box
	for box := range b.boxes() {
		w.reached[box.store] = max(w.reached[box.store], box.number.Seq)
	}
	w.next = time.Time{}
	if m.ending || w.noRights {
		return
	}
	isMoreKnown := b.gapHeard || b.anyBox(func(box *mailbox) bool { return box.reach > box.number.Seq })
	isWithHost := b.isBehind() && !b.isFree(now)
	if isWithHost {
		w.moves(native.SessionCallVerbMail)
	} else if b.reading != readingStands || !m.core.list.mail().reads || b.read.number != 0 || isMoreKnown && now.Before(b.until) {
		w.waits(native.SessionCallVerbMail, now)
	} else if !isMoreKnown && !b.more && !b.readWanted && !b.otherStore {
		w.moves(native.SessionCallVerbMail)
	}
	switch _, owes := b.confirms(); {
	case owes && b.receipt.number != 0:
		w.waits(native.SessionCallVerbReceipt, now)
	case !owes && b.isAnyRead():
		w.moves(native.SessionCallVerbReceipt)
	}
	for id, r := range b.refusals {
		switch isAwaited := b.anyBox(func(box *mailbox) bool { return box.numberOf(id) != 0 }); {
		case isAwaited && r.number != 0:
			w.waits(refusalOf+id, now)
		case !isAwaited && b.reading == readingStands:
			w.moves(refusalOf + id)
		}
	}
	maps.DeleteFunc(w.silent, func(what string, _ time.Time) bool {
		id, isRefusal := strings.CutPrefix(what, refusalOf)
		return isRefusal && b.refusals[id] == nil
	})
	if b.reading == readingStands && !b.isMore() {
		maps.DeleteFunc(w.delayed, func(key string, _ time.Time) bool { return b.itemAt(key) == nil })
	}

	what, since := oldest(w.silent)
	why, level := m.waitsFor(what, now)
	if _, at := oldest(w.delayed); !at.IsZero() && (since.IsZero() || at.Before(since)) {
		since, why, level = at, "the host", slog.LevelInfo
	}
	if still := m.isOver(since, now); still != w.still {
		w.still = still
		if still {
			m.log().Log(m.s.ctx, level, "the session's mail stands still", "waits_for", why, "since", since)
			m.s.tell(Word{Kind: WordMailStill, Since: since})
		} else {
			m.log().Info("the session's mail moves again")
			m.s.tell(Word{Kind: WordMailMoves})
		}
	}
	_, asked := oldest(w.opened)
	if still := m.isOver(asked, now); still != w.hostStill {
		w.hostStill = still
		if still {
			m.log().Info("the host has had an item of the session's mail for long", "since", asked)
		} else {
			m.log().Info("the host has answered the item of the session's mail that it had for long")
		}
	}
	m.topicsAnswered()
}

func (m *ownMail) isOver(since, now time.Time) bool {
	if since.IsZero() {
		return false
	}
	at := since.Add(m.s.times.Still)
	if !now.Before(at) {
		return true
	}
	if m.watched.next.IsZero() || at.Before(m.watched.next) {
		m.watched.next = at
	}
	return false
}

func (m *ownMail) waitsFor(what string, now time.Time) (string, slog.Level) {
	b, call := m.core.box, m.core.box.read
	verb, refused, _ := strings.Cut(what, " ")
	switch verb {
	case native.SessionCallVerbMail:
		switch {
		case m.link == nil:
			return "a connection", slog.LevelError
		case m.core.list.awaitsIDs:
			return "what the session before this one has handled", slog.LevelError
		case m.core.list.tokenAsked && !m.core.list.mail().reads:
			return "new rights", slog.LevelError
		case !m.core.list.mail().reads:
			verb, call = native.SessionCallVerbList, m.core.list.call
		case b.until.After(call.until):
			call.until = b.until
		}
	case native.SessionCallVerbReceipt:
		call = b.receipt
	case native.SessionCallVerbRefuse:
		call = b.refusals[refused].boxCall
	case native.HeartbeatVerb:
		return "a heartbeat that says how the mail stands", slog.LevelWarn
	}
	if call.until.After(now) {
		return "a pause that the service named for " + verb, slog.LevelWarn
	}
	return "an answer to " + verb, slog.LevelError
}

func (m *ownMail) isUnfit(verb string) {
	if !m.watched.unfit[verb] {
		m.watched.unfit[verb] = true
		m.log().Error("the read service refuses a call of the session's mail as malformed, so it goes again with the next heartbeat", "call", verb)
		m.s.tell(Word{Kind: WordCallRefused, Reason: verb})
	}
}

func (m *ownMail) isTaken(verb string) { delete(m.watched.unfit, verb) }

func (m *ownMail) topicsWait(waits []followWait) {
	word := Word{Kind: WordTopicsWait}
	for _, t := range waits {
		if m.watched.topics[t.topic] {
			continue
		}
		m.watched.topics[t.topic] = true
		word.Topics = append(word.Topics, t.topic)
		if word.Since.IsZero() || t.since.Before(word.Since) {
			word.Since = t.since
		}
	}
	if len(word.Topics) > 0 {
		m.log().Warn("changes of the session's topics have no answer", "topics", len(word.Topics), "since", word.Since)
		m.s.tell(word)
	}
}

func (m *ownMail) topicsAnswered() {
	word := Word{Kind: WordTopicsAnswered}
	for _, topic := range slices.Sorted(maps.Keys(m.watched.topics)) {
		if m.core.list.pending(topic) == nil {
			delete(m.watched.topics, topic)
			word.Topics = append(word.Topics, topic)
		}
	}
	if len(word.Topics) > 0 {
		m.s.tell(word)
	}
}

type mailReport struct {
	store     string
	atHost    map[string]uint64
	beat      mailBeat
	confirmed time.Time
	nothing   map[string]time.Time
	boxes     map[string]MailboxStatus
	reads     readCounts
	dropped   uint64
}

func (m *ownMail) publish() {
	b, list := m.core.box, m.core.list
	r := mailReport{
		store: b.store, atHost: map[string]uint64{}, beat: mailBeat{list.answers, list.saves, b.receipts, b.words}, confirmed: list.confirmedAt(),
		nothing: map[string]time.Time{}, boxes: map[string]MailboxStatus{}, reads: b.readsGone, dropped: m.dropped,
	}
	openSince := map[string]time.Time{}
	for _, i := range b.items {
		at, isOpen := m.watched.opened[i.key]
		if was := openSince[i.session()]; isOpen && (was.IsZero() || at.Before(was)) {
			openSince[i.session()] = at
		}
	}
	for _, i := range b.regiven.items {
		at, isOpen := m.watched.opened[i.key]
		if was := openSince[i.copy.Session]; isOpen && (was.IsZero() || at.Before(was)) {
			openSince[i.copy.Session] = at
		}
	}
	for box := range b.boxes() {
		if n := box.atHost(); n != 0 && len(r.atHost) <= mostOtherBoxes {
			r.atHost[box.session] = n
		}
		if !box.nothingMissing.IsZero() {
			r.nothing[box.session] = box.nothingMissing
		}
		s := MailboxStatus{
			Number: box.number.Seq, Reach: max(box.reach, box.number.Seq), Answered: box.stands.Seq, AnsweredMovedAt: m.watched.answeredMovedAt[box.session],
			OldestOpenSince: openSince[box.session], CameLive: box.came[1], CameByPage: box.came[0],
		}
		for id, k := range b.known {
			if k.end != endNone && box.numberOf(id) > box.stands.Seq {
				s.HandledAbove++
			}
		}
		r.boxes[box.session] = s
	}
	m.mu.Lock()
	m.report = r
	m.mu.Unlock()
}

func (m *ownMail) status() SessionMailStatus {
	m.mu.Lock()
	r := m.report
	m.mu.Unlock()
	s := SessionMailStatus{ListConfirmedAt: r.confirmed, DroppedLive: r.dropped, NothingMissingAt: map[string]time.Time{}, Mailboxes: map[string]MailboxStatus{}}
	maps.Copy(s.NothingMissingAt, r.nothing)
	maps.Copy(s.Mailboxes, r.boxes)
	own := s.Mailboxes[m.s.cfg.Session]
	own.Reads = map[ReadReason]uint64{}
	for why, name := range []ReadReason{ReadFirstPage, ReadHigherNumber, ReadMore, ReadGap, ReadPutOff, ReadGivenAgain, ReadAgain} {
		if n := r.reads[why]; n != 0 {
			own.Reads[name] = n
		}
	}
	s.Mailboxes[m.s.cfg.Session] = own
	return s
}
