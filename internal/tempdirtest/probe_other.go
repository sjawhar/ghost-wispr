//go:build !linux

package tempdirtest

import (
	"errors"
	"io/fs"
)

// probeMemoryFS reads no file system off Linux: the tests keep their
// temporary directories where the system has them.
func probeMemoryFS(string) (memoryFS, error) {
	return memoryFS{}, errors.New("no memory file system probe off Linux")
}

func ownedByMe(fs.FileInfo) bool { return false }
