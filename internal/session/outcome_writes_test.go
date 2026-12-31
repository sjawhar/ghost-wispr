package session

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"testing"
)

// outcomeWrites are the session manager's writes of an attempt's outcome at
// a session's refinement: the store's writes of the refinement and the
// summary, the warning hook, and their announcements.
var outcomeWrites = []string{
	"ClaimRefinementLegacy",
	"MarkRefinementSealWait",
	"PublishRefinementAtGeneration",
	"UpdateRefinementAtGeneration",
	"StartSummaryLegacy",
	"StartEmptySummary",
	"CompleteWithoutSummarizerAtGeneration",
	"UpdateSummaryAtRead",
	"FailSummaryAtGeneration",
	"failSummary",
	"broadcastSummaryStatus",
	"BroadcastSummaryReady",
	"BroadcastSummaryFailed",
	"warn",
}

// outcomeFences are the calls whose function-literal argument runs only
// while the attempt owns the refinement: the manager's asNewestRefinement,
// the owns function generateSummaryAs takes (ownsRefinement), and a
// caller's RefinementAttempt.Owns.
var outcomeFences = []string{"asNewestRefinement", "owns", "Owns"}

// outcomeHelpers are functions that make an outcome write for their caller,
// whose own calls are checked: failSummary and broadcastSummaryStatus.
var outcomeHelpers = []string{"failSummary", "broadcastSummaryStatus"}

func calleeName(call *ast.CallExpr) string {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return fn.Name
	case *ast.SelectorExpr:
		return fn.Sel.Name
	}
	return ""
}

// unfencedOutcomeWrites lists each outcome write in file that no fence
// holds, by its position, and names every outcome write it found.
func unfencedOutcomeWrites(t *testing.T, file string) (unfenced, found []string) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || slices.Contains(outcomeHelpers, fn.Name.Name) {
			continue
		}
		var stack []ast.Node
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			stack = append(stack, n)
			call, ok := n.(*ast.CallExpr)
			if !ok || !slices.Contains(outcomeWrites, calleeName(call)) {
				return true
			}
			found = append(found, calleeName(call))
			for i := len(stack) - 2; i > 0; i-- {
				lit, ok := stack[i].(*ast.FuncLit)
				if !ok {
					continue
				}
				if fence, ok := stack[i-1].(*ast.CallExpr); ok && slices.Contains(outcomeFences, calleeName(fence)) && slices.Contains(fence.Args, ast.Expr(lit)) {
					return true
				}
			}
			unfenced = append(unfenced, fset.Position(call.Pos()).String()+" "+fn.Name.Name+": "+calleeName(call))
			return true
		})
	}
	return unfenced, found
}

// TestEveryOutcomeWriteOfTheManagerRunsUnderTheFence fails if the session
// manager writes an outcome of an attempt at a session's refinement outside
// a fence of the attempt's ownership: every write is made only while the
// attempt owns the refinement. A review found the fence at the writes it
// named and not at others, round after round; this finds a write that has
// none, wherever it is in the manager. ReleaseSummaryLegacy is not one: it puts
// back only the summary attempt it names, never a newer one's.
func TestEveryOutcomeWriteOfTheManagerRunsUnderTheFence(t *testing.T) {
	unfenced, found := unfencedOutcomeWrites(t, "manager.go")
	for _, name := range []string{"MarkRefinementSealWait", "ClaimRefinementLegacy", "PublishRefinementAtGeneration", "UpdateRefinementAtGeneration", "StartSummaryLegacy", "UpdateSummaryAtRead", "failSummary", "warn"} {
		if !slices.Contains(found, name) {
			t.Fatalf("control: no call of %s found in manager.go, where the manager makes it; found %v", name, found)
		}
	}
	t.Logf("%d outcome writes found", len(found))
	for _, write := range unfenced {
		t.Errorf("an outcome write outside the fence: %s", write)
	}
}
