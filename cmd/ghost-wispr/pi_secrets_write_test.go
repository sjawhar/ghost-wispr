package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// recordingFileSystem is a privateFileSystem that writes nothing and records
// each call, in order, so a test can hold the order of the writes and syncs.
// A call whose kind is a key of fail ("chmod", "write", "sync file", "close",
// "rename", "remove" or "sync directory") returns that error.
type recordingFileSystem struct {
	calls []string
	fail  map[string]error
}

type recordingFile struct {
	fs   *recordingFileSystem
	name string
}

// record notes the call and returns the error fail gives its kind.
func (fs *recordingFileSystem) record(kind, call string) error {
	fs.calls = append(fs.calls, call)
	return fs.fail[kind]
}

func (fs *recordingFileSystem) CreateTemp(dir, pattern string) (privateFile, error) {
	name := filepath.Join(dir, pattern+"1")
	fs.calls = append(fs.calls, "create "+name)
	return &recordingFile{fs: fs, name: name}, nil
}

func (fs *recordingFileSystem) Rename(oldPath, newPath string) error {
	return fs.record("rename", "rename "+oldPath+" "+newPath)
}

func (fs *recordingFileSystem) Remove(path string) error {
	return fs.record("remove", "remove "+path)
}

func (fs *recordingFileSystem) SyncDir(dir string) error {
	return fs.record("sync directory", "sync directory "+dir)
}

func (f *recordingFile) Name() string { return f.name }

func (f *recordingFile) Chmod(mode os.FileMode) error {
	return f.fs.record("chmod", fmt.Sprintf("chmod %#o", mode))
}

