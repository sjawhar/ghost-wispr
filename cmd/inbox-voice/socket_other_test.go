//go:build !linux

package main

import "testing"

// trustedSocketDir skips the test: the voice listens only on Linux
// (listenPrivateSocket).
func trustedSocketDir(t *testing.T) string {
	t.Helper()
	t.Skip("the voice's Unix socket needs Linux")
	return ""
}
