package nativeclient

import (
	"maps"
	"slices"
	"time"

	"github.com/sjawhar/envoy/listenerwire"
	"github.com/sjawhar/envoy/listenerwire/native"
)

type hostCall struct {
	do     func()
	give   *boxGive
	change int
}

func (m *ownMail) tellHost(c hostCall) {
	m.mu.Lock()
	m.toHost = append(m.toHost, c)
	m.mu.Unlock()
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

func (m *ownMail) serve() {
	for m.s.ctx.Err() == nil {
		if do := m.nextForHost(); do != nil {
			do()
			continue
		}
		select {
		case <-m.kick:
		case <-m.s.ctx.Done():
		}
	}
}

func (m *ownMail) nextForHost() func() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.toHost) == 0 {
		return nil
	}
	c := m.toHost[0]
	m.toHost = m.toHost[1:]
	if c.give != nil && (m.stopping || c.change != m.change) {
		return func() {
			m.post(func() {
				delete(m.watched.opened, c.give.key)
				m.core.box.gave(c.give.key, c.give.given, true, m.now())
			})
		}
	}
	return c.do
}

func (m *ownMail) gives(g boxGive, now time.Time) {
	i := m.core.box.itemAt(g.key)
	item, isMail := Item{Mail: itemOf(i), RecordOnly: i.recordOnly, PutOffs: m.taken}, i.gap == nil && i.fault == nil
	m.watched.opens(g.key, now)
	m.tellHost(hostCall{give: &g, change: m.signed, do: func() { m.givesItem(g, item, isMail) }})
}

func itemOf(i *boxItem) *SessionItem {
	switch {
	case i.gap != nil:
		return &SessionItem{Gap: &SessionGap{Gap: *i.gap, FollowsSlept: i.slept}}
	case i.fault != nil:
		return &SessionItem{Unreadable: &UnreadableSessionMessage{
			MessageID: i.key, NewerFormat: i.fault.reason.Kind == native.RefuseKindNewerFormat, Format: i.fault.format, Mail: *i.copy,
		}}
	}
	envelope, _ := listenerwire.DecodeEnvelope([]byte(i.copy.Body))
	return &SessionItem{Message: &SessionMessage{Mail: *i.copy, Envelope: envelope, GivenAt: i.givenAt, CIEvent: i.event}}
}

func (m *ownMail) givesItem(g boxGive, item Item, isMail bool) {
	said, isOrdinary := false, item.Mail.Message == nil || item.Mail.Message.GivenAt == 0
	answers := func(a Answer, take func(isPutOff bool)) uint64 {
		m.mu.Lock()
		defer m.mu.Unlock()
		if said {
			return m.putOffs
		}
		said = true
		isPutOff := a == NotNow || !isMail && !a.handled
		if isPutOff && isOrdinary {
			m.putOffs++
		}
		m.inbox = append(m.inbox, func() { take(isPutOff) })
		m.wake()
		return m.putOffs
	}
	var err error
	m.s.callsHost("Give", func() {
		err = m.host.Give(m.s.ctx, item, func(a Answer) uint64 {
			return answers(a, func(isPutOff bool) { m.isAnswered(g, a, isPutOff, isOrdinary) })
		})
	})
	failed := false
	if err != nil {
		answers(NotNow, func(bool) {
			failed = true
			m.putsOff(g, isOrdinary, m.now())
		})
	}
	m.post(func() { m.core.box.gave(g.key, g.given, failed, m.now()) })
}

func (m *ownMail) putsOff(g boxGive, isOrdinary bool, now time.Time) {
	m.watched.putsOff(g.key, now)
	if isOrdinary {
		m.taken++
	}
}

func (m *ownMail) isAnswered(g boxGive, a Answer, isPutOff, isOrdinary bool) {
	word, now := boxNever, m.now()
	switch {
	case isPutOff:
		word = boxNotNow
		m.putsOff(g, isOrdinary, now)
	case a.handled:
		word = boxHandled
	}
	if !isPutOff {
		m.watched.ends(g.key)
	}
	m.core.said(g.key, g.given, word, native.SessionRefuseReason{DeadLetterReason: a.reason}, now)
}

