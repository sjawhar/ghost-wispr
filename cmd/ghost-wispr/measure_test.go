package main

import (
	"io"
	"testing"
)

func TestMeasureWakeRoutesMode(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "listener default", args: []string{"measure", "wake"}, want: "listener"},
		{name: "listener explicit", args: []string{"measure", "wake", "-mode", "listener"}, want: "listener"},
		{name: "transcript separate flag", args: []string{"measure", "wake", "-mode", "transcript"}, want: "transcript"},
		{name: "transcript single dash equals flag", args: []string{"measure", "wake", "-mode=transcript"}, want: "transcript"},
		{name: "transcript double dash equals flag", args: []string{"measure", "wake", "--mode=transcript"}, want: "transcript"},
		{name: "last mode flag wins", args: []string{"measure", "wake", "-mode=listener", "-mode=transcript"}, want: "transcript"},
		{name: "mode after terminator is positional", args: []string{"measure", "wake", "-mode=transcript", "-audio", "corpus", "-calls", "calls.json", "--", "-mode=listener"}, want: "transcript"},
		{name: "mode after positional is not parsed", args: []string{"measure", "wake", "-mode=transcript", "positional", "-mode=listener"}, want: "transcript"},
		{name: "flag value is not a mode", args: []string{"measure", "wake", "-mode=transcript", "-audio", "--mode=listener"}, want: "transcript"},
		{name: "boolean flag does not take next value", args: []string{"measure", "wake", "-each", "-mode=transcript"}, want: "transcript"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ""
			listener := func([]string, io.Writer, io.Writer) int {
				got = "listener"
				return 0
			}
			transcript := func([]string, io.Writer, io.Writer) int {
				got = "transcript"
				return 0
			}

			if code := runMeasureCommandFor(tc.args, io.Discard, io.Discard, listener, transcript); code != 0 {
				t.Fatalf("exit = %d, want 0", code)
			}
			if got != tc.want {
				t.Fatalf("route = %q, want %q", got, tc.want)
			}
		})
	}
}
