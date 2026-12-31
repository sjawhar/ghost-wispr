package session

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// expectPhase fails the test unless the manager reports session want in
// phase phase, so a failure names both answers.
func expectPhase(t *testing.T, manager *Manager, what, want string, phase Phase) {
	t.Helper()
	gotID, gotPhase := manager.MeetingPhase()
	if gotID != want || gotPhase != phase {
		t.Errorf("%s the manager reports session %q in phase %s; want %q in %s", what, gotID, gotPhase, want, phase)
	}
}

// TestTheMeetingPhaseNamesTheStateOfTheMeeting fails if MeetingPhase, which
// replaces EndingSession, reads a state of the meeting as another: the
// roster of joined agents asks it both of its questions (is this meeting one
// to join, and does it store the words heard now), which have different
// answers in one of these phases. An agent that joins while a meeting is
// ending listens to the next recorder session, not to the one that is going,
// whose join would end at once, at the close time, before it was made.
// The end is held in the recorder, which it calls while it holds the claim.
func TestTheMeetingPhaseNamesTheStateOfTheMeeting(t *testing.T) {
	store := newStoreMock()
	recorder := &recorderMock{}
	entered, release := blockFirstEnd(recorder)
	manager := NewManager(store, recorder, nil, &hubMock{}, NewDetector(time.Hour), 0)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := manager.StopBackground(ctx); err != nil {
			t.Errorf("stop the background work: %v", err)
		}
	})

	expectPhase(t, manager, "with no session started,", "", PhaseNone)
	if err := manager.ensureSessionStarted(time.Now().UTC()); err != nil {
		t.Fatalf("start session: %v", err)
	}
	sessionID := manager.currentSession()
	expectPhase(t, manager, "while the session records and no end has begun,", sessionID, PhaseRecording)

	ended := make(chan error, 1)
	go func() { ended <- manager.endCurrentSession(context.Background()) }()
	waitClosed(t, entered, "the end to reach the recorder")

	expectPhase(t, manager, "while the end holds the recorder,", sessionID, PhaseEnding)
	if active, _ := manager.ActiveSession(); active != sessionID {
		t.Errorf("ActiveSession = %q while the end runs, want the ending session %q", active, sessionID)
	}

	close(release)
	if err := <-ended; err != nil {
		t.Fatalf("end session: %v", err)
	}
	expectPhase(t, manager, "once the end has returned,", "", PhaseNone)
	if active, _ := manager.ActiveSession(); active != "" {
		t.Errorf("ActiveSession = %q once the end has returned, want no session", active)
	}
}

// TestAnEndThatFailedAfterTheRecordingClosedIsItsOwnPhase fails if the
// manager reports a meeting whose end failed after it stored the close time,
// and which waits for its retry, as one recording. The retry ends the
// session at that close time, so an agent that joins in between and listens
// to the session would be over at once, with a leave before its join; but
// the session does store the words heard, which the roster's other question
// asks. Before, one boolean answered both. The retry that writes the end is
// the control: the meeting is then over.
func TestAnEndThatFailedAfterTheRecordingClosedIsItsOwnPhase(t *testing.T) {
	store := newStoreMock()
	recorder := &recorderMock{endErr: errors.New("encode the recording: no space left on device")}
	manager := NewManager(store, recorder, nil, &hubMock{}, NewDetector(time.Hour), 0)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := manager.StopBackground(ctx); err != nil {
			t.Errorf("stop the background work: %v", err)
		}
	})
	if err := manager.ensureSessionStarted(time.Now().UTC()); err != nil {
		t.Fatalf("start session: %v", err)
	}
	sessionID := manager.currentSession()

	if err := manager.endCurrentSession(context.Background()); err == nil {
		t.Fatal("the end saved a recording the recorder could not save")
	}
	expectPhase(t, manager, "while the end that failed to save its recording waits to be retried,", sessionID, PhaseEndFailedRecording)
	if active, _ := manager.ActiveSession(); active != sessionID {
		t.Fatalf("ActiveSession = %q after the failed end, want %q still current", active, sessionID)
	}

	recorder.mu.Lock()
	recorder.endErr = nil
	recorder.mu.Unlock()
	if err := manager.endCurrentSession(context.Background()); err != nil {
		t.Fatalf("retry the end: %v", err)
	}
	expectPhase(t, manager, "control: once the retried end has written the session's end,", "", PhaseNone)
}

