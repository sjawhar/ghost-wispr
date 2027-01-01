// Package outcomeguard checks, from the source on disk, that every write of a
// session's outcome is made by the attempt that owns it: each statement that
// sets an outcome column names its owner number, takes a new one, or is in a
// named class with its reason. It reads the files, not the build, so an
// -overlay does not reach it; a check of the guard edits files on disk.
package outcomeguard

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// outcomeFamilies maps each owner number to the session columns that hold
// the outcome it owns.
var familyOrder = []string{"refinement_attempt", "summary_attempt"}

var outcomeFamilies = map[string][]string{
	"refinement_attempt": {"refinement_status", "refined_transcript", "refinement_resume", "refinement_error", "refinement_model", "refined_revision", "refinement_generation"},
	"summary_attempt":    {"summary", "summary_status", "summary_error", "summary_model", "summary_preset", "title", "summarized_revision", "speaker_names", "summary_generation"},
}

// notOutcome are the sessions columns whose names look like an outcome's but
// that no owner number fences, each with the reason. Every sessions column
// named refine*, summar*, title or speaker* must be in a family, be an owner
// number, or be here (TestEveryOutcomeColumnIsClassified).
var notOutcome = map[string]string{
	"summary_version":              "the delivery version of the documents; UpdateEnvoyPublishStatusAtVersion names it",
	"refinement_resume_generation": "data of the owed mark: the generation it is for, written with the mark",
}

// startupCallers are the functions allowed to call a start-up-only function;
// each of them is itself called only from this set (TestStartUpRecoveryRunsOnlyAtStartUp).
var startupCallers = []string{"main", "recoverAtStart", "recoverStaleSessions", "openSQLiteStore", "RecoverStaleSessions", "backfillEmptyTitles"}

// startupCallees are the functions that must run only at start-up.
var startupCallees = []string{"RecoverInterruptedSummaries", "RecoverStaleRefinements", "RecoverStaleSessions", "endStaleSession", "recoverAtStart", "recoverStaleSessions", "FillEmptyTitle", "backfillEmptyTitles"}

// deletionWrites are the statements of a segment deletion, named one by
// one: they move deletion_generation, which every attempt's write names, so
// the deletion's own fence holds them, not an owner number.
var deletionWrites = map[string]string{
	"deleteUntimedSegmentText":      "a segment deletion; moves deletion_generation",
	"deleteRefinedSegment":          "a segment deletion; moves deletion_generation",
	"scrubMergedSourcesByRecording": "the deletion of a merged source; moves deletion_generation",
	"moveRefinedWordsAfterSplice":   "a deletion's splice; refined_revision only, in the splice's transaction",
}

// notTheLiveStore are writers of a copy of the database that no attempt
// writes (the backup erase), with the reason.
var notTheLiveStore = map[string]string{
	"scrubBackupSegment": "writes a backup copy, which no attempt writes",
}

// derivedSpec is a derived write: it recomputes columns
// from a value it read, compares that value and deletion_generation, sets
// only its derived columns, and names no owner number.
type derivedSpec struct {
	source   *regexp.Regexp // the top-level conjunct that compares the value it derives from
	sets     []string
	delivery []string // columns other than outcome columns it may set
	reason   string
}

var derivedWrites = map[string]derivedSpec{
	"FillEmptyTitle":          {regexp.MustCompile(`(?i)^\s*title\s*=\s*''\s*$`), []string{"title"}, nil, "a title made from the segments fills only an empty title (main.go:1184-1191)"},
	"RepairStructuredSummary": {regexp.MustCompile(`(?i)^\s*summary\s*=\s*\?\s*$`), []string{"summary", "speaker_names", "title"}, []string{"summary_version", "envoy_publish_status"}, "parses the stored summary text it compares (summaries.go:517); sends the repaired text to Envoy"},
}

// activeRowWrites set refinement columns of a row that is
// still recording: every refinement start refuses an active row, so no
// attempt holds a number there. The statement must pin status = 'active' in a
// top-level conjunct the guard can read (a literal or a folded constant, not a
// bound ?) and set no summary column.
var activeRowWrites = map[string]string{
	"EndSession":      "ends the recording row",
	"endStaleSession": "the start's end of a row a stop left recording",
}

// unheldMarkWrites drop a mark no live claim holds: they
// set only refinement_resume and refinement_error, with a top-level
// refinement_resume = 'pending' conjunct (only start-up recovery writes
// pending, and it moves both numbers).
var unheldMarkWrites = map[string]string{
	"ClaimRefinementResume": "its drop branch (sqlite.go:3041); its claim branch is a start",
	"DropRefinementResume":  "drops a pending mark",
}

// retireWrites are the statements that take an owner number with no
// RETURNING (plan 2.9 class 3: W9, W11, W12's source update): each
// retires every attempt that holds the row, so only these may.
var retireWrites = map[string]string{
	"RecoverStaleRefinements": "the start retires the attempts a stop cut off (W9)",
	"DiscardSession":          "a discard retires the row's attempts (W11)",
	"MergeSessions":           "a merge retires its sources' and the new row's attempts (W12)",
}

// startupHandBacks hand a summary a stop cut off back to pending at
// start-up, with no new number (plan 2.9 class 3c, S7): no attempt lives
// across a restart, and the next start of the summary takes a number. The
// statement sets only summary_status = 'pending', has a top-level
// summary_status = 'running' conjunct, and its function is on startupCallees,
// so only start-up runs it.
var startupHandBacks = map[string]string{
	"RecoverInterruptedSummaries": "the start hands back the summaries a stop cut off (S7)",
}

var runningSummaryConjunct = regexp.MustCompile(`(?i)^\s*(?:sessions\.)?summary_status\s*=\s*'running'\s*$`)

var unheldMarkCols = []string{"refinement_resume", "refinement_error"}

var pendingConjunct = regexp.MustCompile(`(?i)^\s*(?:sessions\.)?refinement_resume\s*=\s*'pending'\s*$`)

var activeConjunct = regexp.MustCompile(`(?i)^\s*(?:sessions\.)?status\s*=\s*'active'\s*$`)

