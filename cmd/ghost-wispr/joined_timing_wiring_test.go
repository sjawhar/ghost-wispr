package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// rosterTimingArgs names the last argument of each startJoinedAgents call in
// src, the roster's Timing hook: the callee's name when it is a call, as in
// voiceTiming(appLogger), and the expression's own text when it is a name,
// as in nil.
func rosterTimingArgs(t *testing.T, name string, src any) []string {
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
		if fn, ok := call.Fun.(*ast.Ident); !ok || fn.Name != "startJoinedAgents" || len(call.Args) == 0 {
			return true
		}
		switch last := call.Args[len(call.Args)-1].(type) {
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
// acceptance driver judges R3 by the roster's pointer_round lines, which
// reach the journal only through that writer, as every voice timing line
// does. The wiring test reads the lines through a hook of its own, so it
// passes whatever main.go hands over; this reads what main.go hands over.
// The control is a unit that passes nil, which the same reading must name.
func TestTheUnitGivesItsRosterTheVoiceTimingLog(t *testing.T) {
	runParallel(t)
	control := rosterTimingArgs(t, "control.go", "package main\nfunc f() { startJoinedAgents(manager, store, agents, &cfg, voiceEnvoy, nil, nil) }\n")
	if len(control) != 1 || control[0] != "nil" {
		t.Fatalf("control: a unit that gives its roster no Timing hook reads as %q, want [nil]", control)
	}
	got := rosterTimingArgs(t, "main.go", nil)
	if len(got) != 1 || got[0] != "voiceTiming()" {
		t.Errorf("main.go builds its roster with the Timing hooks %q, want one call, given voiceTiming(...)", got)
	}
}
