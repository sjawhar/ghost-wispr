package session

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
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

// TestEveryPhaseSwitchNamesEveryPhase fails if a switch in the package that
// names one phase of the meeting (phase.go) leaves another out, or takes a
// default: a phase added later would then be read as an old one by a reader
// that never decided what it means. Phase.String, which names them all, is
// the control: it must pass.
func TestEveryPhaseSwitchNamesEveryPhase(t *testing.T) {
	want := make([]string, 0, len(phases))
	for _, phase := range phases {
		want = append(want, phaseConstName(phase))
	}
	slices.Sort(want)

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
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		files = append(files, file)
	}
	switches := 0
	for _, file := range files {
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
					if name, ok := expr.(*ast.Ident); ok && strings.HasPrefix(name.Name, "Phase") {
						named = append(named, name.Name)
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
				t.Errorf("the switch over the meeting's phase at %s takes a default: a phase added later would be read as one of these", where)
			}
			if !slices.Equal(named, want) {
				t.Errorf("the switch over the meeting's phase at %s names %v; want every phase, %v", where, named, want)
			}
			return true
		})
	}
	if switches < 2 {
		t.Fatalf("control: %d switch(es) over the meeting's phase were read; the package has more", switches)
	}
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
