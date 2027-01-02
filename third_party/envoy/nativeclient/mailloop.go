package nativeclient

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/sjawhar/envoy/clock"
	"github.com/sjawhar/envoy/listenerwire/native"
)

type liveText struct {
	link   *link
	header nats.Header
	body   []byte
}

type lateLists struct {
	made   int
	isOver bool
}

type ownMail struct {
	s     *Session
	host  SessionMailHost
	awake chan struct{}
	kick  chan struct{}
	ready chan struct{}
	over  chan struct{}

	idsCame   chan struct{}
	stopped   chan struct{}
	lateMoves chan struct{}

	mu       sync.Mutex
	inbox    []func()
	toHost   []hostCall
	putOffs  uint64
	change   int
	stopping bool
	report   mailReport
	late     lateLists

	core        *mailCore
	link        *link
	signed      int
	lists       map[uint64]context.CancelFunc
	calls       map[string]context.CancelFunc
	judged      map[string]*mailFault
	ending      bool
	isOnOldPath bool
	hurried     bool
	dropped     uint64

	ids      map[uint64]string
	taken    uint64
	askAgain time.Time

	watched mailWatch
	pace    mailPace
}

func newOwnMail(s *Session, mail SessionMail, host SessionMailHost) *ownMail {
	m := &ownMail{
		s: s, host: host, awake: make(chan struct{}, 1), kick: make(chan struct{}, 1), ready: make(chan struct{}), over: make(chan struct{}),
		idsCame: make(chan struct{}), stopped: make(chan struct{}), lateMoves: make(chan struct{}, 1),
		lists: map[uint64]context.CancelFunc{}, calls: map[string]context.CancelFunc{}, ids: map[uint64]string{}, judged: map[string]*mailFault{},
		watched: newMailWatch(), pace: newMailPace(),
	}
	saved := followRecord{followed: followed{path: mail.PathChangeSaved}, wasAsked: mail.ListWasAsked, replaced: withPrevious(mail.Replaced, s.cfg.PreviousSession), toldLeftOut: mail.LeftOut}
	if l := mail.List; l != nil {
		saved.topics, saved.leaves, saved.takenOff, saved.cameBy = slices.Clone(l.Topics), maps.Clone(l.LeavesOut), maps.Clone(l.TakenOff), l.At.CameBy
		saved.untold = slices.Clone(l.Untold)
		if l.At.Write != "" {
			saved.at = &native.SessionListBase{LogID: l.At.LogID, ListSeq: l.At.ListSeq, Write: l.At.Write}
		}
	}
	times := s.times
	list := newFollows(s.cfg.Session, followLimits{
		putOff: times.PutOff, repeat: times.Repeat, repeatList: times.RepeatList, repeatMost: times.RepeatMost, stalled: times.Still, spread: s.spread,
	}, mail.IsNew, saved, m.numbered(mail.Changes, 0, m.now()))
	box := newInbox(s.cfg.Session, boxLimits{open: mostOpen, putOff: times.PutOff, repeat: times.Repeat, repeatMost: times.RepeatMost, spread: s.spread, judge: m.judge})
	lost := newCoverage(mail.ListConfirmedAt, mail.ProjectRecord)
	if mail.ProjectRecordLost {
		lost.words = append(lost.words, coverageWord{})
	}
	m.core = newMailCore(list, box, lost)
	if mail.HandledBefore != nil {
		list.awaitsIDs = true
	} else {
		close(m.idsCame)
	}
	return m
}

func (m *ownMail) now() time.Time { return m.s.clock.Now() }

func (m *ownMail) log() *slog.Logger { return m.s.log }

func (m *ownMail) wake() {
	select {
	case m.awake <- struct{}{}:
	default:
	}
}

func (m *ownMail) post(do func()) {
	m.mu.Lock()
	m.inbox = append(m.inbox, do)
	m.mu.Unlock()
	m.wake()
}

func (m *ownMail) posted() []func() {
	m.mu.Lock()
	defer m.mu.Unlock()
	all := m.inbox
	m.inbox = nil
	return all
}

func (m *ownMail) run() {
	var timer clock.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
		m.givesUp()
		close(m.stopped)
	}()
	for m.s.ctx.Err() == nil {
		for _, do := range m.posted() {
			do()
		}
		next := m.step()
		if timer != nil {
			timer.Stop()
		}
		var due <-chan time.Time
		if !next.IsZero() {
			timer = m.s.clock.NewTimerAt(next)
			due = timer.C()
		}
		select {
		case <-m.awake:
		case <-due:
		case <-m.s.ctx.Done():
		}
	}
}

