// Command check-key is ghost-wispr pi-secrets check-key alone, with the
// arguments after check-key, for deploy/pi/provision_run_test.sh: its fake
// release binary runs this for pi-secrets check-key, so provision.sh's key
// cases run the release binary's own check, pikey.RunCheckKey, without the
// recorder's C libraries, which the test's runner does not have.
package main

import (
	"os"

	"github.com/sjawhar/ghost-wispr/internal/pikey"
)

func main() {
	os.Exit(pikey.RunCheckKey(os.Args[1:], os.Stdout))
}