func (f *recordingFile) Write(p []byte) (int, error) {
	if err := f.fs.record("write", fmt.Sprintf("write %q", p)); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (f *recordingFile) Sync() error {
	return f.fs.record("sync file", "sync file")
}

func (f *recordingFile) Close() error {
	return f.fs.record("close", "close")
}

// TestWritePrivateFileSyncsTheFileBeforeTheRenameAndTheDirectoryAfter holds
// the order that keeps secrets.env and device.crt whole across a power cut:
// the contents reach the disk before the rename makes them the target, and the
// rename reaches the disk before the write counts as done. Without the file's
// sync the target can be empty after a power cut; without the directory's, it
// can be the old file.
func TestWritePrivateFileSyncsTheFileBeforeTheRenameAndTheDirectoryAfter(t *testing.T) {
	fs := &recordingFileSystem{}
	dir := filepath.Join("out", "dir")
	if err := writePrivateFileWith(fs, dir, "secrets.env", []byte("SAFE=value\n")); err != nil {
		t.Fatal(err)
	}
	temporary := filepath.Join(dir, ".secrets.env-1")
	want := []string{
		"create " + temporary,
		"chmod 0600",
		`write "SAFE=value\n"`,
		"sync file",
		"close",
		"rename " + temporary + " " + filepath.Join(dir, "secrets.env"),
		"sync directory " + dir,
	}
	if !slices.Equal(fs.calls, want) {
		t.Errorf("calls:\n  %s\nwant:\n  %s", strings.Join(fs.calls, "\n  "), strings.Join(want, "\n  "))
	}
}

// TestWritePrivateFileRenamesNothingWhenTheSyncFails holds that contents that
// may not be on the disk never replace the target: a failed sync removes the
// temporary file, returns the error, and renames nothing.
func TestWritePrivateFileRenamesNothingWhenTheSyncFails(t *testing.T) {
	syncError := errors.New("sync failed")
	fs := &recordingFileSystem{fail: map[string]error{"sync file": syncError}}
	err := writePrivateFileWith(fs, "out", "device.crt", []byte("certificate"))
	if !errors.Is(err, syncError) {
		t.Fatalf("error = %v, want the sync's", err)
	}
	for _, call := range fs.calls {
		if strings.HasPrefix(call, "rename ") || strings.HasPrefix(call, "sync directory ") {
			t.Errorf("a failed sync went on to %q; calls: %q", call, fs.calls)
		}
	}
	if last := fs.calls[len(fs.calls)-1]; last != "remove "+filepath.Join("out", ".device.crt-1") {
		t.Errorf("last call = %q, want the temporary file removed; calls: %q", last, fs.calls)
	}
}

// TestWritePrivateFileReturnsEachCleanupErrorWithTheFailure holds that a
// failed write whose cleanup fails too returns both errors. A close that fails
// can mean the file system lost what it was given, and a removal that fails
// leaves the temporary file, which holds a secret or a certificate, beside the
// target: a caller that sees only the first error knows neither. Each case
// still makes every cleanup call: the file is closed once, and the temporary
// file's removal comes last.
func TestWritePrivateFileReturnsEachCleanupErrorWithTheFailure(t *testing.T) {
	temporary := filepath.Join("out", ".device.crt-1")
	for _, tc := range []struct{ failure, cleanup string }{
		{failure: "chmod", cleanup: "close"},
		{failure: "write", cleanup: "close"},
		{failure: "sync file", cleanup: "close"},
		{failure: "sync file", cleanup: "remove"},
		{failure: "close", cleanup: "remove"},
		{failure: "rename", cleanup: "remove"},
	} {
		t.Run(tc.failure+", then "+tc.cleanup, func(t *testing.T) {
			failure := errors.New(tc.failure + " failed")
			cleanup := errors.New(tc.cleanup + " failed")
			fs := &recordingFileSystem{fail: map[string]error{tc.failure: failure, tc.cleanup: cleanup}}
			err := writePrivateFileWith(fs, "out", "device.crt", []byte("certificate"))
			if !errors.Is(err, failure) || !errors.Is(err, cleanup) {
				t.Errorf("error = %v, want both %q and %q", err, failure, cleanup)
			}
			closes := 0
			for _, call := range fs.calls {
				if call == "close" {
					closes++
				}
			}
			if closes != 1 {
				t.Errorf("the file was closed %d times, want once; calls: %q", closes, fs.calls)
			}
			if last := fs.calls[len(fs.calls)-1]; last != "remove "+temporary {
				t.Errorf("last call = %q, want the temporary file removed; calls: %q", last, fs.calls)
			}
		})
	}
}

// TestWritePrivateFileOnTheDiskReplacesTheTargetWholeAndPrivate runs the
// operating system's file system: the target is replaced by the new contents,
// with mode 0600, and no temporary file is left beside it.
func TestWritePrivateFileOnTheDiskReplacesTheTargetWholeAndPrivate(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "secrets.env")
	if err := os.WriteFile(target, []byte("OLD=value\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFile(dir, "secrets.env", []byte("NEW=value\n")); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "NEW=value\n" {
		t.Errorf("secrets.env = %q (%v), want NEW=value", got, err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("secrets.env mode = %#o, want 0600", mode)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "secrets.env" {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Errorf("directory holds %q, want only secrets.env", names)
	}
}

// countingDirectory wraps the real directory that osPrivateFileSystem's
// SyncDir opens. It records each call and passes it to the real *os.File, then
// returns syncError or closeError, when set, in place of the real call's nil.
// At the sync it records what the target holds, so a test sees whether the
// rename came first.
type countingDirectory struct {
	file                  *os.File
	target                string
	calls                 *[]string
	syncError, closeError error
}

func (d *countingDirectory) Sync() error {
	held, err := os.ReadFile(d.target)
	if err != nil {
		held = []byte("unreadable: " + err.Error())
	}
	*d.calls = append(*d.calls, fmt.Sprintf("sync %s, %s holds %q", d.file.Name(), filepath.Base(d.target), held))
	if err := d.file.Sync(); err != nil {
		return err
	}
	return d.syncError
}

func (d *countingDirectory) Close() error {
	*d.calls = append(*d.calls, "close "+d.file.Name())
	if err := d.file.Close(); err != nil {
		return err
	}
	return d.closeError
}

// countingFileSystem is the operating system's file system, whose SyncDir
// opens the real directory wrapped in a countingDirectory.
func countingFileSystem(target string, calls *[]string, syncError, closeError error) osPrivateFileSystem {
	return osPrivateFileSystem{openDirectory: func(name string) (syncedDirectory, error) {
		file, err := os.Open(name)
		if err != nil {
			return nil, err
		}
		return &countingDirectory{file: file, target: target, calls: calls, syncError: syncError, closeError: closeError}, nil
	}}
}

// TestOSPrivateFileSystemSyncsTheDirectoryAfterTheRename runs writePrivateFile's
// steps on the operating system's file system, with the directory that SyncDir
// opens wrapped to record its calls: SyncDir syncs the real directory once,
// after the rename put the new contents in place, and then closes it. The
// tests above record SyncDir's call through a privateFileSystem of their own,
// so a SyncDir that only closed the directory passed them; it fails this one.
func TestOSPrivateFileSystemSyncsTheDirectoryAfterTheRename(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "device.crt")
	if err := os.WriteFile(target, []byte("old certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls []string
	if err := writePrivateFileWith(countingFileSystem(target, &calls, nil, nil), dir, "device.crt", []byte("new certificate")); err != nil {
		t.Fatal(err)
	}
	want := []string{fmt.Sprintf("sync %s, device.crt holds %q", dir, "new certificate"), "close " + dir}
	if !slices.Equal(calls, want) {
		t.Errorf("directory calls:\n  %s\nwant:\n  %s", strings.Join(calls, "\n  "), strings.Join(want, "\n  "))
	}
}

// TestOSPrivateFileSystemReturnsTheDirectorySyncAndCloseErrors holds that the
// write returns a failed sync of the directory, a failed close of it, or both,
// with the new file in place and whole: only whether its rename survives a
// power cut is unknown. The directory is closed after a failed sync too, so no
// descriptor stays open. A directory that cannot be opened, through the
// binary's own openDirectory, returns that error.
func TestOSPrivateFileSystemReturnsTheDirectorySyncAndCloseErrors(t *testing.T) {
	syncError := errors.New("directory sync failed")
	closeError := errors.New("directory close failed")
	for _, tc := range []struct {
		name                  string
		syncError, closeError error
	}{
		{name: "sync fails", syncError: syncError},
		{name: "close fails", closeError: closeError},
		{name: "both fail", syncError: syncError, closeError: closeError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "secrets.env")
			var calls []string
			err := writePrivateFileWith(countingFileSystem(target, &calls, tc.syncError, tc.closeError), dir, "secrets.env", []byte("NEW=value\n"))
			if err == nil {
				t.Fatal("the write returned no error")
			}
			for _, want := range []error{tc.syncError, tc.closeError} {
				if want != nil && !errors.Is(err, want) {
					t.Errorf("error = %v, want %q in it", err, want)
				}
			}
			if len(calls) != 2 || !strings.HasPrefix(calls[0], "sync ") || calls[1] != "close "+dir {
				t.Errorf("directory calls = %q, want its sync, then its close", calls)
			}
			if got, err := os.ReadFile(target); err != nil || string(got) != "NEW=value\n" {
				t.Errorf("secrets.env = %q (%v), want the new contents in place", got, err)
			}
		})
	}
	t.Run("open fails", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing")
		err := osPrivateFileSystem{openDirectory: openDirectory}.SyncDir(missing)
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("error = %v, want the open's: the directory does not exist", err)
		}
	})
}