func (m *ownMail) step() (next time.Time) {
	now := m.now()
	if !m.askAgain.IsZero() && !now.Before(m.askAgain) {
		m.askAgain = time.Time{}
		if m.core.list.asksHost {
			m.asksHost()
		}
	}
	if m.ending && !m.hurried && m.core.onlySignsIn() {
		m.hurried = true
		m.s.hurriesTheEnds()
		m.core.list.endsBy, m.core.list.endPause = m.endBounds()
	}
	for m.carriesOut(m.core.next(now), now) {
	}
	m.logsWhatNobodyIsAsked()
	for number, stop := range m.lists {
		if is := func(s followSent) bool { return s.number == number }; !slices.ContainsFunc(m.core.list.tries, is) && !slices.ContainsFunc(m.core.list.outAtEnd, is) {
			stop()
			delete(m.lists, number)
		}
	}
	m.watch(now)
	m.publish()
	if m.ending && !m.core.awaitsRoles && !m.core.isBusy() {
		shut(m.ready)
	}
	if m.core.list.ended {
		shut(m.over)
	}
	m.sayHowLateItIs()
	for _, at := range []time.Time{m.core.wake(now), m.askAgain, m.watched.next} {
		if !at.IsZero() && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}
	return next
}

func shut(c chan struct{}) {
	select {
	case <-c:
	default:
		close(c)
	}
}

func (m *ownMail) carriesOut(due mailDue, now time.Time) (some bool) {
	if h := due.lastHandled; h != nil {
		some = true
		m.tellHost(hostCall{do: func() {
			m.s.callsHost("Tell", func() { m.host.Tell(Word{Kind: WordLastHandled, MessageID: h.MessageID}) })
		}})
	}
	if due.save != nil {
		some = true
		m.saves(due.save)
	}
	for _, project := range due.gone {
		some = true
		m.s.tell(Word{Kind: WordProjectGone, Project: project})
	}
	if due.list.asksHost {
		some = true
		m.askAgain = time.Time{}
		m.asksHost()
	}
	if due.list.token {
		some = true
		m.log().Info("the session's rights can be older than what the service says of them, so the host has to bring new ones")
		m.s.tell(Word{Kind: WordRightsWanted})
	}
	if due.list.refused != "" {
		some = true
		m.isUnfit(native.SessionCallVerbList)
	}
	if len(due.list.waits) > 0 && !m.isOnOldPath {
		some = true
		m.topicsWait(due.list.waits)
	}
	if due.list.list != nil {
		some = true
		m.states(*due.list.list)
	}
	if due.box.mail != nil {
		some = true
		m.reads(*due.box.mail)
	}
	if due.box.unsafe {
		some = true
		m.log().Error("a receipt of the session's mail would have named a place past a message that is not handled, so the mail is read again")
	}
	if due.box.receipt != nil {
		some = true
		m.confirms(*due.box.receipt)
	}
	for _, r := range due.box.refusals {
		some = true
		m.refuses(r)
	}
	if due.box.lookup != nil {
		some = true
		m.looksUp(*due.box.lookup)
	}
	for _, g := range due.box.gives {
		some = true
		m.gives(g, now)
	}
	return some
}

func (m *ownMail) paced(verb string, body []byte, err error) ([]byte, error) {
	if err == nil && !m.pace.takes(verb, m.now()) {
		err = errForNothing
	}
	return body, err
}

func calls[T any](m *ownMail, verb, id string, isEnd bool, body []byte, err error, decode func([]byte) (native.SessionCallAnswer[T], error), take func(*native.SessionCallAnswer[T])) context.CancelFunc {
	l := m.link
	var pending Pending
	if err == nil {
		pending, err = l.sessionCall(verb, id, body, isEnd)
	}
	if err != nil {
		if !errors.Is(err, errOver) {
			l.warnOnce("a call of the session's mail cannot be sent", err)
		}
		m.post(func() { take(nil) })
		return func() {}
	}
	ctx, cancel := context.WithCancel(m.s.ctx)
	m.s.work.Go(func() {
		defer cancel()
		var answer *native.SessionCallAnswer[T]
		if raw, err := pending.Answer(ctx); err == nil {
			a, err := decode(raw)
			switch {
			case err != nil:
				l.warnOnce("an answer to a call of the session's mail cannot be read", err)
			case a.RequestID == id:
				a.RequestID = ""
				answer = &a
			}
		}
		m.post(func() {
			before := m.core.settled()
			take(answer)
			m.pace.answered(verb, m.core.settled() != before ||
				answer != nil && answer.Refusal != nil && answer.Refusal.Code == native.SessionCallRefusalUnavailable)
		})
	})
	return cancel
}

