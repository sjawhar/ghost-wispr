package phone

import (
	"context"
	"time"
)

// The round 12 timing tests' adapter (round12_timing_test.go,
// model_timing_test.go) for the call of round 11: a clip's start is the
// first report at or past its first loud frame, less the frames it counts
// past it (Speaker.audibleFrom); its check takes the allowance of its
// route's snapshot; and its heard mark checks only that the call is up
// (Call.clipHeard, Functions.lineHeard).

// r12Place is where a clip played: its audible end, its audible start,
// the place of its last frame in the play order; ok once all of them are
// placed.
type r12Place struct {
	e    pageEnd
	from pageTime
	pos  int64
	ok   bool
}

// r12Report has the page report to speaker s that it rendered frames of
// generation gen, the last audible at at, made at now; this page gives no
// idle time.
func r12Report(s *Speaker, gen, frames int64, at, now, _ float64) {
	s.Report(gen, frames, &at, &now)
}

// r12PlaceAt places a clip whose first loud frame the stream took at
// first and whose last frame it took at last.
func r12PlaceAt(s *Speaker, first, last time.Time) r12Place {
	pos, ok := s.queuedAt(last)
	e := s.audibleAt(pos)
	start := pageEnd{}
	if p0, ok0 := s.queuedAt(first); ok0 {
		start = s.audibleFrom(p0)
	}
	return r12Place{e: e, from: start.lo, pos: pos, ok: ok && e.ok && start.ok}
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
// with its echo found, as Call.promptCheck composes it, and returns why
// it was not heard.
func r12Check(ctx context.Context, c *Call, pl *r12Place, id string, found echoFound) string {
	route, ok := c.cfg.Functions.promptRoute(c.fc.key, id)
	if !ok {
		return "the proposal it asks about no longer waits, or its clip came up to play on no audio route"
	}
	if _, err := c.speaker.heardThrough(ctx, pl.pos, thresholdOf(route, echoFound{}).m, receiptWait); err != nil {
		return "the page did not report it audible to its end: " + err.Error()
	}
	r12Echo(c, id, pl.e, found)
	a := thresholdOf(route, found).a
	if !c.micRuns.waitThrough(ctx, pl.e.hi.add(a+micGap), micArbitrate) {
		return "the microphone audio through its end and the capture allowance did not come"
	}
	return heardOver(c.micRuns, pl.from, pl.e, a, c.cfg.Functions.Mode() == PostAtOnce)
}

// r12Mark is the heard mark of the prompt clip of kind of act id placed
// at pl (Call.clipHeard): this call's mark takes no line context, and
// says nothing of why it did not mark.
func r12Mark(_ context.Context, c *Call, id, kind string, pl *r12Place) string {
	c.clipHeard(id, kind, pl.e)
	return ""
}

// r12Begin is what a line of the program's keeps from when it began to
// play: nothing, in this call.
type r12Begin = struct{}

// r12LineBegin is the r12Begin of a line of call c that begins now.
func r12LineBegin(*Call) r12Begin { return r12Begin{} }

// r12NoteHeard is the receipt and the heard mark of the line of note id,
// placed at pl, as Call.playLine composes them (Call.lineReceipt,
// Functions.lineHeard), and returns why it was not marked heard, or "".
func r12NoteHeard(ctx context.Context, c *Call, id string, pl *r12Place, _ r12Begin) string {
	route, _ := c.routeNow()
	if _, err := c.speaker.heardThrough(ctx, pl.pos, thresholdOf(route, echoFound{}).m, receiptWait); err != nil {
		return "the page did not report it audible to its end: " + err.Error()
	}
	if !c.cfg.Functions.lineHeard(id, c.live) {
		return "the call ended"
	}
	return ""
}