// TestAFailedEndThatKeepsTheSessionSealedStoresNoWords fails if the state
// pull request #347 adds, a failed end onto which capture resumed and which
// keeps the session sealed (PhaseEndFailedSealed), is read as another by
// MeetingPhase or by its readers: it names the session, still current, and
// in it no flush stores the words heard, which wait in the buffer, and the
// recorder holds them for the next session. Nothing on this branch reaches
// the state (ResumeCapture does on #347's), so the test sets it; whichever of
// the support pull request and #347 lands second carries the test that
// reaches it through ResumeCapture.
func TestAFailedEndThatKeepsTheSessionSealedStoresNoWords(t *testing.T) {
	store := newStoreMock()
	manager := NewManager(store, &recorderMock{}, nil, &hubMock{}, NewDetector(time.Hour), 0)
	if err := manager.ensureSessionStarted(time.Now().UTC()); err != nil {
		t.Fatalf("start session: %v", err)
	}
	sessionID := manager.currentSession()
	manager.mu.Lock()
	manager.failedEnd = sessionEnd{sessionID: sessionID, closeStored: true}
	manager.mu.Unlock()
	expectPhase(t, manager, "control: after a failed end with capture not resumed onto it,", sessionID, PhaseEndFailedRecording)

	manager.mu.Lock()
	manager.sealedSession = sessionID // what #347's ResumeCapture keeps after the failed end
	manager.mu.Unlock()
	expectPhase(t, manager, "after a failed end that keeps the session sealed,", sessionID, PhaseEndFailedSealed)
	manager.buffer.AddWords(spokenWord("a word heard after the resume"))
	if err := manager.flushBuffer(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if text := segmentText(t, store, sessionID); text != "" {
		t.Errorf("the sealed session stored %q; want nothing stored in it", text)
	}
	manager.mu.Lock()
	waiting, idle := manager.buffer.Len(), manager.noSessionTakesWordsLocked()
	manager.mu.Unlock()
	if waiting == 0 {
		t.Error("the word heard after the resume left the buffer; want it waiting for the next session")
	}
	if !idle {
		t.Error("the recorder holds no preroll for the next session while the sealed session takes no words")
	}
}

// TestEveryPhaseSwitchNamesEveryPhase fails if a switch that names one phase
// of the meeting (phase.go) leaves another out, or takes a default: a phase
// added later would then be read as an old one by a reader that never
// decided what it means. It reads every package of the app, not this one
// alone, since a reader outside it names the phases as session.PhaseX. It
// takes the phases from the package's own source, not from the phases list,
// and fails if the list leaves one out: a constant in neither the list nor
// Phase.String is named by nothing the readers are checked against, and
// every reader would pass without it. It also fails if a reader known to
// decide by the phase no longer switches over it, which every other check
// here is blind to: each of those reads a switch that is there.
//
// What it cannot see, so a reader of these shapes must bring a test of its
// own: a reader that decides by the phase without a switch (an if, an ==,
// a || chain or a map), or with a case that holds an expression rather
// than the phase's name (switch { case phase == meeting.PhaseNone: });
// a phase named through a third package's constant, since the constants it
// reads are those of the reader's own directory; a phase held in a var
// rather than a const; a constant declared inside a function rather than
// at the top of a file (const none = meeting.PhaseNone in the reader's
// body); and a phase declared in this package with neither the type Phase,
// nor a Phase value, nor a name beginning with Phase. Phase.String, which
// names them all, is the control: it must pass.
func TestEveryPhaseSwitchNamesEveryPhase(t *testing.T) {
	fset := token.NewFileSet()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("list the package: %v", err)
	}
	var files []*ast.File
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		files = append(files, parsePhaseFile(t, fset, path, nil))
	}

	want := declaredPhases(files)
	if len(want) == 0 {
		t.Fatalf("control: the package declares no constant of type Phase; %d file(s) were read", len(files))
	}
	listed := make([]string, 0, len(phases))
	for _, phase := range phases {
		listed = append(listed, phaseConstName(phase))
	}
	slices.Sort(listed)
	if !slices.Equal(want, listed) {
		t.Errorf("the package declares the phases %v; the phases list and Phase.String name %v (phase.go): a phase in neither is checked against no reader", want, listed)
	}

	app := appFiles(t, fset)
	findings, switches := phaseSwitches(fset, app, want)
	for _, finding := range findings {
		t.Error(finding)
	}
	if switches < 2 {
		t.Fatalf("control: %d switch(es) over the meeting's phase were read; the app has more", switches)
	}
	// This package's own readers write a bare PhaseX, which is the phase
	// only here (phaseScope.bare): each must still be read as a switch.
	readers := []string{"noSessionTakesWordsLocked", "flushBuffer", "String", "MeetingPhase"}
	var own []*ast.File
	for _, file := range app {
		if strings.Contains(filepath.ToSlash(phaseFile(fset, file)), "/internal/session/") {
			own = append(own, file)
		}
	}
	if _, ownSwitches := phaseSwitches(fset, own, want); ownSwitches < len(readers) {
		t.Errorf("control: %d switch(es) over the meeting's phase were read in the %d file(s) of this package, where %d readers switch over it: a bare PhaseX here must name the phase", ownSwitches, len(own), len(readers))
	}

	// The control for a reader outside this package, which names the phases
	// as session.PhaseX: the check must read that switch, and say it leaves
	// the other phases out. No package of the app reads a phase that way yet
	// (pull request #348 does), so this source stands for one.
	outside := parsePhaseFile(t, fset, "outside_the_package.go", `package other

import "github.com/sjawhar/ghost-wispr/internal/session"

func readsOnePhase(phase session.Phase) bool {
	switch phase {
	case session.PhaseNone:
		return true
	}
	return false
}
`)
	outsideFindings, outsideSwitches := phaseSwitches(fset, []*ast.File{outside}, want)
	if outsideSwitches != 1 {
		t.Errorf("control: a switch outside the package, which names session.PhaseNone, was read as %d switch(es) over the meeting's phase", outsideSwitches)
	}
	if len(outsideFindings) != 1 {
		t.Errorf("control: a switch outside the package that names one phase of %d was read as %v; want one finding, that it leaves the others out", len(want), outsideFindings)
	}

	// A switch that is gone is a reader the findings above cannot see:
	// each one checks a switch that is there. These functions decide by the
	// meeting's phase, and a merge or an edit that takes the switch out of
	// one of them leaves it deciding by something else (a merge with pull
	// request #347 resolves noSessionTakesWordsLocked to a boolean
	// expression, which compiles and passes every other test).
	for _, reader := range readers {
		if !switchesOnAPhase(files, reader, want) {
			t.Errorf("%s decides by the meeting's phase, and no switch in it names one: a reader that stopped switching over the phase decides every phase the same way", reader)
		}
	}
	// The control for the same reader through a constant of its own, which
	// decides a phase without writing the phase's name.
	alias := parsePhaseFile(t, fset, "outside_through_a_constant.go", `package other

import "github.com/sjawhar/ghost-wispr/internal/session"

const startingPhase = session.PhaseStarting

func readsOnePhaseByAnotherName(phase session.Phase) bool {
	switch phase {
	case startingPhase:
		return true
	}
	return false
}
`)
	aliasFindings, aliasSwitches := phaseSwitches(fset, []*ast.File{alias}, want)
	if aliasSwitches != 1 {
		t.Errorf("control: a switch outside the package, on a constant of its own declared from session.PhaseStarting, was read as %d switch(es) over the meeting's phase", aliasSwitches)
	}
	if len(aliasFindings) != 1 {
		t.Errorf("control: a switch outside the package that names one phase of %d through a constant of its own was read as %v; want one finding, that it leaves the others out", len(want), aliasFindings)
	}

	// The control for a reader that imports this package under a name of
	// its own, which is ordinary Go: the phases are named through it.
	renamed := parsePhaseFile(t, fset, "outside_under_another_import_name.go", `package other

import meeting "github.com/sjawhar/ghost-wispr/internal/session"

func readsOnePhaseOfTheMeeting(phase meeting.Phase) bool {
	switch phase {
	case meeting.PhaseNone:
		return true
	}
	return false
}
`)
	renamedFindings, renamedSwitches := phaseSwitches(fset, []*ast.File{renamed}, want)
	if renamedSwitches != 1 {
		t.Errorf("control: a switch outside the package, which imports it as meeting and names meeting.PhaseNone, was read as %d switch(es) over the meeting's phase", renamedSwitches)
	}
	if len(renamedFindings) != 1 {
		t.Errorf("control: a switch outside the package that names one phase of %d through a renamed import was read as %v; want one finding, that it leaves the others out", len(want), renamedFindings)
	}

	// The control for two files of one package that name this package
	// differently, which Go allows: a file that renames the import and
	// reads no phase must not silence a reader in a sibling file that uses
	// the plain name.
	plain := parsePhaseFile(t, fset, filepath.Join("sibling", "reader.go"), `package other

import "github.com/sjawhar/ghost-wispr/internal/session"

func readsOnePhaseOfTheMeeting(phase session.Phase) bool {
	switch phase {
	case session.PhaseNone:
		return true
	}
	return false
}
`)
	sibling := parsePhaseFile(t, fset, filepath.Join("sibling", "renames.go"), `package other

import meeting "github.com/sjawhar/ghost-wispr/internal/session"

func holdsAPhase(phase meeting.Phase) meeting.Phase { return phase }
`)
	siblingFindings, siblingSwitches := phaseSwitches(fset, []*ast.File{plain, sibling}, want)
	if siblingSwitches != 1 {
		t.Errorf("control: a switch on session.PhaseNone, beside a file of the same package that imports this one as meeting, was read as %d switch(es) over the meeting's phase", siblingSwitches)
	}
	if len(siblingFindings) != 1 {
		t.Errorf("control: a switch that names one phase of %d, beside a file of the same package that renames the import, was read as %v; want one finding, that it leaves the others out", len(want), siblingFindings)
	}

	// The control for a reader outside this package that declares a
	// constant of its own under a phase's name: outside this package, and
	// without a dot import, a bare PhaseX is that package's own name, and
	// names a phase only when declared from one.
	shadow := parsePhaseFile(t, fset, "outside_with_a_phase_name_of_its_own.go", `package other

import "github.com/sjawhar/ghost-wispr/internal/session"

const PhaseEnding session.Phase = 42

const PhaseOfThisPackage = session.PhaseStarting

func readsFivePhasesAndAConstantOfItsOwn(phase session.Phase) bool {
	switch phase {
	case session.PhaseNone, PhaseOfThisPackage, session.PhaseRecording, session.PhaseEndFailedRecording, session.PhaseEndFailedSealed, PhaseEnding:
		return true
	}
	return false
}
`)
	shadowFindings, shadowSwitches := phaseSwitches(fset, []*ast.File{shadow}, want)
	if shadowSwitches != 1 {
		t.Errorf("control: a switch outside the package on five phases and a constant of its own named PhaseEnding was read as %d switch(es) over the meeting's phase", shadowSwitches)
	}
	if len(shadowFindings) != 1 || !strings.Contains(strings.Join(shadowFindings, " "), "names [PhaseEndFailedRecording PhaseEndFailedSealed PhaseNone PhaseRecording PhaseStarting]") {
		t.Errorf("control: a switch outside the package on five phases (one through a Phase-named constant declared from PhaseStarting) and a constant of its own named PhaseEnding, which is not the phase, was read as %v; want one finding, that it names the five and leaves PhaseEnding out", shadowFindings)
	}
}