// allowListed take no number; each entry names the outcome
// columns it may set, so a new column in the same function fails. The
// not-owed branch of a kept recording and the not-refining branch of an audio
// restore are functions of their own, so the start or the claim-named write
// beside them cannot pass as allow-listed.
var allowListed = map[string]struct {
	cols   []string
	reason string
}{
	"init":                      {[]string{"refinement_status", "summary_error"}, "migrations at open, before any attempt exists"},
	"MarkAudioRemoved":          {[]string{"refinement_status"}, "availability: GC removed the recording (a held row is not removable)"},
	"RestoreAudio":              {[]string{"refinement_status"}, "availability: the recording is back"},
	"recordKeptRecordingUnowed": {[]string{"refinement_status"}, "availability: a kept recording on a row that owes no refinement"},
	"RestoreAudioUnrefined":     {[]string{"refinement_status"}, "availability on a unit that refines nothing; the refining branch names the claim"},
	"UpdateTitle":               {[]string{"title"}, "a person's edit (api.go:883) and a new session's title hint (manager.go:2086)"},
}

var ownerToken = regexp.MustCompile(`\b(refinement_attempt|summary_attempt)\b`)

type sqlStmt struct {
	pos       token.Position
	fn        string
	text      string // the SQL, with "\x00" for each part that is not a constant
	start     int    // offset of "UPDATE sessions" / "INSERT INTO sessions"
	constName string // the package-level constant this is the value of, if any
}

var dynMark = "\x00"

// flatten returns the SQL of a string expression, constant parts resolved
// through consts, other parts as dynMark.
// constEnv resolves constants: local are the constants of the package being
// read (every file of it, not only the file at hand); pkgs are the constants
// of every package under the root by package name, for a selector such as
// gwstatus.SessionActive. A name two packages share with different values is
// left out, so it reads as not constant (fail closed).
type constEnv struct {
	local map[string]string
	pkgs  map[string]map[string]string
}

func flatten(e ast.Expr, consts constEnv) (string, bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(x.Value)
		if err != nil {
			return "", false
		}
		return s, true
	case *ast.BinaryExpr:
		if x.Op != token.ADD {
			return "", false
		}
		l, lok := flatten(x.X, consts)
		r, rok := flatten(x.Y, consts)
		if !lok && !rok {
			return "", false
		}
		if !lok {
			l = dynMark
		}
		if !rok {
			r = dynMark
		}
		return l + r, true
	case *ast.Ident:
		if v, ok := consts.local[x.Name]; ok {
			return v, true
		}
	case *ast.SelectorExpr:
		if id, ok := x.X.(*ast.Ident); ok {
			if v, ok := consts.pkgs[id.Name][x.Sel.Name]; ok {
				return v, true
			}
		}
	case *ast.ParenExpr:
		return flatten(x.X, consts)
	}
	return "", false
}

// constTable holds the string constants of every package under a root:
// byDir by package directory, byBase by the last element of the directory
// (an import path's last element). Two directories with the same last
// element and different values for one name leave the name out (fail closed).
type constTableT struct {
	byDir  map[string]map[string]string
	byBase map[string]map[string]string
}

var constTables = map[string]constTableT{}

// importAliases maps each name a file uses for an import to the last element
// of the import path.
func importAliases(f *ast.File) map[string]string {
	out := map[string]string{}
	for _, imp := range f.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		base := path[strings.LastIndex(path, "/")+1:]
		alias := base
		if imp.Name != nil {
			alias = imp.Name.Name
		}
		out[alias] = base
	}
	return out
}

// envFor is the constant environment of a file in dir with these imports.
func (c constTableT) envFor(dir string, aliases map[string]string) constEnv {
	pkgs := map[string]map[string]string{}
	for alias, base := range aliases {
		pkgs[alias] = c.byBase[base]
	}
	return constEnv{local: c.byDir[dir], pkgs: pkgs}
}

