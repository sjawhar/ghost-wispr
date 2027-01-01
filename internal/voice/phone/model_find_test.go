package phone

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

// TestModelTimingFind runs the timing family over seeds 1 to 1500 and reports
// each seed that breaks an invariant, with its last steps. It fails,
// to print what it found: it finds the seeds to pin. It is removed once they are pinned.
func TestModelTimingFind(t *testing.T) {
	restore := setModelHandler("timing.", r12Hook)
	defer restore()
	fam := r12Family()
	counts := map[string]int{}
	began := time.Now()
	var out strings.Builder
	for seed := 1; seed <= 1500; seed++ {
		inv, why, hist := r12Find(t, &fam, seed)
		if inv == "" {
			continue
		}
		counts[inv]++
		from := max(0, len(hist)-10)
		fmt.Fprintf(&out, "FIND seed %d: %s after %d steps: %s\n    %s\n", seed, inv, len(hist), why, strings.Join(hist[from:], "\n    "))
	}
	t.Errorf("FIND counts %v in %v\n%s", counts, time.Since(began), out.String())
}

// r12Find runs one seed as runModelSeed does, and returns the invariant
// it broke, why, and its steps.
func r12Find(t *testing.T, fam *modelFamily[*r12World], seed int) (inv, why string, hist []string) {
	rng := rand.New(rand.NewPCG(uint64(seed), 0x6d6f64656c))
	w := fam.setup(t, rng)
	defer fam.done(w)
	for range fam.steps {
		total := 0
		var can []modelEvent[*r12World]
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
		fam.settle(w)
		for _, iv := range fam.invs {
			if why := iv.check(w); why != "" {
				return iv.name, why, hist
			}
		}
	}
	return "", "", hist
}
