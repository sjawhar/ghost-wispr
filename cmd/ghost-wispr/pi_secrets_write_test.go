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
type recordingFileSystem struct {
	calls     []string
	syncError error
}

type recordingFile struct {
	fs   *recordingFileSystem
	name string
}

func (fs *recordingFileSystem) CreateTemp(dir, pattern string) (privateFile, error) {
	name := filepath.Join(dir, pattern+"1")
	fs.calls = append(fs.calls, "create "+name)
	return &recordingFile{fs: fs, name: name}, nil
}

func (fs *recordingFileSystem) Rename(oldPath, newPath string) error {
	fs.calls = append(fs.calls, "rename "+oldPath+" "+newPath)
	return nil
}

func (fs *recordingFileSystem) Remove(path string) error {
	fs.calls = append(fs.calls, "remove "+path)
	return nil
}

func (fs *recordingFileSystem) SyncDir(dir string) error {
	fs.calls = append(fs.calls, "sync directory "+dir)
	return nil
}

func (f *recordingFile) Name() string { return f.name }

func (f *recordingFile) Chmod(mode os.FileMode) error {
	f.fs.calls = append(f.fs.calls, fmt.Sprintf("chmod %#o", mode))
	return nil
}

func (f *recordingFile) Write(p []byte) (int, error) {
	f.fs.calls = append(f.fs.calls, fmt.Sprintf("write %q", p))
	return len(p), nil
}

func (f *recordingFile) Sync() error {
	f.fs.calls = append(f.fs.calls, "sync file")
	return f.fs.syncError
}

func (f *recordingFile) Close() error {
	f.fs.calls = append(f.fs.calls, "close")
	return nil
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
	fs := &recordingFileSystem{syncError: syncError}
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
