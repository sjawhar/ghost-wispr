//go:build callfault

package main

import (
	"bytes"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/call"
	"github.com/sjawhar/ghost-wispr/internal/server"
)

// faultRig is the Pi's call link and its authorizer as main wires them
// (wireAuthorization, wireCallLink), with the release's table in neutral
// names and test tokens.
func faultRig(t *testing.T) *linkRig {
	t.Helper()
	return newLinkRigWith(t, linkRigOptions{wired: true, hooks: func(h *server.ControlHooks) {
		wireAuthorization(t.Context(), h, linkTable(), linkAudience, linkTokens{}, discardLogger, time.Hour)
	}})
}

// takeFaults runs the callfault build's start on args, as main does, and
// gives what it left of them, and the exit it asked for (-1 for none). The
// faults it sets are undone when the test ends.
func takeFaults(t *testing.T, args ...string) (rest []string, exit int, stderr string) {
	t.Helper()
	saved := piFaults
	t.Cleanup(func() { piFaults = saved })
	var errs bytes.Buffer
	exit = -1
	rest = takeFaultFlags(append([]string{"ghost-wispr"}, args...), &errs, func(code int) { exit = code })
	return rest, exit, errs.String()
}

// TestTheFaultBuildsAuthorizerAppliesTheCallfaultTable fails if the callfault
// build's server, wired as main wires it, admits the call pool's bridge on
// /call, or refuses the test pool's, when its config holds the release's
// table: a test on the Pi must never take a real meeting's call (spec, "The
// bridge's identity").
func TestTheFaultBuildsAuthorizerAppliesTheCallfaultTable(t *testing.T) {
	r := faultRig(t)
	conn, resp, err := r.dialRaw(linkCallAccount)
	if err == nil {
		_ = conn.Close()
		t.Fatal("the callfault build's /call admitted the call pool's bridge")
	}
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	if status != http.StatusUnauthorized {
		t.Fatalf("the callfault build's /call answered the call pool's bridge with status %d (%v), want 401", status, err)
	}
	if _, hello := r.dial(linkTestAccount); hello == nil {
		t.Fatal("the callfault build's /call sent the test pool's bridge no hello")
	}
}

// TestTheFaultBuildRefusesTheCallPoolEverywhere fails if the callfault
// build's server, wired as main wires it with the release's table in observe
// mode, serves the call pool's account on an API route from a tailnet
// address, or admits it on /call: the release refuses it there from the start
// (R17: the pool accounts reach no other route), and a test build must not
// reach it any further. The control: the test pool's account, whose call row
// the callfault build keeps, links on /call and is refused on the API too, so
// the tokens and the sources are the ones the server reads.
func TestTheFaultBuildRefusesTheCallPoolEverywhere(t *testing.T) {
	r := faultRig(t)
	for _, source := range []string{"100.64.1.2", linkBridgeAddr} {
		if status := r.apiStatusAs(linkCallAccount, source); status != http.StatusUnauthorized {
			t.Errorf("the callfault build's GET /api/status answered the call pool's token from %s with %d, want 401", source, status)
		}
		if status := r.apiStatusAs(linkTestAccount, source); status != http.StatusForbidden {
			t.Errorf("control: the callfault build's GET /api/status answered the test pool's token from %s with %d, want 403", source, status)
		}
	}
	if conn, resp, err := r.dialRaw(linkCallAccount); err == nil {
		_ = conn.Close()
		t.Error("the callfault build's /call admitted the call pool's bridge")
	} else if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("the callfault build's /call answered the call pool's bridge with %v, want 401", err)
	}
	if _, hello := r.dial(linkTestAccount); hello == nil {
		t.Fatal("control: the callfault build's /call sent the test pool's bridge no hello")
	}
}

// TestTheFaultBuildNamesItselfInItsHelloAndStatus fails if the callfault
// build's hello or GET /api/status's call.build does not name callfault: the
// call pool's bridge makes no bot while the Pi runs it, and the Pi's page
// says "A test build runs. Calls wait for the release." from that build.
func TestTheFaultBuildNamesItselfInItsHelloAndStatus(t *testing.T) {
	r := faultRig(t)
	if _, hello := r.dial(linkTestAccount); hello.Build != call.BuildCallfault {
		t.Errorf("the callfault build's hello names build %q, want %q", hello.Build, call.BuildCallfault)
	}
	if got := r.statusCall()["build"]; got != call.BuildCallfault {
		t.Errorf("the callfault build's GET /api/status gives call.build %v, want %q", got, call.BuildCallfault)
	}
}

// TestAnUnknownFaultIsRefused fails if the callfault build starts with a
// --fault it does not know, or a --fault with no name: main must exit 2,
// name the fault and the faults it knows, and turn on none. The control, a
// known fault, starts with that fault on and its flag taken off the
// arguments.
func TestAnUnknownFaultIsRefused(t *testing.T) {
	for _, args := range [][]string{
		{"--fault", "no_such_fault"},
		{"--fault"},
		{"--fault", "skew_no_drift", "--fault", "no_such_fault"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			_, exit, stderr := takeFaults(t, args...)
			if exit != 2 {
				t.Fatalf("ghost-wispr %s: exit %d, want 2", strings.Join(args, " "), exit)
			}
			if !strings.Contains(stderr, faultSkewNoDrift) || !strings.Contains(stderr, "--fault") {
				t.Errorf("ghost-wispr %s wrote %q; want the refused flag and the faults this build knows", strings.Join(args, " "), stderr)
			}
			if len(args) == 2 && !strings.Contains(stderr, `"no_such_fault"`) {
				t.Errorf("ghost-wispr %s wrote %q; want it to name the unknown fault", strings.Join(args, " "), stderr)
			}
			if piFaults != (faultSet{}) {
				t.Errorf("ghost-wispr %s turned faults on: %+v", strings.Join(args, " "), piFaults)
			}
		})
	}
	t.Run("control: a known fault", func(t *testing.T) {
		rest, exit, _ := takeFaults(t, "--fault", faultSkewNoDrift)
		if exit != -1 || !slices.Equal(rest, []string{"ghost-wispr"}) || !piFaults.skewNoDrift {
			t.Fatalf("ghost-wispr --fault %s: exit %d, arguments left %q, faults %+v; want no exit, none left, %s on",
				faultSkewNoDrift, exit, rest, piFaults, faultSkewNoDrift)
		}
	})
}

// TestSkewNoDriftTurnsThePisDriftControlOff fails if --fault skew_no_drift
// does not make the call input of a live call play the call mix 300 ppm slow
// with no drift control (c-rate-drift's control, plan C8), or if a run with
// no fault does. internal/audio's TestCallInputWithAFixedCorrectionHasNoDriftControl
// holds what that input does: its depth reaches its 300 ms bound.
func TestSkewNoDriftTurnsThePisDriftControlOff(t *testing.T) {
	for _, tc := range []struct {
		name  string
		args  []string
		fixed float64
	}{
		{"--fault skew_no_drift", []string{"--fault", faultSkewNoDrift}, -300e-6},
		{"control: no fault", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, exit, stderr := takeFaults(t, tc.args...); exit != -1 {
				t.Fatalf("exit %d: %s", exit, stderr)
			}
			r := newLinkRig(t)
			r.liveCall()
			cfg := r.speaker.made()[0].cfg
			if cfg.FixedCorrection != tc.fixed || cfg.TargetDepth != 80*time.Millisecond {
				t.Fatalf("the live call's call input = %+v, want the 80ms target and the fixed correction %v", cfg, tc.fixed)
			}
		})
	}
}
