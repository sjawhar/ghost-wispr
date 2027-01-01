package audio_test

import (
	"bytes"
	"flag"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// ownProcessEnv names, in the test binary run again by inOwnProcess, the test
// the child runs.
const ownProcessEnv = "GHOST_WISPR_AUDIO_TEST_OWN_PROCESS"

// relayMu keeps the output of one child from mixing with another's.
var relayMu sync.Mutex

// inOwnProcess runs t in a process of its own, beside the other tests that
// call it. A Mic takes its clock and its capture streams from package-level
// variables (audio.UseClock, audio.UseInputStreams), so two tests that run a
// Mic on a VirtualCapture cannot share a process, and the long ones (hours of
// virtual capture, tens of seconds under the race detector) would otherwise
// run one after the other. The parent holds a parallel slot and runs the test
// binary again with only t, and with what -test.run asks of t's subtests; the
// child runs t's body. When the child fails, or the run is verbose, the
// parent prints the child's output, less the lines that start and end t and
// the tests above it, which the parent prints itself: each subtest's result
// and log appear as if t ran here. Call it first in t: in the parent it
// returns true, and t returns. A subtest of a test that calls it may call it
// too, for a process of its own inside the child.
func inOwnProcess(t *testing.T) bool {
	t.Helper()
	if name := os.Getenv(ownProcessEnv); name == t.Name() || strings.HasPrefix(name, t.Name()+"/") {
		return false
	}
	t.Parallel()
	names := strings.Split(t.Name(), "/")
	pattern := make([]string, len(names))
	for i, name := range names {
		pattern[i] = "^" + regexp.QuoteMeta(name) + "$"
	}
	if run := splitRun(flag.Lookup("test.run").Value.String()); len(run) > len(names) {
		pattern = append(pattern, run[len(names):]...)
	}
	args := []string{"-test.run=" + strings.Join(pattern, "/"), "-test.count=1", "-test.v"}
	if testing.Short() {
		args = append(args, "-test.short")
	}
	if deadline, ok := t.Deadline(); ok {
		// The child times out first, so its stacks are printed.
		args = append(args, "-test.timeout="+(time.Until(deadline)*9/10).Round(time.Second).String())
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], args...)
	cmd.Env = append(os.Environ(), ownProcessEnv+"="+t.Name())
	out, err := cmd.CombinedOutput()
	ran := bytes.Contains(out, []byte("--- PASS: "+t.Name()+" ("))
	if err != nil || !ran || testing.Verbose() {
		relay(out, names)
	}
	switch {
	case err != nil:
		t.Fatalf("%s in a process of its own: %v (its output is above)", t.Name(), err)
	case !ran:
		t.Fatalf("%s did not run in the process of its own (its output is above)", t.Name())
	}
	return true
}

// relay prints a child's output, less the lines that start and end the test
// names lists the levels of and the tests above it (the parent prints those)
// and the binary's last line, in writes of whole lines no longer than a pipe
// writes at once, so no other test's line lands inside one of them.
func relay(out []byte, names []string) {
	starts := regexp.MustCompile(`^=== (RUN|PAUSE|CONT)\s+(\S+)$`)
	ends := regexp.MustCompile(`^\s*--- (PASS|FAIL|SKIP): (\S+) \(`)
	relayMu.Lock()
	defer relayMu.Unlock()
	var chunk []byte
	for line := range bytes.Lines(out) {
		text := strings.TrimRight(string(line), "\n")
		if text == "PASS" || text == "FAIL" {
			continue
		}
		if m := starts.FindStringSubmatch(text); len(m) > 2 && isAncestor(m[2], names) {
			continue
		}
		if m := ends.FindStringSubmatch(text); len(m) > 2 && isAncestor(m[2], names) {
			continue
		}
		if len(chunk)+len(line) > 4096 && len(chunk) > 0 {
			_, _ = os.Stdout.Write(chunk)
			chunk = chunk[:0]
		}
		chunk = append(chunk, line...)
	}
	if len(chunk) > 0 {
		_, _ = os.Stdout.Write(chunk)
	}
}

// isAncestor reports whether name is the test names lists the levels of, or
// one of the tests above it.
func isAncestor(name string, names []string) bool {
	for i := range names {
		if name == strings.Join(names[:i+1], "/") {
			return true
		}
	}
	return false
}

// splitRun splits a -test.run pattern into its levels, at each slash outside
// brackets and parentheses, as the testing package does.
func splitRun(s string) []string {
	if s == "" {
		return nil
	}
	var parts []string
	brackets, parens, start := 0, 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '[':
			brackets++
		case ']':
			brackets = max(brackets-1, 0)
		case '(':
			if brackets == 0 {
				parens++
			}
		case ')':
			if brackets == 0 {
				parens--
			}
		case '\\':
			i++
		case '/':
			if brackets == 0 && parens == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	return append(parts, s[start:])
}
