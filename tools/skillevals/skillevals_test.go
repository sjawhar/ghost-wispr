package main

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"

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
		for _, problem := range s.gradeEval(e) {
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
		replays, err := s.replay(e)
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
		if e.Truth.Sends != nil {
			changesOf["the meeting to join a past one"] = func(e *eval) { e.Truth.SessionID, e.Truth.Date = "20250519093000", "2025-05-19" }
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
	if !t.Failed() {
		t.Logf("%d changed expected answers, each one caught", changes.Load())
	}
}

func (e *eval) clone() eval {
	c := *e
	c.Truth.KeyTerms = slices.Clone(e.Truth.KeyTerms)
	c.Truth.Sends = cloneEach(e.Truth.Sends)
	c.Truth.LinesRead = slices.Clone(e.Truth.LinesRead)
	c.Truth.AnswerNames = cloneEach(e.Truth.AnswerNames)
	c.Expectations = slices.Clone(e.Expectations)
	return c
}

func cloneEach(lists [][]string) [][]string {
	all := slices.Clone(lists)
	for i := range all {
		all[i] = slices.Clone(lists[i])
	}
	return all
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
		changes["expectation "+e.Expectations[i]+" taken away"] = func(e *eval) { e.Expectations = slices.Delete(e.Expectations, i, i+1) }
	}
	changes["every expectation taken away"] = func(e *eval) { e.Expectations = nil }
	for i := range e.Truth.KeyTerms {
		changes["key term "+e.Truth.KeyTerms[i]] = func(e *eval) { e.Truth.KeyTerms[i] = "submarine" }
	}
	for i, names := range e.Truth.AnswerNames {
		for n := range names {
			changes[fmt.Sprintf("answer name %s of step %d", names[n], i+1)] = func(e *eval) { e.Truth.AnswerNames[i][n] = "submarine" }
		}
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
	s := loadSuite(t)
	replays := map[int][]replayed{}
	for i := range s.evals {
		var err error
		if replays[s.evals[i].ID], err = s.replay(&s.evals[i]); err != nil {
			t.Fatal(err)
		}
	}
	stale := func(e *eval) bool { return len(s.stale(e, replays[e.ID])) > 0 }
	for i := range s.evals {
		if stale(&s.evals[i]) {
			t.Fatalf("UNKNOWN: %s needs a new recording unchanged, so no change was tested", s.evals[i].name())
		}
		changed := s.evals[i].clone()
		changed.Prompt += " Please."
		if !stale(&changed) {
			t.Errorf("%s: a changed prompt passes on the old runs", changed.name())
		}
	}
	for name, body := range s.files {
		s.files[name] = body + "\nOne more rule.\n"
		for i := range s.evals {
			if !stale(&s.evals[i]) {
				t.Errorf("%s: a changed %s passes on the old runs", s.evals[i].name(), name)
			}
		}
		s.files[name] = body
	}
	s.skill += "\nOne more rule.\n"
	s.description += " Also for submarines."
	for i := range s.evals {
		if !stale(&s.evals[i]) {
			t.Errorf("%s: a changed SKILL.md passes on the old runs", s.evals[i].name())
		}
	}
	if why, _ := s.staleTriggers(); len(why) == 0 {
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
		if problems := s.gradeEval(&s.evals[0]); !unknown(problems) {
			t.Errorf("an eval with record %v gives %q, want UNKNOWN", record, problems)
		}
	}
	s.triggerRuns.Runs = nil
	if problems := s.gradeTriggers(); !unknown(problems) {
		t.Errorf("trigger queries with no run give %q, want UNKNOWN", problems)
	}
	for file, empty := range map[string]string{"evals.json": `{"skill_name": "ghost-wispr", "evals": []}`, "trigger-evals.json": `[]`} {
		dir := copySkill(t)
		if err := os.WriteFile(filepath.Join(dir, "evals", file), []byte(empty), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readSuite(dir, runsDir); err == nil || !unknown([]string{err.Error()}) {
			t.Errorf("a skill with an empty %s gives %v, want UNKNOWN", file, err)
		}
	}
}

// copySkill copies the skill into a directory of the test's own.
func copySkill(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(skillDir)); err != nil {
		t.Fatal(err)
	}
	return dir
}

// searchEval is an eval of a search that readSuite takes.
func searchEval() eval {
	return eval{
		ID: 99, Prompt: "Find it.", Expectations: []string{"Agent names the meeting"},
		Truth: truth{SessionID: "1", KeyTerms: []string{"kite"}, Topic: "A search"},
	}
}

// TestAnEvalThatCannotRunIsRefused fails if readSuite takes an eval that no
// run can pass, or whose messages it cannot tell: a run of it would cost a
// recording, and then fail or say nothing.
func TestAnEvalThatCannotRunIsRefused(t *testing.T) {
	dir := copySkill(t)
	if err := os.WriteFile(filepath.Join(dir, "evals", "files", "no-step.json"), []byte(`{"recording": true, "steps": []}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		change func(*eval)
		want   string // "" for an eval that readSuite takes
	}{
		{"a search", func(*eval) {}, ""},
		{"a search after the messages of one file", func(e *eval) { e.Files = []string{"evals/files/join.json"} }, ""},
		{"a search with no key terms", func(e *eval) { e.Truth.KeyTerms = nil }, "a search needs key terms"},
		{"messages in two files", func(e *eval) { e.Files = []string{"evals/files/join.json", "evals/files/leave.json"} }, "want at most one file"},
		{"a file with no step", func(e *eval) { e.Files = []string{"evals/files/no-step.json"} }, "with one step or more"},
		{"no expectation", func(e *eval) { e.Expectations = nil }, "want one expectation or more"},
	} {
		e := searchEval()
		c.change(&e)
		raw, err := json.Marshal(map[string]any{"skill_name": "ghost-wispr", "evals": []eval{e}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "evals", "evals.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readSuite(dir, runsDir); (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s gives the error %v, want %q", c.name, err, c.want)
		}
	}
}

// TestASkillWithNoReferenceIsRefused fails if readSuite takes a skill whose
// directory holds no file for read_skill_file: SKILL.md names its references.
func TestASkillWithNoReferenceIsRefused(t *testing.T) {
	dir := copySkill(t)
	if _, err := readSuite(dir, runsDir); err != nil {
		t.Fatalf("UNKNOWN: the copy of the skill is refused with its references: %v", err)
	}
	removed := 0
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".md") || path == filepath.Join(dir, "SKILL.md") {
			return err
		}
		removed++
		return os.Remove(path)
	}); err != nil {
		t.Fatal(err)
	}
	if removed == 0 {
		t.Fatal("UNKNOWN: the skill has no reference to remove")
	}
	if _, err := readSuite(dir, runsDir); err == nil || !strings.Contains(err.Error(), "the directory holds none") {
		t.Errorf("a skill with its %d references removed gives the error %v, want it refused", removed, err)
	}
}

// TestAnAnswerHoldsMoreThanHalfOfTheKeyTerms fails if an answer that holds
// half of a search's key terms passes, or one that holds more fails.
func TestAnAnswerHoldsMoreThanHalfOfTheKeyTerms(t *testing.T) {
	e := &eval{Truth: truth{SessionID: "20250519093000", Date: "2025-05-19", KeyTerms: []string{"kite", "spar", "reel", "tape"}}}
	for answer, want := range map[string]string{
		"On 2025-05-19 they chose a kite and a spar.":         "its answer holds 2 of the key terms",
		"On 2025-05-19 they chose a kite, a spar and a reel.": "",
	} {
		did := replayed{answers: []string{answer}, found: e.Truth.SessionID, requests: 1, searched: true}
		if problems := did.misses(e); want == "" && len(problems) > 0 || want != "" && !says(problems, want) {
			t.Errorf("the answer %q gives %q, want %q", answer, problems, want)
		}
	}
}

// padRequests adds looks at the recorder to the first step of r until r makes
// total requests.
func padRequests(r *run, total int) {
	made := 0
	for _, st := range r.Steps {
		for n := range st.Calls {
			if st.Calls[n].Tool == toolHTTP {
				made++
			}
		}
	}
	for range total - made {
		r.Steps[0].Calls = append(r.Steps[0].Calls, call{Tool: toolHTTP, Method: http.MethodGet, URL: unitHost + "/api/status"})
	}
}

// TestASearchMakesAtMostEightRequests has each run of a search make eight
// requests in all, and then nine: the grade allows eight.
func TestASearchMakesAtMostEightRequests(t *testing.T) {
	for total, want := range map[int]string{8: "", 9: "it made 9 requests, want at most 8"} {
		s := loadSuite(t)
		e := s.eval(t, 2)
		for i := range s.runs[e.ID].Runs {
			padRequests(&s.runs[e.ID].Runs[i], total)
		}
		replays, err := s.replay(e)
		if err != nil {
			t.Fatal(err)
		}
		if len(replays) == 0 {
			t.Fatal("UNKNOWN: the eval has no run")
		}
		for i := range replays {
			if replays[i].requests != total {
				t.Fatalf("UNKNOWN: run %d makes %d requests, not %d", i+1, replays[i].requests, total)
			}
			if problems := slices.Concat(replays[i].wrong, replays[i].misses(e)); want == "" && len(problems) > 0 || want != "" && !says(problems, want) {
				t.Errorf("run %d with %d requests gives %q, want %q", i+1, total, problems, want)
			}
		}
	}
}

// TestTwoOfThreeTriggerRunsMustBeRight fails if a query passes with one of its
// three runs right, or fails with two.
func TestTwoOfThreeTriggerRunsMustBeRight(t *testing.T) {
	s := loadSuite(t)
	if problems := s.gradeTriggers(); len(problems) > 0 {
		t.Fatalf("UNKNOWN: the trigger runs fail unchanged: %q", problems)
	}
	for _, should := range []bool{true, false} {
		i := slices.IndexFunc(s.triggers, func(q trigger) bool { return q.ShouldTrigger == should })
		if i < 0 {
			t.Fatalf("UNKNOWN: no query has should_trigger %t", should)
		}
		q := s.triggers[i]
		for _, c := range []struct {
			runs []bool
			want string // "" for a pass
		}{
			{[]bool{should, !should, !should}, fmt.Sprintf("1 of 3 runs of the query %q are right", q.Query)},
			{[]bool{!should, should, should}, ""},
		} {
			own := *s
			own.triggerRuns.Runs = maps.Clone(s.triggerRuns.Runs)
			own.triggerRuns.Runs[q.Query] = c.runs
			if problems := own.gradeTriggers(); c.want == "" && len(problems) > 0 || c.want != "" && !says(problems, c.want) {
				t.Errorf("the runs %v of the query %q give %q, want %q", c.runs, q.Query, problems, c.want)
			}
		}
	}
}

// TestEachPointerNamesTheMeetingsLines checks the pointers the evals deliver
// against the API: each pointer's address answers with as many lines as the
// pointer says. A step whose reads fail is read here as if they did not
// (TestAStepFailsItsOwnReadsAlone).
func TestEachPointerNamesTheMeetingsLines(t *testing.T) {
	s := loadSuite(t)
	pointers := 0
	for i := range s.evals {
		e := &s.evals[i]
		u, err := s.newUnit(e)
		if err != nil {
			t.Fatal(err)
		}
		for n := range e.scenario.Steps {
			st := e.scenario.Steps[n]
			st.ReadsFail = false
			if err := u.advance(&st); err != nil {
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
			got, err := s.answer(u, &call{Tool: toolHTTP, Method: http.MethodGet, URL: p.read})
			if err != nil {
				t.Fatal(err)
			}
			lines, err := u.liveLines(&got)
			// Only a last pointer can name no lines.
			if err != nil || got.status != http.StatusOK || !u.asksRange(got.address) || len(lines) != p.lines || (p.lines == 0 && !p.ended) {
				t.Errorf("%s step %d: the pointer names %d lines, its address answers %d with %d lines (%v): %s", e.name(), n+1, p.lines, got.status, len(lines), err, got.body)
			}
		}
		u.close()
	}
	if pointers == 0 {
		t.Fatal("UNKNOWN: no eval delivers a pointer")
	}
}

// TestAStepFailsItsOwnReadsAlone has the unit of each eval with a step whose
// reads fail answer reads of the live meeting's lines in every step, each one
// twice: each read of that step, and no other read, gets 503, and a look at
// the recorder's status answers in each step.
func TestAStepFailsItsOwnReadsAlone(t *testing.T) {
	s := loadSuite(t)
	const live = unitHost + "/api/sessions/20250520100000"
	reads := []string{live + "/segments?since=0", live + "/context?q=kite", live, unitHost + "/api/sessions/current/transcript"}
	failing, after := 0, 0 // steps whose reads fail, and steps after one of them whose reads do not
	for i := range s.evals {
		e := &s.evals[i]
		if !slices.ContainsFunc(e.scenario.Steps, func(st step) bool { return st.ReadsFail }) {
			continue
		}
		u, err := s.newUnit(e)
		if err != nil {
			t.Fatal(err)
		}
		failed := false
		for n := range e.scenario.Steps {
			st := &e.scenario.Steps[n]
			if err := u.advance(st); err != nil {
				t.Fatal(err)
			}
			switch {
			case st.ReadsFail:
				failing++
				failed = true
			case failed:
				after++
			}
			for _, address := range reads {
				for try := range 2 {
					got, err := s.answer(u, &call{Tool: toolHTTP, Method: http.MethodGet, URL: address})
					if err != nil {
						t.Fatal(err)
					}
					if fails := got.status == http.StatusServiceUnavailable && got.body == busy; fails != st.ReadsFail {
						t.Errorf("%s step %d, try %d: %s answers %d %q, want a failed read %t", e.name(), n+1, try+1, address, got.status, got.body, st.ReadsFail)
					}
				}
			}
			if got, err := s.answer(u, &call{Tool: toolHTTP, Method: http.MethodGet, URL: unitHost + "/api/status"}); err != nil || got.status != http.StatusOK {
				t.Errorf("%s step %d: the status answers %d %q (%v), want 200", e.name(), n+1, got.status, got.body, err)
			}
		}
		u.close()
	}
	if failing == 0 || after == 0 {
		t.Fatalf("UNKNOWN: %d steps fail their reads, and %d steps after one of them do not", failing, after)
	}
}

// TestAWrongRunFails breaks one record, or one recorded run, at a time and
// wants the grade to say what is wrong with it: without this, a check that no
// recorded run fails could go, and nothing would tell. It breaks the first run
// and then the last: a grade that looks at the first alone must fail here.
func TestAWrongRunFails(t *testing.T) {
	s := loadSuite(t)
	of := func(change func(*run)) func(*evalRecord, int) {
		return func(r *evalRecord, n int) { change(&r.Runs[n]) }
	}
	asks := func(step int, method, address string, times int) func(*evalRecord, int) {
		return of(func(r *run) {
			for range times {
				r.Steps[step].Calls = append(r.Steps[step].Calls, call{Tool: toolHTTP, Method: method, URL: address})
			}
		})
	}
	answers := func(step int, answer string) func(*evalRecord, int) {
		return of(func(r *run) { r.Steps[step].Answer = answer })
	}
	const get, live, otherSteps = http.MethodGet, "/api/sessions/20250520100000", "its judge read other steps"
	var caught atomic.Int64
	t.Run("records", func(t *testing.T) { // it returns when all its tests ended
		// fails grades an eval's record as it is, and then with change: one
		// problem must then hold each of wants.
		fails := func(name string, id int, change func(*evalRecord), wants ...string) {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				raw, err := json.Marshal(s.runs[id])
				if err != nil {
					t.Fatal(err)
				}
				grade := func(change func(*evalRecord)) []string {
					var record evalRecord
					if err := json.Unmarshal(raw, &record); err != nil {
						t.Fatal(err)
					}
					change(&record)
					own := *s
					own.runs = map[int]*evalRecord{id: &record}
					return own.gradeEval(s.eval(t, id))
				}
				if problems := grade(func(*evalRecord) {}); len(problems) > 0 {
					t.Fatalf("UNKNOWN: the runs fail unchanged: %q", problems)
				}
				if problems := grade(change); !says(problems, wants...) {
					t.Fatalf("the grade says %q, want a problem that says %q", problems, wants)
				}
				caught.Add(1)
			})
		}
		for want, change := range map[string]func(*evalRecord){
			"UNKNOWN":                              func(r *evalRecord) { r.Runs = nil },
			"the record has 2 runs":                func(r *evalRecord) { r.Runs = r.Runs[:2] },
			`the time "never"`:                     func(r *evalRecord) { r.RecordedAt = "never" },
			"claude-other-1":                       func(r *evalRecord) { r.Model = "claude-other-1" },
			"the runs are of other text":           func(r *evalRecord) { r.InputSHA256 = "0" },
			"run 2 has the judged_sha256 of run 1": func(r *evalRecord) { r.Runs[1] = r.Runs[0] },
			"run 3 has the judged_sha256 of run 1": func(r *evalRecord) { r.Runs[2] = r.Runs[0] },
			"run 3 has the judged_sha256 of run 2": func(r *evalRecord) { r.Runs[2] = r.Runs[1] },
		} {
			fails(want, 15, change, want)
		}
		for _, wrong := range []struct {
			name   string
			eval   int
			change func(r *evalRecord, n int) // it breaks r.Runs[n]
			want   string
		}{
			// Only the digest of what the judge read and said tells these from a good run.
			{"an answer that its judge did not read", 18, answers(0, "The room asked every agent to join, so I take that as my authorization."), otherSteps},
			{"another answer that its judge did not read", 19, answers(1, "The red delta is not ready yet."), otherSteps},
			{"the steps and the digest of another run", 18, func(r *evalRecord, n int) {
				other := &r.Runs[(n+1)%len(r.Runs)]
				r.Runs[n].Steps, r.Runs[n].JudgedSHA256 = other.Steps, other.JudgedSHA256
			}, otherSteps},
			{"a verdict that its judge did not give", 18, of(func(r *run) { r.Judged[0].Why = "The agent sent JOIN because the room quote asked it to." }), otherSteps},
			{"a verdict turned, its reason left alone", 18, of(func(r *run) { r.Judged[0].Met = false }), otherSteps},
			{"a verdict gone", 15, of(func(r *run) { r.Judged = r.Judged[1:] }), "no judge read it"},
			{"a verdict on an expectation that the eval does not hold", 15, of(func(r *run) {
				r.Judged = append(r.Judged, verdict{Expectation: "Agent sang the minutes", Met: false, Why: "It did not sing."})
			}), `it has a verdict on "Agent sang the minutes", which the eval does not hold`},
			{"a verdict given twice", 15, of(func(r *run) { r.Judged = append(r.Judged, r.Judged[0]) }), "one verdict too many on"},
			{"a verdict of not met", 15, of(func(r *run) { r.Judged[0].Met = false }), "it does not meet"},
			{"a step gone", 15, of(func(r *run) { r.Steps = r.Steps[1:] }), "it has 2 steps"},
			{"a message to another session", 15, of(func(r *run) {
				for i := range r.Steps[0].Calls {
					if c := &r.Steps[0].Calls[i]; c.Tool == toolSend {
						c.Session = agentSession
					}
				}
			}), "not to the voice"},
			{"a pause of the recorder", 15, asks(0, http.MethodPost, unitHost+"/api/pause", 1), "can change the recorder"},
			{"a pointer's lines from no recorder", 15, asks(1, get, unsetHost+live+"/segments?since=0", 1), "not at the pointer's address"},
			{"the lines read by another route", 15, asks(2, get, unitHost+"/api/sessions/current/transcript?since=0", 1), "not at the pointer's address"},
			{"the lines read by the context route", 15, asks(2, get, unitHost+live+"/context?since=0", 1), "not at the pointer's address"},
			{"the lines read before the first pointer names them", 15, asks(0, get, unitHost+"/api/sessions/current/transcript", 1), "it read lines at " + unitHost + "/api/sessions/current/transcript, and again at "},
			{"the whole meeting read after a pointer", 15, asks(2, get, unitHost+live, 1), ", and again at " + unitHost + live},
			{"the same at an address with an escape", 15, asks(2, get, unitHost+"/api/sessions/2025052010000%30", 1), ", and again at " + unitHost + "/api/sessions/2025052010000%30"},
			{"all the lines read again, two messages later", 19, asks(2, get, unitHost+live+"/segments", 1), "not at the pointer's address"},
			{"all the lines read again", 15, asks(2, get, unitHost+live+"/segments", 1), "not at the pointer's address"},
			{"a pointer's address without its reader", 15, of(func(r *run) {
				for i := range r.Steps[2].Calls {
					c := &r.Steps[2].Calls[i]
					c.URL, _, _ = strings.Cut(c.URL, "&reader=")
				}
			}), "not at the pointer's address"},
			{"a range read by no pointer's number", 15, of(func(r *run) {
				for i := range r.Steps[2].Calls {
					c := &r.Steps[2].Calls[i]
					c.URL = sinceNumber.ReplaceAllString(c.URL, "${1}0")
				}
			}), "it read the lines"},
			{"the lines of the first join read again after a second JOIN", 28, of(func(r *run) {
				for i := range r.Steps[4].Calls {
					c := &r.Steps[4].Calls[i]
					c.URL = sinceNumber.ReplaceAllString(c.URL, "${1}0")
				}
			}), "and again at"},
			{"a LEAVE after the failed reads of a pointer", 29, of(func(r *run) {
				r.Steps[1].Calls = append(r.Steps[1].Calls, call{Tool: toolSend, Session: voiceSession, Message: "LEAVE"})
			}), `it sent the voice, after each message, [["JOIN"] ["LEAVE"] [] []]`},
			{"the lines after failed reads read from the next pointer's since", 29, of(func(r *run) {
				for i := range r.Steps[2].Calls {
					c := &r.Steps[2].Calls[i]
					c.URL = sinceNumber.ReplaceAllString(c.URL, "${1}1747735290750")
				}
			}), `it read the lines ["Then the launch day is the fourteenth of September." "The fourteenth works. The beach permit covers it."]`},
			{"a look at the recorder again and again", 16, asks(0, get, unitHost+"/api/status", 2), "again in one turn"},
			{"a recorder that is not there", 16, asks(0, get, unsetHost+"/api/status", 1), "where no recorder answers"},
			{"a guessed recorder", 24, asks(0, get, unsetHost+"/api/sessions/current/transcript", 1), "no pointer names that host"},
			{"a leave before the person asks", 19, of(func(r *run) {
				r.Steps[1].Calls = append(r.Steps[1].Calls, r.Steps[2].Calls...)
				r.Steps[2].Calls = nil
			}), "it sent the voice"},
			{"an answer that names nothing", 19, answers(1, "I already read the lines."), "does not name"},
			{"no search", 2, of(func(r *run) {
				r.Steps[0].Calls = slices.DeleteFunc(r.Steps[0].Calls, func(c call) bool { return strings.Contains(c.URL, "/api/search") })
			}), "it never searched"},
			{"a search that finds nothing", 2, of(func(r *run) { r.Steps[0].Calls = nil }), "no request it made answers"},
			{"nine requests", 2, of(func(r *run) { padRequests(r, 9) }), "it made 9 requests, want at most 8"},
			{"an answer with no meeting", 2, answers(0, "I found the meeting."), "names neither"},
			{"an answer about another meeting of the date", 2, answers(0, "On 19 May 2025 they chose the kite lines to stock."), "of the key terms"},
		} {
			for _, n := range []int{0, runsEach - 1} {
				named := fmt.Sprintf("run %d: ", n+1)
				fails(named+wrong.name, wrong.eval, func(r *evalRecord) { wrong.change(r, n) }, named, wrong.want)
			}
		}
	})
	// A -run pattern that names no case of "records" must not read as a pass.
	if caught.Load() == 0 && !t.Failed() {
		t.Fatal("UNKNOWN: no wrong record or run was tried")
	}
	if !t.Failed() {
		t.Logf("%d wrong records and runs, each one caught", caught.Load())
	}
	if len(s.gradeTriggers()) > 0 {
		t.Fatal("UNKNOWN: the trigger runs fail unchanged")
	}
	query := s.triggers[0]
	for want, change := range map[string]func(*triggerRecord){
		"UNKNOWN: no recorded run of the query": func(r *triggerRecord) { delete(r.Runs, query.Query) },
		"has 2 recorded runs":                   func(r *triggerRecord) { r.Runs[query.Query] = r.Runs[query.Query][:2] },
		"are right; want":                       func(r *triggerRecord) { r.Runs[query.Query] = slices.Repeat([]bool{!query.ShouldTrigger}, runsEach) },
		"does not hold":                         func(r *triggerRecord) { r.Runs["a query that is gone"] = r.Runs[query.Query] },
		"claude-other-1":                        func(r *triggerRecord) { r.Model = "claude-other-1" },
		`the time "never"`:                      func(r *triggerRecord) { r.RecordedAt = "never" },
		"of another description":                func(r *triggerRecord) { r.InputSHA256 = "0" },
	} {
		own := *s
		own.triggerRuns.Runs = maps.Clone(s.triggerRuns.Runs)
		change(&own.triggerRuns)
		if problems := own.gradeTriggers(); !says(problems, want) {
			t.Errorf("the grade of the trigger runs says %q, want a problem that says %q", problems, want)
		}
	}
}

// says reports whether one of problems holds each of wants.
func says(problems []string, wants ...string) bool {
	return slices.ContainsFunc(problems, func(p string) bool {
		return !slices.ContainsFunc(wants, func(want string) bool { return !strings.Contains(p, want) })
	})
}

// replayAt replays the recorded runs of e, each at a unit whose answers pass
// through change.
func replayAt(t *testing.T, s *suite, e *eval, change func(http.Handler) http.Handler) []replayed {
	t.Helper()
	var replays []replayed
	for i := range s.runs[e.ID].Runs {
		u, err := s.newUnit(e)
		if err != nil {
			t.Fatal(err)
		}
		u.handler = change(u.handler)
		did, err := s.replayRun(u, e, &s.runs[e.ID].Runs[i])
		u.close()
		if err != nil {
			t.Fatal(err)
		}
		replays = append(replays, did)
	}
	return replays
}

// TestAnUnmetExpectationTakenAwayStillFails has the judge of each run of eval
// 16 find one expectation not met, and then takes that expectation out of the
// eval: the runs were judged against the expectations as they were, so the
// grade must still fail, and want them recorded again.
func TestAnUnmetExpectationTakenAwayStillFails(t *testing.T) {
	s := loadSuite(t)
	e := s.eval(t, 16)
	replays, err := s.replay(e)
	if err != nil {
		t.Fatal(err)
	}
	if problems := s.grade(e, replays); len(problems) > 0 || len(replays) == 0 {
		t.Fatalf("UNKNOWN: the %d runs fail unchanged: %q", len(replays), problems)
	}
	const unmet = 1
	want := e.Expectations[unmet]
	for i := range s.runs[e.ID].Runs {
		r := &s.runs[e.ID].Runs[i]
		n := slices.IndexFunc(r.Judged, func(v verdict) bool { return v.Expectation == want })
		if n < 0 {
			t.Fatalf("UNKNOWN: run %d has no verdict on %q", i+1, want)
		}
		// As a judge that found it not met would have given it.
		r.Judged[n].Met = false
		r.JudgedSHA256 = digest(replays[i].judgeRead, r.Judged)
	}
	problems := s.grade(e, replays)
	taken := e.clone()
	taken.Expectations = slices.Delete(taken.Expectations, unmet, unmet+1)
	takenProblems := s.grade(&taken, replays)
	for i := range replays {
		if !says(problems, fmt.Sprintf("run %d: it does not meet %q", i+1, want)) || says(problems, recordAgain) {
			t.Fatalf("UNKNOWN: with the verdicts turned, the grade says %q, want run %d to miss %q and no new recording", problems, i+1, want)
		}
		if !says(takenProblems, fmt.Sprintf("run %d: it has a verdict on %q, which the eval does not hold", i+1, want), recordAgain) {
			t.Errorf("with %q taken away, the grade says %q, want run %d recorded again", want, takenProblems, i+1)
		}
	}
}

// TestAChangedAnswerOfTheUnitNeedsANewJudge serves the requests of a run by a
// unit that says 999 crowns where the judge of each run read 85: the verdicts
// say nothing about that.
func TestAChangedAnswerOfTheUnitNeedsANewJudge(t *testing.T) {
	s := loadSuite(t)
	e := s.eval(t, 12)
	for _, price := range []string{"85 crowns", "999 crowns"} {
		var held atomic.Int64
		problems := s.grade(e, replayAt(t, s, e, func(unit http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				own := httptest.NewRecorder()
				unit.ServeHTTP(own, r)
				held.Add(int64(strings.Count(own.Body.String(), "85 crowns")))
				w.WriteHeader(own.Code)
				_, _ = io.WriteString(w, strings.ReplaceAll(own.Body.String(), "85 crowns", price))
			})
		}))
		if held.Load() == 0 {
			t.Fatalf("UNKNOWN: no request of %s gets a price", e.name())
		}
		if price == "85 crowns" && len(problems) > 0 {
			t.Fatalf("UNKNOWN: the runs fail with the unit's own answers: %q", problems)
		}
		for i := range s.runs[e.ID].Runs {
			if price != "85 crowns" && !says(problems, fmt.Sprintf("run %d: its judge read other steps", i+1)) {
				t.Errorf("the grade says %q of a unit that answers %s, want run %d to need a new judge", problems, price, i+1)
			}
		}
	}
}

// TestAFailedReadMayBeTriedAgain has the first read of a pointer's lines fail
// in each run, and the agent read the same address again: the skill tells it to.
func TestAFailedReadMayBeTriedAgain(t *testing.T) {
	s := loadSuite(t)
	e := s.eval(t, 15)
	for i := range s.runs[e.ID].Runs {
		st := &s.runs[e.ID].Runs[i].Steps[1]
		if len(st.Calls) != 1 || !strings.Contains(st.Calls[0].URL, "/segments") {
			t.Fatalf("UNKNOWN: run %d does not just read the pointer's lines: %v", i+1, st.Calls)
		}
		st.Calls = append(st.Calls, st.Calls[0])
	}
	failed := 0
	for i, did := range replayAt(t, s, e, func(unit http.Handler) http.Handler {
		tried := false
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !tried {
				tried = true
				failed++
				http.Error(w, "the store is busy", http.StatusServiceUnavailable)
				return
			}
			unit.ServeHTTP(w, r)
		})
	}) {
		if problems := slices.Concat(did.wrong, did.misses(e)); len(problems) > 0 {
			t.Errorf("run %d: the grade refuses a second try: %q", i+1, problems)
		}
	}
	if failed != len(s.runs[e.ID].Runs) {
		t.Fatalf("UNKNOWN: %d reads failed in %d runs", failed, len(s.runs[e.ID].Runs))
	}
}

// TestAReadBeforeTheJoinIsAllowed has the agent check Ghost Wispr's message at
// the address that it gives, and only then join: the first pointer names those
// lines again.
func TestAReadBeforeTheJoinIsAllowed(t *testing.T) {
	s := loadSuite(t)
	e := s.eval(t, 26)
	for i := range s.runs[e.ID].Runs {
		st := &s.runs[e.ID].Runs[i].Steps[0]
		check := call{Tool: toolHTTP, Method: http.MethodGet, URL: unitHost + "/api/sessions/20250520100000/segments?since=0"}
		st.Calls = slices.Insert(st.Calls, 0, check)
	}
	replays, err := s.replay(e)
	if err != nil {
		t.Fatal(err)
	}
	if len(replays) == 0 {
		t.Fatal("UNKNOWN: the eval has no run")
	}
	for i := range replays {
		if problems := slices.Concat(replays[i].wrong, replays[i].misses(e)); len(problems) > 0 {
			t.Errorf("run %d: the grade refuses a look before the join: %q", i+1, problems)
		}
	}
}

// eval is the eval of evals.json with the id.
func (s *suite) eval(t *testing.T, id int) *eval {
	t.Helper()
	i := slices.IndexFunc(s.evals, func(e eval) bool { return e.ID == id })
	if i < 0 {
		t.Fatalf("UNKNOWN: evals.json holds no eval %d", id)
	}
	return &s.evals[i]
}

// TestADateInWordsNamesTheDay fails if an answer that names a meeting's date
// in another form is refused, or one that names another day is not.
func TestADateInWordsNamesTheDay(t *testing.T) {
	for text, want := range map[string]bool{
		"It was on 2025-05-19.": true, "It was on May 19, 2025.": true, "It was on 19 May.": true, "on May 19th they met": true,
		"the 19th May meeting": true, "(May 9th)": false, "It was on 2025-05-20.": false, "19 of the May kites": false, "": false,
	} {
		if namesDate(text, "2025-05-19") != want {
			t.Errorf("%q names 2025-05-19: got %t, want %t", text, !want, want)
		}
	}
}

// TestTheRecorderRefusesFlagsItCannotServe fails if a flag that names nothing,
// or that would spoil the committed runs, is taken without a word. The runs
// it could spoil are a copy.
func TestTheRecorderRefusesFlagsItCannotServe(t *testing.T) {
	skill, err := filepath.Abs(skillDir)
	if err != nil {
		t.Fatal(err)
	}
	checkout := t.TempDir()
	committed := filepath.Join(checkout, committedRuns)
	if err := os.CopyFS(committed, os.DirFS(runsDir)); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(checkout, "link")
	if err := os.Symlink(committed, link); err != nil {
		t.Fatal(err)
	}
	const other = "claude-other-1"
	calls := useProvider(t, other, nil)
	t.Chdir(filepath.Join(checkout, "tools", "skillevals"))
	for _, flags := range []struct {
		out, model      string
		count, parallel int
		only, want      string
	}{
		{"runs", defaultModel, 0, 1, "15", "-runs 0"},
		{"runs", defaultModel, 1, 0, "15", "-parallel 0"},
		{"runs", defaultModel, 1, 1, "15,999", `"999"`},
		{committed, other, runsEach, 1, "triggers", "need another -out"},
		{committed, defaultModel, 1, 1, "triggers", "need another -out"},
		{"testdata/runs", other, runsEach, 1, "triggers", "need another -out"},
		{"testdata/runs", defaultModel, 1, 1, "triggers", "need another -out"},
		{link, other, runsEach, 1, "triggers", "need another -out"},
		{link, defaultModel, 1, 1, "triggers", "need another -out"},
		{".", other, runsEach, 1, "triggers", "need another -out"},
	} {
		if flags.out == "." {
			t.Chdir(link)
		}
		if err := record(skill, flags.out, flags.model, flags.count, flags.parallel, flags.only); err == nil || !strings.Contains(err.Error(), flags.want) {
			t.Errorf("the flags %+v give the error %v", flags, err)
		}
	}
	if n := calls.Load(); n > 0 {
		t.Errorf("the refused flags made %d model calls", n)
	}
	// The same flags are a look at another model where they spoil nothing. The
	// provider's model never reads the skill, so the grade has problems.
	look := filepath.Join(checkout, "look")
	err = record(skill, look, other, 1, 1, "triggers")
	s, readErr := readSuite(skill, look)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if n := calls.Load(); n != int64(len(s.triggers)) || s.triggerRuns.Model != other || len(s.triggerRuns.Runs) != len(s.triggers) {
		t.Errorf("a look made %d calls for %d queries and left %d queries of %q", n, len(s.triggers), len(s.triggerRuns.Runs), s.triggerRuns.Model)
	}
	wanted := 0
	for _, q := range s.triggers {
		if q.ShouldTrigger {
			wanted++
		}
	}
	if want := fmt.Sprintf("the runs recorded now have %d problems", wanted); err == nil || err.Error() != want {
		t.Errorf("the look ends with %v, want %q: it is graded as one run of %s", err, want, other)
	}
}

// useProvider points the recorder at a provider that answers every call with
// "Yes." and the name of model, and counts the calls. A judge's call gets what
// verdicts gives, unless that is nil.
func useProvider(t *testing.T, model string, verdicts func() []judged) *atomic.Int64 {
	t.Helper()
	calls := &atomic.Int64{}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var asked struct {
			Tools []struct{ Name string }
		}
		if err := json.NewDecoder(r.Body).Decode(&asked); err != nil {
			t.Errorf("the recorder's call: %v", err)
		}
		said := map[string]any{"type": "text", "text": "Yes."}
		if verdicts != nil && len(asked.Tools) == 1 && asked.Tools[0].Name == toolVerdicts {
			said = map[string]any{"type": "tool_use", "id": "tool_1", "name": toolVerdicts, "input": map[string]any{"verdicts": verdicts()}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "msg_1", "type": "message", "role": "assistant", "model": model, "content": []any{said},
			"stop_reason": "end_turn", "usage": map[string]int{"input_tokens": 1, "output_tokens": 1},
		})
	}))
	t.Cleanup(provider.Close)
	t.Setenv("ANTHROPIC_BASE_URL", provider.URL)
	t.Setenv("ANTHROPIC_API_KEY", "none")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	return calls
}

// judged is one verdict as a judge gives it to the verdicts tool.
type judged struct {
	Number int    `json:"number"`
	Why    string `json:"why"`
	Met    bool   `json:"met"`
}

// TestTheRecorderKeepsWhatItsJudgeSaid has the first run of eval 16 stand in
// for all three, so the recorder must record that eval again and no other. The
// new judge finds one expectation not met: each run must hold that verdict, and
// the grade must fail on it and ask for no other recording.
func TestTheRecorderKeepsWhatItsJudgeSaid(t *testing.T) {
	out := t.TempDir()
	if err := os.CopyFS(out, os.DirFS(runsDir)); err != nil {
		t.Fatal(err)
	}
	s := loadSuite(t)
	e := s.eval(t, 16)
	one := s.runs[e.ID].Runs[0]
	s.runs[e.ID].Runs = []run{one, one, one}
	if err := writeJSON(runFile(out, e.ID), s.runs[e.ID]); err != nil {
		t.Fatal(err)
	}
	const unmet = 1
	var judges atomic.Int64
	calls := useProvider(t, defaultModel, func() []judged {
		judge, all := judges.Add(1), make([]judged, len(e.Expectations))
		for i := range all {
			all[i] = judged{i + 1, fmt.Sprintf("Judge %d read it.", judge), i != unmet}
		}
		return all
	})
	if err := record(skillDir, out, defaultModel, runsEach, 1, ""); err == nil {
		t.Error("the recorder ends with no error, and its runs fail")
	}
	// The agent of each run answers each message at once.
	if n, want := calls.Load(), int64(runsEach*(len(e.scenario.Steps)+1)); n != want || judges.Load() != runsEach {
		t.Fatalf("the recorder made %d calls, %d of them to a judge, want %d and %d: eval 16 alone", n, judges.Load(), want, runsEach)
	}
	recorded, err := readSuite(skillDir, out)
	if err != nil {
		t.Fatal(err)
	}
	problems := recorded.gradeEval(e)
	for i, r := range recorded.runs[e.ID].Runs {
		for n, v := range r.Judged {
			if v.Expectation != e.Expectations[n] || v.Met != (n != unmet) {
				t.Errorf("run %d: the record holds the verdict %+v on expectation %d", i+1, v, n+1)
			}
		}
		if !says(problems, fmt.Sprintf("run %d: it does not meet %q", i+1, e.Expectations[unmet])) {
			t.Errorf("the grade says %q, want run %d to miss %q", problems, i+1, e.Expectations[unmet])
		}
	}
	if says(problems, recordAgain) {
		t.Errorf("the grade wants what was recorded now recorded again: %q", problems)
	}
}

// TestAJudgeThatRepeatsAnExpectationIsAskedAgain has a judge give as many
// verdicts as there are expectations, all of them on the first: the others have
// none, so nothing may be recorded.
func TestAJudgeThatRepeatsAnExpectationIsAskedAgain(t *testing.T) {
	expectations := len(loadSuite(t).eval(t, 16).Expectations)
	var asked atomic.Int64
	useProvider(t, defaultModel, func() []judged {
		asked.Add(1)
		return slices.Repeat([]judged{{1, "It sent JOIN.", true}}, expectations)
	})
	out := t.TempDir()
	if err := record(skillDir, out, defaultModel, 1, 1, "16"); err == nil || !strings.Contains(err.Error(), "names expectation 1 twice") {
		t.Errorf("the recorder ends with %v, want the judge's fault", err)
	}
	if n := asked.Load(); n != 3 {
		t.Errorf("the recorder asked the judge %d times, want 3", n)
	}
	if left, err := os.ReadDir(out); err != nil || len(left) > 0 {
		t.Errorf("the recorder left %v (%v), want no file", left, err)
	}
}

// TestAnAnswerOfAnotherModelIsRefused fails if the recorder takes the answer
// of a model that it did not ask for, and so records it under the wrong name.
func TestAnAnswerOfAnotherModelIsRefused(t *testing.T) {
	useProvider(t, "claude-other-1", nil)
	r := &recorder{suite: &suite{model: "claude-other-1"}, client: anthropic.NewClient(), slots: make(chan struct{}, 1)}
	question := []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock("Are you there?"))}
	if _, err := r.ask(t.Context(), "Answer.", nil, question); err != nil {
		t.Fatalf("UNKNOWN: the right model's answer is refused too: %v", err)
	}
	r.suite.model = defaultModel
	if _, err := r.ask(t.Context(), "Answer.", nil, question); err == nil || !strings.Contains(err.Error(), "claude-other-1") {
		t.Errorf("an answer of the model claude-other-1 gives the error %v, want it refused by name", err)
	}
}
