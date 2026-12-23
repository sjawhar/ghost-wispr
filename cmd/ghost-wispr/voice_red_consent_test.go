package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

func TestVoiceRedRequiresConfirmedUninterruptedRecordingLight(t *testing.T) {
	gate := newCaptureGate(nil, nil, nil)
	mic := &openMicFake{}
	mic.open.Store(true)
	device := &reconnectLightFake{}
	hardware := &hardwareControl{light: &reconnectingLight{light: device, warnings: newWarningsRegistry()}}
	wireLightConsent(gate, hardware, newWarningsRegistry(), nil)
	if (&hardwareControl{}).voiceRed(gate, mic) {
		t.Fatal("missing light permitted an answer sound")
	}
	if hardware.voiceRed(gate, mic) {
		t.Fatal("unconfirmed light permitted an answer sound")
	}
	if err := hardware.EnsureRed(); err != nil {
		t.Fatalf("control: confirm red: %v", err)
	}
	hardware.ReleaseRedHold()
	gate.redMark.Store(hardware.lightRedMark())
	if !hardware.voiceRed(gate, mic) {
		t.Fatal("control: confirmed red recording light refused the answer sound")
	}
	device.mu.Lock()
	device.readErr = errors.New("light unplugged")
	device.mu.Unlock()
	hardware.checkLight()
	if hardware.voiceRed(gate, mic) {
		t.Fatal("failed readback permitted an answer sound")
	}
}

// The answer guard runs under the loop lock, so it must not wait for a device
// command: a pause must be able to take that lock while a light read stalls.
func TestVoiceRedDoesNotReadTheLight(t *testing.T) {
	gate := newCaptureGate(nil, nil, nil)
	mic := &openMicFake{}
	mic.open.Store(true)
	device := &reconnectLightFake{}
	hardware := &hardwareControl{light: &reconnectingLight{light: device, warnings: newWarningsRegistry()}}
	wireLightConsent(gate, hardware, newWarningsRegistry(), nil)
	if err := hardware.EnsureRed(); err != nil {
		t.Fatal(err)
	}
	hardware.ReleaseRedHold()
	gate.redMark.Store(hardware.lightRedMark())
	device.mu.Lock()
	done := make(chan bool, 1)
	go func() { done <- hardware.voiceRed(gate, mic) }()
	select {
	case red := <-done:
		device.mu.Unlock()
		if !red {
			t.Fatal("confirmed red was refused")
		}
	case <-time.After(time.Second):
		device.mu.Unlock()
		t.Fatal("answer guard blocked on a physical light read")
	}
}

func TestVoiceRedRefusesNonRedReadback(t *testing.T) {
	gate := newCaptureGate(nil, nil, nil)
	mic := &openMicFake{}
	mic.open.Store(true)
	device := &reconnectLightFake{}
	hardware := &hardwareControl{light: &reconnectingLight{light: device, warnings: newWarningsRegistry()}}
	wireLightConsent(gate, hardware, newWarningsRegistry(), nil)
	if err := hardware.EnsureRed(); err != nil {
		t.Fatal(err)
	}
	hardware.ReleaseRedHold()
	gate.redMark.Store(hardware.lightRedMark())
	if !hardware.voiceRed(gate, mic) {
		t.Fatal("control: red not accepted")
	}
	if err := hardware.light.SetRGB(0, 0, 0); err != nil {
		t.Fatal(err)
	}
	if hardware.voiceRed(gate, mic) {
		t.Fatal("off light was accepted as red")
	}
}

func TestHeldAnswerSoundUsesConfirmedPhysicalLight(t *testing.T) {
	runParallel(t)
	for _, state := range []string{"missing", "unconfirmed", "read-error", "red"} {
		t.Run(state, func(t *testing.T) {
			gate := newCaptureGate(nil, nil, nil)
			mic := &openMicFake{}
			mic.open.Store(true)
			device := &reconnectLightFake{}
			hardware := &hardwareControl{light: &reconnectingLight{light: device, warnings: newWarningsRegistry()}}
			wireLightConsent(gate, hardware, newWarningsRegistry(), nil)
			if state == "missing" {
				hardware.light = nil
			} else if state != "unconfirmed" {
				if err := hardware.EnsureRed(); err != nil {
					t.Fatal(err)
				}
				hardware.ReleaseRedHold()
				gate.redMark.Store(hardware.lightRedMark())
				if state == "read-error" {
					device.mu.Lock()
					device.readErr = errors.New("light unplugged")
					device.mu.Unlock()
					hardware.checkLight()
				}
			}
			store := conciergeStore(t)
			if err := store.CreateSession("meeting", time.Now()); err != nil {
				t.Fatal(err)
			}
			output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				return &pacedSilence{rate: 48000}, 48000, nil
			}})
			t.Cleanup(func() { _ = output.Close() })
			sounds := make(chan struct{}, 1)
			loop := voice.NewLoop(&voice.LoopConfig{
				Recorder: store, Session: func() string { return "meeting" }, Output: output,
				Red: func() bool { return hardware.voiceRed(gate, mic) },
				Timing: func(event, _ string, _ monoclock.Stamp, _ ...any) {
					if event == "answer_chime" {
						sounds <- struct{}{}
					}
				},
			})
			t.Cleanup(loop.Close)
			if err := loop.Deliver(context.Background(), &envoy.Message{EventID: "reply", SourceSession: "agent-7", Text: "Ready"}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-sounds:
				if state != "red" {
					t.Fatal("answer sound played without a confirmed recording light")
				}
			case <-time.After(time.Second):
				if state == "red" {
					t.Fatal("control: answer sound did not play under confirmed red")
				}
			}
			rows, err := store.VoiceItems("meeting")
			if err != nil || len(rows) != 1 || !rows[0].Held {
				t.Fatalf("result not held: %+v, %v", rows, err)
			}
		})
	}
}
