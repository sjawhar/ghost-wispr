package main

import (
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// An open gate does not mean a red light: no-audio can turn it off,
// and a pause closes the gate before the microphone and light go off.
func TestWisprStateReadsPhysicalLightIndependentlyOfGate(t *testing.T) {
	gate := newCaptureGate(nil, nil, nil)
	device := &reconnectLightFake{}
	hardware := &hardwareControl{light: &reconnectingLight{light: device, warnings: newWarningsRegistry()}}
	capture := captureNoAudio
	state := unitState{
		capture:  func() string { return capture },
		hardware: hardware,
		engine:   func() string { return config.VoiceEngineGPTLive },
	}
	check := func(want string) {
		t.Helper()
		got := state.State()
		if got != (tools.WisprState{Capture: capture, Light: want, Engine: config.VoiceEngineGPTLive}) {
			t.Errorf("gate closed=%t: wispr_state = %+v, want capture %s and light %s", gate.isClosed(), got, capture, want)
		}
	}
	check("off") // open gate, no audio and the physical light off
	_ = device.SetRGB(255, 0, 0)
	check("red")
	gate.CloseMicrophone()
	capture = capturePaused
	check("red") // microphone close is still in progress
	_ = device.SetRGB(0, 0, 0)
	check("off")
	_ = device.SetRGB(200, 0, 0)
	check("other")
	device.readErr = errLightUnplugged
	check("unknown")
	state.hardware = &hardwareControl{}
	check("unavailable")
}