func (m *ownMail) saves(n *mailSave) {
	number, news := n.number, m.newsOf(n)
	stored := once(m, func(err error) {
		if err != nil {
			m.log().Warn("the host has not stored the news of the session's mail, and gets them again", "error", err)
			m.core.isPutOff(number, m.now())
			return
		}
		m.core.isSaved(number, m.now())
		for _, a := range n.answered {
			delete(m.ids, a.number)
		}
	})
	m.tellHost(hostCall{do: func() { m.s.callsHost("Save", func() { m.host.Save(m.s.ctx, news, stored) }) }})
}

func once[T any](m *ownMail, take func(T)) func(T) {
	said := false
	return func(answer T) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if !said {
			said = true
			m.inbox = append(m.inbox, func() { take(answer) })
			m.wake()
		}
	}
}

func (m *ownMail) newsOf(n *mailSave) SessionNews {
	news := SessionNews{
		FollowsGone: n.gone, ListWasAsked: n.listWasAsked, ListAskIsOver: n.listAskIsOver, ProjectRecord: n.projectRecord,
		TakenOff: noticesOf(n.takenOff), TakenOn: noticesOf(n.takenOn), Replaced: slices.Clone(n.replaced), LeftOut: n.leavesOut,
	}
	newest := newestAnswers(n.answered)
	for _, a := range n.answered {
		if id := m.ids[a.number]; id != "" {
			news.Answered = append(news.Answered, id)
		}
		if no := a.refused; no != nil && newest[a.topic] == a {
			news.Refused = append(news.Refused, TopicRefusal{Topic: no.Topic, Reason: no.Reason, Instead: no.Instead})
		}
	}
	for _, c := range n.changes {
		m.ids[c.number] = c.id
		news.Changes = append(news.Changes, TopicChange{ID: c.id, Topic: c.topic, Ends: c.ends, WasFollowed: c.wasFollowed})
	}
	if l := n.list; l != nil {
		news.PathChangeSaved = l.path
		news.List = &SavedList{
			At:     ListAt{LogID: l.at.LogID, ListSeq: l.at.ListSeq, Write: l.at.Write, CameBy: l.cameBy},
			Topics: slices.Clone(l.topics), LeavesOut: maps.Clone(l.leaves), TakenOff: maps.Clone(l.takenOff), Untold: slices.Clone(l.untold),
		}
	}
	if n.gap != nil {
		news.Gap = &SessionGap{Gap: *n.gap, FollowsSlept: n.followsSlept}
	}
	for _, w := range n.missing {
		news.Missing = append(news.Missing, MissingMail{Project: w.project, Since: w.since, Until: w.until})
	}
	return news
}

func noticesOf(topics map[string]string) (notices []TopicNotice) {
	for _, topic := range slices.Sorted(maps.Keys(topics)) {
		notices = append(notices, TopicNotice{Topic: topic, Reason: topics[topic]})
	}
	return notices
}

type wholeList struct {
	changes []TopicChange
	known   bool
	err     error
}

func (m *ownMail) asksHost() {
	answered := once(m, func(a wholeList) {
		if a.err != nil {
			m.log().Warn("the host has not named the topics that its agent follows, and is asked again", "error", a.err)
			m.askAgain = m.now().Add(m.s.times.PutOff)
			return
		}
		m.core.list.hostList(m.numbered(a.changes, m.core.list.numbers, m.now()), a.known, m.now())
	})
	m.tellHost(hostCall{do: func() {
		m.s.callsHost("WholeList", func() {
			m.host.WholeList(m.s.ctx, func(changes []TopicChange, known bool, err error) {
				answered(wholeList{slices.Clone(changes), known, err})
			})
		})
	}})
}

func (m *ownMail) numbered(changes []TopicChange, from uint64, now time.Time) []followChange {
	all := make([]followChange, 0, len(changes))
	for _, c := range changes {
		number, known := m.numberOf(c.ID)
		if !known {
			from++
			number = from
			m.ids[number] = c.ID
		}
		change := followChange{topic: c.Topic, ends: c.Ends, number: number, since: now, wasFollowed: c.WasFollowed}
		if number&madeHere != 0 {
			change.id = c.ID
		}
		all = append(all, change)
	}
	return all
}

func (m *ownMail) numberOf(id string) (uint64, bool) {
	for number, known := range m.ids {
		if known == id {
			return number, true
		}
	}
	return 0, false
}

func (m *ownMail) changes(all []TopicChange) {
	for _, c := range all {
		if _, known := m.numberOf(c.ID); known {
			continue
		}
		if number := m.core.list.wishes(c.Topic, c.Ends, c.WasFollowed, m.now()); number != 0 {
			m.ids[number] = c.ID
		}
	}
}
