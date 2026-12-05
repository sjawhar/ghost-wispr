//go:build darwin

package main

import "golang.org/x/sys/unix"

// renameNoReplace renames from to to, and fails with EEXIST, changing nothing, when to exists:
// renameatx_np with RENAME_EXCL, where rename(2) would replace an empty directory.
func renameNoReplace(from, to string) error {
	return unix.RenameatxNp(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_EXCL)
}
