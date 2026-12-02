package main

import (
	"fmt"
	"io"
)

const measureUsage = "usage: ghost-wispr measure wake [flags]"

func runMeasureCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) < 2 || args[1] != "wake" {
		_, _ = fmt.Fprintln(stderr, measureUsage)
		return 2
	}
	return runMeasureWake(args[2:], stdout, stderr, newDetector)
}
