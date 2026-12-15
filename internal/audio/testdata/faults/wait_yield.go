package audio

import (
	"context"
	"runtime"
	"slices"
)

// Yield after registering the waiter to exercise a legal scheduler interleaving.
func (o *Output) waitRoom(ctx context.Context, wake chan struct{}) error {
	o.waiting = append(o.waiting, wake)
	o.mu.Unlock()
	runtime.Gosched()
	defer o.mu.Lock()
	select {
	case <-wake:
		return nil
	case <-ctx.Done():
		o.mu.Lock()
		if i := slices.Index(o.waiting, wake); i >= 0 {
			o.waiting = slices.Delete(o.waiting, i, i+1)
		}
		o.mu.Unlock()
		return ctx.Err()
	}
}
