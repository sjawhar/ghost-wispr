package main

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestTheLightFixturesWaitForTheirGateOpenings fails if a light fixture's
// cleanup returns while a gate opening the test started is still under way.
// An opening's light check (hardwareControl.CheckLight) uses the fixture's
// light, which the cleanup stops: Sol's review of #205 found startLightRig,
// startTestLight and startMicStatesRig returning while an opening that
// ReleaseLightHold started still ran its check, which then read a hook the
// cleanup had restored, a data race. Here the opening's light check takes
// 200 ms and then runs the fixture's check; the subtest ends while it waits,
// and a cleanup registered before the fixture's, which runs after it, finds
// the check still under way. The test then waits for the check to end. A
// case go test does not run (-run or -skip leaves it out, or -failfast after
// an earlier failure), or whose setup fails, has no opening in its light
// check: then the cleanup checks nothing, and the test waits for nothing.
func TestTheLightFixturesWaitForTheirGateOpenings(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name  string
		start func(t *testing.T) *captureGate
	}{
		{"startLightRig", func(t *testing.T) *captureGate { return startLightRig(t, false).capture }},
		{"startTestLight", func(t *testing.T) *captureGate {
			capture := newCaptureGate(nil, nil, nil)
			startTestLight(t, &pluggableLight{present: true}, time.Hour, capture, &openMicFake{}, newWarningsRegistry())
			return capture
		}},
		{"startMicStatesRig", func(t *testing.T) *captureGate { return startMicStatesRig(t, statesOptions{}).capture }},
	} {
		var finished atomic.Bool
		entered, checked := make(chan struct{}), make(chan struct{})
		reached := func() bool {
			select {
			case <-entered:
				return true
			default:
				return false
			}
		}
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(func() {
				if reached() && !finished.Load() {
					t.Errorf("%s's cleanup returned while a gate opening was still in its light check, which uses the fixture's light", tc.name)
				}
			})
			capture := tc.start(t)
			var enter, leave sync.Once
			check := capture.checkLightPattern
			capture.checkLightPattern = func() error {
				enter.Do(func() { close(entered) })
				time.Sleep(200 * time.Millisecond)
				finished.Store(true)
				leave.Do(func() { close(checked) })
				return check()
			}
			capture.HoldForLight()
			capture.ReleaseLightHold()
			select {
			case <-entered:
			case <-time.After(testWait):
				t.Fatal("control: the opening ReleaseLightHold started did not reach its light check")
			}
		})
		if !reached() {
			continue
		}
		select {
		case <-checked:
		case <-time.After(testWait):
			t.Fatalf("%s: the opening's light check never ended", tc.name)
		}
	}
}