// constTable parses every non-test Go file under root and resolves its
// string constants, across files and packages, until no more resolve.
func constTable(t *testing.T, root string) constTableT {
	t.Helper()
	if c, ok := constTables[root]; ok {
		return c
	}
	type pending struct {
		dir, name string
		aliases   map[string]string
		value     ast.Expr
	}
	var specs []pending
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n == "node_modules" || n == ".git" || n == "testdata" || n == ".codegraph" || n == "web" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		aliases := importAliases(f)
		for _, decl := range f.Decls {
			if g, ok := decl.(*ast.GenDecl); ok && g.Tok == token.CONST {
				for _, spec := range g.Specs {
					vs := spec.(*ast.ValueSpec)
					for i, name := range vs.Names {
						if i < len(vs.Values) {
							specs = append(specs, pending{filepath.Dir(path), name.Name, aliases, vs.Values[i]})
						}
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	c := constTableT{byDir: map[string]map[string]string{}, byBase: map[string]map[string]string{}}
	clash := map[string]bool{}
	for progress := true; progress; {
		progress = false
		for _, sp := range specs {
			if _, done := c.byDir[sp.dir][sp.name]; done {
				continue
			}
			v, ok := flatten(sp.value, c.envFor(sp.dir, sp.aliases))
			if !ok || strings.Contains(v, dynMark) {
				continue
			}
			if c.byDir[sp.dir] == nil {
				c.byDir[sp.dir] = map[string]string{}
			}
			c.byDir[sp.dir][sp.name] = v
			base := filepath.Base(sp.dir)
			key := base + "." + sp.name
			if old, seen := c.byBase[base][sp.name]; seen && old != v {
				clash[key] = true
				delete(c.byBase[base], sp.name)
			} else if !clash[key] {
				if c.byBase[base] == nil {
					c.byBase[base] = map[string]string{}
				}
				c.byBase[base][sp.name] = v
			}
			progress = true
		}
	}
	constTables[root] = c
	return c
}

var stmtStart = regexp.MustCompile(`(?is)\b(UPDATE\s+(?:OR\s+\w+\s+)?sessions\b|(?:INSERT|REPLACE)\s+(?:OR\s+\w+\s+)?INTO\s+sessions\s*\(|DO\s+UPDATE\s+SET)`)

// topLevel splits s at sep where it is outside parentheses and CASE ... END.
func topLevel(s string, sep *regexp.Regexp) []string {
	var parts []string
	depth, last := 0, 0
	upper := strings.ToUpper(s)
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '(':
			depth++
		case s[i] == ')':
			depth--
		case wordAt(upper, i, "CASE"):
			depth++
		case wordAt(upper, i, "END"):
			depth--
		case depth == 0:
			if loc := sep.FindStringIndex(s[i:]); loc != nil && loc[0] == 0 {
				parts = append(parts, s[last:i])
				last = i + loc[1]
				i = last - 1
			}
		}
	}
	return append(parts, s[last:])
}

func wordAt(upper string, i int, w string) bool {
	if !strings.HasPrefix(upper[i:], w) {
		return false
	}
	isWord := func(c byte) bool { return c == '_' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' }
	if i > 0 && isWord(upper[i-1]) {
		return false
	}
	return i+len(w) >= len(upper) || !isWord(upper[i+len(w)])
}

var (
	setKw   = regexp.MustCompile(`(?i)^\s*SET\b`)
	whereKw = regexp.MustCompile(`(?i)^\bWHERE\b`)
	tailKw  = regexp.MustCompile(`(?i)^\b(RETURNING|ON\s+CONFLICT)\b`)
	andKw   = regexp.MustCompile(`(?i)^\bAND\b`)
	comma   = regexp.MustCompile(`^,`)
	colName = regexp.MustCompile(`^\s*(?:sessions\.)?([a-z_]+)\s*=`)
)

type verdict struct {
	stmt    sqlStmt
	set     []string
	class   string // names, takes, new-row, start-up, not-live, VIOLATION
	missing []string
}

func classify(st sqlStmt) *verdict {
	body := st.text[st.start:]
	if i := strings.Index(body, ";"); i >= 0 {
		body = body[:i]
	}
	upper := strings.ToUpper(body)
	v := &verdict{stmt: st}
	if strings.HasPrefix(upper, "INSERT") || strings.HasPrefix(upper, "REPLACE") {
		v.class = "new-row"
		for _, number := range familyOrder {
			for _, c := range outcomeFamilies[number] {
				if regexp.MustCompile(`\b` + c + `\b`).MatchString(strings.SplitN(body, ")", 2)[0]) {
					v.set = append(v.set, c)
				}
			}
		}
		if len(v.set) == 0 {
			return nil
		}
		return v
	}
	// UPDATE sessions [alias] SET ... [WHERE ...] [RETURNING ...]
	afterSet := body
	if loc := regexp.MustCompile(`(?is)\bSET\b`).FindStringIndex(body); loc != nil {
		afterSet = body[loc[1]:]
	}
	parts := topLevel(afterSet, whereKw)
	setPart, wherePart := parts[0], ""
	if len(parts) > 1 {
		wherePart = strings.Join(parts[1:], " WHERE ")
	}
	wherePart = topLevel(wherePart, tailKw)[0]
	setPart = topLevel(setPart, tailKw)[0]
	assigned := map[string]string{}
	dynamicSet := false // a column name that is not a constant
	for _, a := range topLevel(setPart, comma) {
		if m := colName.FindStringSubmatch(a); m != nil {
			assigned[m[1]] = strings.TrimSpace(a[len(m[0]):])
		} else if t := strings.TrimSpace(a); strings.HasPrefix(t, dynMark) || strings.HasPrefix(t, "%") {
			dynamicSet = true
		}
	}
	conjuncts := topLevel(wherePart, andKw)
	names := func(number string) bool {
		re := regexp.MustCompile(`^\s*(?:sessions\.)?` + number + `\s*=\s*\?\s*$`)
		for _, c := range conjuncts {
			if re.MatchString(c) {
				return true
			}
		}
		return false
	}
	takes := func(number string) bool {
		return regexp.MustCompile(`^` + number + `\s*\+\s*1$`).MatchString(assigned[number])
	}
	positive := func(number string) bool {
		re := regexp.MustCompile(`^\s*(?:sessions\.)?` + number + `\s*>\s*0\s*$`)
		for _, c := range conjuncts {
			if re.MatchString(c) {
				return true
			}
		}
		return false
	}
	hasConjunct := func(re *regexp.Regexp) bool {
		for _, c := range conjuncts {
			if re.MatchString(c) {
				return true
			}
		}
		return false
	}
	returning := regexp.MustCompile(`(?is)\bRETURNING\b`).MatchString(body)
	any := false
	classes := map[string]bool{}
	// Rule 1: whatever moves refinement_attempt also moves summary_attempt.
	if takes("refinement_attempt") && !takes("summary_attempt") {
		any = true
		classes["VIOLATION"] = true
		v.set = append(v.set, "refinement_attempt")
		v.missing = append(v.missing, "summary_attempt: it takes refinement_attempt without summary_attempt")
	}
	for _, number := range familyOrder {
		cols := outcomeFamilies[number]
		var set []string
		for _, c := range cols {
			if _, ok := assigned[c]; ok {
				set = append(set, c)
			}
		}
		if len(set) == 0 && !dynamicSet {
			continue
		}
		if len(set) == 0 && dynamicSet {
			set = []string{"<dynamic column>"}
		}
		any = true
		v.set = append(v.set, set...)
		spec, derived := derivedWrites[st.fn]
		entry, listed := allowListed[st.fn]
		switch {
		case notTheLiveStore[st.fn] != "":
			classes["not-live"] = true
		case set[0] == "<dynamic column>":
			classes["VIOLATION"] = true
			v.missing = append(v.missing, "a dynamic column that may be "+number+"'s")
		case derived:
			var why []string
			if !hasConjunct(spec.source) {
				why = append(why, "the derived write "+st.fn+" does not compare the value it derives from ("+spec.source.String()+")")
			}
			if !hasConjunct(regexp.MustCompile(`(?i)^\s*deletion_generation\s*=\s*\?\s*$`)) {
				why = append(why, "the derived write "+st.fn+" does not compare deletion_generation = ?")
			}
			for c := range assigned {
				if !slices.Contains(spec.sets, c) && !slices.Contains(spec.delivery, c) {
					why = append(why, "the derived write "+st.fn+" sets "+c+", not one of its derived columns")
				}
			}
			if ownerToken.MatchString(body) {
				why = append(why, "the derived write "+st.fn+" names an owner number")
			}
			if len(why) > 0 {
				classes["VIOLATION"] = true
				v.missing = append(v.missing, why...)
			} else {
				classes["derived"] = true
			}
		case takes(number) && returning:
			if slices.Contains(claimMakers, st.fn) {
				classes["start"] = true
			} else {
				classes["VIOLATION"] = true
				v.missing = append(v.missing, "a start that takes "+number+" outside the claim makers ("+st.fn+" is not one)")
			}
		case takes(number):
			if retireWrites[st.fn] != "" {
				classes["retire"] = true
			} else {
				classes["VIOLATION"] = true
				v.missing = append(v.missing, "a retire of "+number+" outside the named retires ("+st.fn+" is not one): it supersedes a running attempt")
			}
		case names(number) && positive(number):
			classes["names"] = true
		case names(number):
			classes["VIOLATION"] = true
			v.missing = append(v.missing, number+" > 0 beside "+number+" = ? (a zero claim matches a row no start claimed)")
		case deletionWrites[st.fn] != "":
			classes["deletion"] = true
		case startupHandBacks[st.fn] != "":
			var why []string
			if !hasConjunct(runningSummaryConjunct) {
				why = append(why, "the start-up hand-back "+st.fn+" has no top-level summary_status = 'running' conjunct")
			}
			cols := make([]string, 0, len(assigned))
			for c := range assigned {
				cols = append(cols, c)
			}
			sort.Strings(cols)
			for _, c := range cols {
				if c != "summary_status" || assigned[c] != "'pending'" {
					why = append(why, "the start-up hand-back "+st.fn+" sets "+c+" = "+assigned[c]+", not only summary_status = 'pending'")
				}
			}
			if !slices.Contains(startupCallees, st.fn) {
				why = append(why, "the start-up hand-back "+st.fn+" is not on the start-up-only list")
			}
			if len(why) > 0 {
				classes["VIOLATION"] = true
				v.missing = append(v.missing, why...)
			} else {
				classes["hand-back"] = true
			}
		case unheldMarkWrites[st.fn] != "":
			var why []string
			if !hasConjunct(pendingConjunct) {
				why = append(why, "the unheld-mark write "+st.fn+" has no top-level refinement_resume = 'pending' conjunct")
			}
			for _, c := range set {
				if !slices.Contains(unheldMarkCols, c) {
					why = append(why, "the unheld-mark write "+st.fn+" sets "+c+", not only refinement_resume and refinement_error")
				}
			}
			if len(why) > 0 {
				classes["VIOLATION"] = true
				v.missing = append(v.missing, why...)
			} else {
				classes["unheld-mark"] = true
			}
		case activeRowWrites[st.fn] != "":
			var why []string
			if !hasConjunct(activeConjunct) {
				why = append(why, "the active-row write "+st.fn+" has no top-level status = 'active' conjunct the guard can read")
			}
			if number != "refinement_attempt" {
				why = append(why, "the active-row write "+st.fn+" sets "+strings.Join(set, ",")+", a summary column")
			}
			if len(why) > 0 {
				classes["VIOLATION"] = true
				v.missing = append(v.missing, why...)
			} else {
				classes["active-row"] = true
			}
		case listed:
			var extra []string
			for _, c := range set {
				if !slices.Contains(entry.cols, c) {
					extra = append(extra, c)
				}
			}
			if len(extra) > 0 {
				classes["VIOLATION"] = true
				v.missing = append(v.missing, "the allow-listed "+st.fn+" sets "+strings.Join(extra, ",")+", not on its entry")
			} else {
				classes["allowed"] = true
			}
		default:
			classes["VIOLATION"] = true
			why := number
			if strings.Contains(wherePart, dynMark) {
				why += " (WHERE has a non-constant part)"
			}
			v.missing = append(v.missing, why)
		}
	}
	if !any {
		return nil
	}
	for _, c := range []string{"VIOLATION", "not-live", "derived", "deletion", "hand-back", "unheld-mark", "active-row", "allowed", "start", "retire", "names"} {
		if classes[c] {
			v.class = c
			break
		}
	}
	return v
}

// statementsIn finds every write of the sessions table in the Go files under
// dir that pick says to read.
func statementsIn(t *testing.T, dir string, pick func(path string) bool) (stmts []sqlStmt, files int) {
	t.Helper()
	table := constTable(t, guardRoot())
	fset := token.NewFileSet()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n == "node_modules" || n == ".git" || n == "testdata" || n == ".codegraph" || n == "web" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || !pick(path) {
			return nil
		}
		files++
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		consts := table.envFor(filepath.Dir(path), importAliases(f))
		for _, decl := range f.Decls {
			name := "<package level>"
			var root ast.Node = decl
			if fn, ok := decl.(*ast.FuncDecl); ok {
				name = fn.Name.Name
				if fn.Body == nil {
					continue
				}
				root = fn.Body
			}
			ast.Inspect(root, func(n ast.Node) bool {
				e, ok := n.(ast.Expr)
				if !ok {
					return true
				}
				switch e.(type) {
				case *ast.BasicLit, *ast.BinaryExpr:
				default:
					return true
				}
				s, ok := flatten(e, consts)
				if !ok {
					return true
				}
				for _, loc := range stmtStart.FindAllStringIndex(s, -1) {
					stmts = append(stmts, sqlStmt{pos: fset.Position(e.Pos()), fn: name, text: s, start: loc[0]})
				}
				return false // the whole expression is read once
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return stmts, files
}

func guardRoot() string {
	if r := os.Getenv("OUTCOME_GUARD_ROOT"); r != "" {
		return r
	}
	return filepath.Join("..", "..", "..")
}

// TestEveryOutcomeStatementNamesItsAttempt: every SQL statement that sets an
// outcome column names its owner number in a top-level WHERE conjunct, or
// takes a new one (SET n = n + 1, or a deletion's new generation), or makes
// a new row, or runs only at start-up.
func TestEveryOutcomeStatementNamesItsAttempt(t *testing.T) {
	root := guardRoot()
	storageDir := filepath.Join(root, "internal", "storage")
	inStorage, nStorage := statementsIn(t, storageDir, func(string) bool { return true })
	outside, nOutside := statementsIn(t, root, func(p string) bool {
		rel, _ := filepath.Rel(root, p)
		return !strings.HasPrefix(rel, filepath.Join("internal", "storage")+string(filepath.Separator))
	})
	if nStorage == 0 || nOutside == 0 {
		t.Fatalf("UNKNOWN: read %d storage files and %d other files under %s; the guard enumerated nothing", nStorage, nOutside, root)
	}
	var verdicts []*verdict
	seenFn := map[string]bool{}
	for _, st := range inStorage {
		if v := classify(st); v != nil {
			verdicts = append(verdicts, v)
			seenFn[st.fn] = true
		}
	}
	for _, st := range outside {
		if v := classify(st); v != nil {
			v.class = "VIOLATION"
			v.missing = append(v.missing, "an outcome write outside internal/storage")
			verdicts = append(verdicts, v)
		}
	}
	// Anchors: writers the guard must find, or it reads the wrong files.
	for _, fn := range []string{"releaseSummary", "ClaimRefinement", "startSummaryIn", "RecoverInterruptedSummaries", "RecoverStaleRefinements", "EndSession", "MergeSessions"} {
		if !seenFn[fn] {
			t.Errorf("control: no outcome statement found in %s, which writes one; the guard reads the wrong files", fn)
		}
	}
	for fn := range derivedWrites {
		if !seenFn[fn] {
			violation(t, "stale derived entry %s: it writes no outcome statement", fn)
		}
	}
	for fn := range unheldMarkWrites {
		if !seenFn[fn] {
			violation(t, "stale unheld-mark entry %s: it writes no outcome statement", fn)
		}
	}
	for fn := range activeRowWrites {
		if !seenFn[fn] {
			violation(t, "stale active-row entry %s: it writes no outcome statement", fn)
		}
	}
	for fn := range allowListed {
		if !seenFn[fn] {
			violation(t, "stale allow-list entry %s: it writes no outcome statement", fn)
		}
	}
	for fn := range notTheLiveStore {
		if !seenFn[fn] {
			violation(t, "stale exemption %s: it writes no outcome statement", fn)
		}
	}
	for fn := range deletionWrites {
		if !seenFn[fn] {
			violation(t, "stale deletion exemption %s: it writes no outcome statement", fn)
		}
	}
	for fn := range startupHandBacks {
		if !seenFn[fn] {
			violation(t, "stale start-up hand-back entry %s: it writes no outcome statement", fn)
		}
	}
	for fn := range retireWrites {
		if !seenFn[fn] {
			violation(t, "stale retire entry %s: it writes no outcome statement", fn)
		}
	}
	sort.Slice(verdicts, func(i, j int) bool {
		a, b := verdicts[i].stmt.pos, verdicts[j].stmt.pos
		return a.Filename < b.Filename || a.Filename == b.Filename && a.Line < b.Line
	})
	counts := map[string]int{}
	for _, v := range verdicts {
		counts[v.class]++
		rel, _ := filepath.Rel(root, v.stmt.pos.Filename)
		line := rel + ":" + strconv.Itoa(v.stmt.pos.Line) + " " + v.stmt.fn + " sets " + strings.Join(v.set, ",") + ": " + v.class
		if v.class == "VIOLATION" {
			violation(t, "%s; missing: %s", line, strings.Join(v.missing, "; "))
		} else {
			t.Log(line)
		}
	}
	t.Logf("%d outcome statements in %d storage files (%d files outside storage read): %v", len(verdicts), nStorage, nOutside, counts)
}

// goFiles parses every non-test .go file under dir that pick says to read.
func goFiles(t *testing.T, dir string, pick func(string) bool) (*token.FileSet, map[string]*ast.File) {
	t.Helper()
	fset := token.NewFileSet()
	files := map[string]*ast.File{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n == "node_modules" || n == ".git" || n == "testdata" || n == ".codegraph" || n == "web" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || !pick(path) {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		files[path] = f
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatalf("UNKNOWN: no Go file read under %s", dir)
	}
	return fset, files
}

func inStorageDir(root string) func(string) bool {
	return func(p string) bool {
		rel, _ := filepath.Rel(root, p)
		return strings.HasPrefix(rel, filepath.Join("internal", "storage")+string(filepath.Separator)) && !strings.Contains(strings.TrimPrefix(rel, filepath.Join("internal", "storage")+string(filepath.Separator)), string(filepath.Separator))
	}
}

// TestOwnerNumbersAreReadOnlyByStarts: an owner number is
// named in SQL only by a start that takes it (SET n = n + 1 ... RETURNING n),
// by a WHERE conjunct n = ?, or by its column definition. Any other read of
// it (a SELECT, a RETURNING of a statement that did not take it) lets a
// writer bind the row's current number, a fence that does nothing. A
// package-level constant that names a number (a start's RETURNING list) is
// read wherever it is used: it passes only when it is unexported and every
// use of it is part of a start that takes the number.
func TestOwnerNumbersAreReadOnlyByStarts(t *testing.T) {
	root := guardRoot()
	storageDir := filepath.Join(root, "internal", "storage")
	stmtsAll, n := stringsIn(t, storageDir)
	if n == 0 {
		t.Fatalf("UNKNOWN: no storage file read")
	}
	seen := 0
	viaConst := map[[2]string]token.Position{} // {constant, number}: where the constant names it
	takes := map[string]*regexp.Regexp{}
	for number := range outcomeFamilies {
		occ := regexp.MustCompile(`\b` + number + `\b`)
		fence := regexp.MustCompile(`(?i)\b(AND|WHERE)\s+(?:sessions\.)?` + number + `\s*(=\s*\?|>\s*0\b)`)
		def := regexp.MustCompile(`^\s*` + number + `\s+INTEGER\b`)
		take := regexp.MustCompile(number + `\s*=\s*` + number + `\s*\+\s*1`)
		takes[number] = take
		for _, s := range stmtsAll {
			locs := occ.FindAllStringIndex(s.text, -1)
			if len(locs) == 0 {
				continue
			}
			ok := make([]bool, len(s.text))
			for _, l := range fence.FindAllStringIndex(s.text, -1) {
				for i := l[0]; i < l[1]; i++ {
					ok[i] = true
				}
			}
			if def.MatchString(s.text) || take.MatchString(s.text) && stmtStart.MatchString(s.text) {
				for i := range ok {
					ok[i] = true
				}
			}
			for _, l := range locs {
				seen++
				if ok[l[0]] {
					continue
				}
				if s.constName != "" {
					if _, dup := viaConst[[2]string{s.constName, number}]; !dup {
						viaConst[[2]string{s.constName, number}] = s.pos
					}
					continue
				}
				rel, _ := filepath.Rel(root, s.pos.Filename)
				violation(t, "%s:%d %s reads %s outside a start that takes it or a WHERE %s = ?", rel, s.pos.Line, s.fn, number, number)
			}
		}
	}
	if seen == 0 {
		t.Fatalf("UNKNOWN: no owner number found in storage SQL; summary_attempt is there at least in its column definition")
	}
	t.Logf("%d owner-number occurrences read", seen)
	if len(viaConst) == 0 {
		return
	}
	names := map[string]bool{}
	var keys [][2]string
	for k := range viaConst {
		names[k[0]] = true
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i][0]+" "+keys[i][1] < keys[j][0]+" "+keys[j][1] })
	uses := constUses(t, root, storageDir, names)
	for _, k := range keys {
		name, number, pos := k[0], k[1], viaConst[k]
		rel, _ := filepath.Rel(root, pos.Filename)
		bad := 0
		if ast.IsExported(name) {
			bad++
			violation(t, "%s:%d the exported constant %s names %s: code outside storage can read it", rel, pos.Line, name, number)
		}
		if len(uses[name]) == 0 {
			bad++
			violation(t, "%s:%d the constant %s names %s and no storage code uses it, so no use shows it is a start's", rel, pos.Line, name, number)
		}
		for _, u := range uses[name] {
			if !takes[number].MatchString(u.text) || !stmtStart.MatchString(u.text) {
				bad++
				urel, _ := filepath.Rel(root, u.pos.Filename)
				violation(t, "%s:%d %s reads %s through the constant %s outside a start that takes it", urel, u.pos.Line, u.fn, number, name)
			}
		}
		if bad == 0 {
			var fns []string
			for _, u := range uses[name] {
				fns = append(fns, u.fn)
			}
			sort.Strings(fns)
			t.Logf("%s:%d the constant %s names %s; each of its %d uses is a start that takes it: %v", rel, pos.Line, name, number, len(fns), fns)
		}
	}
}

// constUse is one use of a constant: the function it is in and the string
// expression it is part of, with the package's constants resolved.
type constUse struct {
	pos  token.Position
	fn   string
	text string
}

// constUses finds, in the Go files of dir, every use of a constant named in
// names, and the string expression around it: the chain of + and
// parentheses it is part of. A use passed to a function or kept in a
// variable is an expression of its own, which names no start.
func constUses(t *testing.T, root, dir string, names map[string]bool) map[string][]constUse {
	t.Helper()
	table := constTable(t, root)
	fset, parsed := goFiles(t, dir, func(p string) bool { return filepath.Dir(p) == filepath.Clean(dir) })
	out := map[string][]constUse{}
	for path, f := range parsed {
		env := table.envFor(filepath.Dir(path), importAliases(f))
		for _, decl := range f.Decls {
			where := "<package level>"
			if fn, ok := decl.(*ast.FuncDecl); ok {
				where = fn.Name.Name
			}
			var stack []ast.Node
			ast.Inspect(decl, func(n ast.Node) bool {
				if n == nil {
					stack = stack[:len(stack)-1]
					return true
				}
				stack = append(stack, n)
				id, ok := n.(*ast.Ident)
				if !ok || !names[id.Name] || len(stack) < 2 {
					return true
				}
				switch p := stack[len(stack)-2].(type) {
				case *ast.SelectorExpr:
					if p.Sel == id {
						return true // a field or method of that name
					}
				case *ast.ValueSpec:
					if slices.Contains(p.Names, id) {
						return true // the constant's own declaration
					}
				}
				top := ast.Expr(id)
			climb:
				for i := len(stack) - 2; i >= 0; i-- {
					switch p := stack[i].(type) {
					case *ast.BinaryExpr:
						if p.Op != token.ADD {
							break climb
						}
						top = p
					case *ast.ParenExpr:
						top = p
					default:
						break climb
					}
				}
				text, _ := flatten(top, env)
				out[id.Name] = append(out[id.Name], constUse{pos: fset.Position(id.Pos()), fn: where, text: text})
				return true
			})
		}
	}
	return out
}

// stringsIn returns every constant string expression in the Go files of dir;
// the value of a package-level constant carries the constant's name.
func stringsIn(t *testing.T, dir string) (out []sqlStmt, files int) {
	t.Helper()
	fset, parsed := goFiles(t, dir, func(p string) bool { return filepath.Dir(p) == filepath.Clean(dir) })
	for _, f := range parsed {
		files++
		for _, decl := range f.Decls {
			name := "<package level>"
			var node ast.Node = decl
			constOf := map[ast.Expr]string{}
			switch d := decl.(type) {
			case *ast.FuncDecl:
				name = d.Name.Name
			case *ast.GenDecl:
				if d.Tok == token.CONST {
					for _, spec := range d.Specs {
						vs := spec.(*ast.ValueSpec)
						for i, v := range vs.Values {
							if i < len(vs.Names) {
								constOf[v] = vs.Names[i].Name
							}
						}
					}
				}
			}
			ast.Inspect(node, func(n ast.Node) bool {
				switch e := n.(type) {
				case *ast.BasicLit, *ast.BinaryExpr:
					if s, ok := flatten(e.(ast.Expr), constEnv{}); ok {
						out = append(out, sqlStmt{pos: fset.Position(e.Pos()), fn: name, text: s, constName: constOf[e.(ast.Expr)]})
						return false
					}
				}
				return true
			})
		}
	}
	return out, files
}

// claimTypes are the storage types that carry an owner number.
var claimTypes = []string{"SummaryClaim", "RefinementClaim"}

// claimMakers are the storage functions whose SQL may take an owner number
// and return it (classify), as plan v5.4 names them: the five summary
// starts, the three refinement starts, the two helpers that hold their
// statements, and the read of a batch job's stored claim.
var claimMakers = []string{"StartSummary", "StartBackfillSummary", "StartBatchSummary", "PublishRefinement", "FailRefinement",
	"StartRefinement", "ClaimRefinementResume", "RecordKeptRecording", "startSummaryIn", "scanRefinementStart", "SummaryBatchSessions"}

// claimBuilders are, for each claim type, the only functions that fill one
// (plan v5.4): the helper that reads a start's RETURNING row, and for a
// summary claim the read of a batch job's stored claim (G1). A literal of
// the type with fields is only there. A zero literal, which holds nothing,
// may stand in any storage function's error return.
var claimBuilders = map[string][]string{
	"SummaryClaim":    {"startSummaryIn", "SummaryBatchSessions"},
	"RefinementClaim": {"scanRefinementStart"},
}

// builderCallers are the only functions that may use each builder: the
// starts whose statement it reads (plan v5.4).
var builderCallers = map[string][]string{
	"startSummaryIn":      {"StartSummary", "StartBackfillSummary", "StartBatchSummary", "PublishRefinement", "FailRefinement"},
	"scanRefinementStart": {"StartRefinement", "ClaimRefinementResume", "RecordKeptRecording"},
}

// TestClaimsAreMadeOnlyByStarts: a claim type has only unexported fields
// and holds no other claim (a refinement claim keeps its summary number as
// an int, so no claim gives out another); no code outside storage makes a
// claim; inside storage a claim is filled only by its builder (a literal
// with fields, or a write of a field that holds an owner number: a Scan into
// it or an assignment), and each builder is used only by its starts.
func TestClaimsAreMadeOnlyByStarts(t *testing.T) {
	root := guardRoot()
	fset, files := goFiles(t, root, func(string) bool { return true })
	storage := inStorageDir(root)
	declared := 0
	ownerFields := map[string]bool{}  // fields of a claim type that hold an owner number
	storageFuncs := map[string]bool{} // every function and method declared in storage
	for path, f := range files {
		if !storage(path) {
			continue
		}
		for _, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok {
				storageFuncs[fn.Name.Name] = true
				continue
			}
			g, ok := decl.(*ast.GenDecl)
			if !ok || g.Tok != token.TYPE {
				continue
			}
			for _, spec := range g.Specs {
				ts := spec.(*ast.TypeSpec)
				st, ok := ts.Type.(*ast.StructType)
				if !ok || !slices.Contains(claimTypes, ts.Name.Name) {
					continue
				}
				declared++
				for _, field := range st.Fields.List {
					var names []string
					for _, name := range field.Names {
						names = append(names, name.Name)
						if name.IsExported() {
							violation(t, "%s: %s.%s is exported: a caller can make a claim up", fset.Position(name.Pos()), ts.Name.Name, name.Name)
						}
						if strings.Contains(strings.ToLower(name.Name), "attempt") {
							ownerFields[name.Name] = true
						}
					}
					if len(field.Names) == 0 {
						violation(t, "%s: %s embeds a field, whose fields a caller can set", fset.Position(field.Pos()), ts.Name.Name)
					}
					ast.Inspect(field.Type, func(n ast.Node) bool {
						if id, ok := n.(*ast.Ident); ok && slices.Contains(claimTypes, id.Name) {
							violation(t, "%s: %s.%s holds a %s: a claim gives out no other claim; it keeps the other's number as an int", fset.Position(field.Pos()), ts.Name.Name, strings.Join(names, ","), id.Name)
						}
						return true
					})
				}
			}
		}
	}
	if declared == 0 {
		t.Fatalf("UNKNOWN: no claim type declared in internal/storage")
	}
	if len(ownerFields) == 0 {
		t.Fatalf("UNKNOWN: no field of a claim type holds an owner number (a field named *attempt*); the guard cannot see a claim being filled")
	}
	// Every name on the claim lists is a storage function, so an entry for
	// a function that is gone, or renamed, fails.
	listed := slices.Clone(claimMakers)
	for builder, callers := range builderCallers {
		listed = append(append(listed, builder), callers...)
	}
	for _, builders := range claimBuilders {
		listed = append(listed, builders...)
	}
	slices.Sort(listed)
	for _, name := range slices.Compact(listed) {
		if !storageFuncs[name] {
			violation(t, "stale claim-list entry %s: no storage function has that name", name)
		}
	}
	isBuilder := func(fn string) bool {
		for _, b := range claimBuilders {
			if slices.Contains(b, fn) {
				return true
			}
		}
		return false
	}
	literals, ownerWrites, builderUses := 0, 0, 0
	for path, f := range files {
		inStorage := storage(path)
		claimType := func(e ast.Expr) string {
			switch x := e.(type) {
			case *ast.Ident:
				if inStorage && slices.Contains(claimTypes, x.Name) {
					return x.Name
				}
			case *ast.SelectorExpr:
				if id, ok := x.X.(*ast.Ident); ok && id.Name == "storage" && slices.Contains(claimTypes, x.Sel.Name) {
					return x.Sel.Name
				}
			case *ast.StarExpr:
				if inStorage {
					if id, ok := x.X.(*ast.Ident); ok && slices.Contains(claimTypes, id.Name) {
						return id.Name
					}
				}
			}
			return ""
		}
		for _, decl := range f.Decls {
			fn, _ := decl.(*ast.FuncDecl)
			where := "<package level>"
			if fn != nil {
				where = fn.Name.Name
			}
			literal := func(lit *ast.CompositeLit, typeName string) {
				literals++
				switch {
				case len(lit.Elts) == 0:
					// The zero claim, the value `var c storage.RefinementClaim`
					// also gives: it holds no session, and every claim write
					// refuses it (x_attempt > 0; the seams' "zero" cases).
				case !inStorage:
					violation(t, "%s: %s makes a %s outside storage; only a start makes one", fset.Position(lit.Pos()), where, typeName)
				case !slices.Contains(claimBuilders[typeName], where):
					violation(t, "%s: %s fills a %s; only %v fill one", fset.Position(lit.Pos()), where, typeName, claimBuilders[typeName])
				}
			}
			ownerWrite := func(e ast.Expr, how string) {
				sel, ok := e.(*ast.SelectorExpr)
				if !ok || !inStorage || !ownerFields[sel.Sel.Name] {
					return
				}
				ownerWrites++
				if !isBuilder(where) {
					violation(t, "%s: %s %s a claim's %s; only %v fill a claim", fset.Position(sel.Pos()), where, how, sel.Sel.Name, claimBuilders)
				}
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CompositeLit:
					if typeName := claimType(x.Type); typeName != "" {
						literal(x, typeName)
						return true
					}
					// Elements of a slice, array or map of claims, whose type is left out.
					var elem ast.Expr
					switch tt := x.Type.(type) {
					case *ast.ArrayType:
						elem = tt.Elt
					case *ast.MapType:
						elem = tt.Value
					}
					if typeName := claimType(elem); typeName != "" {
						for _, el := range x.Elts {
							if kv, ok := el.(*ast.KeyValueExpr); ok {
								el = kv.Value
							}
							if lit, ok := el.(*ast.CompositeLit); ok && lit.Type == nil {
								literal(lit, typeName)
							}
						}
					}
				case *ast.CallExpr:
					if typeName := claimType(x.Fun); typeName != "" && len(x.Args) == 1 {
						violation(t, "%s: %s converts a value to a %s; only %v fill one", fset.Position(x.Pos()), where, typeName, claimBuilders[typeName])
					}
				case *ast.UnaryExpr:
					if x.Op == token.AND {
						ownerWrite(x.X, "takes the address of")
					}
				case *ast.AssignStmt:
					for _, l := range x.Lhs {
						ownerWrite(l, "sets")
					}
				case *ast.IncDecStmt:
					ownerWrite(x.X, "moves")
				case *ast.Ident:
					callers, ok := builderCallers[x.Name]
					if !ok || !inStorage || fn != nil && fn.Name == x {
						return true
					}
					builderUses++
					if !slices.Contains(callers, where) {
						violation(t, "%s: %s uses %s; only %v start through it", fset.Position(x.Pos()), where, x.Name, callers)
					}
				}
				return true
			})
		}
	}
	if literals == 0 || ownerWrites == 0 || builderUses == 0 {
		t.Fatalf("UNKNOWN: read %d claim literals, %d owner-number field writes and %d builder uses; each start has some", literals, ownerWrites, builderUses)
	}
	t.Logf("read %d claim literals, %d owner-number field writes, %d builder uses; owner fields %v", literals, ownerWrites, builderUses, ownerFields)
}

// TestStartUpRecoveryRunsOnlyAtStartUp: every call of a
// start-up-only function is made from a start-up function.
func TestStartUpRecoveryRunsOnlyAtStartUp(t *testing.T) {
	root := guardRoot()
	fset, files := goFiles(t, root, func(string) bool { return true })
	calls := 0
	for _, f := range files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				name := calleeName(call)
				if !slices.Contains(startupCallees, name) && !(name == "init" && isMethodCall(call)) {
					return true
				}
				calls++
				if !slices.Contains(startupCallers, fn.Name.Name) {
					violation(t, "%s: %s calls %s, which runs only at start-up", fset.Position(call.Pos()), fn.Name.Name, name)
				}
				return true
			})
		}
	}
	if calls == 0 {
		t.Fatalf("UNKNOWN: no call of a start-up-only function found")
	}
	t.Logf("%d calls of start-up-only functions read", calls)
}

