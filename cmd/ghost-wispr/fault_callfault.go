//go:build callfault

package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/call"
	"github.com/sjawhar/ghost-wispr/internal/config"
)

// piBuild is the build the Pi names in its hello and in GET /api/status's
// call.build: the callfault build, which a member runs on the Pi for one
// live check (deploy/pi/callfault-run.sh). The call pool's bridge makes no
// bot while the Pi names it, and the Pi's page says "A test build runs.
// Calls wait for the release."
const piBuild = call.BuildCallfault

// faultSkewNoDrift, a fault of the Pi (plan C8), plays the call mix 300 ppm
// slow with the drift control off, so that the call's jitter buffer fills
// to its bound within the hour: the control of the live check of the drift
// control (c-rate-drift).
const faultSkewNoDrift = "skew_no_drift"

// skewNoDriftCorrection is skew_no_drift's fixed correction: the call input
// takes the call mix 300 ppm slower than the speaker's clock, so it plays
// the mix 1.0003 times as long as the bridge sent it, and its depth grows by
// 0.3 ms each second, from the 80 ms target to the 300 ms bound in about 12
// minutes. It is within call.MaxCorrection, which the resampler holds to.
const skewNoDriftCorrection = -300e-6

// faultNames are the faults this build knows, which a refusal names.
var faultNames = []string{faultSkewNoDrift}

// faultSet is the faults a run turns on.
type faultSet struct {
	skewNoDrift bool
}

// piFaults is the faults --fault named. takeFaultFlags sets it once, at the
// process's start, before any of the app runs; nothing writes it after.
var piFaults faultSet

// takeFaultFlags takes the fault flags, each --fault NAME, off the front of
// args, the process's arguments, turns those faults on (piFaults), and
// gives the arguments that are left. A --fault with no name, or with a name
// this build does not know, turns no fault on: it writes why to stderr, and
// calls exit with 2 before any of the app runs.
func takeFaultFlags(args []string, stderr io.Writer, exit func(code int)) []string {
	if len(args) == 0 {
		return args
	}
	var set faultSet
	var named []string
	rest := args[1:]
	for len(rest) > 0 && rest[0] == "--fault" {
		if len(rest) == 1 {
			return refuseFault(stderr, exit, "--fault names no fault")
		}
		switch rest[1] {
		case faultSkewNoDrift:
			set.skewNoDrift = true
		default:
			return refuseFault(stderr, exit, fmt.Sprintf("unknown fault %q (--fault)", rest[1]))
		}
		named = append(named, rest[1])
		rest = rest[2:]
	}
	piFaults = set
	if len(named) > 0 {
		_, _ = fmt.Fprintf(stderr, "ghost-wispr: the callfault build, with the faults %s\n", strings.Join(named, ", "))
	}
	return append(args[:1:1], rest...)
}

// refuseFault writes why a --fault is refused, with the faults this build
// knows, and exits 2.
func refuseFault(stderr io.Writer, exit func(code int), why string) []string {
	_, _ = fmt.Fprintf(stderr, "ghost-wispr: %s; this build knows: %s\n", why, strings.Join(faultNames, ", "))
	exit(2)
	return nil
}

// piTable is the authorization table the callfault build serves: the
// config's, with /call for the test pool's bridge alone (callfaultAuth).
func piTable(t config.Auth) config.Auth { return callfaultAuth(t) }

// faultCallInput is the call input a live call opens: with skew_no_drift
// on, it plays at skewNoDriftCorrection with no drift control.
func faultCallInput(c audio.CallInputConfig) audio.CallInputConfig {
	if piFaults.skewNoDrift {
		c.FixedCorrection = skewNoDriftCorrection
	}
	return c
}
