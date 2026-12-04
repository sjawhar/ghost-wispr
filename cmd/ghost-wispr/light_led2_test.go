package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/indicator"
)

type twoLEDCommandLight struct {
	commandLightFake
	second    [3]uint8
	secondErr error
}

func (l *twoLEDCommandLight) ReadLED2() (uint8, uint8, uint8, error) {
	return l.second[0], l.second[1], l.second[2], l.secondErr
}

func TestLightStateSelectsLED2(t *testing.T) {
	for _, tc := range []struct {
		name   string
		second [3]uint8
		want   string
		code   int
	}{
		{"green", [3]uint8{0, 255, 0}, "green\n", 0},
		{"off", [3]uint8{}, "off\n", 0},
		{"red", [3]uint8{255, 0, 0}, "red\n", 0},
		{"other", [3]uint8{1, 2, 3}, "other 1,2,3\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			light := &twoLEDCommandLight{commandLightFake: commandLightFake{colour: [3]uint8{255, 0, 0}}, second: tc.second}
			original := openBlink1Command
			openBlink1Command = func(string, string) (indicator.Light, error) { return light, nil }
			t.Cleanup(func() { openBlink1Command = original })
			var stdout, stderr bytes.Buffer
			code := runLightCommand([]string{"light-state", "--led", "2"}, &stdout, &stderr)
			if code != tc.code || stdout.String() != tc.want || !light.closed {
				t.Fatalf("light-state --led 2 = code %d stdout %q stderr %q closed %t; want %d %q", code, stdout.String(), stderr.String(), light.closed, tc.code, tc.want)
			}
		})
	}
}

func TestLightStateExplicitLED1StillReadsRecordingLight(t *testing.T) {
	light := &twoLEDCommandLight{commandLightFake: commandLightFake{colour: [3]uint8{255, 0, 0}}, second: [3]uint8{0, 255, 0}}
	original := openBlink1Command
	openBlink1Command = func(string, string) (indicator.Light, error) { return light, nil }
	t.Cleanup(func() { openBlink1Command = original })
	var stdout, stderr bytes.Buffer
	if code := runLightCommand([]string{"light-state", "--led", "1"}, &stdout, &stderr); code != 0 || stdout.String() != "red\n" {
		t.Fatalf("LED 1: code %d stdout %q stderr %q", code, stdout.String(), stderr.String())
	}
}

func TestLightStateLED2ReadErrorsAreUnknown(t *testing.T) {
	for _, failure := range []error{indicator.ErrBusy, indicator.ErrOtherReply, errors.New("device read failed")} {
		t.Run(failure.Error(), func(t *testing.T) {
			light := &twoLEDCommandLight{commandLightFake: commandLightFake{colour: [3]uint8{255, 0, 0}}, second: [3]uint8{0, 255, 0}, secondErr: failure}
			original := openBlink1Command
			openBlink1Command = func(string, string) (indicator.Light, error) { return light, nil }
			t.Cleanup(func() { openBlink1Command = original })
			var stdout, stderr bytes.Buffer
			if code := runLightCommand([]string{"light-state", "--led", "2"}, &stdout, &stderr); code != 1 || stdout.String() != "unknown\n" || !strings.Contains(stderr.String(), failure.Error()) {
				t.Fatalf("LED 2 failure: code %d stdout %q stderr %q", code, stdout.String(), stderr.String())
			}
		})
	}
}

func TestLightStateLED2OpenFailureIsUnknown(t *testing.T) {
	original := openBlink1Command
	openBlink1Command = func(string, string) (indicator.Light, error) { return nil, indicator.ErrNoBlink1 }
	t.Cleanup(func() { openBlink1Command = original })
	var stdout, stderr bytes.Buffer
	if code := runLightCommand([]string{"light-state", "--led", "2"}, &stdout, &stderr); code != 1 || stdout.String() != "unknown\n" || !strings.Contains(stderr.String(), indicator.ErrNoBlink1.Error()) {
		t.Fatalf("LED 2 open failure: code %d stdout %q stderr %q", code, stdout.String(), stderr.String())
	}
}

func TestLightStateRejectsInvalidLEDWithoutOpening(t *testing.T) {
	original := openBlink1Command
	opened := false
	openBlink1Command = func(string, string) (indicator.Light, error) { opened = true; return nil, indicator.ErrNoBlink1 }
	t.Cleanup(func() { openBlink1Command = original })
	for _, args := range [][]string{{"light-state", "--led", "0"}, {"light-state", "--led", "3"}, {"light-state", "--led", "abc"}, {"light-state", "--led"}} {
		var stdout, stderr bytes.Buffer
		if code := runLightCommand(args, &stdout, &stderr); code != 2 || stdout.Len() != 0 || opened {
			t.Fatalf("%v: code %d stdout %q stderr %q opened %t", args, code, stdout.String(), stderr.String(), opened)
		}
	}
}

func TestLightStateLED2WithoutReaderIsUnknown(t *testing.T) {
	original := openBlink1Command
	openBlink1Command = func(string, string) (indicator.Light, error) {
		return &commandLightFake{colour: [3]uint8{255, 0, 0}}, nil
	}
	t.Cleanup(func() { openBlink1Command = original })
	var stdout, stderr bytes.Buffer
	if code := runLightCommand([]string{"light-state", "--led", "2"}, &stdout, &stderr); code != 1 || stdout.String() != "unknown\n" {
		t.Fatalf("unsupported read: code %d stdout %q stderr %q", code, stdout.String(), stderr.String())
	}
}