func (m *ownMail) goes(key string, stop context.CancelFunc) {
	if before := m.calls[key]; before != nil {
		before()
	}
	m.calls[key] = stop
}

func (m *ownMail) states(r native.SessionListRequest) {
	number := m.core.list.calls
	if r.Start {
		r.Presence = m.s.shownPresence()
	}
	if r.End != "" {
		m.s.leaves()
	}
	r.RequestID = newRequestID()
	body, err := native.EncodeSessionListRequest(r)
	if r.End == "" {
		body, err = m.paced(native.SessionCallVerbList, body, err)
	}
	m.lists[number] = calls(m, native.SessionCallVerbList, r.RequestID, r.End != "", body, err, native.DecodeSessionListAnswer, func(a *native.SessionCallAnswer[native.SessionListResult]) {
		m.core.listed(number, a, m.now())
		if a != nil && a.Result != nil {
			m.isTaken(native.SessionCallVerbList)
			if g := a.Result.Gap; g != nil {
				m.pace.brings(gapKey(g.GapID))
			}
		}
	})
}

func (m *ownMail) reads(r native.SessionMailRequest) {
	l, number := m.link, m.core.box.read.number
	r.RequestID = newRequestID()
	body, err := native.EncodeSessionMailRequest(r)
	body, err = m.paced(native.SessionCallVerbMail, body, err)
	m.goes(native.SessionCallVerbMail, calls(m, native.SessionCallVerbMail, r.RequestID, false, body, err, native.DecodeSessionMailAnswer, func(a *native.SessionCallAnswer[native.SessionMailPage]) {
		b := m.core.box
		if a == nil || b.read.number != number {
			return
		}
		items := len(b.items)
		if err := m.core.paged(number, a, m.now()); err != nil {
			l.warnOnce("a page of the session's mail cannot be used", err)
			return
		}
		if p := a.Result; p != nil {
			m.pace.settled = p.RetryAfterMs != 0
			for session, through := range p.Through {
				m.pace.reaches("the reading of "+boxStore(p.MailboxID, session), through.Seq)
			}
			for _, c := range p.Copies {
				m.pace.brings(c.MessageID)
				if after, isNamed := r.After[c.Session]; isNamed && c.Seq <= after {
					l.warnOnce("a page holds a copy at or below the number that its read named, and the host does not get it from there",
						fmt.Errorf("message %s, number %d in the mailbox %s", c.MessageID, c.Seq, p.MailboxID))
				}
			}
			for _, c := range p.GivenAgain {
				m.pace.reaches(fmt.Sprint("the copies given again at ", c.GivenAt, " of ", c.Session), c.Seq)
			}
			for _, g := range p.Gaps {
				m.pace.brings(gapKey(g.GapID))
			}
		}
		m.hears(native.SessionCallVerbMail, a.Refusal, b.read.beat)
		if b.isAnyRead() && a.Refusal == nil && (len(b.items) > items || b.anyBox(m.watched.hasMoved) || b.reading == readingStands && !b.rests()) {
			m.watched.moves(native.SessionCallVerbMail)
		}
	}))
}

func (m *ownMail) confirms(r native.SessionReceiptRequest) {
	number := m.core.box.receipt.number
	r.RequestID = newRequestID()
	body, err := native.EncodeSessionReceiptRequest(r)
	body, err = m.paced(native.SessionCallVerbReceipt, body, err)
	m.goes(native.SessionCallVerbReceipt, calls(m, native.SessionCallVerbReceipt, r.RequestID, false, body, err, native.DecodeSessionReceiptAnswer, func(a *native.SessionCallAnswer[native.SessionPlaces]) {
		b := m.core.box
		if a == nil || b.receipt.number != number {
			return
		}
		before := map[string]spot{}
		for box := range b.boxes() {
			before[box.session] = box.stands
		}
		b.receipted(number, a, m.now())
		for box := range b.boxes() {
			if box.stands != before[box.session] {
				m.watched.answeredMovedAt[box.session] = m.now()
			}
		}
		if p := a.Result; p != nil && p.MailboxID == r.MailboxID {
			for session, place := range p.Places {
				m.pace.reaches("the place in "+boxStore(p.MailboxID, session), place.Seq)
			}
		}
		m.hears(native.SessionCallVerbReceipt, a.Refusal, b.receipt.beat)
		if isAnswer(a.Refusal, r.MailboxID) {
			m.watched.moves(native.SessionCallVerbReceipt)
		}
	}))
}

