package phone

import (
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"testing"
)

// The model test generates sequences of events over one call and checks
// the consent invariants after every step: the class, not the examples
// (round 12). A family is one harness's world: the events it can take,
// the ground truth it records as it takes them, and the invariants it
// checks against that truth. Races are events too: the world exposes the
// call's hook points (modelHook) and a step releases one, so the order
// of two paths inside the program is a choice of the generator, not of
// the scheduler.

// modelEvent is one step a family can take: ok says whether it can be
// taken now (nil: always), and do takes it and returns a line for the
// history that a failure prints.
type modelEvent[W any] struct {
	name   string
	weight int
	ok     func(w W) bool
	do     func(w W, rng *rand.Rand) string
}

// modelInvariant is checked after every step; a non-empty result is a
// violation, said as what broke.
type modelInvariant[W any] struct {
	name  string
	check func(w W) string
}

// modelFamily is a world to generate steps in. settle runs after each
// step and returns once the call did all the step started (a barrier on
// the call's own state or hooks, never a sleep); done closes the world
// and runs once, also after a failure.
type modelFamily[W any] struct {
	name   string
	steps  int
	setup  func(t *testing.T, rng *rand.Rand) W
	settle func(w W)
	done   func(w W)
	events []modelEvent[W]
	invs   []modelInvariant[W]
}

// modelEnv is the integer in environment variable name, or def.
func modelEnv(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

// runModel runs fam once for each seed from MODEL_SEED (1) on, MODEL_SEEDS
// (seeds, else 200) of them. A violation fails the test with the seed, the
// invariant, what broke and every step so far, so that one sequence runs
// again alone with MODEL_SEED=<seed> MODEL_SEEDS=1.
func runModel[W any](t *testing.T, fam modelFamily[W], seeds int) {
	t.Helper()
	first := modelEnv("MODEL_SEED", 1)
	n := modelEnv("MODEL_SEEDS", seeds)
	for seed := first; seed < first+n; seed++ {
		if runModelSeed(t, fam, seed) {
			return
		}
	}
}

// runModelSeed runs one sequence of fam; it reports whether it failed.
func runModelSeed[W any](t *testing.T, fam modelFamily[W], seed int) bool {
	t.Helper()
	rng := rand.New(rand.NewPCG(uint64(seed), 0x6d6f64656c))
	w := fam.setup(t, rng)
	if fam.done != nil {
		defer fam.done(w)
	}
	var hist []string
	for range fam.steps {
		total := 0
		var can []modelEvent[W]
		for _, e := range fam.events {
			if e.ok == nil || e.ok(w) {
				can = append(can, e)
				total += e.weight
			}
		}
		if total == 0 {
			break
		}
		k := rng.IntN(total)
		pick := can[len(can)-1]
		for _, e := range can {
			if k < e.weight {
				pick = e
				break
			}
			k -= e.weight
		}
		hist = append(hist, pick.name+": "+pick.do(w, rng))
		if fam.settle != nil {
			fam.settle(w)
		}
		for _, inv := range fam.invs {
			if why := inv.check(w); why != "" {
				t.Errorf("%s: seed %d: invariant %s broke after step %d: %s\nsteps:\n  %s",
					fam.name, seed, inv.name, len(hist), why, strings.Join(hist, "\n  "))
				return true
			}
		}
	}
	return false
}
