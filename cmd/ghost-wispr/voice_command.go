package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

// runVoiceCommand is ghost-wispr voice: its one subcommand is replay
// (runVoiceReplay), which an interrupt stops with its report. Any other
// arguments exit 2 with the replay's usage.
func runVoiceCommand(args []string, configPath string, stdout, stderr io.Writer) int {
	if len(args) < 2 || args[1] != "replay" {
		_, _ = fmt.Fprintf(stderr, "voice: the subcommand is replay\n%s\n", voiceReplayUsage)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runVoiceReplay(ctx, args[2:], configPath, nil, stdout, stderr)
}
