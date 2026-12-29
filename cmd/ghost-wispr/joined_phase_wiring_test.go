package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// sessionPhases is every session.Phase, read from the type itself: the
// package's own list is unexported, and String names a phase it does not
// know as "Phase(%d)". A phase added there is in this list at once, so the
// tests below fail until the wiring names it.
func sessionPhases(t *testing.T) []session.Phase {
	t.Helper()
	var phases []session.Phase
	for i := range 64 {
		phase := session.Phase(i)
		if strings.HasPrefix(phase.String(), "Phase(") {
			break
		}
		phases = append(phases, phase)
	}
	if len(phases) < 2 {
		t.Fatalf("control: read %d session phases, want every one: session.Phase.String names none of them", len(phases))
	}
	return phases
}

// TestTheRostersPhasesNameEverySessionPhase fails if meetingPhaseOf answers
// a session.Phase with no phase of the roster's own, or panics for one. The
// roster declares its own MeetingPhase, since internal/session's tests
// import internal/voice and the import back is a cycle, so this mapping is
// the one place the two meet: a phase added to the recorder must be given
// its answer here.
func TestTheRostersPhasesNameEverySessionPhase(t *testing.T) {
	runParallel(t)
	seen := map[voice.MeetingPhase]session.Phase{}
	for _, phase := range sessionPhases(t) {
		got := meetingPhaseOf(phase)
		if got.String() == "" || strings.HasPrefix(got.String(), "MeetingPhase(") {
			t.Errorf("meetingPhaseOf(%s) = %v, which is no phase of the roster", phase, got)
		}
		if earlier, twice := seen[got]; twice {
			t.Errorf("meetingPhaseOf names %s for both %s and %s; each phase of the recorder has its own", got, earlier, phase)
		}
		seen[got] = phase
	}
	if len(seen) != len(sessionPhases(t)) {
		t.Errorf("the wiring maps %d recorder phases onto %d of the roster's; want one each", len(sessionPhases(t)), len(seen))
	}
}

// TestTheWiringsPhaseSwitchNamesEveryPhase fails if a switch over
// session.Phase in this package takes a default or names fewer than every
// phase: a phase added later must be decided here and not read as an old
// one. It is internal/session's TestEveryPhaseSwitchNamesEveryPhase over
// the wiring's own file.
//
// It fails if it read no such switch, so a rename that hides the switch
// from it cannot pass as a clean run.
func TestTheWiringsPhaseSwitchNamesEveryPhase(t *testing.T) {
	runParallel(t)
	want := make([]string, 0)
	for _, phase := range sessionPhases(t) {
		want = append(want, phaseConstName(phase))
	}
	slices.Sort(want)
	fset := token.NewFileSet()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	switches := 0
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			stmt, ok := node.(*ast.SwitchStmt)
			if !ok {
				return true
			}
			var named []string
			hasDefault := false
			for _, item := range stmt.Body.List {
				clause, ok := item.(*ast.CaseClause)
				if !ok {
					continue
				}
				if clause.List == nil {
					hasDefault = true
					continue
				}
				for _, expr := range clause.List {
					selector, ok := expr.(*ast.SelectorExpr)
					if !ok {
						continue
					}
					pkg, ok := selector.X.(*ast.Ident)
					if ok && pkg.Name == "session" && strings.HasPrefix(selector.Sel.Name, "Phase") {
						named = append(named, selector.Sel.Name)
					}
				}
			}
			if len(named) == 0 {
				return true
			}
			switches++
			slices.Sort(named)
			where := fset.Position(stmt.Pos())
			if hasDefault {
				t.Errorf("the switch over the recorder's phase at %s takes a default: a phase added later would be read as one of these", where)
			}
			if !slices.Equal(named, want) {
				t.Errorf("the switch over the recorder's phase at %s names %v; want every phase, %v", where, named, want)
			}
			return true
		})
	}
	if switches < 1 {
		t.Fatalf("control: %d switches over the recorder's phase were read; the wiring has one (meetingPhaseOf)", switches)
	}
}

// phaseConstName is the name of a recorder phase's constant, as the source
// writes it: internal/session's test of the same name, over the exported
// String.
func phaseConstName(phase session.Phase) string {
	name := "Phase"
	for _, part := range strings.Split(phase.String(), "_") {
		name += strings.ToUpper(part[:1]) + part[1:]
	}
	return name
}
