package phone

import (
	"context"
	"time"
)

// The round 12 timing tests' adapter (round12_timing_test.go,
// model_timing_test.go) for this round's call: a clip's stream record
// bounds its start and names its generation (Speaker.recordAt); its check
// takes the highest allowance of its route's readings (Call.checkClip);
// and its heard mark checks the line, the call, the stream and the route
// again under the proposals' lock (Call.heardClip, Functions.lineHeard).

// r12Place is where a clip played: its audible end, the lower bound of
// its audible start, the place of its last frame in the play order, and
// its stream record; ok once all of them are placed.
type r12Place struct {
	e    pageEnd
	from pageTime
	pos  int64
	ok   bool
	rec  streamRecord
}

// r12Report has the page report to speaker s that it rendered frames of
// generation gen, the last audible at at, made at now, with its output
// idle for idle seconds of the generation (Speaker.ReportIdle).
func r12Report(s *Speaker, gen, frames int64, at, now, idle float64) {
	s.ReportIdle(gen, frames, &at, &now, &idle)
}

// r12PlaceAt places a clip whose first loud frame the stream took at
// first and whose last frame it took at last.
func r12PlaceAt(s *Speaker, first, last time.Time) r12Place {
	pos, ok := s.queuedAt(last)
	e := s.audibleAt(pos)
	rec := s.recordAt(first)
	return r12Place{e: e, from: rec.from, pos: pos, ok: ok && e.ok && rec.ok, rec: rec}
}

// r12Echo marks the echo of the prompt clip of act id, whose audible end
// is e, measured: found.
func r12Echo(c *Call, id string, e pageEnd, found echoFound) *clipEcho {
	ce := &clipEcho{end: e.hi, done: make(chan struct{}), heard: true, found: found}
	close(ce.done)
	c.mu.Lock()
	if c.echoes == nil {
		c.echoes = map[string]*clipEcho{}
	}
	c.echoes[id] = ce
	c.mu.Unlock()
	return ce
}

// r12Check is the heard check of the prompt clip of act id placed at pl,
// with its echo found (Call.checkClip), and returns why it was not heard.
func r12Check(ctx context.Context, c *Call, pl *r12Place, id string, found echoFound) string {
	readings, ok := c.cfg.Functions.promptRoute(c.fc.key, id)
	if !ok {
		return "the proposal it asks about no longer waits, or its clip came up to play on no audio route"
	}
	ce := r12Echo(c, id, pl.e, found)
	cp := clipPlace{e: pl.e, rec: pl.rec, pos: pl.pos}
	return c.checkClip(ctx, &cp, readings, ce)
}

// r12Mark is the heard mark of the prompt clip of kind of act id placed
// at pl, whose line's context is ctx (Call.heardClip), and returns why it
// did not mark it, or "".
func r12Mark(ctx context.Context, c *Call, id, kind string, pl *r12Place) string {
	return c.heardClip(id, kind, &clipHeardAt{e: pl.e, rec: pl.rec, ctx: ctx})
}

// r12Begin is what a line of the program's keeps from when it began to
// play: the page's audio route mark (Functions.routeMark).
type r12Begin = routeMark

// r12LineBegin is the r12Begin of a line of call c that begins now.
func r12LineBegin(c *Call) r12Begin { return c.cfg.Functions.routeMark(c.fc.key) }

// r12NoteHeard is the receipt and the heard mark of the line of note id,
// placed at pl, whose line's context is ctx and which began at begin
// (Call.noteReceipt, Functions.lineHeard), and returns why it was not
// marked heard, or "".
func r12NoteHeard(ctx context.Context, c *Call, id string, pl *r12Place, begin r12Begin) string {
	cp := clipPlace{e: pl.e, rec: pl.rec, pos: pl.pos}
	if err := c.noteReceipt(ctx, &cp); err != nil {
		return err.Error()
	}
	return c.cfg.Functions.lineHeard(id, c.lineNow(ctx, &cp.rec, begin))
}

// r12Live is the check of a heard mark of a test's clip that has no line:
// the call is up.
func r12Live(c *Call) func() string {
	return func() string {
		if !c.live() {
			return "the call ended"
		}
		return ""
	}
}

// clipHeard takes the prompt clip of kind for proposal id as heard to its
// end, with audible end e, for a test's clip that has no line or stream:
// the mark checks only that the call is up (r12Live), then starts the
// drain of the answers queued for it, as heardClip does.
func (c *Call) clipHeard(id, kind string, e pageEnd) {
	prompt, mark := c.cfg.Functions.clipHeard(c.fc.key, id, kind, e, r12Live(c))
	c.sendQueue()
	if mark.why != "" {
		if c.ctx.Err() == nil {
			c.clipLost(id, kind, mark.why)
		}
		return
	}
	if prompt > 0 {
		c.armAnswer(id, prompt)
	}
	if mark.drain {
		if h := modelHook; h != nil {
			h("timing.drain.spawn")
		}
		go c.drainAnswers(id)
	}
}
