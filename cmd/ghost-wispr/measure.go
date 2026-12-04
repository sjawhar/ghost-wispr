package main

import (
	"fmt"
	"io"
	"strings"
)

const measureUsage = "usage: ghost-wispr measure wake [flags]"

func runMeasureCommand(args []string, stdout, stderr io.Writer) int {
	return runMeasureCommandFor(args, stdout, stderr,
		func(args []string, stdout, stderr io.Writer) int {
			return runMeasureWake(args, stdout, stderr, newDetector)
		},
		runMeasureTranscript,
	)
}

func runMeasureCommandFor(args []string, stdout, stderr io.Writer, listener, transcript func([]string, io.Writer, io.Writer) int) int {
	if len(args) < 2 || args[1] != "wake" {
		_, _ = fmt.Fprintln(stderr, measureUsage)
		return 2
	}
	if measureWakeMode(args[2:]) == "transcript" {
		return transcript(args[2:], stdout, stderr)
	}
	return listener(args[2:], stdout, stderr)
}

func measureWakeMode(args []string) string {
	mode := "listener"
	for i, arg := range args {
		switch {
		case arg == "-mode" || arg == "--mode":
			if i+1 < len(args) {
				mode = args[i+1]
			}
		case strings.HasPrefix(arg, "-mode="):
			mode = strings.TrimPrefix(arg, "-mode=")
		case strings.HasPrefix(arg, "--mode="):
			mode = strings.TrimPrefix(arg, "--mode=")
		}
	}
	return mode
}
