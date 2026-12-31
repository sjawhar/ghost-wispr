package voice

import (
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/monoclock"
)

// pointerRounds keeps the pointer_round lines the roster writes, one for
// each round, as the number of pointers each round sent.
type pointerRounds struct {
	mu       sync.Mutex
	pointers []int
}

func (p *pointerRounds) timing(event, _ string, _ monoclock.Stamp, kv ...any) {
	if event != "pointer_round" {
		return
	}
	sent := -1
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i] == "pointers" {
			if n, ok := kv[i+1].(int); ok {
				sent = n
			}
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pointers = append(p.pointers, sent)
}

func (p *pointerRounds) lines() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int(nil), p.pointers...)
}

// TestALastPointerBehindARetryGoesInThatRetrysRound fails unless a last
// pointer that falls due while a failed send to its agent waits for its
// retry goes in that retry's round, after the resend: the first send of a
// last pointer does not wait for the interval, unless a failed send to the
// agent waits for its retry, and then the agent's pointers stay in order.
//
// a1's live pointer fails at T, as Envoy fails, so it goes again one
// interval after the start of that round. Envoy works again by T+10 s, when
// the meeting ends and owes a1 its last pointer, and the end's check of a1
// sends nothing: no send reaches Envoy before T+interval. At T+interval one
// round resends the live pointer under the key of its first try, and then
// sends the last pointer, from the live pointer's to_ms to the meeting's last
// line; Envoy stores both. It breaks if a round that a last pointer starts
// runs before the retry that waits (roundOf), and if the round that runs then
// sends the last pointer before the resend.
func TestALastPointerBehindARetryGoesInThatRetrysRound(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	lines := &pointerRounds{}
	rig.roster.cfg.Timing = lines.timing
	interval := rig.roster.cfg.Interval
	rig.record("m1")
	rig.join("a1")
	first := rig.say("m1", "the bridge holds")

	// T: the live pointer's send fails.
	rig.envoy.fails(errEnvoyDown)
	failedAt := rig.clock.Now()
	rig.stored("m1")
	tried := rig.envoy.attempts("a1")
	if len(tried) != 1 || tried[0].field("ended") != "false" || tried[0].number(t, "to_ms") != first || len(rig.envoy.to("a1")) != 0 {
		t.Fatalf("control: at T a1 got %d sends and Envoy stored %d; want one live pointer to %d, refused:\n%s",
			len(tried), len(rig.envoy.to("a1")), first, pointersOf(tried))
	}
	if open := rig.openJoin("a1"); open.Flight == nil || open.Flight.ToMs != first {
		t.Fatalf("control: after the refused send a1's join is %+v; want its flight to %d on the row", open, first)
	}

	// T+10 s: Envoy works again, and the meeting ends.
	rig.clock.Advance(10*time.Second - time.Millisecond)
	tail := rig.say("m1", "the hinge is cut")
	rig.envoy.fails(nil)
	rig.end("m1")
	if sends := rig.envoy.attempts("a1"); len(sends) != 1 {
		t.Fatalf("at the end, %s after the refused send, a1 got %d more sends; want none before its retry at T+%s:\n%s",
			rig.clock.Now().Sub(failedAt), len(sends)-1, interval, pointersOf(sends[1:]))
	}
	// The control that the end left a1 owed its last pointer, unsent.
	rig.awaitOwed("a1")

	// Up to the moment before T+interval: still no send.
	rig.clock.Advance(failedAt.Add(interval).Sub(rig.clock.Now()) - time.Millisecond)
	rig.settled()
	if sends := rig.envoy.attempts("a1"); len(sends) != 1 {
		t.Fatalf("a1 got %d more sends before T+%s, the retry of its refused live pointer:\n%s", len(sends)-1, interval, pointersOf(sends[1:]))
	}

	// T+interval: the retry's round.
	rig.clock.Advance(time.Millisecond)
	rig.settled()
	retryAt := failedAt.Add(interval)
	sends := rig.envoy.attempts("a1")
	if len(sends) != 3 {
		t.Fatalf("at T+%s a1 got %d more sends; want the resend of its live pointer and then its last pointer:\n%s", interval, len(sends)-1, pointersOf(sends[1:]))
	}
	resend, last := sends[1], sends[2]
	if resend.key != tried[0].key || resend.field("ended") != "false" {
		t.Errorf("the retry's round sent first:\n%swant the live pointer again under the key of its first try %s", resend.text, tried[0].key)
	}
	if last.field("ended") != "true" || last.number(t, "since") != first || last.number(t, "to_ms") != tail || last.number(t, "lines") != 1 {
		t.Errorf("the retry's round sent second:\n%swant the last pointer since %d, the live pointer's to_ms, to %d, 1 line", last.text, first, tail)
	}
	for _, p := range sends[1:] {
		if !p.at.Equal(retryAt) {
			t.Errorf("a1 was sent at %s after T; want each send of the retry's round at T+%s:\n%s", p.at.Sub(failedAt), interval, p.text)
		}
	}
	if got := lines.lines(); len(got) != 2 || got[0] != 0 || got[1] != 2 {
		t.Errorf("the roster wrote the pointer_round lines %v (pointers sent in each round); want two rounds: the one at T that sent none, and the retry's that sent both", got)
	}
	stored := rig.envoy.to("a1")
	if len(stored) != 2 || stored[0].key != tried[0].key || stored[1].key != last.key {
		t.Errorf("Envoy stored for a1:\n%swant the live pointer and then the last pointer", pointersOf(stored))
	}
	if joins := rig.listed("m1"); len(joins) != 1 || joins[0].Flight != nil || joins[0].Owed != nil {
		t.Errorf("after the retry's round a1's join is %+v; want no flight and nothing owed", joins)
	}
}
