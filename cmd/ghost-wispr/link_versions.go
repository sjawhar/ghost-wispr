package main

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/sjawhar/ghost-wispr/internal/call"
)

// runLinkVersionsCommand is ghost-wispr link-versions: it prints the link
// versions this build accepts (call.Accepted) as one JSON array and exits 0.
// The release step (deploy/pi/build-deploy-tarball.sh) writes that array
// into the release's manifest.json, and the nightly update holds a release
// that shares no version with the call pool's bridge. An argument is a
// usage error, exit 2.
func runLinkVersionsCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		_, _ = fmt.Fprintln(stderr, "link-versions: expected no arguments")
		return 2
	}
	data, err := json.Marshal(call.Accepted)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "link-versions:", err)
		return 1
	}
	if _, err := fmt.Fprintf(stdout, "%s\n", data); err != nil {
		return 1
	}
	return 0
}
