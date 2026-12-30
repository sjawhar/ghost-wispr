package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/audio/audiotest"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

const (
	skillDir = "../../.opencode/skills/ghost-wispr"
	runsDir  = "testdata/runs"
)

// TestMain silences the unit, which logs each store it opens and each read it
// serves, and lets its stores skip their flushes: no store here outlives its
// test, and a busy disk makes the flushes of opening one slow. The unit's
// server links the microphone's code, so audiotest.Main runs the tests.
func TestMain(m *testing.M) {
	storage.SkipFlushesForTests()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	audiotest.Main(m)
}

func loadSuite(t *testing.T) *suite {
	t.Helper()
	s, err := readSuite(skillDir, runsDir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// eachEval runs check for each eval side by side, and returns when all ended.
func eachEval(t *testing.T, s *suite, check func(*testing.T, *eval)) {
	t.Helper()
	t.Run("evals", func(t *testing.T) {
		for i := range s.evals {
			t.Run(s.evals[i].name(), func(t *testing.T) {
				t.Parallel()
				check(t, &s.evals[i])
			})
		}
	})
}

// TestTheSkillsEvalsPass grades the recorded runs of each eval against what
// the eval expects now, with each request of a run served again by this
// build's API. An eval with no recorded run fails: nothing was measured.
func TestTheSkillsEvalsPass(t *testing.T) {
	s := loadSuite(t)
	files, err := filepath.Glob(filepath.Join(runsDir, "eval-*.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range files {
		if !slices.ContainsFunc(s.evals, func(e eval) bool { return path == runFile(runsDir, e.ID) }) {
			t.Errorf("%s holds runs of an eval that evals.json does not hold: delete it", path)
		}
	}
	var graded atomic.Int64
	eachEval(t, s, func(t *testing.T, e *eval) {
		for _, problem := range s.gradeEval(t.TempDir(), e) {
			t.Error(problem)
		}
		if record := s.runs[e.ID]; record != nil {
			t.Logf("%d runs of %s, recorded %s", len(record.Runs), record.Model, record.RecordedAt)
			graded.Add(int64(len(record.Runs)))
		}
	})
	t.Logf("%d evals, %d recorded runs graded", len(s.evals), graded.Load())
}

// TestTheTriggerQueriesLoadTheSkill grades which of the trigger queries made
// a model read the skill from its description.
func TestTheTriggerQueriesLoadTheSkill(t *testing.T) {
	s := loadSuite(t)
	for _, problem := range s.gradeTriggers() {
		t.Error(problem)
	}
	t.Logf("%d trigger queries, recorded with %s at %s", len(s.triggers), s.triggerRuns.Model, s.triggerRuns.RecordedAt)
}

// TestAChangedExpectedAnswerFails changes one expected answer at a time and
// wants the grade to fail on it: without this, an expectation that nothing
// reads would pass for ever.
func TestAChangedExpectedAnswerFails(t *testing.T) {
	s := loadSuite(t)
	var changes atomic.Int64
	eachEval(t, s, func(t *testing.T, e *eval) {
		replays, err := s.replay(t.TempDir(), e)
		if err != nil {
			t.Fatal(err)
		}
		// Runs that fail already would fail with any change, and show nothing.
		if len(s.grade(e, replays)) > 0 {
			t.Fatal("UNKNOWN: the eval fails unchanged, so no change of it was tested")
		}
		changesOf := truthChanges(e)
		// Another search's meeting contradicts nothing in the meeting set: only
		// the runs can refuse it.
		for i := range s.evals {
			if o := &s.evals[i]; o.ID != e.ID && e.Truth.Sends == nil && o.Truth.Sends == nil {
				changesOf["the meeting of "+o.name()] = func(e *eval) { e.Truth = o.Truth }
			}
		}
		for name, change := range changesOf {
			changes.Add(1)
			changed := e.clone()
			change(&changed)
			if problems := s.grade(&changed, replays); len(problems) == 0 {
				t.Errorf("the runs still pass with %s changed", name)
			}
		}
	})
	if len(s.gradeTriggers()) > 0 {
		t.Fatal("UNKNOWN: the trigger runs fail unchanged, so no change of a query was tested")
	}
	for i := range s.triggers {
		changes.Add(1)
		s.triggers[i].ShouldTrigger = !s.triggers[i].ShouldTrigger
		if problems := s.gradeTriggers(); len(problems) == 0 {
			t.Errorf("the trigger runs still pass with should_trigger flipped for %q", s.triggers[i].Query)
		}
		s.triggers[i].ShouldTrigger = !s.triggers[i].ShouldTrigger
	}
	if n := changes.Load(); n < int64(len(s.evals)+len(s.triggers)) {
		t.Fatalf("UNKNOWN: only %d expected answers were changed for %d evals and %d queries", n, len(s.evals), len(s.triggers))
	}
	t.Logf("%d changed expected answers, each one caught", changes.Load())
}

// truthChanges names one change for each expected answer that e holds.
func truthChanges(e *eval) map[string]func(*eval) {
	changes := map[string]func(*eval){
		"the expected output": func(e *eval) { e.ExpectedOutput += ", twice" },
		"the session id":      func(e *eval) { e.Truth.SessionID = "20250101000000" },
		"the date":            func(e *eval) { e.Truth.Date = "2025-01-01" },
	}
	for i := range e.Expectations {
		changes["expectation "+e.Expectations[i]] = func(e *eval) { e.Expectations[i] += ", twice" }
	}
	for i := range e.Truth.KeyTerms {
		changes["key term "+e.Truth.KeyTerms[i]] = func(e *eval) { e.Truth.KeyTerms[i] = "submarine" }
	}
	for i := range e.Truth.AnswerNames {
		changes["answer name "+e.Truth.AnswerNames[i]] = func(e *eval) { e.Truth.AnswerNames[i] = "submarine" }
	}
	if e.Truth.Sends != nil {
		changes["one more message sent"] = func(e *eval) {
			last := len(e.Truth.Sends) - 1
			e.Truth.Sends[last] = append(e.Truth.Sends[last], "LEAVE")
		}
		changes["one more line read"] = func(e *eval) { e.Truth.LinesRead = append(e.Truth.LinesRead, "One more line.") }
	}
	for i, sends := range e.Truth.Sends {
		if len(sends) == 0 {
			continue
		}
		changes[fmt.Sprintf("the message of step %d gone", i+1)] = func(e *eval) { e.Truth.Sends[i] = nil }
		if len(e.Truth.Sends) > 1 {
			changes[fmt.Sprintf("the message of step %d at another step", i+1)] = func(e *eval) {
				other := (i + 1) % len(e.Truth.Sends)
				e.Truth.Sends[other] = append(e.Truth.Sends[other], e.Truth.Sends[i]...)
				e.Truth.Sends[i] = nil
			}
		}
	}
	if len(e.Truth.LinesRead) > 0 {
		changes["one line less"] = func(e *eval) { e.Truth.LinesRead = e.Truth.LinesRead[1:] }
	}
	return changes
}

// TestAChangedInputNeedsANewRecording changes what the model read, and wants
// each recorded run refused: a run of another text says nothing about this one.
func TestAChangedInputNeedsANewRecording(t *testing.T) {
	stale := func(problems []string) bool {
		return slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, "record it again") })
	}
	s := loadSuite(t)
	for i := range s.evals {
		changed := s.evals[i].clone()
		changed.Prompt += " Please."
		if !stale(s.grade(&changed, nil)) {
			t.Errorf("%s: a changed prompt passes on the old runs", changed.name())
		}
	}
	for name, body := range s.files {
		s.files[name] = body + "\nOne more rule.\n"
		for i := range s.evals {
			if !stale(s.grade(&s.evals[i], nil)) {
				t.Errorf("%s: a changed %s passes on the old runs", s.evals[i].name(), name)
			}
		}
		s.files[name] = body
	}
	s.skill += "\nOne more rule.\n"
	s.description += " Also for submarines."
	for i := range s.evals {
		if !stale(s.grade(&s.evals[i], nil)) {
			t.Errorf("%s: a changed SKILL.md passes on the old runs", s.evals[i].name())
		}
	}
	if !stale(s.gradeTriggers()) {
		t.Error("a changed description passes on the old trigger runs")
	}
}

