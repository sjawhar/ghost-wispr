package tempdirtest

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// onDiskVariable is the environment variable the package comment and the
// README name, which, set to 1, keeps the tests' temporary directories on disk.
const onDiskVariable = "GHOST_WISPR_TEST_TMP_ON_DISK"

// fakeEnv is an environment chooseTempDir reads and sets, in place of the
// process's.
type fakeEnv map[string]string

func (e fakeEnv) get(key string) string { return e[key] }

func (e fakeEnv) set(key, value string) error {
	e[key] = value
	return nil
}

// fakeProbe answers each directory's file system from fss, a directory under
// one of its keys as that key's; any other directory is on disk.
func fakeProbe(fss map[string]memoryFS) func(string) (memoryFS, error) {
	return func(path string) (memoryFS, error) {
		for dir, fs := range fss {
			if path == dir || strings.HasPrefix(path, dir+string(filepath.Separator)) {
				return fs, nil
			}
		}
		return memoryFS{exec: true, free: 1 << 40}, nil
	}
}

// usableMemory is a memory file system chooseTempDir uses.
var usableMemory = memoryFS{tmpfs: true, exec: true, free: memoryTempFree}

// madeIn lists the directories in root.
func madeIn(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// TestTheTestsTempDirsGoToAUsableMemoryFS fails if, with a usable memory file
// system, the tests' temporary directories do not go to a directory of their
// own on it with both TMPDIR and GOTMPDIR set to it, or if what chooseTempDir
// returns does not remove it. GOTMPDIR, which t.TempDir reads first, names a
// disk directory: set to the disk, it kept t.TempDir there while TMPDIR went
// to memory (Sol's review of #278 at bfcceebf). In the second case TMPDIR is
// already in memory, and GOTMPDIR still on disk.
func TestTheTestsTempDirsGoToAUsableMemoryFS(t *testing.T) {
	t.Parallel()
	for name, start := range map[string]fakeEnv{
		"GOTMPDIR on disk":                   {"TMPDIR": "/disk/tmp", "GOTMPDIR": "/disk/gotmp"},
		"TMPDIR in memory, GOTMPDIR on disk": {"TMPDIR": "/memory/tmp", "GOTMPDIR": "/disk/gotmp"},
		"neither set":                        {},
		"TMPDIR on disk, GOTMPDIR not set":   {"TMPDIR": "/disk/tmp"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			probe := fakeProbe(map[string]memoryFS{root: usableMemory, "/memory": usableMemory})
			choice, remove := chooseTempDir(root, probe, start.get, start.set, time.Now())
			if !choice.memory || filepath.Dir(choice.dir) != root || !strings.HasPrefix(filepath.Base(choice.dir), memoryTempPrefix) {
				t.Fatalf("the choice is %+v, want a directory of its own in %s", choice, root)
			}
			if start["TMPDIR"] != choice.dir || start["GOTMPDIR"] != choice.dir || testTempBase(start.get) != choice.dir {
				t.Fatalf("TMPDIR %q, GOTMPDIR %q, t.TempDir's base %q; want all %s", start["TMPDIR"], start["GOTMPDIR"], testTempBase(start.get), choice.dir)
			}
			remove()
			if _, err := os.Stat(choice.dir); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("the directory chosen is still there once removed: %v", err)
			}
		})
	}
}

