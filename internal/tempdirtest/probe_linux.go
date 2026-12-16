//go:build linux

package tempdirtest

import (
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// probeMemoryFS reads the file system of path: whether it is tmpfs, lets a
// program run from it, and how much it has free.
func probeMemoryFS(path string) (memoryFS, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return memoryFS{}, err
	}
	return memoryFS{
		tmpfs: st.Type == unix.TMPFS_MAGIC,
		exec:  st.Flags&unix.ST_NOEXEC == 0,
		free:  st.Bavail * uint64(st.Bsize),
	}, nil
}

// ownedByMe reports whether this process's user owns the file info describes.
func ownedByMe(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}
