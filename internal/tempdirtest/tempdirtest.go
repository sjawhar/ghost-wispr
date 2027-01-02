// Package tempdirtest puts a test binary's temporary directories on a memory
// file system where the machine allows: a package's TestMain wraps its
// testing.M in InMemory, and a test of the package calls CheckTempDirs. The
// tests keep nothing, and on a busy disk their writes made a package pass go
// test's 10 minutes. GHOST_WISPR_TEST_TMP_ON_DISK=1 in the environment keeps
// them where t.TempDir puts them without this package (GOTMPDIR, else TMPDIR,
// else /tmp), and leaves the memory file system alone: on a machine where it
// counts against a container's memory limit, and many test binaries run at
// once, their directories there take that memory (onDiskSetting).
package tempdirtest

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// memoryTempRoot is the memory file system the tests' temporary directories
// go on when it is usable (chooseTempDir).
const memoryTempRoot = "/dev/shm"

// memoryTempFree is the least free space a memory file system needs to take
// the tests' temporary directories.
const memoryTempFree = 2 << 30

// memoryTempPrefix begins the name of the directory a test binary makes for
// its temporary directories on a memory file system.
const memoryTempPrefix = "ghost-wispr-test-"

// memoryTempStale is how old a directory a test binary made on a memory file
// system is, by its modification time, before another test binary removes
// it: one whose binary go test's timeout ended, which removes nothing, holds
// memory. A running binary's directory changes with each temporary directory
// a test makes in it.
const memoryTempStale = 6 * time.Hour

// onDiskSetting is the environment variable that, set to 1, keeps the tests'
// temporary directories in the directory t.TempDir already uses
// (testTempBase): chooseTempDir then neither probes the memory root nor
// removes or makes anything in it.
const onDiskSetting = "GHOST_WISPR_TEST_TMP_ON_DISK"

// memoryFS is what a probe of a directory's file system found.
type memoryFS struct {
	tmpfs bool   // a memory file system
	exec  bool   // a program may run from it (the tests run scripts they write)
	free  uint64 // bytes free
}

// tempDirChoice is where InMemory put the tests' temporary directories
// (chooseTempDir).
type tempDirChoice struct {
	dir    string // the directory t.TempDir makes its directories in
	memory bool   // dir is on a memory file system
	why    string // why dir is on disk, when it is
}

// chosen is InMemory's choice, which CheckTempDirs checks.
var chosen tempDirChoice

// Runner is what a TestMain runs: a testing.M, or a wrapper of one, such as
// InMemory's.
type Runner interface{ Run() int }

// InMemory is m with its tests' temporary directories on a memory file system
// where it is usable (chooseTempDir): its Run chooses where they go, runs m,
// and removes the directory it made for them once they end.
func InMemory(m Runner) Runner { return inMemory{m} }

type inMemory struct{ m Runner }

func (r inMemory) Run() int {
	choice, remove := chooseTempDir(memoryTempRoot, probeMemoryFS, os.Getenv, os.Setenv, time.Now())
	chosen = choice
	defer remove()
	return r.m.Run()
}

// CheckTempDirs fails t if a temporary directory it makes is not where
// InMemory put the tests' (chooseTempDir), or not on a memory file system
// when InMemory put them on one, as when the package's TestMain does not use
// InMemory. It logs where they are, and, where InMemory kept them on disk, as
// on a memory file system it could not use, why.
func CheckTempDirs(t testing.TB) {
	t.Helper()
	if err := checkTempDir(chosen, t.TempDir(), probeMemoryFS); err != nil {
		t.Fatal(err)
	}
	if chosen.memory {
		t.Logf("the tests' temporary directories are in memory, in %s", chosen.dir)
	} else {
		t.Logf("the tests keep their temporary directories on disk, in %s: %s", chosen.dir, chosen.why)
	}
}

// testTempBase is the directory t.TempDir makes its directories in, as
// getenv has the environment: GOTMPDIR when it is set (testing.TempDir),
// else os.TempDir (TMPDIR, else /tmp).
func testTempBase(getenv func(string) string) string {
	if dir := getenv("GOTMPDIR"); dir != "" {
		return dir
	}
	if dir := getenv("TMPDIR"); dir != "" {
		return dir
	}
	return "/tmp"
}

