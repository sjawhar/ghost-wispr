package nativeclient

import (
	"context"
	"time"
)

const (
	handOverWait = 5 * time.Second
	handOverEnds = 2 * time.Second
	handOverIDs  = 15 * time.Second
	handOverLate = 30 * time.Second
)

// HandOver ends the session for good where its program goes on in a new one, as at a /clear. handled are the ids of
// the messages that the host has handled and that no answered receipt covers, those of a session before this one
// among them. A message that was given again stands among them as its id and its SessionMessage.GivenAt in one text.
// The host gives them all to the new session in SessionMail.HandledBefore as they are, so that none of them comes again.
// Until the session has read its own mailbox to the end, ids that a receipt covers can be among them too.
//
// It does what End does, with three differences. It waits for no item that the host still has: the host answers each
// of them before, with NotNow for what the old conversation was not shown, and that comes to the new session. It
// takes five seconds at most for the receipts and two more for the ends, or less where ctx has a deadline. And where
// one of the ends has no answer by then, or a sign-in that is still on its way, the connection stays for up to 30
// seconds after the return and the ends go again. Close ends that at once.
//
// Where SessionMail.HandledBefore has given this session nothing yet, it waits 15 seconds at most for these ids, since
// the next session needs them too.
//
// For a session without Config.Mail there are no ids. During and after a Stop, and after a Close, it ends no list and
// says ErrNoEnd. The ids count then too, and the new session takes the mail over as from a program that has crashed.
func (s *Session) HandOver(ctx context.Context) (handled []string, err error) {
	s.ends(ctx, true, true)
	if s.mail == nil {
		return nil, nil
	}
	handled = s.mail.unconfirmed()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.forGood {
		return handled, ErrNoEnd
	}
	return handled, nil
}

func (s *Session) awaitsIDs(ctx context.Context, began time.Time) {
	by := began.Add(handOverIDs)
	s.within(ctx, &by, s.mail.idsCame)
	select {
	case <-s.mail.idsCame:
	default:
		s.log.Warn("the session before this one has not said what it has handled, so the next one can get a message again")
	}
}

func (s *Session) hurriesTheEnds() {
	s.mu.Lock()
	if by := s.clock.Now().Add(handOverEnds); by.Before(s.endsBy) {
		s.endsBy = by
	}
	if until := s.endsBy.Add(-handOverEnds / 2); until.Before(s.rolesUntil) {
		s.rolesUntil = until
	}
	s.mu.Unlock()
	select {
	case s.shortened <- struct{}{}:
	default:
	}
}

func (s *Session) lingers(isGone bool) {
	defer s.Close()
	s.mu.Lock()
	s.endsBy, s.lingering = s.clock.Now().Add(handOverLate), true
	s.mu.Unlock()
	s.mail.lingers()
	said := 0
	for s.ctx.Err() == nil && s.isBeforeTheEnd() {
		made, isOver := s.mail.lateLists()
		switch {
		case !isGone || made > said:
			said, isGone = made, s.farewell(s.ctx, handOverLate)
		case isOver:
			return
		default:
			s.within(s.ctx, &s.endsBy, s.mail.lateMoves)
		}
	}
}

func (s *Session) isBeforeTheEnd() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clock.Now().Before(s.endsBy)
}

func (m *ownMail) lingers() {
	m.post(func() { m.core.list.lingers = true })
}

func (m *ownMail) lateLists() (made int, isOver bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.late.made, m.late.isOver
}

func (m *ownMail) sayHowLateItIs() {
	now := lateLists{made: m.core.list.lateMade, isOver: m.core.list.ended && len(m.core.list.outAtEnd) == 0}
	m.mu.Lock()
	hasMoved := now != m.late
	m.late = now
	m.mu.Unlock()
	if hasMoved {
		select {
		case m.lateMoves <- struct{}{}:
		default:
		}
	}
}

func (m *ownMail) takesOver(before <-chan []string) {
	select {
	case ids := <-before:
		m.post(func() {
			m.core.takesOver(ids)
			close(m.idsCame)
		})
	case <-m.s.ctx.Done():
	}
}

func (m *ownMail) unconfirmed() []string {
	ids := make(chan []string, 1)
	m.post(func() { ids <- m.core.box.unconfirmed() })
	select {
	case all := <-ids:
		return all
	case <-m.stopped:
		return m.core.box.unconfirmed()
	}
}
