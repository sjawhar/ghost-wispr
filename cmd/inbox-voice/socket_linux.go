package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

type socketListener struct {
	*net.UnixListener
	addr  *net.UnixAddr
	close func() error
}

func (l *socketListener) Addr() net.Addr { return l.addr }
func (l *socketListener) Close() error   { return l.close() }

// unsafeDirError is a directory on the socket's path that a user other than
// root and the voice's own can change. Such a user could move the voice's
// socket aside and listen at its path, and tailscale serve, which dials the
// path for each connection, would hand the owner's requests to that socket.
type unsafeDirError struct {
	dir, why string
	uid      int
}

func (e *unsafeDirError) Error() string {
	return fmt.Sprintf("%s %s, so another user could put their own socket in the voice's place: "+
		"put VOICE_SOCKET in a directory that only root and user %d can change, such as $XDG_RUNTIME_DIR", e.dir, e.why, e.uid)
}

// openTrustedDir opens dir, an absolute clean path, for reading, once it has
// found dir and every directory above it owned by root or by uid, writable
// by no one else (no group or other write bit, so no shared sticky directory
// such as /tmp), and none of them a symbolic link. It walks down from / with
// openat and O_NOFOLLOW, so the directory it opens is the one it checked.
func openTrustedDir(dir string, uid int) (*os.File, error) {
	at := "/"
	fd, err := unix.Open(at, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: at, Err: err}
	}
	defer func() { _ = unix.Close(fd) }()
	if err := checkTrustedDir(fd, at, uid); err != nil {
		return nil, err
	}
	for _, name := range strings.Split(strings.TrimPrefix(dir, "/"), "/") {
		if name == "" {
			continue // dir is /
		}
		at = filepath.Join(at, name)
		next, err := unix.Openat(fd, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, &os.PathError{Op: "open", Path: at, Err: err}
		}
		_ = unix.Close(fd)
		fd = next
		if err := checkTrustedDir(fd, at, uid); err != nil {
			return nil, err
		}
	}
	opened, err := unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: dir, Err: err}
	}
	return os.NewFile(uintptr(opened), dir), nil
}

// checkTrustedDir refuses fd, the directory at path, unless it is a
// directory that root or uid owns and that no one else may write.
func checkTrustedDir(fd int, path string, uid int) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	switch {
	case st.Mode&unix.S_IFMT == unix.S_IFLNK:
		return &unsafeDirError{dir: path, why: "is a symbolic link", uid: uid}
	case st.Mode&unix.S_IFMT != unix.S_IFDIR:
		return &unsafeDirError{dir: path, why: "is not a directory", uid: uid}
	case (st.Uid != 0 && st.Uid != uint32(uid)) || st.Mode&0o022 != 0:
		return &unsafeDirError{dir: path, uid: uid,
			why: fmt.Sprintf("can be changed by a user other than root and user %d (owner %d, mode %#o)", uid, st.Uid, st.Mode&0o7777)}
	}
	return nil
}

func listenPrivateSocket(path string) (net.Listener, error) {
	dir, name := filepath.Split(path)
	if !filepath.IsAbs(path) || path != filepath.Clean(path) || name == "" || strings.IndexByte(path, 0) >= 0 || len(path) >= len(unix.RawSockaddrUnix{}.Path) {
		return nil, errors.New("the socket needs an absolute, clean Unix socket pathname")
	}
	parent, err := openTrustedDir(filepath.Clean(dir), os.Geteuid())
	if err != nil {
		return nil, err
	}
	keepParent := false
	defer func() {
		if !keepParent {
			_ = parent.Close()
		}
	}()
	// Serialize startups and shutdowns in this directory. The open directory
	// also keeps cleanup tied to it if a parent path is renamed or replaced.
	if err := unix.Flock(int(parent.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, fmt.Errorf("lock socket directory: %w", err)
	}
	defer func() { _ = unix.Flock(int(parent.Fd()), unix.LOCK_UN) }()

	pinnedPath := filepath.Join(procFD(parent), name)
	if err := removeStaleSocket(pinnedPath); err != nil {
		return nil, err
	}
	// Prepare the listening inode inside a private directory. Publish it
	// atomically without overwriting anything created at the configured path.
	stage, err := os.MkdirTemp(procFD(parent), ".inbox-voice-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Rmdir(stage) }()
	stagedPath := filepath.Join(stage, "socket")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: stagedPath, Net: "unix"})
	if err != nil {
		return nil, err
	}
	ln.SetUnlinkOnClose(false)
	defer func() {
		_ = unix.Unlink(stagedPath)
		if !keepParent {
			_ = ln.Close()
		}
	}()
	staged, info, err := openSocketInode(stagedPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = staged.Close() }()
	if err := os.Chmod(procFD(staged), 0o600); err != nil {
		return nil, err
	}
	if err := unix.Linkat(unix.AT_FDCWD, procFD(staged), int(parent.Fd()), name, unix.AT_SYMLINK_FOLLOW); err != nil {
		return nil, fmt.Errorf("publish socket: %w", err)
	}

	keepParent = true
	return &socketListener{UnixListener: ln, addr: &net.UnixAddr{Name: path, Net: "unix"}, close: sync.OnceValue(func() error {
		// Closing parent releases the lock. Always close the listener, even
		// if the pathname is already gone or cannot be removed.
		defer func() { _ = parent.Close() }()
		if err := unix.Flock(int(parent.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			// Close immediately when the directory is busy. The next start
			// can reclaim the entry once the lock is released.
			return errors.Join(fmt.Errorf("lock socket directory for cleanup: %w", err), ln.Close())
		}
		return errors.Join(unlinkSocket(pinnedPath, info), ln.Close())
	})}, nil
}

func procFD(f *os.File) string { return fmt.Sprintf("/proc/self/fd/%d", f.Fd()) }

func openSocketInode(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, unix.O_PATH|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && info.Mode().Type() != os.ModeSocket {
		err = errors.New("the path already exists and is not a socket")
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func removeStaleSocket(path string) error {
	f, info, err := openSocketInode(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	conn, err := net.DialTimeout("unix", procFD(f), 200*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		return errors.New("another process is listening on the socket")
	}
	if !errors.Is(err, unix.ECONNREFUSED) {
		return fmt.Errorf("could not verify that the socket is stale: %w", err)
	}
	return unlinkSocket(path, info)
}

func unlinkSocket(path string, want os.FileInfo) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !os.SameFile(info, want) {
		return nil
	}
	if err := unix.Unlink(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove socket: %w", err)
	}
	return nil
}
