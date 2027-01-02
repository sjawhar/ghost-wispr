package clock

import "time"

type Ticker struct {
	clock    Clock
	interval time.Duration
	due      time.Time
	timer    Timer
	late     chan time.Time
	c        <-chan time.Time
}

func NewTicker(c Clock, interval time.Duration, atStart bool) *Ticker {
	if interval <= 0 {
		panic("clock: NewTicker of a non-positive interval")
	}
	t := &Ticker{clock: c, interval: interval, late: make(chan time.Time, 1)}
	start := c.Now()
	if atStart {
		t.due = start
		t.late <- start
		t.c = t.late
		return t
	}
	t.due = start.Add(interval)
	t.timer = c.NewTimer(interval)
	t.c = t.timer.C()
	return t
}

func (t *Ticker) C() <-chan time.Time { return t.c }

func (t *Ticker) Took() time.Time {
	taken := t.clock.Now()
	t.due = t.due.Add(t.interval)
	for !t.due.After(taken) {
		t.due = t.due.Add(t.interval)
	}
	return taken
}

func (t *Ticker) Next() {
	now := t.clock.Now()
	wait := t.due.Sub(now)
	if wait <= 0 {
		t.late <- now.Add(wait)
		t.c = t.late
		return
	}
	if t.timer == nil {
		t.timer = t.clock.NewTimerAt(t.due)
	} else {
		t.timer.ResetAt(t.due)
	}
	t.c = t.timer.C()
}

func (t *Ticker) Stop() {
	if t.timer != nil {
		t.timer.Stop()
	}
	select {
	case <-t.late:
	default:
	}
}
