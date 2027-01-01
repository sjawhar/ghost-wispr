package voice

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// roomLog keeps what the roster writes to the journal (Logf), beside the
// test's own log.
type roomLog struct {
	t     *testing.T
	mu    sync.Mutex
	lines []string
}

func (l *roomLog) logf(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	l.mu.Lock()
	l.lines = append(l.lines, line)
	l.mu.Unlock()
	l.t.Log(line)
}

// with are the lines that hold every one of parts.
func (l *roomLog) with(parts ...string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var found []string
	for _, line := range l.lines {
		all := true
		for _, part := range parts {
			all = all && strings.Contains(line, part)
		}
		if all {
			found = append(found, line)
		}
	}
	return found
}

// clockBackWords is what the roster's journal line says when a line stored
// now would be at or below the to_ms of a join's last pointer.
const clockBackWords = "the clock was set back past the last pointer"

// TestALineStampedBelowTheLastPointerAfterTheClockWentBackIsInNoPointer pins
// a limit the PR states: a wall clock set back past the end of an agent's
// last range leaves a line stamped in that gap in no pointer, the last
// pointer included, since each range begins where the one before it ended
// and the store orders lines by their stamp. The unit waits up to 120 s for
// the clock to sync before it starts, so the clock moving back under a
// meeting is rare; the roster says so in the journal when it meets it, with
// the agent, the meeting and the to_ms the clock fell behind, so a hit on a
// unit can be found and fixed.
//
// The agent gets a pointer to one line; 61 s later the clock is set back to
// 30 s before that pointer's to_ms, and a second line is stored then. The
// meeting ends after 130 s. One of the two lines is named, and the journal
// holds the line. The control lets the clock run on: both lines are named,
// and the journal holds no such line.
func TestALineStampedBelowTheLastPointerAfterTheClockWentBackIsInNoPointer(t *testing.T) {
	runParallel(t)
	for _, back := range []time.Duration{0, 30 * time.Second} {
		name := "control: the clock runs on"
		if back > 0 {
			name = fmt.Sprintf("the clock set back to %s before the last pointer's to_ms", back)
		}
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			journal := &roomLog{t: t}
			rig.roster.cfg.Logf = journal.logf
			rig.record("sess-1")
			rig.join("a1")
			rig.clock.Advance(time.Minute)
			rig.say("sess-1", "one")
			rig.stored("sess-1")
			to := rig.onePointer("a1").number(t, "to_ms")
			rig.clock.Advance(61 * time.Second)
			if back > 0 {
				rig.clock.Advance(time.UnixMilli(to).Add(-back).Sub(rig.clock.Now()))
			}
			second := rig.say("sess-1", "two")
			rig.stored("sess-1")
			rig.clock.Advance(130 * time.Second)
			rig.settled()
			rig.end("sess-1")

			named := int64(0)
			for _, p := range rig.envoy.to("a1") {
				named += p.number(t, "lines")
			}
			said := clockBackLines(journal, "a1", "sess-1", to)
			t.Logf("the second line is stored at %d, the first pointer's to_ms is %d: the pointers name %d of 2 lines; %d journal lines say the clock was set back", second, to, named, len(said))
			if back == 0 {
				if named != 2 || len(said) != 0 {
					t.Errorf("control: with the clock running on, the pointers name %d of 2 lines and %d journal lines say it was set back; want 2 and none", named, len(said))
				}
				return
			}
			if second > to || named != 1 {
				t.Errorf("the limit as stated: a line stored at %d, at or below the last pointer's to_ms %d after the clock went back, is in no pointer; want 1 of 2 lines named, got %d", second, to, named)
			}
			if len(said) == 0 {
				t.Errorf("the journal holds no line saying %q for a1 in sess-1 at to_ms %d, though a line was stored at %d, at or below it", clockBackWords, to, second)
			}
		})
	}
}

// clockBackLines are the roster's journal lines that say the clock fell
// behind the to_ms of agent's last pointer in sessionID.
func clockBackLines(journal *roomLog, agent, sessionID string, to int64) []string {
	return journal.with(clockBackWords, agent, strconv.Quote(sessionID), "to_ms "+strconv.FormatInt(to, 10))
}