func (m *ownMail) refuses(r native.SessionRefuseRequest) {
	b := m.core.box
	var message string
	var number uint64
	for id, refusal := range b.refusals {
		if callID(refusal.number) == r.RequestID {
			message, number = id, refusal.number
		}
	}
	r.RequestID = newRequestID()
	body, err := native.EncodeSessionRefuseRequest(r)
	key := refusalOf + message
	if !m.pace.isFirst(key) {
		body, err = m.paced(native.SessionCallVerbRefuse, body, err)
	}
	m.goes(key, calls(m, native.SessionCallVerbRefuse, r.RequestID, false, body, err, native.DecodeSessionRefuseAnswer, func(a *native.SessionCallAnswer[native.SessionRefuseResult]) {
		refusal := b.refusals[message]
		if a == nil || refusal == nil || refusal.number != number {
			return
		}
		b.refusalAnswered(message, number, a, m.now())
		m.hears(native.SessionCallVerbRefuse, a.Refusal, refusal.beat)
		if a.Refusal == nil {
			delete(m.calls, key)
		}
		if isAnswer(a.Refusal, r.MailboxID) {
			m.watched.moves(key)
		}
	}))
}

func (m *ownMail) looksUp(r native.SessionReadOneRequest) {
	b := m.core.box
	number := b.lookup.number
	r.RequestID = newRequestID()
	body, err := native.EncodeSessionReadOneRequest(r)
	body, err = m.paced(native.SessionCallVerbRead, body, err)
	key := fmt.Sprint(native.SessionCallVerbRead, " ", number)
	m.goes(key, calls(m, native.SessionCallVerbRead, r.RequestID, false, body, err, m.decodeLookup, func(a *native.SessionCallAnswer[native.SessionReadOneResult]) {
		delete(m.calls, key)
		if a == nil {
			return
		}
		if a.Result != nil {
			try := b.lookup.tries[number]
			m.pace.brings(fmt.Sprint("the event ", try.key, " of ", try.copy.Session, " at ", try.copy.Seq))
		}
		b.lookedUp(number, a, m.now())
		m.hears(native.SessionCallVerbRead, a.Refusal, b.lookup.beat)
	}))
}

func (m *ownMail) decodeLookup(raw []byte) (native.SessionCallAnswer[native.SessionReadOneResult], error) {
	a, err := native.DecodeSessionReadOneAnswer(raw)
	if err != nil && a.RequestID != "" {
		m.log().Warn("the answer with the text of a CI event cannot be read", "error", err)
		a.Result, err = &native.SessionReadOneResult{Status: native.SessionReadOneStatusEnded}, nil
	}
	return a, err
}

func isAnswer(refusal *native.SessionCallRefusal, named string) bool {
	return refusal == nil || refusal.Code == native.SessionCallRefusalOtherMailbox && refusal.MailboxID != named
}

func (m *ownMail) hears(verb string, refusal *native.SessionCallRefusal, malformed bool) {
	switch {
	case refusal == nil:
		m.isTaken(verb)
	case malformed:
		m.isUnfit(verb)
	}
}

func (m *ownMail) givesUp() {
	for number, stop := range m.lists {
		stop()
		delete(m.lists, number)
	}
	for key, stop := range m.calls {
		stop()
		delete(m.calls, key)
	}
}

func (m *ownMail) connected(l *link) {
	if l.replaced() {
		return
	}
	m.link, m.pace = l, newMailPace()
	if m.ending {
		m.core.list.endPause = m.s.pauseOfTheEnds(m.core.list.endPause)
	}
	present, _ := m.s.present()
	m.core.list.pathChange = present.PathChange
	m.core.connect(l.rights.Context, l.rights.heldProjects(), l.change != m.signed, m.now())
	m.signed = l.change
}

func (m *ownMail) disconnected() {
	if m.link == nil {
		return
	}
	m.link = nil
	m.givesUp()
	m.core.disconnect()
}

func (m *ownMail) cut(change int) {
	m.mu.Lock()
	m.change = change
	m.inbox = append(m.inbox, m.disconnected)
	m.mu.Unlock()
	m.wake()
}

func (m *ownMail) renewed(rights Rights) {
	m.post(func() {
		m.core.list.pathChange = rights.PathChange
		if m.core.list.tokenAsked {
			m.core.renewed(rights.Context, m.now())
		}
	})
}

func (m *ownMail) arrives(text liveText) {
	if text.link != m.link || text.link.replaced() {
		return
	}
	live, whole, ok := m.readLive(text)
	if !ok {
		m.dropped++
		return
	}
	m.core.live(live, whole, m.now())
}