// TestATempDirAlreadyInMemoryIsKept fails if the tests' temporary directory,
// already on a memory file system, as a test's child process has its
// parent's or a machine with a memory-backed /tmp has its own, is moved, the
// environment changed, or a directory made, whatever that file system's
// other properties: it is the machine's choice. One on another tmpfs than
// the memory root, small and noexec, is Sol's case in the review of #278 at
// 3449d7ef, where the removed namespace test assumed such a base was disk.
// GHOST_WISPR_TEST_TMP_ON_DISK=1 keeps it too, where it is: that setting
// keeps the directory t.TempDir already uses.
func TestATempDirAlreadyInMemoryIsKept(t *testing.T) {
	t.Parallel()
	smallNoexec := memoryFS{tmpfs: true, free: 64 << 20}
	for name, tc := range map[string]struct {
		env  fakeEnv
		fss  map[string]memoryFS
		kept string
	}{
		"GOTMPDIR in memory":                       {fakeEnv{"TMPDIR": "/disk/tmp", "GOTMPDIR": "/memory/parent"}, map[string]memoryFS{"/memory": usableMemory}, "/memory/parent"},
		"TMPDIR in memory, GOTMPDIR not set":       {fakeEnv{"TMPDIR": "/memory/parent"}, map[string]memoryFS{"/memory": usableMemory}, "/memory/parent"},
		"TMPDIR on another tmpfs, small, noexec":   {fakeEnv{"TMPDIR": "/tmpfs-tmp/run"}, map[string]memoryFS{"/tmpfs-tmp": smallNoexec}, "/tmpfs-tmp/run"},
		"GOTMPDIR on another tmpfs, ending in '/'": {fakeEnv{"TMPDIR": "/disk/tmp", "GOTMPDIR": "/run/user/1000/"}, map[string]memoryFS{"/run/user/1000": smallNoexec}, "/run/user/1000/"},
		"TMPDIR in memory, the disk asked for":     {fakeEnv{"TMPDIR": "/memory/parent", onDiskVariable: "1"}, map[string]memoryFS{"/memory": usableMemory}, "/memory/parent"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			before := fakeEnv{}
			for k, v := range tc.env {
				before[k] = v
			}
			fss := map[string]memoryFS{root: usableMemory}
			for dir, fs := range tc.fss {
				fss[dir] = fs
			}
			choice, remove := chooseTempDir(root, fakeProbe(fss), tc.env.get, tc.env.set, time.Now())
			defer remove()
			if !choice.memory || choice.dir != tc.kept {
				t.Fatalf("the choice is %+v, want %s kept", choice, tc.kept)
			}
			if len(tc.env) != len(before) || tc.env["TMPDIR"] != before["TMPDIR"] || tc.env["GOTMPDIR"] != before["GOTMPDIR"] {
				t.Fatalf("the environment went from %v to %v", before, tc.env)
			}
			if made := madeIn(t, root); len(made) != 0 {
				t.Fatalf("it made %v in %s", made, root)
			}
			made := filepath.Join(filepath.Clean(tc.kept), "TestX123", "001")
			if err := checkTempDir(choice, made, fakeProbe(fss)); err != nil {
				t.Fatalf("the guard refused %s: %v", made, err)
			}
		})
	}
}

// TestAnUnusableMemoryFSKeepsTheDisk fails if, with a memory file system the
// tests cannot use, the tests' temporary directories leave the one they had,
// the environment changes, or the choice does not say why. The read-only
// case is a memory file system whose properties pass but in which no
// directory can be made: the guard then failed the package although the
// fallback was right (Sol's review of #278 at bfcceebf).
func TestAnUnusableMemoryFSKeepsTheDisk(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		fs       memoryFS
		readOnly bool
		why      string
	}{
		"not a memory file system": {fs: memoryFS{exec: true, free: memoryTempFree}, why: "is not a memory file system"},
		"no program may run":       {fs: memoryFS{tmpfs: true, free: memoryTempFree}, why: "does not let a program run"},
		"too small":                {fs: memoryFS{tmpfs: true, exec: true, free: memoryTempFree - 1}, why: "bytes free"},
		"read-only":                {fs: usableMemory, readOnly: true, why: "no directory can be made"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if tc.readOnly {
				if os.Getuid() == 0 {
					t.Skip("control: root makes directories in a directory it may not write")
				}
				if err := os.Chmod(root, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
			}
			start := fakeEnv{"TMPDIR": "/disk/tmp"}
			choice, remove := chooseTempDir(root, fakeProbe(map[string]memoryFS{root: tc.fs}), start.get, start.set, time.Now())
			defer remove()
			if choice.memory || choice.dir != "/disk/tmp" || !strings.Contains(choice.why, tc.why) {
				t.Fatalf("the choice is %+v, want /disk/tmp kept, because it %s", choice, tc.why)
			}
			if len(start) != 1 || start["TMPDIR"] != "/disk/tmp" {
				t.Fatalf("the environment is %v, want TMPDIR=/disk/tmp alone", start)
			}
			if made := madeIn(t, root); len(made) != 0 {
				t.Fatalf("it made %v in %s", made, root)
			}
		})
	}
	// A probe that fails, as one the machine denies (a statfs of /dev/shm a
	// container's policy refuses), keeps the disk and says why.
	for name, probeErr := range map[string]error{
		"the probe fails":              errors.New("no statfs"),
		"the probe is denied":          &fs.PathError{Op: "statfs", Path: "/nowhere", Err: fs.ErrPermission},
		"the probe of the base denied": nil,
	} {
		t.Run(name, func(t *testing.T) {
			start := fakeEnv{"TMPDIR": "/disk/tmp"}
			probe := func(path string) (memoryFS, error) { return memoryFS{}, probeErr }
			want := "cannot be read"
			if probeErr == nil {
				// The base's probe denied, the memory root's a disk: neither
				// is memory.
				probe = func(path string) (memoryFS, error) {
					if path == "/disk/tmp" {
						return memoryFS{}, &fs.PathError{Op: "statfs", Path: path, Err: fs.ErrPermission}
					}
					return memoryFS{exec: true, free: memoryTempFree}, nil
				}
				want = "is not a memory file system"
			} else {
				want += ": " + probeErr.Error()
			}
			choice, remove := chooseTempDir("/nowhere", probe, start.get, start.set, time.Now())
			defer remove()
			if choice.memory || choice.dir != "/disk/tmp" || !strings.Contains(choice.why, want) {
				t.Fatalf("the choice is %+v, want /disk/tmp kept, saying %q", choice, want)
			}
			if len(start) != 1 || start["TMPDIR"] != "/disk/tmp" {
				t.Fatalf("the environment is %v, want TMPDIR=/disk/tmp alone", start)
			}
		})
	}
}

