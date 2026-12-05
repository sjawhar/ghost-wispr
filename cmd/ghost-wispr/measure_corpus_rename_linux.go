//go:build linux

package main

import "golang.org/x/sys/unix"

// renameNoReplace renames from to to, and fails with EEXIST, changing nothing, when to exists:
// renameat2 with RENAME_NOREPLACE, where rename(2) would replace an empty directory.
func renameNoReplace(from, to string) error {
	return unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
}