// phaseSwitches reads every switch in files that names a phase of the
// meeting, and returns what is wrong with each and how many it read: a
// switch that takes a default, or that leaves a phase of want out, is a
// finding. A reader in this package names the phases as PhaseX, one outside
// it as meeting.PhaseX, under whatever name its own file's import gives
// this package.
func phaseSwitches(fset *token.FileSet, files []*ast.File, want []string) (findings []string, switches int) {
	scopes := phaseScopes(fset, files)
	for _, file := range files {
		local := scopes[phaseFile(fset, file)]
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
					if name, ok := phaseName(expr, local); ok {
						named = append(named, name)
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
				findings = append(findings, fmt.Sprintf("the switch over the meeting's phase at %s takes a default: a phase added later would be read as one of these", where))
			}
			if !slices.Equal(named, want) {
				findings = append(findings, fmt.Sprintf("the switch over the meeting's phase at %s names %v; want every phase, %v", where, named, want))
			}
			return true
		})
	}
	return findings, switches
}

// switchesOnAPhase reports whether the function named name, in files,
// switches over the meeting's phase: a case of a switch in it names one of
// want. A reader known to decide by the phase that no longer switches over
// it is one every other check here is blind to, since each of those reads
// the switches that are there.
func switchesOnAPhase(files []*ast.File, name string, want []string) bool {
	found := false
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != name {
				continue
			}
			ast.Inspect(fn, func(node ast.Node) bool {
				stmt, ok := node.(*ast.SwitchStmt)
				if !ok {
					return true
				}
				for _, item := range stmt.Body.List {
					clause, ok := item.(*ast.CaseClause)
					if !ok {
						continue
					}
					for _, expr := range clause.List {
						if phase, ok := phaseName(expr, nil); ok && slices.Contains(want, phase) {
							found = true
							return false
						}
					}
				}
				return true
			})
		}
	}
	return found
}