// listedCallers: an allow-listed writer that takes no number is called only
// from the places its reason names, so a new caller does not
// join the no-number list unseen. Keys are "<file relative to root>:<func>".
var listedCallers = map[string][]string{
	"UpdateTitle": {"internal/server/api.go:registerAPIRoutes", "internal/session/manager.go:ManualStartSession"},
}

func TestAllowListedWritersHaveOnlyTheirCallers(t *testing.T) {
	root := guardRoot()
	fset, files := goFiles(t, root, func(string) bool { return true })
	calls := map[string]int{}
	for path, f := range files {
		rel, _ := filepath.Rel(root, path)
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || !isMethodCall(call) {
					return true
				}
				name := calleeName(call)
				allowed, listed := listedCallers[name]
				if !listed {
					return true
				}
				calls[name]++
				if !slices.Contains(allowed, rel+":"+fn.Name.Name) {
					violation(t, "%s: %s calls %s, whose no-number reason names only %v", fset.Position(call.Pos()), fn.Name.Name, name, allowed)
				}
				return true
			})
		}
	}
	for name, allowed := range listedCallers {
		if calls[name] < len(allowed) {
			violation(t, "UNKNOWN or stale: %d calls of %s found, %d callers listed", calls[name], name, len(allowed))
		}
	}
	t.Logf("calls read: %v", calls)
}

