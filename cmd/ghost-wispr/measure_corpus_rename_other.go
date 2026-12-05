//go:build !linux && !darwin

package main

import (
	"errors"
	"fmt"
)

// renameNoReplace refuses: this system has no rename that fails, rather than replace, when to
// exists, so the corpus builder cannot put its corpus in place without the risk of replacing a
// directory that appeared there. Build the corpus on Linux or macOS.
func renameNoReplace(from, to string) error {
	return fmt.Errorf("rename %s to %s without replacing a directory there: %w", from, to, errors.ErrUnsupported)
}
