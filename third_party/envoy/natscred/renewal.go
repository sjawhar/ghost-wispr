package natscred

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"weak"

	"github.com/nats-io/nats.go"
)

// Renewal is what the planned renewals of a connection's login have done so far: Began counts the
// renewals begun on it, and Pending holds from the start of one until the keeper reads the
// connection connected again or gives up on it. A service keeper's renewal (Keep) and Renew are
// planned renewals; a reconnect that nats.go makes by itself, or that other code asks for, is not.
type Renewal struct {
	Began   uint64
	Pending bool
}

// Since reports whether a planned renewal ran on the connection after mark was read from it: one
// began since, or one was under way at mark.
func (r Renewal) Since(mark Renewal) bool {
	return r.Began != mark.Began || mark.Pending
}

type renewals struct {
	began   atomic.Uint64
	pending atomic.Int64
}

var renewing sync.Map

// Renewals answers the planned renewals of nc's login so far, the zero Renewal for a connection
// that has had none. It reads no state of nats.go's, so it waits for no lock that nats.go holds
// through a reconnect.
func Renewals(nc *nats.Conn) Renewal {
	held, ok := renewing.Load(weak.Make(nc))
	if !ok {
		return Renewal{}
	}
	r := held.(*renewals)
	return Renewal{Began: r.began.Load(), Pending: r.pending.Load() > 0}
}

func renewalsOf(nc *nats.Conn) *renewals {
	key := weak.Make(nc)
	held, loaded := renewing.LoadOrStore(key, &renewals{})
	if !loaded {
		runtime.AddCleanup(nc, func(key weak.Pointer[nats.Conn]) { renewing.Delete(key) }, key)
	}
	return held.(*renewals)
}

// Renew moves nc onto a new login now, as a service keeper does at its renewal: with a reconnect
// that Renewals counts as planned. It answers whether nc read itself connected again before ctx
// ended or nc closed.
func Renew(ctx context.Context, nc *nats.Conn) bool {
	ctx, stop := untilClosed(ctx, nc)
	defer stop()
	connected := nc.StatusChanged(nats.CONNECTED)
	defer nc.RemoveStatusListener(connected)
	return renewOn(ctx, nc, connected)
}

func renewOn(ctx context.Context, nc *nats.Conn, connected <-chan nats.Status) bool {
	held := renewalsOf(nc)
	held.pending.Add(1)
	held.began.Add(1)
	defer held.pending.Add(-1)
	return nc.ForceReconnect() == nil && awaitLogin(ctx, connected)
}
