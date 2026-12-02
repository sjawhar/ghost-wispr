// Package ghostwispr is what the binary carries of the repository's root:
// the README, whose "Meeting voice" section is the meeting voice's own help
// (the Concierge's wispr_help tool).
package ghostwispr

import _ "embed"

// README is the repository's README.md.
//
//go:embed README.md
var README string
