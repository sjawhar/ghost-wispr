package nativeclient

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/sjawhar/envoy/clock"
	"github.com/sjawhar/envoy/listenerwire/native"
)

func newRequestID() string {
	var id [16]byte
	_, _ = rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func (s *Session) capabilities() []string {
	if shown := s.modes.Load(); shown != nil {
		return *shown
	}
	return nil
}

func (s *Session) heartbeat(end bool) (request native.HeartbeatRequest, body []byte, was mailBeat, err error) {
	request.RequestID = newRequestID()
	if end {
		request.End = s.cfg.ClientInstanceID
	} else {
		presence := s.presence()
		request.Presence, request.NewerWanted = &presence, s.cfg.NewerWanted
		if s.mail != nil {
			s.shows(&presence)
			request.Mail, was = s.mail.beat()
		}
	}
	body, err = native.EncodeHeartbeatRequest(request)
	return request, body, was, err
}

func (s *Session) shows(p *native.Presence) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastShown = p
}

func (s *Session) shownPresence() *native.Presence {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastShown
}

func (s *Session) presence() native.Presence {
	var given native.Presence
	s.callsHost("Presence", func() { given = s.cfg.Presence() })
	given.SessionID, given.ClientInstanceID = s.cfg.Session, s.cfg.ClientInstanceID
	sent := native.FitPresence(given)
	noPlace := given.TmuxPlace != nil && sent.TmuxPlace == nil
	s.fitted("tmux_place", 0, noPlace)
	if noPlace {
		given.TmuxPlace = nil
	}
	fits := descriptions(sent)
	for i, d := range descriptions(given) {
		s.fitted(d.field, len(d.text), d != fits[i])
	}
	return sent
}

func (s *Session) fitted(field string, bytes int, now bool) {
	s.mu.Lock()
	first := now && !s.repairs[field]
	s.repairs[field] = now
	s.mu.Unlock()
	if first {
		s.log.Warn("a field of the session's presence does not fit, so it goes out changed or not at all", "field", field, "bytes", bytes)
	}
}

type description struct{ field, text string }

func descriptions(p native.Presence) []description {
	var place native.TmuxPlace
	if p.TmuxPlace != nil {
		place = *p.TmuxPlace
	}
	return []description{
		{"plugin", p.Plugin},
		{"plugin_version", p.PluginVersion},
		{"machine_id", p.MachineID},
		{"host", p.Host},
		{"machine_label", p.MachineLabel},
		{"dir", p.Dir},
		{"title", p.Title},
		{"capabilities", strings.Join(p.Capabilities, " ")},
		{"tmux_place.socket", place.Socket},
		{"tmux_place.server_pid", place.ServerPID},
		{"tmux_place.session_name", place.SessionName},
		{"tmux_place.window_id", place.WindowID},
		{"tmux_place.window_name", place.WindowName},
		{"tmux_place.pane_id", place.PaneID},
		{"tmux_place.layout", place.Layout},
	}
}

func (l *link) heartbeat(request native.HeartbeatRequest, body []byte) (Pending, error) {
	end := request.Presence == nil
	subject, err := native.SessionServiceSubject(native.HeartbeatVerb, l.s.cfg.Session, l.rights.Context)
	if err != nil {
		return nil, err
	}
	l.s.sending.Lock()
	defer l.s.sending.Unlock()
	l.s.mu.Lock()
	over := !end && (l.s.saidEnd || l.s.leaving || l.change != l.s.changes)
	if end {
		l.s.openAtEnd = l.s.openBeat
	} else if !over {
		l.s.copies.sent = sentBeat{number: l.s.copies.sent.number + 1, at: l.s.clock.Now()}
		l.s.copies.moves(beatOut)
	}
	l.s.mu.Unlock()
	if over {
		return nil, errOver
	}
	pending, err := l.conn.Send(subject, nil, body, request.RequestID)
	if err == nil {
		if !end {
			l.s.modes.Store(&request.Presence.Capabilities)
		}
		l.s.mu.Lock()
		l.s.shown = true
		if end {
			l.s.saidEnd = true
		} else {
			l.s.openBeat = make(chan struct{})
		}
		l.s.mu.Unlock()
	}
	return pending, err
}

func beaten(ctx context.Context, pending Pending, id string) (answer native.HeartbeatAnswer, unanswered bool) {
	raw, err := pending.Answer(ctx)
	if err != nil {
		return native.HeartbeatAnswer{}, true
	}
	answer, err = native.DecodeHeartbeatAnswer(raw)
	if err != nil || answer.RequestID != id {
		return native.HeartbeatAnswer{}, true
	}
	return answer, answer.Refusal != nil && answer.Refusal.Code == native.HeartbeatRefusalUnavailable
}

