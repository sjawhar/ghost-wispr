package voice

import (
	"testing"
	"time"
)

// selfJoinWords is what the roster's journal line says when it drops a JOIN
// that names the unit's own Envoy session.
const selfJoinWords = "names the unit's own Envoy session"

// TestAJoinFromTheUnitsOwnEnvoySessionIsDropped fails if the roster takes a
// JOIN from the unit's own Envoy session (Self): the unit would join the
// meeting it records, and each of its pointers would come back to it as a
// held result. The JOIN comes once while nothing records and once while a
// meeting records with a line stored. It leaves no join, costs no registry
// read and no send, and the journal says why, each time. The control is a
// JOIN from another session under the same Self: it joins, and its one
// pointer names the line.
func TestAJoinFromTheUnitsOwnEnvoySessionIsDropped(t *testing.T) {
	runParallel(t)
	const self = "unit-self"
	for _, agent := range []string{"agent-1", self} {
		name := "control: a JOIN from " + agent
		if agent == self {
			name = "a JOIN from the unit's own session"
		}
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			journal := &roomLog{t: t}
			rig.roster.cfg.Logf = journal.logf
			rig.roster.cfg.Self = func() string { return self }
			rig.join(agent)
			rig.record("sess-1")
			rig.join(agent)
			rig.clock.Advance(time.Second)
			rig.say("sess-1", "one")
			rig.stored("sess-1")
			rig.round()

			rows, sent, reads := rig.joins(), rig.envoy.to(agent), rig.envoy.readCount()
			said := journal.with(selfJoinWords, agent)
			t.Logf("JOINs from %s: %d join rows, %d pointers, %d registry reads, %d journal lines", agent, len(rows), len(sent), reads, len(said))
			if agent != self {
				if len(rows) != 1 || rows[0].Agent != agent || len(sent) != 1 || sent[0].number(t, "lines") != 1 || len(said) != 0 {
					t.Fatalf("control: a JOIN from %s left %+v and %d pointers, %d journal lines say it was dropped; want its one join, one pointer to the line and none", agent, rows, len(sent), len(said))
				}
				return
			}
			if len(rows) != 0 || len(sent) != 0 || reads != 0 || rig.envoy.allSends() != 0 {
				t.Errorf("a JOIN from the unit's own Envoy session %s left %+v, %d pointers, %d registry reads and %d sends; want no join and no Envoy call", self, rows, len(sent), reads, rig.envoy.allSends())
			}
			if len(said) != 2 {
				t.Errorf("%d journal lines say a JOIN from %s was dropped as the unit's own session, want 2, one for each JOIN", len(said), self)
			}
		})
	}
}