// phaseScope is what one file calls the phases it reads: the name that file
// gives this package in its own imports, which a renamed import changes
// (import meeting ".../internal/session"), whether a bare PhaseX names this
// package's phase there, and the constants declared from a phase that it
// can see.
type phaseScope struct {
	pkg string
	// bare is a file of this package, or one that imports it with a dot:
	// only there is a bare PhaseX the phase of that name. Anywhere else it
	// is that package's own name, a phase only when declared from one.
	bare bool
	// own is each constant this file declares from a phase. A file is
	// compiled with its own declarations, whichever build alternative it
	// is, so it reads its own constants before the package's.
	own map[string]string
	// aliases is each constant of the package declared from a phase, shared
	// by the files of its directory. Build alternatives (phase_linux.go,
	// phase_windows.go) may declare one name from different phases: that
	// name is "", which names no phase, because no file but the one that
	// declares it can know which alternative it is compiled with. In own,
	// "" is a constant this file declares from such a name.
	aliases map[string]string
}

// phaseName is the name of the phase expr names, as a reader writes it:
// PhaseX in this package (or through a dot import), meeting.PhaseX in a
// package that imports this one under the name meeting, or the name of a
// constant declared from one of those (scope.own, then scope.aliases),
// which names the phase without writing its name, whatever that name is. A
// constant that build alternatives declare from different phases names
// none. A nil scope is this package's own.
func phaseName(expr ast.Expr, scope *phaseScope) (string, bool) {
	switch named := expr.(type) {
	case *ast.Ident:
		if strings.HasPrefix(named.Name, "Phase") && (scope == nil || scope.bare) {
			return named.Name, true
		}
		phase, declared := phaseConstant(named, scope)
		return phase, declared && phase != ""
	case *ast.SelectorExpr:
		if scope == nil || scope.pkg == "" {
			return "", false
		}
		pkg, ok := named.X.(*ast.Ident)
		return named.Sel.Name, ok && pkg.Name == scope.pkg && strings.HasPrefix(named.Sel.Name, "Phase")
	}
	return "", false
}