func (s *Session) beat(ctx context.Context, l *link, went func()) {
	defer s.beatMoves(beatAway)
	tries, regular := 0, time.Time{}
	for ctx.Err() == nil {
		at := s.clock.Now()
		if !at.Before(regular) {
			regular = at.Add(s.times.Heartbeat)
			if s.mail != nil {
				s.mail.beatGoes()
			}
		}
		var pending Pending
		request, body, was, err := s.heartbeat(false)
		if err == nil {
			pending, err = l.heartbeat(request, body)
		}
		if errors.Is(err, errOver) {
			break
		}
		went()
		if err != nil {
			l.warnOnce("the session's heartbeat cannot go out", err)
		}
		again := err != nil
		var answer native.HeartbeatAnswer
		if err == nil {
			try, cancel := s.clock.WithTimeout(ctx, s.times.HeartbeatAnswer)
			answer, again = beaten(try, pending, request.RequestID)
			cancel()
			s.mu.Lock()
			close(s.openBeat)
			s.openBeat = nil
			s.mu.Unlock()
		}
		if again {
			s.unheard(at)
		}
		if ctx.Err() != nil {
			break
		}
		if again {
			pause := s.quickWait(tries)
			if r := answer.Refusal; r != nil {
				pause = max(pause, min(waitOf(r.RetryAfterMs).wait, s.times.HeartbeatMost))
			}
			tries++
			s.pauseBeat(ctx, pause)
			continue
		}
		s.unheard(time.Time{})
		tries = 0
		s.hearsOfCopies(answer)
		if r := answer.Refusal; r != nil {
			s.refused(string(r.Code), "the read service refuses the session's heartbeat", "reason", r.Code)
		} else {
			s.refused("", "")
		}
		next := at.Add(s.times.Heartbeat)
		if s.mail != nil && answer.Refusal == nil {
			s.mail.beaten(l, at, was, answer.Mail)
			if again := s.mailWaits(answer.Mail); !again.IsZero() && again.Before(next) {
				next = again
			}
		}
		if answer.Refusal != nil {
			s.pauseBeat(ctx, next.Sub(s.clock.Now()))
			continue
		}
		s.restBeat(ctx, next)
	}
	went()
}

