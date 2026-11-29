//go:build !callfault

package main

import (
	"io"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/call"
	"github.com/sjawhar/ghost-wispr/internal/config"
)

// piBuild is the build the Pi names in its hello and in GET /api/status's
// call.build. The release build runs no fault; the callfault build
// (fault_callfault.go) is the one a member runs for a live check.
const piBuild = call.BuildRelease

// takeFaultFlags takes the fault flags off args, the process's arguments.
// The release build has none: it gives args back whole, so a --fault goes on
// to the subcommands, which refuse it.
func takeFaultFlags(args []string, _ io.Writer, _ func(code int)) []string { return args }

// piTable is the authorization table the release build serves: the
// config's.
func piTable(t config.Auth) config.Auth { return t }

// faultCallInput is the call input a live call opens: in the release build,
// as the call state makes it, with its drift control.
func faultCallInput(c audio.CallInputConfig) audio.CallInputConfig { return c }
