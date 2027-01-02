package main

import (
	"flag"
	"fmt"
	"io"
)

const measureUsage = `usage: ghost-wispr measure wake [flags]
       ghost-wispr measure labels -audio FILE -vendors deepgram [-labels FILE]
       ghost-wispr measure cut-phrases -audio FILE -out DIR -expect N [-min-gap 1s] [-margin 250ms]
       ` + timelineUsageLine + `
       ` + corpusUsageLines + `
       ` + alignUsageLine + `
       ` + stagedMeetingUsageLine

func runMeasureCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) > 1 {
		switch args[1] {
		case "labels":
			return runMeasureLabels(args[2:], stdout, stderr)
		case "corpus":
			return runMeasureCorpus(args[2:], stdout, stderr)
		case "gptlive-timeline":
			return runMeasureGPTLiveTimeline(args[2:], stdout, stderr)
		case "align":
			return runMeasureAlign(args[2:], stdout, stderr)
		case "staged-meeting":
			return runMeasureStagedMeeting(args[2:], stdout, stderr)
		}
	}
	if len(args) > 1 && args[1] == "cut-phrases" {
		return runMeasureCutPhrases(args[2:], stdout, stderr)
	}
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

// measureWakeMode is the -mode Go's flag parser would read from args, by the
// listener's and the transcript measurement's own flag definitions, so a
// flag value, a boolean flag, "--" and the first positional argument end the
// scan where each parser's own Parse ends it. It reads only the mode: each
// parser still reports its own errors.
func measureWakeMode(args []string) string {
	router := flag.NewFlagSet("measure wake", flag.ContinueOnError)
	router.SetOutput(io.Discard)
	for _, defined := range []*flag.FlagSet{
		measureWakeFlags(&options{}, io.Discard),
		transcriptFlags(&transcriptOptions{}, io.Discard),
	} {
		defined.VisitAll(func(f *flag.Flag) {
			if router.Lookup(f.Name) == nil {
				router.Var(f.Value, f.Name, f.Usage)
			}
		})
	}
	_ = router.Parse(args)
	return router.Lookup("mode").Value.String()
}