// TestTheDiskAskedForLeavesTheMemoryRootAlone fails if, with
// GHOST_WISPR_TEST_TMP_ON_DISK=1 and a usable memory file system, the tests'
// temporary directories leave the directory t.TempDir already uses, the
// environment changes, the choice does not say it was asked, or chooseTempDir
// probes the memory root, makes a directory in it or removes a stale one from
// it: where that file system counts against a container's memory, the tests
// must not write there. Without the setting, or with it set to another value,
// the same root is probed, its stale directory removed and a directory of the
// tests' own made there: that shows the test sees each of those.
func TestTheDiskAskedForLeavesTheMemoryRootAlone(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		env  fakeEnv
		kept string
	}{
		"TMPDIR on disk":   {fakeEnv{"TMPDIR": "/disk/tmp"}, "/disk/tmp"},
		"GOTMPDIR on disk": {fakeEnv{"TMPDIR": "/disk/tmp", "GOTMPDIR": "/disk/gotmp"}, "/disk/gotmp"},
		"neither set":      {fakeEnv{}, "/tmp"},
	} {
		for _, setting := range []string{"1", "", "0"} {
			t.Run(fmt.Sprintf("%s, %s=%q", name, onDiskVariable, setting), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				now := time.Now()
				stale := memoryTempPrefix + "stale"
				if err := os.Mkdir(filepath.Join(root, stale), 0o700); err != nil {
					t.Fatal(err)
				}
				old := now.Add(-memoryTempStale - time.Minute)
				if err := os.Chtimes(filepath.Join(root, stale), old, old); err != nil {
					t.Fatal(err)
				}
				env := maps.Clone(tc.env)
				if setting != "" {
					env[onDiskVariable] = setting
				}
				before := maps.Clone(env)
				var probedRoot []string
				disk := fakeProbe(map[string]memoryFS{root: usableMemory})
				probe := func(path string) (memoryFS, error) {
					if path == root || withinDir(root, path) {
						probedRoot = append(probedRoot, path)
					}
					return disk(path)
				}
				choice, remove := chooseTempDir(root, probe, env.get, env.set, now)
				defer remove()
				made := madeIn(t, root)
				if setting != "1" {
					if !choice.memory || len(probedRoot) == 0 || slices.Contains(made, stale) || len(made) != 1 {
						t.Fatalf("control: the choice is %+v, %s probed at %v, and %v in it; want it probed, %s removed and a directory of the tests' own made", choice, root, probedRoot, made, stale)
					}
					return
				}
				if choice.memory || choice.dir != tc.kept || !strings.Contains(choice.why, onDiskVariable) {
					t.Fatalf("the choice is %+v, want %s kept, saying %s asked for it", choice, tc.kept, onDiskVariable)
				}
				if len(probedRoot) != 0 {
					t.Fatalf("it probed the memory root at %v", probedRoot)
				}
				if !maps.Equal(env, before) {
					t.Fatalf("the environment went from %v to %v", before, env)
				}
				remove()
				if left := madeIn(t, root); !slices.Equal(left, []string{stale}) {
					t.Fatalf("%s holds %v, want %s alone, as it was", root, left, stale)
				}
			})
		}
	}
}

