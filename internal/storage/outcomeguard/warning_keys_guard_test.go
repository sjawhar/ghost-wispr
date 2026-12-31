package outcomeguard

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// removedKeys are the registry keys whose warnings now come from the row.
var removedKeys = []string{"retry-refinement-", "refinement-model-", "segment-deletion-refinement:"}

// TestNoCodeSetsARefinementWarningInTheRegistry: no code sets or clears a
// refinement warning in the in-memory registry, since those warnings are read
// from the session row. It reads the source from disk.
func TestNoCodeSetsARefinementWarningInTheRegistry(t *testing.T) {
	root := guardRoot()
	dir := filepath.Join(root, "cmd", "ghost-wispr")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	consts := map[string]string{}
	var files []*ast.File
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
		for _, decl := range f.Decls {
			if g, ok := decl.(*ast.GenDecl); ok && g.Tok == token.CONST {
				for _, spec := range g.Specs {
					vs := spec.(*ast.ValueSpec)
					for i, n := range vs.Names {
						if i < len(vs.Values) {
							if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
								consts[n.Name], _ = strconv.Unquote(lit.Value)
							}
						}
					}
				}
			}
		}
	}
	if len(files) == 0 {
		t.Fatalf("UNKNOWN: no Go file read in %s", dir)
	}
	isRemoved := func(s string) bool {
		for _, k := range removedKeys {
			if strings.HasPrefix(s, k) {
				return true
			}
		}
		return false
	}
	calls := 0
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if s, _ := strconv.Unquote(lit.Value); isRemoved(s) {
					violation(t, "%s: the key %q of a refinement warning the registry no longer holds", fset.Position(lit.Pos()), s)
				}
				return true
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "Set" && sel.Sel.Name != "Clear") || len(call.Args) == 0 {
				return true
			}
			calls++
			ast.Inspect(call.Args[0], func(m ast.Node) bool {
				var s string
				switch x := m.(type) {
				case *ast.BasicLit:
					if x.Kind == token.STRING {
						s, _ = strconv.Unquote(x.Value)
					}
				case *ast.Ident:
					s = consts[x.Name]
				}
				if isRemoved(s) {
					violation(t, "%s: %s of a refinement warning in the registry (key part %q); it is read from the session row now", fset.Position(call.Pos()), sel.Sel.Name, s)
					return false
				}
				return true
			})
			return true
		})
	}
	if calls == 0 {
		t.Fatalf("UNKNOWN: no Set or Clear call found in %s; the test reads the wrong files", dir)
	}
	t.Logf("%d Set/Clear calls read in %d files", calls, len(files))
}
