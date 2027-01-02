package ctxlock

import (
	"context"
	"sync"
)

type Mutex struct {
	once sync.Once
	slot chan struct{}
}

func (m *Mutex) Lock() { m.ready() <- struct{}{} }

func (m *Mutex) LockContext(ctx context.Context) error {
	slot := m.ready()
	select {
	case slot <- struct{}{}:
		return nil
	default:
	}
	select {
	case slot <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Mutex) Unlock() {
	select {
	case <-m.ready():
	default:
		panic("ctxlock: unlock of unlocked mutex")
	}
}

func (m *Mutex) ready() chan struct{} {
	m.once.Do(func() { m.slot = make(chan struct{}, 1) })
	return m.slot
}
