package voice

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// TestEveryOwnerSwitchNamesBothKinds fails if a switch over an owner's kind
// (meeting.Kind) in the loop or in the unit leaves a kind to a default, or lets
// a kind it does not name pass: each must name meeting.Decided and
// meeting.Undecided, have no default, end each case in a return or a panic, and
// panic right after it. An owner of no kind, or of a kind added later, then
// panics where it is read, rather than being read as one of the two.
//
// It reads a switch any of whose cases names meeting.Decided or
// meeting.Undecided: it reads no types, and other kinds (a conversation event's,
// a record row's) are switched over with a .Kind tag too. What it cannot see,
// so a reader of these shapes must bring a test of its own: a switch over an
// owner's kind that names neither kind, and a reader that decides by the kind
// with an if or an ==, or through a map.
func TestEveryOwnerSwitchNamesBothKinds(t *testing.T) {
	fset := token.NewFileSet()
	var files []*ast.File
	for _, dir := range []string{".", filepath.Join("..", "..", "cmd", "ghost-wispr")} {
		paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatalf("list %s: %v", dir, err)
		}
		if len(paths) == 0 {
			t.Fatalf("control: %s holds no Go file", dir)
		}
		for _, path := range paths {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}
			files = append(files, f)
		}
	}
	findings, switches := ownerSwitches(fset, files)
	for _, f := range findings {
		t.Error(f)
	}
	// The loop's resolver and its consumers switch over the kind in more
	// places than this: a count below it means the scan read nothing.
	if switches < 10 {
		t.Fatalf("control: %d switch(es) over an owner's kind were read in %d file(s); the loop has more", switches, len(files))
	}
	// A switch over another kind, as a conversation event's, is not read.
	other, err := parser.ParseFile(fset, "planted_event_kind.go", "package p\n\nfunc f(e TalkEvent) {\n\tswitch e.Kind {\n\tcase Said:\n\t\tsay()\n\t}\n}\n", 0)
	if err != nil {
		t.Fatalf("parse the planted event switch: %v", err)
	}
	if got, n := ownerSwitches(fset, []*ast.File{other}); n != 0 || len(got) != 0 {
		t.Errorf("control: the scan read %d switch(es) over an event's kind, with findings %q; want none", n, got)
	}

	// The scanner's own control: a planted switch of each broken shape must be
	// caught, and one of the right shape must pass.
	for _, planted := range []struct {
		name, body string
		caught     bool
	}{
		{"two cases and no panic", `switch o.Kind {
	case meeting.Decided:
		return 1
	case meeting.Undecided:
		return 2
	}
	return 0`, true},
		{"one kind left to a default", `switch o.Kind {
	case meeting.Decided:
		return 1
	default:
		return 2
	}`, true},
		{"one kind not named", `switch o.Kind {
	case meeting.Decided:
		return 1
	}
	panic("no kind")`, true},
		{"a case that falls to the panic", `switch o.Kind {
	case meeting.Decided:
		n = 1
	case meeting.Undecided:
		return 2
	}
	panic("no kind")`, true},
		{"control: both kinds, each returning, and a panic", `switch o.Kind {
	case meeting.Decided:
		return 1
	case meeting.Undecided:
		return 2
	}
	panic("no kind")`, false},
	} {
		src := fmt.Sprintf("package p\n\nfunc f(o meeting.Owner) (n int) {\n\t%s\n}\n", planted.body)
		f, err := parser.ParseFile(fset, "planted_"+strings.ReplaceAll(planted.name, " ", "_")+".go", src, 0)
		if err != nil {
			t.Fatalf("parse the planted switch %q: %v", planted.name, err)
		}
		got, n := ownerSwitches(fset, []*ast.File{f})
		if n != 1 {
			t.Errorf("control: the scan read %d switch(es) in the planted %q, want 1", n, planted.name)
		}
		if caught := len(got) > 0; caught != planted.caught {
			t.Errorf("control: the scan of the planted switch %q found %q, want a finding: %v", planted.name, got, planted.caught)
		}
	}
}

// ownerSwitches are the findings of each switch over an owner's kind in files,
// and how many it read.
func ownerSwitches(fset *token.FileSet, files []*ast.File) (findings []string, switches int) {
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			var list []ast.Stmt
			switch b := n.(type) {
			case *ast.BlockStmt:
				list = b.List
			case *ast.CaseClause:
				list = b.Body
			case *ast.CommClause:
				list = b.Body
			default:
				return true
			}
			for i, stmt := range list {
				sw, ok := stmt.(*ast.SwitchStmt)
				if !ok || !overKind(sw) {
					continue
				}
				switches++
				at := fset.Position(sw.Pos())
				named := map[string]bool{}
				for _, c := range sw.Body.List {
					clause := c.(*ast.CaseClause)
					if clause.List == nil {
						findings = append(findings, fmt.Sprintf("%s: a switch over an owner's kind has a default", at))
					}
					for _, e := range clause.List {
						named[kindName(e)] = true
					}
					if !terminates(clause.Body) {
						findings = append(findings, fmt.Sprintf("%s: a case of a switch over an owner's kind ends in neither a return nor a panic", fset.Position(clause.Pos())))
					}
				}
				for _, kind := range []string{"Decided", "Undecided"} {
					if !named[kind] {
						findings = append(findings, fmt.Sprintf("%s: a switch over an owner's kind does not name meeting.%s", at, kind))
					}
				}
				if i+1 >= len(list) || !isPanic(list[i+1]) {
					findings = append(findings, fmt.Sprintf("%s: a switch over an owner's kind is not followed by a panic", at))
				}
			}
			return true
		})
	}
	return findings, switches
}

// overKind reports whether sw switches over an owner's kind: a case names a
// kind.
func overKind(sw *ast.SwitchStmt) bool {
	for _, c := range sw.Body.List {
		for _, e := range c.(*ast.CaseClause).List {
			if kindName(e) != "" {
				return true
			}
		}
	}
	return false
}

// kindName is the kind e names, meeting.Decided or meeting.Undecided, or "".
func kindName(e ast.Expr) string {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "meeting" {
		return ""
	}
	if name := sel.Sel.Name; name == "Decided" || name == "Undecided" {
		return name
	}
	return ""
}

// terminates reports whether body ends in a return or a panic.
func terminates(body []ast.Stmt) bool {
	if len(body) == 0 {
		return false
	}
	switch last := body[len(body)-1].(type) {
	case *ast.ReturnStmt:
		return true
	case *ast.BlockStmt:
		return terminates(last.List)
	case *ast.SwitchStmt: // a nested switch over a kind ends in its own panic
		return false
	}
	return isPanic(body[len(body)-1])
}

// isPanic reports whether stmt is a call of panic.
func isPanic(stmt ast.Stmt) bool {
	expr, ok := stmt.(*ast.ExprStmt)
	if !ok {
		return false
	}
	call, ok := expr.X.(*ast.CallExpr)
	if !ok {
		return false
	}
	fn, ok := call.Fun.(*ast.Ident)
	return ok && fn.Name == "panic"
}