func (s *Session) mailWaits(mail *native.HeartbeatMail) (until time.Time) {
	if mail == nil {
		return time.Time{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if mail.State != native.HeartbeatMailStateUnknown {
		s.mailUntil = time.Time{}
		return s.mailUntil
	}
	named := s.clock.Now().Add(max(s.times.PauseLeast, namedWait(waitOf(mail.RetryAfterMs).wait, s.spread)))
	if named.After(s.mailUntil) {
		s.mailUntil = named
	}
	return s.mailUntil
}

func (s *Session) unheard(at time.Time) {
	s.mu.Lock()
	if at.IsZero() || s.silentSince.IsZero() {
		s.silentSince = at
	}
	s.mu.Unlock()
	s.hasBeaten()
}

func (s *Session) hasBeaten() {
	select {
	case s.beaten <- struct{}{}:
	default:
	}
}

func (s *Session) watchHeartbeat() {
	var told time.Time
	for s.ctx.Err() == nil {
		s.mu.Lock()
		since, isRefused := s.silentSince, s.beatRefused != ""
		s.mu.Unlock()
		var over <-chan time.Time
		var timer clock.Timer
		switch due := since.Add(s.times.Still); {
		case !told.IsZero() && !since.Equal(told):
			told = time.Time{}
			s.log.Info("the session's heartbeat is answered again")
			s.tellOfHeartbeat(Word{Kind: WordMoves})
			continue
		case since.IsZero() || !told.IsZero():
		case !s.clock.Now().Before(due):
			told = since
			s.log.Error("the session's heartbeat has no answer", "since", since)
			s.tellOfHeartbeat(Word{Kind: WordStill, Since: since})
			continue
		default:
			timer = s.clock.NewTimerAt(due)
			over = timer.C()
		}
		s.unpushes(isRefused || !told.IsZero())
		select {
		case <-s.beaten:
		case <-over:
		case <-s.ctx.Done():
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func (s *Session) unpushes(now bool) {
	if s.unpushed.Swap(now) == now {
		return
	}
	for _, h := range s.holders() {
		h.wake()
	}
}

func (s *Session) refused(why, line string, args ...any) {
	s.mu.Lock()
	before := s.beatRefused
	s.beatRefused = why
	s.mu.Unlock()
	s.hasBeaten()
	if why != "" && why != before {
		s.log.Error(line, args...)
		s.tellOfHeartbeat(Word{Kind: WordHeartbeatRefused, Reason: why})
	}
}

func (s *Session) tellOfHeartbeat(w Word) {
	s.mu.Lock()
	isOver := s.saidEnd
	s.mu.Unlock()
	if !isOver {
		s.tell(w)
	}
}

func (s *Session) tick(ctx context.Context) {
	for s.clock.Sleep(ctx, s.times.Heartbeat) == nil {
		for _, h := range s.holders() {
			h.post(h.beat)
		}
	}
}

type goodbye struct {
	refused bool
	open    <-chan struct{}
}

const endPauseLeast = 250 * time.Millisecond

func endPause(left time.Duration) time.Duration {
	return min(endPauseMost, max(endPauseLeast, left/4))
}

func (s *Session) pauseOfTheEnds(most time.Duration) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return min(most, endPause(s.endsBy.Sub(s.clock.Now())))
}

func (s *Session) farewell(ctx context.Context, share time.Duration) (isHeard bool) {
	s.mu.Lock()
	now, least := s.clock.Now(), time.Duration(0)
	pause := endPause(s.endsBy.Sub(s.rolesUntil))
	if by := now.Add(share); by.Before(s.endsBy) {
		s.endsBy = by
	}
	if s.mail != nil {
		least = endPauseLeast
	} else {
		pause = min(time.Second, s.endsBy.Sub(now)/2)
	}
	lingers := s.lingering
	if lingers {
		pause = s.times.Repeat
	}
	s.mu.Unlock()
	var tries sync.WaitGroup
	defer tries.Wait()
	bound, cancel := context.WithCancel(ctx)
	defer cancel()
	tries.Go(func() {
		s.within(bound, &s.endsBy, nil)
		cancel()
	})
	answers := make(chan goodbye)
	var newest <-chan struct{}
	var last *link
	for {
		s.sending.Lock()
		s.mu.Lock()
		l, shown := s.link, s.shown
		s.openAtEnd = nil
		s.saidEnd = s.saidEnd || !shown
		hasMore := !s.saidEnd && len(s.finished) < len(s.roles)
		s.mu.Unlock()
		s.sending.Unlock()
		if !shown {
			return true
		}
		if s.mail != nil && !lingers && l != nil && l != last {
			pause, last = s.pauseOfTheEnds(pause), l
		}
		isOut := false
		if l != nil {
			var open <-chan struct{}
			if open, isOut = l.sayGoodbye(bound, &tries, answers); isOut {
				newest = open
			}
		}
		var linked <-chan struct{}
		if !isOut && !hasMore {
			linked = s.linked
		}
		next, soonest := s.clock.NewTimer(pause), s.clock.NewTimer(least)
		over, isHeard := s.hearsGoodbye(bound, answers, newest, next.C(), soonest.C(), linked)
		next.Stop()
		soonest.Stop()
		if over {
			return isHeard
		}
		if lingers {
			pause = min(2*pause, s.times.RepeatMost)
		}
	}
}

func (s *Session) hearsGoodbye(bound context.Context, answers <-chan goodbye, newest <-chan struct{}, again, soonest <-chan time.Time, linked <-chan struct{}) (over, isHeard bool) {
	var open <-chan struct{}
	for {
		select {
		case a := <-answers:
			switch {
			case a.refused || a.open == nil:
				return true, true
			case s.mail == nil || a.open == newest:
				again, linked, open = nil, nil, a.open
			}
		case <-open:
			again, open = soonest, nil
		case <-again:
			return false, false
		case <-linked:
			return false, false
		case <-bound.Done():
			return true, false
		}
	}
}

func (l *link) sayGoodbye(ctx context.Context, tries *sync.WaitGroup, answers chan<- goodbye) (open <-chan struct{}, isOut bool) {
	request, body, _, err := l.s.heartbeat(true)
	if err != nil {
		return nil, false
	}
	pending, err := l.heartbeat(request, body)
	if err != nil {
		return nil, false
	}
	l.s.mu.Lock()
	said := goodbye{open: l.s.openAtEnd}
	l.s.mu.Unlock()
	tries.Go(func() {
		answer, again := beaten(ctx, pending, request.RequestID)
		if again || answer.Refusal == nil && answer.Presence != native.HeartbeatPresenceEnded {
			return
		}
		if r := answer.Refusal; r != nil {
			said.refused = true
			l.s.log.Warn("the read service refuses the session's goodbye, so the session can look alive for 300 seconds", "reason", r.Code)
		}
		select {
		case answers <- said:
		case <-ctx.Done():
		}
	})
	return said.open, true
}
