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
	arms := 0
	for seed := 1; seed <= 1500; seed++ {
		inv, why, hist, at, late := r12Find(t, &fam, seed)
		for _, h := range hist {
			if strings.Contains(h, "over its highest at its commit") {
				arms++
			}
		}
		if late != "" {
			fmt.Fprintf(&out, "FIND late seed %d: %s\n", seed, late)
		}
		if inv == "" {
			continue
		}
		counts[inv]++
		from := max(0, at-10)
		fmt.Fprintf(&out, "FIND seed %d: %s after %d steps: %s\n    %s\n", seed, inv, at, why, strings.Join(hist[from:at], "\n    "))
	}
	t.Errorf("FIND counts %v, %d raises armed, in %v\n%s", counts, arms, time.Since(began), out.String())
}

// r12Find runs one seed as runModelSeed does, and returns the invariant
// it broke first, why, its steps, and how many steps it took to break it.
// After another invariant broke, it goes on with M2 alone, and late says
// when M2 broke then.
func r12Find(t *testing.T, fam *modelFamily[*r12World], seed int) (inv, why string, hist []string, at int, late string) {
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
			if inv != "" && !strings.HasPrefix(iv.name, "M2") {
				continue
			}
			got := iv.check(w)
			switch {
			case got == "":
			case inv == "":
				inv, why, at = iv.name, got, len(hist)
				if strings.HasPrefix(iv.name, "M2") || strings.HasPrefix(iv.name, "M0") {
					return inv, why, hist, at, ""
				}
			default:
				return inv, why, hist, at, fmt.Sprintf("M2 after %d steps (%s first, after %d): %s", len(hist), inv, at, got)
			}
		}
	}
	return inv, why, hist, at, ""
}
