//go:build !callfault

package main

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/call"
	"github.com/sjawhar/ghost-wispr/internal/server"
)

// TestTheReleaseBuildHasNoFault fails if the release build takes a --fault
// flag: main must leave the arguments whole, so its subcommands refuse them
// with exit 2.
func TestTheReleaseBuildHasNoFault(t *testing.T) {
	args := []string{"ghost-wispr", "--fault", "skew_no_drift"}
	var stdout, stderr bytes.Buffer
	rest := takeFaultFlags(slices.Clone(args), &stderr, func(code int) { t.Fatalf("the release build exited %d at --fault", code) })
	if !slices.Equal(rest, args) {
		t.Fatalf("the release build took %q down to %q; want the arguments whole", args, rest)
	}
	if code := runLightCommand(rest[1:], &stdout, &stderr); code != 2 {
		t.Fatalf("ghost-wispr --fault skew_no_drift in the release build: exit %d, want 2; stderr %q", code, stderr.String())
	}
}

// TestTheReleaseBuildNamesRelease fails if the release build, wired as main
// wires it, names another build than release in its hello or in GET
// /api/status's call.build, or does not serve the release's table: the call
// pool's bridge must reach /call.
func TestTheReleaseBuildNamesRelease(t *testing.T) {
	r := newLinkRigWith(t, linkRigOptions{wired: true, hooks: func(h *server.ControlHooks) {
		wireAuthorization(t.Context(), h, linkTable(), linkAudience, linkTokens{}, discardLogger, time.Hour)
	}})
	if _, hello := r.dial(linkCallAccount); hello.Build != call.BuildRelease {
		t.Errorf("the release build's hello names build %q, want %q", hello.Build, call.BuildRelease)
	}
	if got := r.statusCall()["build"]; got != call.BuildRelease {
		t.Errorf("the release build's GET /api/status gives call.build %v, want %q", got, call.BuildRelease)
	}
}

// TestTheReleaseBuildKeepsTheDriftControl fails if a live call's call input
// in the release build plays at a fixed correction: the drift control must
// hold its depth.
func TestTheReleaseBuildKeepsTheDriftControl(t *testing.T) {
	r := newLinkRig(t)
	r.liveCall()
	if cfg := r.speaker.made()[0].cfg; cfg != (audio.CallInputConfig{TargetDepth: 80 * time.Millisecond}) {
		t.Fatalf("the live call's call input = %+v, want the 80ms target and the drift control", cfg)
	}
}