// phaseConstant is the phase of the constant expr names in scope, and
// whether expr is one declared from a phase: "" when build alternatives
// declare it from different phases.
func phaseConstant(expr ast.Expr, scope *phaseScope) (phase string, declared bool) {
	ident, ok := expr.(*ast.Ident)
	if !ok || scope == nil {
		return "", false
	}
	if phase, declared = scope.own[ident.Name]; declared {
		return phase, true
	}
	phase, declared = scope.aliases[ident.Name]
	return phase, declared
}

// joinPhase is what a constant names once a declaration of it from phase
// is read, where it named old if had: one phase while every declaration
// read gives that phase, and "" once two give different ones, or one gives
// "". A name never leaves "", so phaseScopes ends.
func joinPhase(old string, had bool, phase string) string {
	if had && old != phase {
		return ""
	}
	return phase
}

// phaseScopes reads what each file calls the phases: the name that file
// gives this package in its own imports, and each constant declared from a
// phase (const startingPhase = meeting.PhaseStarting, or from another such
// constant), which decides a phase without writing the phase's name. The
// import name is each file's own, because Go lets two files of one package
// name the same import differently, and one file's renamed import must not
// silence the readers of the others. Constants are each file's own first,
// then the directory's, as the package shares them. A name that two files
// of one directory declare from different phases, as build alternatives
// can, names no phase but in the file that declares it: a reader elsewhere
// that relies on it is a finding, never a pass. The scopes are keyed by
// file name.
func phaseScopes(fset *token.FileSet, files []*ast.File) map[string]*phaseScope {
	const path = `"github.com/sjawhar/ghost-wispr/internal/session"`
	aliases := map[string]map[string]string{}
	scopes := map[string]*phaseScope{}
	for _, file := range files {
		dir := phaseDir(fset, file)
		if aliases[dir] == nil {
			aliases[dir] = map[string]string{}
		}
		scope := &phaseScope{bare: phaseInThisPackage(dir), own: map[string]string{}, aliases: aliases[dir]}
		for _, imported := range file.Imports {
			if imported.Path == nil || imported.Path.Value != path {
				continue
			}
			if imported.Name != nil {
				scope.pkg = imported.Name.Name
				scope.bare = scope.bare || imported.Name.Name == "."
				continue
			}
			scope.pkg = "session"
		}
		scopes[phaseFile(fset, file)] = scope
	}
	// Each pass reads every declaration again until none changes what a
	// name names. A name only moves from unknown to one phase to "", so the
	// passes end.
	for grew := true; grew; {
		grew = false
		for _, file := range files {
			scope := scopes[phaseFile(fset, file)]
			for _, decl := range file.Decls {
				gen, ok := decl.(*ast.GenDecl)
				if !ok || gen.Tok != token.CONST {
					continue
				}
				for _, spec := range gen.Specs {
					value, ok := spec.(*ast.ValueSpec)
					if !ok || len(value.Names) != len(value.Values) {
						continue
					}
					for i, name := range value.Names {
						if scope.bare && strings.HasPrefix(name.Name, "Phase") {
							continue
						}
						phase, ok := phaseName(value.Values[i], scope)
						if _, declared := phaseConstant(value.Values[i], scope); !ok && !declared {
							continue
						}
						for _, names := range []map[string]string{scope.own, scope.aliases} {
							old, had := names[name.Name]
							if next := joinPhase(old, had, phase); !had || next != old {
								names[name.Name] = next
								grew = true
							}
						}
					}
				}
			}
		}
	}
	return scopes
}

