package clock

import (
	"context"
	"fmt"
	"time"
)

type Deadline struct {
	at        time.Time
	unbounded bool
}

const deadlineNone = "none"

func DeadlineAt(end time.Time, bounded bool) Deadline {
	if !bounded {
		return Deadline{unbounded: true}
	}
	if end.IsZero() {
		panic("clock: DeadlineAt with a bounded end needs a moment, not the zero time")
	}
	return Deadline{at: end}
}

func ParseDeadline(value string) (Deadline, error) {
	if value == deadlineNone {
		return Deadline{unbounded: true}, nil
	}
	at, err := time.Parse(time.RFC3339Nano, value)
	if err != nil || at.IsZero() {
		return Deadline{}, fmt.Errorf("a test deadline is an RFC 3339 moment or %q, not %q", deadlineNone, value)
	}
	return Deadline{at: at}, nil
}

func (d Deadline) String() string {
	switch {
	case d.unbounded:
		return deadlineNone
	case d.at.IsZero():
		return ""
	}
	return d.at.Format(time.RFC3339Nano)
}

func (d Deadline) IsZero() bool { return !d.unbounded && d.at.IsZero() }

type Bounded interface {
	Now() time.Time
	WithTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc)
}

func (d Deadline) WithTimeout(c Bounded, ctx context.Context, production time.Duration) (context.Context, context.CancelFunc) {
	if d.unbounded {
		return context.WithCancel(ctx)
	}
	span, _ := d.Within(c, production)
	return c.WithTimeout(ctx, span)
}

func (d Deadline) Within(c interface{ Now() time.Time }, production time.Duration) (time.Duration, bool) {
	switch {
	case d.unbounded:
		return 0, false
	case !d.at.IsZero():
		return d.at.Sub(c.Now()), true
	}
	return production, true
}