func isMethodCall(call *ast.CallExpr) bool {
	_, ok := call.Fun.(*ast.SelectorExpr)
	return ok
}

func calleeName(call *ast.CallExpr) string {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return fn.Name
	case *ast.SelectorExpr:
		return fn.Sel.Name
	}
	return ""
}

// TestEveryOutcomeColumnIsClassified: every sessions column
// named like an outcome is in a family, is an owner number, or is listed as
// not an outcome with its reason, so a new column is not left unchecked.
func TestEveryOutcomeColumnIsClassified(t *testing.T) {
	root := guardRoot()
	all, _ := stringsIn(t, filepath.Join(root, "internal", "storage"))
	col := regexp.MustCompile(`^\s*([a-z_]+)\s+(TEXT|INTEGER|REAL|BLOB)\b`)
	like := regexp.MustCompile(`^(refine|summar|title|speaker)`)
	found := 0
	for _, s := range all {
		if s.fn != "<package level>" {
			continue
		}
		m := col.FindStringSubmatch(s.text)
		if m == nil {
			continue
		}
		found++
		name := m[1]
		if !like.MatchString(name) {
			continue
		}
		_, number := outcomeFamilies[name]
		inFamily := false
		for _, cols := range outcomeFamilies {
			inFamily = inFamily || slices.Contains(cols, name)
		}
		if !number && !inFamily && notOutcome[name] == "" {
			rel, _ := filepath.Rel(root, s.pos.Filename)
			violation(t, "%s:%d the sessions column %s is in no outcome family and not listed as not an outcome", rel, s.pos.Line, name)
		}
	}
	if found < 20 {
		t.Fatalf("UNKNOWN: read %d column definitions; sessionColumns has more", found)
	}
}