// phaseDir is the directory of file, which is its package's.
func phaseDir(fset *token.FileSet, file *ast.File) string {
	return filepath.Dir(fset.Position(file.Pos()).Filename)
}

// phaseInThisPackage is whether dir, a file's directory, is this package's:
// internal/session, as appFiles reads it from the module's root.
func phaseInThisPackage(dir string) bool {
	return filepath.Base(dir) == "session" && filepath.Base(filepath.Dir(dir)) == "internal"
}

// phaseFile is the name of file, which keys the scope it reads phases in.
func phaseFile(fset *token.FileSet, file *ast.File) string {
	return fset.Position(file.Pos()).Filename
}

// appFiles parses every file of the app that is not a test, from the
// module's root: a reader of the meeting's phase in any package is read.
func appFiles(t *testing.T, fset *token.FileSet) []*ast.File {
	t.Helper()
	root := filepath.Join("..", "..")
	var files []*ast.File
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", "node_modules", "testdata", "vendor":
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		files = append(files, parsePhaseFile(t, fset, path, nil))
		return nil
	})
	if err != nil {
		t.Fatalf("read the app: %v", err)
	}
	if len(files) == 0 {
		t.Fatalf("control: no file of the app was read under %s", root)
	}
	return files
}

// parsePhaseFile parses one file, src when it is not nil, and fails t if it
// cannot: a file the check cannot read is a reader it cannot see.
func parsePhaseFile(t *testing.T, fset *token.FileSet, path string, src any) *ast.File {
	t.Helper()
	file, err := parser.ParseFile(fset, path, src, 0)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return file
}