func (m *ownMail) readLive(text liveText) (live liveCopy, whole native.SessionMailCopy, ok bool) {
	session := m.s.cfg.Session
	if !strings.HasPrefix(text.header.Get(native.HeaderNatsSubject), native.SessionMailboxPrefix+session+".") {
		return liveCopy{}, native.SessionMailCopy{}, false
	}
	c, err := native.DecodeSessionLiveCopy(session, text.header, text.body)
	if err != nil {
		named := map[string][]string{
			native.HeaderNatsSequence: text.header[native.HeaderNatsSequence], native.HeaderMailboxID: text.header[native.HeaderMailboxID],
			native.HeaderKind: {native.SessionLiveGap},
		}
		if c, err = native.DecodeSessionLiveCopy(session, named, nil); err != nil {
			return liveCopy{}, native.SessionMailCopy{}, false
		}
		return liveCopy{seenCopy: seenCopy{spot: spot{Seq: c.Seq}}, store: c.MailboxID}, native.SessionMailCopy{}, true
	}
	return liveCopy{
		seenCopy: seenCopy{spot{Seq: c.Seq, LogID: c.LogID, LogSeq: c.LogSeq}, c.MessageID}, store: c.MailboxID, before: c.Before,
		list: listNumber{c.LogID, c.ListSeq}, isGap: c.Kind == native.SessionLiveGap,
	}, c.SessionMailCopy, true
}

func (m *ownMail) judge(c native.SessionMailCopy) *mailFault {
	fault := mailJudge(m.s.cfg.Session, m.s.capabilities())(c)
	if fault != nil && fault.silent {
		m.judged[c.MessageID] = fault
	}
	return fault
}

func (m *ownMail) logsWhatNobodyIsAsked() {
	for id, fault := range m.judged {
		if m.core.box.refusals[id] != nil {
			m.log().Warn("a message is refused, and the host does not get it", "message", id, "reason", fault.reason.Kind, "case", fault.reason.Case)
		}
	}
	clear(m.judged)
}

type mailBeat struct{ answers, saves, receipts, words uint64 }

func (m *ownMail) beat() (*native.HeartbeatMailRequest, mailBeat) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := &native.HeartbeatMailRequest{}
	if len(m.report.atHost) != 0 {
		r.MailboxID, r.AtHost = m.report.store, maps.Clone(m.report.atHost)
	}
	return r, m.report.beat
}

func (m *ownMail) beatGoes() { m.post(func() { m.core.beatGoes(m.now()) }) }

func (m *ownMail) beaten(l *link, at time.Time, was mailBeat, mail *native.HeartbeatMail) {
	m.post(func() {
		if m.link != l || l.replaced() {
			return
		}
		if mail == nil || mail.State != native.HeartbeatMailStateKnown {
			m.watched.waits(native.HeartbeatVerb, m.now())
			m.core.beats(followBeat{}, boxBeat{at: at, unknown: true}, m.now())
			return
		}
		m.watched.moves(native.HeartbeatVerb)
		list := listNumber{logID: mail.LogID}
		if mail.ListSeq != nil {
			list.seq = *mail.ListSeq
		}
		m.core.beats(followBeat{
			list: list, takenOff: mail.TakenOff, names: mail.ReplacesWanted, answers: was.answers, write: mail.ListWrite, listRead: mail.ListRead,
			gaps: mail.Gaps, saves: was.saves, sent: at,
		}, boxBeat{
			at: at, store: mail.MailboxID, newest: mail.Newest[m.s.cfg.Session], others: mail.Newest, words: was.words, gaps: mail.Gaps, again: mail.GivenAgain, receipts: was.receipts,
		}, m.now())
	})
}

func (m *ownMail) finish(forGood, hasRoles, handsOver bool) {
	m.mu.Lock()
	m.stopping = true
	m.mu.Unlock()
	m.post(func() {
		m.ending, m.core.awaitsRoles, m.core.list.handsOver = true, hasRoles, handsOver
		if forGood {
			m.core.ends(m.endBounds())
		} else {
			m.core.stops()
		}
		if m.pace.holds() {
			m.core.box.triesAgain(m.now())
		}
		m.pace = newMailPace()
	})
}

func (m *ownMail) endsSooner() {
	m.post(func() {
		m.core.list.endsBy, m.core.list.endPause = m.endBounds()
	})
}

func (m *ownMail) endBounds() (until time.Time, pause time.Duration) {
	until, share := m.s.endBounds()
	if m.core.awaitsRoles {
		until = until.Add(share)
	}
	return until, endPause(share)
}

func (m *ownMail) rolesAreThrough() {
	m.post(func() {
		m.core.awaitsRoles = false
		m.core.list.endsBy, m.core.list.endPause = m.endBounds()
	})
}
