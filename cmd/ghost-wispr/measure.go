package main

import (
	"fmt"
	"io"
	"strings"
)

const measureUsage = "usage: ghost-wispr measure <wake|labels> [flags]"

// runMeasureCommand dispatches measurements that run from the released binary.
// Every subcommand owns its status guard before it reads or sends room audio.
func runMeasureCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) < 2 {
		_, _ = fmt.Fprintln(stderr, measureUsage)
		return 2
	}
	switch args[1] {
	case "wake":
		if measureWakeMode(args[2:]) == "transcript" {
			return runMeasureTranscript(args[2:], stdout, stderr)
		}
		return runMeasureWake(args[2:], stdout, stderr, newDetector)
	case "labels":
		return runMeasureLabels(args[2:], stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "measure: unknown measurement %q\n%s\n", args[1], measureUsage)
		return 2
	}
}

func measureWakeMode(args []string) string {
	for i, arg := range args {
		if arg == "-mode" && i+1 < len(args) {
			return args[i+1]
		}
		if value, found := strings.CutPrefix(arg, "-mode="); found {
			return value
		}
	}
	return "listener"
}
