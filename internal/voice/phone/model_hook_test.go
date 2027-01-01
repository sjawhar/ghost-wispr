package phone

import (
	"strings"
	"sync"
)

// The one writer of modelHook in the tests. It is set once, before any
// test runs, to a dispatcher; a test sets a handler for the points with a
// prefix ("timing.", "words.") through setModelHandler. Writing modelHook
// from a test would race with the hook points of other calls' goroutines
// (go test -race), so no test writes it.

var modelHandlers struct {
	sync.Mutex
	by map[string]func(point string)
}

func init() {
	modelHook = func(point string) {
		modelHandlers.Lock()
		var h func(string)
		for prefix, fn := range modelHandlers.by {
			if strings.HasPrefix(point, prefix) {
				h = fn
				break
			}
		}
		modelHandlers.Unlock()
		if h != nil {
			h(point)
		}
	}
}

// setModelHandler routes the hook points whose name begins with prefix to
// fn until the returned restore runs; it returns the handler it replaced
// to restore. A nil fn routes them nowhere. Tests that set a handler do
// not run in parallel with other tests of the same prefix.
func setModelHandler(prefix string, fn func(point string)) (restore func()) {
	modelHandlers.Lock()
	defer modelHandlers.Unlock()
	if modelHandlers.by == nil {
		modelHandlers.by = map[string]func(string){}
	}
	old, had := modelHandlers.by[prefix]
	if fn == nil {
		delete(modelHandlers.by, prefix)
	} else {
		modelHandlers.by[prefix] = fn
	}
	return func() {
		modelHandlers.Lock()
		defer modelHandlers.Unlock()
		if had {
			modelHandlers.by[prefix] = old
		} else {
			delete(modelHandlers.by, prefix)
		}
	}
}
