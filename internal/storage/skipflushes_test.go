package storage

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestSkipFlushesRefusesOutsideATestBinary fails if an ordinary program, one
// go build makes with no test harness (testdata/skipflushes), can call
// SkipFlushesForTests: the call must panic, saying why, before the program
// prints that its flushes are skipped. A test binary cannot see the refusal
// itself, as testing.Testing is true in it.
func TestSkipFlushesRefusesOutsideATestBinary(t *testing.T) {
	runParallel(t)
	gocmd, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("no go command on PATH to build the program with: %v", err)
	}
	bin := filepath.Join(t.TempDir(), "skipflushes")
	args := []string{"build", "-o", bin}
	if raceEnabled {
		args = append(args, "-race")
	}
	build := exec.Command(gocmd, append(args, "./testdata/skipflushes")...)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the program: %v\n%s", err, out)
	}
	out, err := exec.Command(bin).CombinedOutput()
	var exit *exec.ExitError
	switch {
	case strings.Contains(string(out), "flushes skipped outside a test binary"):
		t.Fatalf("an ordinary program skipped its stores' flushes (exit %v):\n%s", err, out)
	case !errors.As(err, &exit):
		t.Fatalf("the program ended with %v, want a panic:\n%s", err, out)
	case !strings.Contains(string(out), "storage.SkipFlushesForTests called outside a test binary"):
		t.Fatalf("the program failed without the refusal (exit %v):\n%s", err, out)
	}
}