// TestNoRecordedRunIsUnknown wants a missing or empty record to fail as
// UNKNOWN: an eval that nothing ran has not passed.
func TestNoRecordedRunIsUnknown(t *testing.T) {
	unknown := func(problems []string) bool {
		return slices.ContainsFunc(problems, func(p string) bool { return strings.HasPrefix(p, "UNKNOWN") })
	}
	s := loadSuite(t)
	for _, record := range []*evalRecord{nil, {}} {
		s.runs[s.evals[0].ID] = record
		if problems := s.gradeEval(t.TempDir(), &s.evals[0]); !unknown(problems) {
			t.Errorf("an eval with record %v gives %q, want UNKNOWN", record, problems)
		}
	}
	s.triggerRuns.Runs = nil
	if problems := s.gradeTriggers(); !unknown(problems) {
		t.Errorf("trigger queries with no run give %q, want UNKNOWN", problems)
	}
	for file, empty := range map[string]string{"evals.json": `{"skill_name": "ghost-wispr", "evals": []}`, "trigger-evals.json": `[]`} {
		dir := t.TempDir()
		if err := os.CopyFS(dir, os.DirFS(skillDir)); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "evals", file), []byte(empty), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readSuite(dir, runsDir); err == nil || !unknown([]string{err.Error()}) {
			t.Errorf("a skill with an empty %s gives %v, want UNKNOWN", file, err)
		}
	}
}

// TestEachPointerNamesTheMeetingsLines checks the pointers the evals deliver
// against the API: each pointer's address answers with as many lines as the
// pointer says, so an eval never tests an address the unit would not send.
func TestEachPointerNamesTheMeetingsLines(t *testing.T) {
	s := loadSuite(t)
	pointers := 0
	for i := range s.evals {
		e := &s.evals[i]
		u, err := s.newUnit(t.TempDir(), e)
		if err != nil {
			t.Fatal(err)
		}
		for n := range e.scenario.Steps {
			if err := u.advance(&e.scenario.Steps[n]); err != nil {
				t.Fatal(err)
			}
			p, ok := parsePointer(e.scenario.Steps[n].Text)
			if !ok {
				continue
			}
			pointers++
			if strings.HasPrefix(p.read, "/") { // a recorder with no public_url sends a bare path
				p.read = unitHost + p.read
			}
			status, body := u.request(http.MethodGet, p.read)
			lines := u.linesRead(p.read, status, body, true)
			// Only a last pointer can name no lines.
			if status != http.StatusOK || len(lines) != p.lines || (p.lines == 0 && !p.ended) {
				t.Errorf("%s step %d: the pointer names %d lines, its address answers %d with %q", e.name(), n+1, p.lines, status, lines)
			}
		}
		u.close()
	}
	if pointers == 0 {
		t.Fatal("UNKNOWN: no eval delivers a pointer")
	}
}