// TestStaleTempDirsAreRemovedByAgeAndOwnerOnly fails if removeStaleTempDirs
// removes a test binary's directory that is not memoryTempStale old, as a
// running binary's is whatever its process id, or one another user owns, or
// a directory a test binary did not make; or if it keeps a stale one of this
// user's. It judged a binary ended when its process id did not answer, and
// removed the directory of a running binary in another process-id namespace
// sharing the memory file system (Sol's review of #278 at bfcceebf).
func TestStaleTempDirsAreRemovedByAgeAndOwnerOnly(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	now := time.Now()
	dirs := map[string]time.Duration{ // each directory, by how long ago it changed
		memoryTempPrefix + "stale":          memoryTempStale + time.Minute,
		memoryTempPrefix + "running":        time.Minute,
		memoryTempPrefix + "stale-not-mine": memoryTempStale + time.Minute,
		"another-program-stale":             memoryTempStale + time.Minute,
	}
	for name, age := range dirs {
		path := filepath.Join(root, name)
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	notMine := func(info fs.FileInfo) bool { return !strings.HasSuffix(info.Name(), "not-mine") }
	removeStaleTempDirs(root, now, notMine)
	left := strings.Join(madeIn(t, root), " ")
	for name := range dirs {
		removed := !strings.Contains(" "+left+" ", " "+name+" ")
		if want := name == memoryTempPrefix+"stale"; removed != want {
			t.Errorf("%s removed %t, want %t (left: %s)", name, removed, want, left)
		}
	}
}

// TestTheGuardChecksTheChoice fails if checkTempDir, the guard's check,
// accepts a temporary directory outside the one chosen, or off a memory file
// system chosen, or refuses one in a disk directory kept on purpose, or one
// in a directory the environment named with a separator at its end (Sol's
// review of #278 at e17e20d6: the guard refused /dev/shm/inherited/Test…/001
// as not in /dev/shm/inherited/).
func TestTheGuardChecksTheChoice(t *testing.T) {
	t.Parallel()
	probe := fakeProbe(map[string]memoryFS{"/memory": usableMemory})
	for name, tc := range map[string]struct {
		choice tempDirChoice
		dir    string
		ok     bool
	}{
		"in the memory directory chosen":                {tempDirChoice{dir: "/memory/run", memory: true}, "/memory/run/TestX/001", true},
		"outside the memory directory chosen":           {tempDirChoice{dir: "/memory/run", memory: true}, "/disk/gotmp/TestX/001", false},
		"chosen as memory, but on disk":                 {tempDirChoice{dir: "/disk/claimed", memory: true}, "/disk/claimed/TestX/001", false},
		"in the disk directory kept":                    {tempDirChoice{dir: "/disk/tmp", why: "read-only"}, "/disk/tmp/TestX/001", true},
		"outside the disk directory kept":               {tempDirChoice{dir: "/disk/tmp", why: "read-only"}, "/elsewhere/TestX/001", false},
		"no choice":                                     {tempDirChoice{}, "/disk/tmp/TestX/001", false},
		"memory directory named with a separator":       {tempDirChoice{dir: "/memory/inherited/", memory: true}, "/memory/inherited/TestX/001", true},
		"disk directory named with a separator":         {tempDirChoice{dir: "/disk/tmp/", why: "read-only"}, "/disk/tmp/TestX/001", true},
		"a sibling whose name begins with the chosen's": {tempDirChoice{dir: "/memory/run", memory: true}, "/memory/run2/TestX/001", false},
		"the chosen directory itself":                   {tempDirChoice{dir: "/memory/run", memory: true}, "/memory/run/", false},
		"out of the chosen directory through ..":        {tempDirChoice{dir: "/memory/run", memory: true}, "/memory/run/../other/TestX/001", false},
	} {
		if err := checkTempDir(tc.choice, tc.dir, probe); (err == nil) != tc.ok {
			t.Errorf("%s: checkTempDir = %v, want ok %t", name, err, tc.ok)
		}
	}
}

// TestTheGuardTakesWhatMkdirTempMakesUnderABaseEndingInASeparator fails if
// the guard refuses the directory os.MkdirTemp, which t.TempDir calls, makes
// in a base the environment names with a separator at its end, whether the
// base is already in memory (kept as it is) or chosen against a disk one:
// Sol's reproduction of #278 at e17e20d6, with the real os.MkdirTemp.
func TestTheGuardTakesWhatMkdirTempMakesUnderABaseEndingInASeparator(t *testing.T) {
	t.Parallel()
	for name, memory := range map[string]bool{"a base in memory, kept": true, "a disk base, kept as the fallback": false} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir() + string(filepath.Separator)
			fss := map[string]memoryFS{}
			if memory {
				fss[filepath.Clean(base)] = usableMemory
			}
			probe := fakeProbe(fss)
			env := fakeEnv{"GOTMPDIR": base}
			// root is not a memory file system: a disk base stays.
			choice, remove := chooseTempDir(filepath.Join(filepath.Clean(base), "root"), probe, env.get, env.set, time.Now())
			defer remove()
			if choice.dir != base || choice.memory != memory {
				t.Fatalf("the choice is %+v, want %s kept, in memory %t", choice, base, memory)
			}
			made, err := os.MkdirTemp(testTempBase(env.get), "TestX")
			if err != nil {
				t.Fatal(err)
			}
			if err := checkTempDir(choice, made, probe); err != nil {
				t.Fatalf("the guard refused %s, which os.MkdirTemp made in %s: %v", made, base, err)
			}
		})
	}
}

