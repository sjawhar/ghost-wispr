//go:build unix

package cipherclient

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func lockSignInFile(file *os.File) error {
	return unix.Flock(int(file.Fd()), unix.LOCK_EX)
}

func signInFileID(_ *os.File, info os.FileInfo) (string, error) {
	stat := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino), nil
}
