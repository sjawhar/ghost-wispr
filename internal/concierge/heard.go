package concierge

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// Reading the records of the issue keys a turn names while the asker speaks
// (R5 (4)): the Supervisor calls Heard with the turn so far on every interim
// and final result, and each key it names, of one of Dispatch's projects, is
// read in the background as read_issue reads it. Answer gives the model the
// records read by then, with the turn, as data: they choose nothing. Nothing
// else is read ahead: no search, and no agent (R5).

const (
	// prefetchTimeout bounds one read ahead.
	prefetchTimeout = 10 * time.Second
	// maxKeys is how many of a turn's keys are read for its context.
	maxKeys = 3
)

// keyRead is one read ahead of an issue key's record, for turn turn of its
// exchange. result is read_issue's answer, or {"error": ...} for a key
// Dispatch has no issue for or did not answer; it is set before done closes,
// and stays nil for a read cancelled.
type keyRead struct {
	turn   uint64
	done   chan struct{}
	cancel context.CancelFunc
	result map[string]any
}

// fresh reports whether r may stand for a read made now for turn: it was
// made for that turn, and it is running, or it ended with an answer that is
// no outage, which is read again (R10).
func (r *keyRead) fresh(turn uint64) bool {
	if r == nil || r.turn != turn {
		return false
	}
	select {
	case <-r.done:
		return r.result != nil && !outOfReach(r.result)
	default:
		return true
	}
}

// prefetch is the records read ahead for one exchange, by key. answered is
// one past the last turn an answer began for (answerBegins): a Heard of that
// turn or an earlier one reads nothing more.
type prefetch struct {
	at       time.Time
	reads    map[string]*keyRead
	answered uint64
}

// cancelAll ends every read of p still running.
func (p *prefetch) cancelAll() {
	for _, r := range p.reads {
		r.cancel()
	}
}

// Heard tells the Concierge the turn so far in exchange x. It returns at
// once; each read runs in the background and ends when ctx, the exchange's
// context, ends with a stop. With no Dispatch it reads nothing. Only what the
// room said after its last take-back is read ahead (roomFinals; Main, after
// Sol's review of #191 at 31b6af9): "what about ABC-42? never mind" reads
// nothing ahead. A key of one digit is read only from the turn's final words
// (namedKeys), as every read ahead of one read an issue the room did not
// mean (Main's rule after Sol's review of #194 at e5cf4d6).
func (c *Concierge) Heard(ctx context.Context, x *voice.Exchange, words string) {
	if ctx.Err() != nil || c.records == nil {
		return
	}
	view := c.viewProjects()
	if finals := roomFinals(x, words); takesItBack(finals) {
		words = view.replyText(finals)
	}
	keys := view.namedKeys(words, false)
	if len(keys) == 0 {
		return
	}
	exchange := *x
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if closed, _ := c.closedLocked(exchange.SessionID); closed {
		return
	}
	for key, p := range c.prefetches {
		if now.Sub(p.at) > namedFor {
			p.cancelAll()
			delete(c.prefetches, key)
		}
	}
	p := c.prefetchLocked(&exchange)
	if p == nil {
		p = &prefetch{at: now, reads: map[string]*keyRead{}}
		c.prefetches[exchangeKey(&exchange)] = p
	}
	// The Supervisor tells the read-ahead of a turn apart from its answer,
	// and can deliver it after the answer began: for a turn an answer
	// began, it reads nothing (Sol's review of #191).
	if exchange.Turn < p.answered {
		return
	}
	for _, key := range keys {
		// Each key is read ahead once a turn, even after a read that failed:
		// the answer reads a failed key again (namedRecords), the read-ahead
		// does not, on every word while Dispatch fails (the review of
		// 2026-11-24).
		old := p.reads[key]
		if old != nil && old.turn == exchange.Turn {
			continue
		}
		if old != nil {
			old.cancel()
		}
		readCtx, cancel := context.WithTimeout(ctx, prefetchTimeout)
		r := &keyRead{turn: exchange.Turn, done: make(chan struct{}), cancel: cancel}
		p.reads[key] = r
		go func() {
			defer cancel()
			defer close(r.done)
			result := c.readNamed(readCtx, &exchange, key)
			if readCtx.Err() == nil {
				r.result = result
			}
		}()
	}
}

