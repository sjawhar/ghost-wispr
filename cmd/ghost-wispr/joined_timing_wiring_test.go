package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// rosterTimingArgs names one argument of each startJoinedAgents call in src,
// counted from the last (fromEnd 0 is the Timing hook, 1 the clock): the
// callee's name when it is a call, as in voiceTiming(appLogger), and the
// expression's own text when it is a name, as in nil.
func rosterTimingArgs(t *testing.T, name string, src any, fromEnd int) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), name, src, 0)
	if err != nil {
		t.Fatal(err)
	}
	var args []string
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		if fn, ok := call.Fun.(*ast.Ident); !ok || fn.Name != "startJoinedAgents" || len(call.Args) <= fromEnd {
			return true
		}
		switch last := call.Args[len(call.Args)-1-fromEnd].(type) {
		case *ast.CallExpr:
			if fn, ok := last.Fun.(*ast.Ident); ok {
				args = append(args, fn.Name+"()")
				return true
			}
		case *ast.Ident:
			args = append(args, last.Name)
			return true
		}
		args = append(args, "?")
		return true
	})
	return args
}

// TestTheUnitGivesItsRosterTheVoiceTimingLog fails if the unit builds its
// roster with no Timing hook, or with one other than voiceTiming: the
// roster's pointer_round lines reach the journal only through that writer,
// as every voice timing line does. The line is plain logging, which no
// acceptance step reads (spec v17), but a line that never reaches the
// journal shows no one where a round's time went. The wiring test reads the
// lines through a hook of its own, so it passes whatever main.go hands over;
// this reads what main.go hands over.
//
// It fails too if the unit gives its roster a clock of its own: nil is the
// wall clock, and a line's round_ms is read from the roster's clock while
// its at_mono_ns is CLOCK_MONOTONIC, which a reader subtracts one from the
// other, so both must be real time. The controls are a unit that passes nil
// for the hook and one that passes a clock, which the same reading must name.
func TestTheUnitGivesItsRosterTheVoiceTimingLog(t *testing.T) {
	runParallel(t)
	control := "package main\nfunc f() { startJoinedAgents(manager, store, agents, &cfg, voiceEnvoy, clock, nil) }\n"
	if got := rosterTimingArgs(t, "control.go", control, 0); len(got) != 1 || got[0] != "nil" {
		t.Fatalf("control: a unit that gives its roster no Timing hook reads as %q, want [nil]", got)
	}
	if got := rosterTimingArgs(t, "control.go", control, 1); len(got) != 1 || got[0] != "clock" {
		t.Fatalf("control: a unit that gives its roster a clock of its own reads as %q, want [clock]", got)
	}
	if got := rosterTimingArgs(t, "main.go", nil, 0); len(got) != 1 || got[0] != "voiceTiming()" {
		t.Errorf("main.go builds its roster with the Timing hooks %q, want one call, given voiceTiming(...)", got)
	}
	if got := rosterTimingArgs(t, "main.go", nil, 1); len(got) != 1 || got[0] != "nil" {
		t.Errorf("main.go builds its roster with the clocks %q, want nil, the wall clock: round_ms must be real time beside at_mono_ns", got)
	}
}
