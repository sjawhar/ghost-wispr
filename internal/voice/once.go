package voice

import "sync/atomic"

// Once runs a func once, and has every later caller wait until that first
// call has returned, as sync.Once does. The wait is on a channel, not on a
// mutex: a test runs the loop and the voices' sessions in a testing/synctest
// bubble, whose clock stands still while a goroutine waits on a mutex, and
// the first call can wait on that clock (a closing talk's finish waits up to
// loopSaveWait, GPT-Live's Close for its budget). A panic in the func reaches
// only the first caller, as with sync.Once: the channel closes in a defer.
// The zero value has no channel: NewOnce makes one.
type Once struct {
	began atomic.Bool
	done  chan struct{}
}

// NewOnce is a Once no one has called.
func NewOnce() *Once { return &Once{done: make(chan struct{})} }

// Do runs f if no call of Do has begun; otherwise it waits until the first
// call's f has returned.
func (o *Once) Do(f func()) {
	if !o.began.CompareAndSwap(false, true) {
		<-o.done
		return
	}
	defer close(o.done)
	f()
}

// onceAwaited is sync.OnceFunc(f) on a Once: its later callers wait until
// the first call of f has returned, and a panic in f reaches only the first
// caller, where sync.OnceFunc's func panics again in every caller.
func onceAwaited(f func()) func() {
	once := NewOnce()
	return func() { once.Do(f) }
}
