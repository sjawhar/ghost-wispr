package clock

import (
	"context"
	"math"
	"sync"
	"time"
)

type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
	NewTimer(d time.Duration) Timer
	NewTimerAt(at time.Time) Timer
	AfterFunc(d time.Duration, f func()) Timer
	Sleep(ctx context.Context, d time.Duration) error
	WithTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc)
	WithTimeoutCause(ctx context.Context, d time.Duration, cause error) (context.Context, context.CancelFunc)
	WithDeadline(ctx context.Context, at time.Time) (context.Context, context.CancelFunc)
	WithDeadlineCause(ctx context.Context, at time.Time, cause error) (context.Context, context.CancelFunc)
}

type Timer interface {
	C() <-chan time.Time
	Stop() bool
	Reset(d time.Duration) bool
	ResetAt(at time.Time) bool
}

func Real() Clock { return realClock{} }

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

func (realClock) NewTimer(d time.Duration) Timer { return realTimer{time.NewTimer(d)} }

func (realClock) NewTimerAt(at time.Time) Timer { return realTimer{time.NewTimer(time.Until(at))} }

func (realClock) AfterFunc(d time.Duration, f func()) Timer { return realTimer{time.AfterFunc(d, f)} }

func (realClock) Sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (realClock) WithTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, d)
}

func (realClock) WithTimeoutCause(ctx context.Context, d time.Duration, cause error) (context.Context, context.CancelFunc) {
	return context.WithTimeoutCause(ctx, d, cause)
}

func (realClock) WithDeadline(ctx context.Context, at time.Time) (context.Context, context.CancelFunc) {
	return context.WithDeadline(ctx, at)
}

func (realClock) WithDeadlineCause(ctx context.Context, at time.Time, cause error) (context.Context, context.CancelFunc) {
	return context.WithDeadlineCause(ctx, at, cause)
}

type realTimer struct{ timer *time.Timer }

func (t realTimer) C() <-chan time.Time { return t.timer.C }

func (t realTimer) Stop() bool { return t.timer.Stop() }

func (t realTimer) Reset(d time.Duration) bool { return t.timer.Reset(d) }

func (t realTimer) ResetAt(at time.Time) bool { return t.timer.Reset(time.Until(at)) }

const unreported = time.Duration(math.MaxInt64)

func WithShownDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, reported := ctx.Deadline(); reported {
		return ctx, func() {}
	}
	return shownContext{Context: ctx, deadline: time.Now().Add(unreported)}, func() {}
}

type shownContext struct {
	context.Context
	deadline time.Time
}

func (s shownContext) Deadline() (time.Time, bool) { return s.deadline, true }

type Timeouts interface {
	WithTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc)
}

func WithShownTimeout(c Timeouts, ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	clocked, cancel := c.WithTimeout(ctx, d)
	shown, _ := WithShownDeadline(clocked)
	return shown, cancel
}

type Schedules interface {
	AfterFunc(d time.Duration, f func()) Timer
}

// Outlast is a context that goes on for bound on c after ctx ends, and then ends with ctx's cause.
// Where ctx has a deadline, the context has one later by bound, and it ends there with
// context.DeadlineExceeded, as ctx did: a Canceled reads as a caller that left. That deadline runs on
// real time, whatever c is.
// start begins that time before ctx ends, and it begins once. The caller ends the context with
// release, after which no time begins. One that has begun stays armed: it has nothing more to end.
func Outlast(c Schedules, ctx context.Context, bound time.Duration) (longer context.Context, start, release func()) {
	longer, end := context.WithCancelCause(context.WithoutCancel(ctx))
	endDeadline := func() {}
	deadline, bounded := ctx.Deadline()
	deadline = deadline.Add(bound)
	if bounded {
		longer, endDeadline = context.WithDeadline(longer, deadline)
	}
	var begin sync.Once
	start = func() {
		begin.Do(func() {
			c.AfterFunc(bound, func() {
				// Both timers are due together when ctx ended at its deadline, and the deadline's has to win.
				if !bounded || time.Now().Before(deadline) {
					end(context.Cause(ctx))
				}
			})
		})
	}
	unhook := context.AfterFunc(ctx, start)
	return longer, start, func() {
		unhook()
		begin.Do(func() {})
		endDeadline()
		end(nil)
	}
}
