package main

import (
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

const (
	skillDir = "../../.opencode/skills/ghost-wispr"
	runsDir  = "testdata/runs"
)

// TestMain silences the unit, which logs each store it opens and each read it
// serves, and lets its stores skip their flushes: no store here outlives its
// test, and a busy disk makes the flushes of opening one slow.
func TestMain(m *testing.M) {
	storage.SkipFlushesForTests()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	os.Exit(m.Run())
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
		for name, change := range truthChanges(e) {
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
		changes["one more message sent"] = func(e *eval) { e.Truth.Sends = append(e.Truth.Sends, "LEAVE") }
		changes["one more line read"] = func(e *eval) { e.Truth.LinesRead = append(e.Truth.LinesRead, "One more line.") }
	}
	if len(e.Truth.Sends) > 0 {
		changes["one message less"] = func(e *eval) { e.Truth.Sends = e.Truth.Sends[1:] }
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
	if _, err := readSuite(t.TempDir(), runsDir); err == nil {
		t.Error("a skill directory with no evals loads")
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
			lines := u.rangeLines(p.read, status, body)
			if len(lines) != p.lines || p.lines == 0 {
				t.Errorf("%s step %d: the pointer names %d lines, its address answers %q", e.name(), n+1, p.lines, lines)
			}
		}
		u.close()
	}
	if pointers == 0 {
		t.Fatal("UNKNOWN: no eval delivers a pointer")
	}
}