// TestTheRealMemoryFSIsChosenOnlyWhereUsable fails if chooseTempDir, from a
// disk base, does not make the tests' directory on the machine's memory file
// system where a test can make one there and the probe (probeMemoryFS) finds
// it a usable one, or makes it anywhere but where the tests had their
// directories when it is not usable, saying why. A read-only tmpfs passes
// the probe but takes no directory: this test wanted memory there although
// keeping the disk was right (Sol's review of #278 at e17e20d6). It logs
// which case the machine is. With GHOST_WISPR_TEST_TMP_ON_DISK=1 in the
// environment it is skipped: it writes in the memory file system, which that
// setting asks the tests to leave alone.
func TestTheRealMemoryFSIsChosenOnlyWhereUsable(t *testing.T) {
	t.Parallel()
	if os.Getenv(onDiskVariable) == "1" {
		t.Skipf("%s=1: the tests leave %s alone", onDiskVariable, memoryTempRoot)
	}
	fs, err := probeMemoryFS(memoryTempRoot)
	usable := err == nil && fs.tmpfs && fs.exec && fs.free >= memoryTempFree
	why := fmt.Sprintf("probe: %+v, %v", fs, err)
	if usable {
		writable, err := os.MkdirTemp(memoryTempRoot, "ghost-wispr-writable-")
		if err != nil {
			usable, why = false, fmt.Sprintf("no directory can be made: %v", err)
		} else {
			_ = os.Remove(writable)
		}
	}
	start := fakeEnv{"TMPDIR": "/disk/tmp"}
	disk := func(path string) (memoryFS, error) {
		if strings.HasPrefix(path, "/disk/") {
			return memoryFS{}, nil
		}
		return probeMemoryFS(path)
	}
	choice, remove := chooseTempDir(memoryTempRoot, disk, start.get, start.set, time.Now())
	defer remove()
	if !usable {
		t.Logf("%s is not usable here (%s); the disk is kept: %s", memoryTempRoot, why, choice.why)
		if choice.memory || choice.dir != "/disk/tmp" || choice.why == "" || len(start) != 1 || start["TMPDIR"] != "/disk/tmp" {
			t.Fatalf("the choice is %+v and the environment %v; want /disk/tmp kept, saying why", choice, start)
		}
		return
	}
	t.Logf("%s is usable here, and chosen: %s", memoryTempRoot, choice.dir)
	if !choice.memory || filepath.Dir(choice.dir) != memoryTempRoot {
		t.Fatalf("the choice is %+v, want a directory in %s", choice, memoryTempRoot)
	}
	if got, err := probeMemoryFS(choice.dir); err != nil || !got.tmpfs {
		t.Fatalf("%s: %+v, %v; want a memory file system", choice.dir, got, err)
	}
}
