package concierge

import (
	"testing"
	"time"
)

// persistNow makes, now, the writes the row of the task of local id local
// and event event still takes after its send: its holder, its rekey.
func persistNow(t *testing.T, c *Concierge, local, event string) {
	t.Helper()
	if !landWrites(c, local, event) {
		t.Fatal("control: the writes after the send failed")
	}
}

// landWrites is persistNow for any goroutine: it reports whether the writes
// landed, or none was left.
func landWrites(c *Concierge, local, event string) bool {
	c.mu.Lock()
	p := c.persisting[local]
	if p == nil {
		p = c.persisting[event]
	}
	c.mu.Unlock()
	return p == nil || c.persistOnce(p)
}

// settle waits until each send's writes after it had their first try: they
// landed, or failed once and wait to try again. A test reads the ledger, or
// delivers a reply, as the voice would after the model read the tool's
// answer.
func (r *rig) settle(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; {
		r.concierge.mu.Lock()
		trying := false
		for _, p := range r.concierge.persisting {
			trying = trying || p.tries == 0
		}
		r.concierge.mu.Unlock()
		if !trying {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("a send's writes after it had no first try within 10 s")
		}
		time.Sleep(time.Millisecond)
	}
}