// chooseTempDir puts the tests' temporary directories on a memory file system:
// the tests keep nothing, and on a busy disk their writes made a package pass
// go test's 10 minutes (cmd/ghost-wispr took 190 s with its temporary
// directories on tmpfs against over 600 s on the disk, on 4 CPUs beside a 2
// GB write after another, 2026-12-15). When the directory t.TempDir uses
// (testTempBase) is on one already, as in a test's child process
// (cmd/ghost-wispr's runInOwnProcess), it keeps it. Else, when root is usable
// (a memory file system on which a program may run, with memoryTempFree
// free, in which it can make a directory), it makes a directory of its own
// there and points both TMPDIR and GOTMPDIR at it, so t.TempDir and the
// test's child processes use it; else the tests keep the directory they had,
// and the choice says why. It returns what removes the directory it made,
// and first removes the stale ones in root (removeStaleTempDirs). With
// onDiskSetting set to 1 (getenv), the tests keep the directory they had,
// and the choice says it was asked, before chooseTempDir probes root.
func chooseTempDir(root string, probe func(string) (memoryFS, error), getenv func(string) string, setenv func(string, string) error, now time.Time) (tempDirChoice, func()) {
	base := testTempBase(getenv)
	keep := func(why string) (tempDirChoice, func()) {
		return tempDirChoice{dir: base, why: why}, func() {}
	}
	if fs, err := probe(base); err == nil && fs.tmpfs {
		return tempDirChoice{dir: base, memory: true}, func() {}
	}
	if getenv(onDiskSetting) == "1" {
		return keep(onDiskSetting + "=1 asks to keep them there")
	}
	fs, err := probe(root)
	switch {
	case err != nil:
		return keep(fmt.Sprintf("%s cannot be read: %v", root, err))
	case !fs.tmpfs:
		return keep(root + " is not a memory file system")
	case !fs.exec:
		return keep(root + " does not let a program run from it")
	case fs.free < memoryTempFree:
		return keep(fmt.Sprintf("%s has %d bytes free, under %d", root, fs.free, memoryTempFree))
	}
	removeStaleTempDirs(root, now, ownedByMe)
	dir, err := os.MkdirTemp(root, memoryTempPrefix)
	if err != nil {
		return keep(fmt.Sprintf("no directory can be made in %s: %v", root, err))
	}
	// An empty value means what an unset one does to t.TempDir and
	// os.TempDir, so a value put back as it was undoes the choice.
	previous := map[string]string{}
	for _, key := range []string{"TMPDIR", "GOTMPDIR"} {
		previous[key] = getenv(key)
		if err := setenv(key, dir); err != nil {
			for undo, value := range previous {
				_ = setenv(undo, value)
			}
			_ = os.RemoveAll(dir)
			return keep(fmt.Sprintf("%s cannot be set: %v", key, err))
		}
	}
	return tempDirChoice{dir: dir, memory: true}, func() { _ = os.RemoveAll(dir) }
}

// removeStaleTempDirs removes, in root, each directory a test binary made for
// its temporary directories (memoryTempPrefix) that owned reports this user
// owns and that is memoryTempStale old: it judges no process ended by its
// process id, which another process-id namespace sharing root does not show.
func removeStaleTempDirs(root string, now time.Time, owned func(fs.FileInfo) bool) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), memoryTempPrefix) || !entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil || !owned(info) || now.Sub(info.ModTime()) < memoryTempStale {
			continue
		}
		_ = os.RemoveAll(filepath.Join(root, entry.Name()))
	}
}

// checkTempDir reports whether dir, a temporary directory a test made, is
// inside the directory choice put the tests' in (chooseTempDir; withinDir),
// and on a memory file system (probe) when choice put them on one.
func checkTempDir(choice tempDirChoice, dir string, probe func(string) (memoryFS, error)) error {
	if choice.dir == "" {
		return fmt.Errorf("TestMain chose no directory for the tests' temporary directories: it does not run them through InMemory")
	}
	if !withinDir(choice.dir, dir) {
		return fmt.Errorf("a test's temporary directory %s is not in %s, where TestMain put them", dir, choice.dir)
	}
	if !choice.memory {
		return nil
	}
	if fs, err := probe(dir); err != nil || !fs.tmpfs {
		return fmt.Errorf("a test's temporary directory %s is not on a memory file system (%v)", dir, err)
	}
	return nil
}

// withinDir reports whether path is inside dir, below it and not dir itself,
// comparing the paths cleaned: an environment variable may name dir with a
// separator at its end, which os.MkdirTemp, and so t.TempDir, does not
// double (Sol's review of #278 at e17e20d6).
func withinDir(dir, path string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
