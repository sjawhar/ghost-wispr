package nativeclient

import (
	"context"
	"time"

	"github.com/sjawhar/envoy/listenerwire/native"
)

type beatPhase int

const (
	beatAway beatPhase = iota
	beatOut
	beatRests
	beatPauses
)

type sentBeat struct {
	number int
	at     time.Time
}

type copies struct {
	phase beatPhase
	moved chan struct{}
	early chan struct{}

	sent, answered, told sentBeat
	isNewer              bool
	newerID              string
}

func newCopies() copies {
	return copies{moved: make(chan struct{}), early: make(chan struct{}, 1)}
}

// NewerCopy says whether a newer process of this session runs, and whether that word is fresh: the answer to
// a heartbeat that went out at most maxAge before the call, or after it. With maxAge 0 only one that goes out
// after the call counts. Where there is no such answer, a heartbeat goes out now, and NewerCopy waits for its
// answer until ctx or the session ends.
//
// A word that is not fresh is the last one that came, false before the first. It comes at once while the
// session pauses after a refused or unanswered heartbeat, since this call shortens no pause, and from a
// service that does not say who is newer. So a program that has to have a fresh word waits before it asks
// again. Without Config.NewerWanted it is always that.
func (s *Session) NewerCopy(ctx context.Context, maxAge time.Duration) (isNewer, isFresh bool) {
	if !s.cfg.NewerWanted {
		return false, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, called := &s.copies, s.clock.Now()
	last := c.sent.number
	counts := func(b sentBeat) bool {
		return b.number > last || b.number != 0 && maxAge > 0 && called.Sub(b.at) <= maxAge
	}
	for {
		switch {
		case counts(c.told):
			return c.isNewer, true
		case counts(c.answered), c.phase == beatPauses, ctx.Err() != nil, s.ctx.Err() != nil:
			return c.isNewer, false
		case c.phase == beatRests:
			select {
			case c.early <- struct{}{}:
			default:
			}
		}
		moved := c.moved
		s.mu.Unlock()
		select {
		case <-moved:
		case <-ctx.Done():
		case <-s.ctx.Done():
		}
		s.mu.Lock()
	}
}

func (c *copies) moves(to beatPhase) {
	c.phase = to
	close(c.moved)
	c.moved = make(chan struct{})
}

func (s *Session) beatMoves(to beatPhase) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.copies.moves(to)
}

func (s *Session) pauseBeat(ctx context.Context, pause time.Duration) {
	s.beatMoves(beatPauses)
	_ = s.clock.Sleep(ctx, pause)
}

func (s *Session) restBeat(ctx context.Context, until time.Time) {
	select {
	case <-s.copies.early:
	default:
	}
	s.beatMoves(beatRests)
	timer := s.clock.NewTimerAt(until)
	defer timer.Stop()
	select {
	case <-timer.C():
	case <-s.copies.early:
	case <-ctx.Done():
	}
}

func (s *Session) hearsOfCopies(answer native.HeartbeatAnswer) {
	s.mu.Lock()
	c := &s.copies
	was := c.isNewer
	c.answered = c.sent
	if answer.Newer != nil {
		c.told, c.isNewer = c.sent, *answer.Newer
	}
	if answer.NewerID != "" {
		c.newerID = answer.NewerID
	}
	is, id := c.isNewer, c.newerID
	s.mu.Unlock()
	switch {
	case is && !was:
		s.log.Warn("a newer process of the session runs, so this one has to stand back", "newer_id", id)
	case was && !is:
		s.log.Info("no newer process of the session runs any more, so this one can go on", "newer_id", id)
	}
}
