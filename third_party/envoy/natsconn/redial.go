package natsconn

import (
	"math/rand/v2"
	"time"

	"github.com/nats-io/nats.go"
)

const (
	promptRedialJitter = 50 * time.Millisecond
	promptRedialBase   = 250 * time.Millisecond
	promptRedialCap    = 2 * time.Second
)

// PromptRedialWait is the wait before pass, counted from 1, over all the servers of one outage: up
// to 50 ms before the first, then a wait drawn from the upper half of a bound that doubles from
// 250 ms to 2 s.
func PromptRedialWait(pass int, draw func(n int64) int64) time.Duration {
	if pass <= 1 {
		return time.Duration(draw(int64(promptRedialJitter)))
	}
	bound := promptRedialBase
	for round := 2; round < pass && bound < promptRedialCap; round++ {
		bound = min(bound*2, promptRedialCap)
	}
	return bound/2 + time.Duration(draw(int64(bound/2)))
}

// PromptReconnect has a connection wait PromptRedialWait between its redials, whatever
// nats.ReconnectWait it holds. take, where it is not nil, answers the wait in place of the drawn
// one, which it is given.
//
// The connection stays open however often a server refuses it (nats.IgnoreAuthErrorAbort). nats.go
// closes one for good at the second refusal in a row for the same reason, which these waits bring
// within a quarter of a second of the first.
func PromptReconnect(take func(pass int, wait time.Duration) time.Duration) nats.Option {
	return func(o *nats.Options) error {
		o.IgnoreAuthErrorAbort = true
		o.CustomReconnectDelayCB = func(pass int) time.Duration {
			wait := PromptRedialWait(pass, rand.Int64N)
			if take != nil {
				return take(pass, wait)
			}
			return wait
		}
		return nil
	}
}