// readNamed is read_issue's answer for key, or {"error": ...} with what the
// model is told of the failure (toolError), as a tool's failure is.
func (c *Concierge) readNamed(ctx context.Context, x *voice.Exchange, key string) map[string]any {
	result, err := (&runner{c: c, x: x}).readIssue(ctx, key)
	if err != nil {
		return map[string]any{"key": key, "error": toolError(err)}
	}
	return result
}

// namedKeys is the issue keys words name whose project the view holds, the
// last said first, each once, at most maxKeys; with oneDigit, a key of one
// digit the view reads too ("what about INFRA seven").
func (v projectsView) namedKeys(words string, oneDigit bool) []string {
	said := v.issueKeys(v.readSpelledKeys(words))
	var keys []string
	for i := len(said) - 1; i >= 0 && len(keys) < maxKeys; i-- {
		key := said[i]
		project, number, _ := strings.Cut(key, "-")
		if !v.holds(project) || slices.Contains(keys, key) || len(number) < 2 && !oneDigit {
			continue
		}
		keys = append(keys, key)
	}
	return keys
}

// namedRecords is the record of each key, for the turn's context: the read
// ahead's for this turn of exchange x when it is running or ended with no
// outage (keyRead.fresh), else a read made now, all at once. It waits at
// most namedWait in all, so the model starts within it; a record not read by
// then is left out, and the model reads it itself.
func (c *Concierge) namedRecords(ctx context.Context, x *voice.Exchange, keys []string) []map[string]any {
	if c.records == nil || len(keys) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, c.namedWait)
	defer cancel()
	reads := make([]*keyRead, len(keys))
	c.mu.Lock()
	if p := c.prefetchLocked(x); p != nil {
		for i, key := range keys {
			if r := p.reads[key]; r.fresh(x.Turn) {
				reads[i] = r // a running read is waited for below
			}
		}
	}
	c.mu.Unlock()
	for i, key := range keys {
		if reads[i] != nil {
			continue
		}
		readCtx, stop := context.WithCancel(ctx)
		r := &keyRead{done: make(chan struct{}), cancel: stop}
		reads[i] = r
		go func() {
			defer close(r.done)
			result := c.readNamed(readCtx, x, key)
			if readCtx.Err() == nil {
				r.result = result
			}
		}()
	}
	var records []map[string]any
	for _, r := range reads {
		select {
		case <-r.done:
		case <-ctx.Done():
		}
	}
	for _, r := range reads {
		select {
		case <-r.done:
			if r.result != nil {
				records = append(records, r.result)
			}
		default:
		}
	}
	return records
}

// prefetchLocked is exchange x's read-ahead. An exchange whose wake came
// before the recording session existed got its id only later, so its reads
// from before then are under no session id: they move to the id it has now.
// c.mu is held.
func (c *Concierge) prefetchLocked(x *voice.Exchange) *prefetch {
	key := exchangeKey(x)
	if p, ok := c.prefetches[key]; ok || x.SessionID == "" {
		return p
	}
	early := exchangeKey(&voice.Exchange{WakeAt: x.WakeAt})
	p, ok := c.prefetches[early]
	if !ok {
		return nil
	}
	delete(c.prefetches, early)
	c.prefetches[key] = p
	return p
}

// answerBegins marks x's turn answered for its read-ahead: from now, a Heard
// of that turn or an earlier one reads nothing.
func (c *Concierge) answerBegins(x *voice.Exchange) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.prefetchLocked(x)
	if p == nil {
		p = &prefetch{at: c.now(), reads: map[string]*keyRead{}}
		c.prefetches[exchangeKey(x)] = p
	}
	p.answered = max(p.answered, x.Turn+1)
}
