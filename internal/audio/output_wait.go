package audio

import (
	"context"
	"slices"
)

// waitRoom waits, with mu released, until the stream takes audio or a
// playback ends, signalled on wake, the waiting playback's. The caller holds
// mu.
func (o *Output) waitRoom(ctx context.Context, wake chan struct{}) error {
	o.waiting = append(o.waiting, wake)
	o.mu.Unlock()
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