// phaseConstName is the name of phase's constant, as the source writes it.
func phaseConstName(phase Phase) string {
	parts := strings.Split(phase.String(), "_")
	name := "Phase"
	for _, part := range parts {
		name += strings.ToUpper(part[:1]) + part[1:]
	}
	return name
}

// declaredPhases lists, sorted, the names of the package's constants of type
// Phase, as its source declares them: the ones that name the type, those a
// const block carries the type on to (iota), those given a Phase value, and
// those whose name begins with Phase, which an untyped constant used as a
// phase does (var _ Phase = PhaseX compiles, and a switch over the phase
// can name it). It reads what a phase added later is named by, whether or
// not anyone added it to the phases list or to Phase.String.
func declaredPhases(files []*ast.File) []string {
	var names []string
	for _, file := range files {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			// A spec with neither a type nor a value repeats the one before
			// it, as iota does, so the type carries down the block.
			phaseTyped := false
			for _, spec := range gen.Specs {
				value, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				switch {
				case value.Type != nil:
					name, ok := value.Type.(*ast.Ident)
					phaseTyped = ok && name.Name == "Phase"
				case len(value.Values) != 0:
					phaseTyped = isPhaseValue(value.Values)
				}
				for _, name := range value.Names {
					if phaseTyped || strings.HasPrefix(name.Name, "Phase") {
						names = append(names, name.Name)
					}
				}
			}
		}
	}
	slices.Sort(names)
	return names
}

// isPhaseValue reports whether values, a constant's, give it the type Phase
// with no type written: a Phase conversion (Phase(7)), or an expression that
// names a constant of that type (PhaseNone + 100), whose type Go carries to
// the constant declared from it.
func isPhaseValue(values []ast.Expr) bool {
	phase := false
	for _, value := range values {
		ast.Inspect(value, func(node ast.Node) bool {
			name, ok := node.(*ast.Ident)
			if !ok || !strings.HasPrefix(name.Name, "Phase") {
				return true
			}
			// Phase(7) names the type, PhaseNone a constant of it: both
			// make the constant declared from them one of the phases.
			phase = true
			return false
		})
	}
	return phase
}

// TestAMeetingWhoseStartIsUnderWayNamesNoSession fails if MeetingPhase,
// while a session start is under way, names the id the start claimed: the
// start may find that id taken and move to the next (startSession), so the
// roster of joined agents (pull request #348), which reads this answer to
// bind a join, would bind it to a session that never exists. It must
// answer PhaseStarting with no session, as SettledSession does. The start
// is held in the recorder, which it calls once it has claimed the id; the
// id ActiveSession names meanwhile is the control that one is claimed, and
// the settled start, which MeetingPhase then names, is the control after.
func TestAMeetingWhoseStartIsUnderWayNamesNoSession(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	held := false
	recorder := &recorderMock{startHook: func() {
		if !held {
			held = true
			close(entered)
			<-release
		}
	}}
	manager := NewManager(newStoreMock(), recorder, nil, &hubMock{}, NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })

	started := make(chan error, 1)
	go func() { started <- manager.ensureSessionStarted(time.Now().UTC()) }()
	waitClosed(t, entered, "the start to reach the recorder")
	claimed, _ := manager.ActiveSession()
	if claimed == "" {
		t.Fatal("control: no id is claimed while the start is held in the recorder")
	}
	expectPhase(t, manager, "while the start of "+claimed+" is under way,", "", PhaseStarting)

	close(release)
	if err := <-started; err != nil {
		t.Fatalf("start session: %v", err)
	}
	expectPhase(t, manager, "control: once the start has settled,", manager.currentSession(), PhaseRecording)
}
