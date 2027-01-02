package session

import (
	"go/ast"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestReviewPhaseScopesTerminatesForBuildAlternatives fails if phaseScopes
// does not return on two valid files of one package that declare a constant
// of the same name from two phases under mutually exclusive build tags: a
// later platform-specific reader would then hang CI instead of getting a
// verdict. Sol's probe of the review of 4e6c5d47, with a deadline in place
// of go test's own timeout.
func TestReviewPhaseScopesTerminatesForBuildAlternatives(t *testing.T) {
	runParallel(t)
	fset := token.NewFileSet()
	a := parsePhaseFile(t, fset, "other/phase_linux.go", `//go:build linux
package other
import "github.com/sjawhar/ghost-wispr/internal/session"
const selected = session.PhaseNone
`)
	b := parsePhaseFile(t, fset, "other/phase_windows.go", `//go:build windows
package other
import "github.com/sjawhar/ghost-wispr/internal/session"
const selected = session.PhaseStarting
`)
	done := make(chan struct{})
	go func() {
		phaseScopes(fset, []*ast.File{a, b})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("phaseScopes did not return within 10 s on two build alternatives that declare one constant from two phases")
	}
}

// allPhaseNames is the name of every phase, sorted, as the phases list and
// Phase.String give them (TestEveryPhaseSwitchNamesEveryPhase checks that
// the package declares no other).
func allPhaseNames() []string {
	names := make([]string, 0, len(phases))
	for _, phase := range phases {
		names = append(names, phaseConstName(phase))
	}
	slices.Sort(names)
	return names
}

// buildAlternative is the source of a file of package other, under build
// tag tag, that declares selected from phase and, unless cases is empty,
// reads the meeting's phase in a switch over cases.
func buildAlternative(tag, phase, cases string) string {
	src := "//go:build " + tag + `
package other

import "github.com/sjawhar/ghost-wispr/internal/session"

const selected = session.` + phase + "\n"
	if cases != "" {
		src += `
func reads` + tag + `(phase session.Phase) bool {
	switch phase {
	case ` + cases + `:
		return true
	}
	return false
}
`
	}
	return src
}

// TestTheBuildAlternativesOfAReaderAreEachReadWithTheirOwnConstant fails if
// the phase check, on a package whose files are build alternatives that
// declare one constant from different phases, hangs, credits a reader with
// a phase the build it is compiled in does not give the constant, or passes
// a reader that leaves a phase out. A reader in the file that declares the
// constant is read with that declaration, which is the one it is built
// with; a reader in any other file cannot know which alternative it is
// built with, so the constant names no phase there, and the reader fails
// unless it names every phase itself.
func TestTheBuildAlternativesOfAReaderAreEachReadWithTheirOwnConstant(t *testing.T) {
	runParallel(t)
	const allButNone = "session.PhaseStarting, session.PhaseRecording, session.PhaseEnding, session.PhaseEndFailedRecording, session.PhaseEndFailedSealed"
	const allButStarting = "session.PhaseNone, session.PhaseRecording, session.PhaseEnding, session.PhaseEndFailedRecording, session.PhaseEndFailedSealed"
	const allButStartingAndSealed = "session.PhaseNone, session.PhaseRecording, session.PhaseEnding, session.PhaseEndFailedRecording"
	for _, tc := range []struct {
		name     string
		files    map[string]string
		switches int
		findings []string // a substring of each finding, in file order
	}{
		{
			name: "each alternative's reader names every phase",
			files: map[string]string{
				"phase_linux.go":   buildAlternative("linux", "PhaseNone", "selected, "+allButNone),
				"phase_windows.go": buildAlternative("windows", "PhaseStarting", "selected, "+allButStarting),
			},
			switches: 2,
		},
		{
			name: "one alternative's reader leaves a phase out",
			files: map[string]string{
				"phase_linux.go":   buildAlternative("linux", "PhaseNone", "selected, "+allButNone),
				"phase_windows.go": buildAlternative("windows", "PhaseStarting", "selected, "+allButStartingAndSealed),
			},
			switches: 2,
			findings: []string{"phase_windows.go:9:2 names [PhaseEndFailedRecording PhaseEnding PhaseNone PhaseRecording PhaseStarting]"},
		},
		{
			name: "a reader in a file of neither alternative names their constant",
			files: map[string]string{
				"phase_linux.go":   buildAlternative("linux", "PhaseNone", ""),
				"phase_windows.go": buildAlternative("windows", "PhaseStarting", ""),
				"reader.go": `package other

import "github.com/sjawhar/ghost-wispr/internal/session"

func readsEither(phase session.Phase) bool {
	switch phase {
	case selected, ` + allButNone + `:
		return true
	}
	return false
}
`,
			},
			switches: 1,
			findings: []string{"reader.go:6:2 names [PhaseEndFailedRecording PhaseEndFailedSealed PhaseEnding PhaseRecording PhaseStarting]"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			names := make([]string, 0, len(tc.files))
			for name := range tc.files {
				names = append(names, name)
			}
			slices.Sort(names)
			var files []*ast.File
			for _, name := range names {
				files = append(files, parsePhaseFile(t, fset, filepath.Join("other", name), tc.files[name]))
			}
			type verdict struct {
				findings []string
				switches int
			}
			done := make(chan verdict, 1)
			go func() {
				findings, switches := phaseSwitches(fset, files, allPhaseNames())
				done <- verdict{findings, switches}
			}()
			var got verdict
			select {
			case got = <-done:
			case <-time.After(10 * time.Second):
				t.Fatalf("the phase check did not return within 10 s on %d build alternative(s)", len(files))
			}
			if got.switches != tc.switches {
				t.Errorf("the check read %d switch(es) over the meeting's phase; want %d", got.switches, tc.switches)
			}
			if len(got.findings) != len(tc.findings) {
				t.Fatalf("the check found %q; want %d finding(s), %q", got.findings, len(tc.findings), tc.findings)
			}
			for i, want := range tc.findings {
				if !strings.Contains(got.findings[i], want) {
					t.Errorf("finding %d is %q; want it to say %q", i, got.findings[i], want)
				}
			}
		})
	}
}
