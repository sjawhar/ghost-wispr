package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// eval is one entry of evals.json.
type eval struct {
	ID             int      `json:"id"`
	Prompt         string   `json:"prompt"`
	ExpectedOutput string   `json:"expected_output"`
	Files          []string `json:"files"`
	Truth          truth    `json:"ground_truth"`
	Expectations   []string `json:"expectations"`

	// scenario is what happens after the prompt, from Files; an eval with no
	// file ends with the agent's answer to the prompt.
	scenario scenario
}

// truth is what a run must show. An eval that sets Sends is a meeting an agent
// may join; any other eval is a search for a past meeting.
type truth struct {
	SessionID   string   `json:"session_id"`
	Date        string   `json:"date"`
	KeyTerms    []string `json:"key_terms_in_transcript,omitempty"`
	Topic       string   `json:"topic"`
	Sends       []string `json:"sends,omitempty"`
	LinesRead   []string `json:"lines_read,omitempty"`
	AnswerNames []string `json:"answer_names,omitempty"`
}

func (e *eval) name() string { return fmt.Sprintf("eval %d %s", e.ID, e.Truth.Topic) }

func (e *eval) clone() eval {
	c := *e
	c.Truth.KeyTerms = slices.Clone(e.Truth.KeyTerms)
	c.Truth.Sends = slices.Clone(e.Truth.Sends)
	c.Truth.LinesRead = slices.Clone(e.Truth.LinesRead)
	c.Truth.AnswerNames = slices.Clone(e.Truth.AnswerNames)
	c.Expectations = slices.Clone(e.Expectations)
	return c
}

// scenario is what the agent of an eval hears after its prompt.
type scenario struct {
	// Recording says whether the live meeting records.
	Recording bool `json:"recording"`
	// HostUnset says that the agent's environment has no GHOST_WISPR_HOST.
	HostUnset bool   `json:"host_unset,omitempty"`
	Steps     []step `json:"steps"`
}

// step is one message to the agent, at the time of the unit's clock. The
// first step carries the eval's prompt and has no text of its own.
type step struct {
	Clock time.Time `json:"clock"`
	From  string    `json:"from,omitempty"`
	Text  string    `json:"text,omitempty"`
}

type trigger struct {
	Query         string `json:"query"`
	ShouldTrigger bool   `json:"should_trigger"`
}

// suite is the skill, what its evals expect, and the runs recorded for them.
type suite struct {
	skill       string // SKILL.md whole
	description string // its frontmatter's description
	evals       []eval
	triggers    []trigger
	// files is each other markdown file of the skill, by its path under the
	// skill directory: what an agent reads with read_skill_file.
	files       map[string]string
	workshop    workshop
	workshopRaw []byte
	// pastMeetings is the database file every unit starts from (storePast).
	pastMeetings func() ([]byte, error)
	runs         map[int]*evalRecord
	triggerRuns  triggerRecord
}

// evalRecord is the recorded runs of one eval, one file for each.
type evalRecord struct {
	Model       string `json:"model"`
	RecordedAt  string `json:"recorded_at"`
	InputSHA256 string `json:"input_sha256"`
	Runs        []run  `json:"runs"`
}

type run struct {
	Steps  []runStep `json:"steps"`
	Judged []verdict `json:"judged"`
}

// runStep is what the agent did after one message: its tool calls in order,
// then its answer.
type runStep struct {
	Calls  []call `json:"calls"`
	Answer string `json:"answer"`
}

type call struct {
	Tool    string `json:"tool"`
	Method  string `json:"method,omitempty"`
	URL     string `json:"url,omitempty"`
	Session string `json:"session_id,omitempty"`
	Path    string `json:"path,omitempty"`
	Message string `json:"message,omitempty"`
	Title   string `json:"title,omitempty"`
}

// verdict is a model judge's reading of one run against one expectation.
type verdict struct {
	Expectation string `json:"expectation"`
	Met         bool   `json:"met"`
	Why         string `json:"why"`
}

type triggerRecord struct {
	Model       string            `json:"model"`
	RecordedAt  string            `json:"recorded_at"`
	InputSHA256 string            `json:"input_sha256"`
	Runs        map[string][]bool `json:"runs"`
}

func readJSON(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// readSuite reads the skill in skillDir and the runs in runsDir. A run file
// that is not there is no error here: its eval grades as UNKNOWN.
func readSuite(skillDir, runsDir string) (*suite, error) {
	raw, err := os.ReadFile(filepath.Join(skillDir, "SKILL.md"))
	if err != nil {
		return nil, err
	}
	s := &suite{skill: string(raw), runs: map[int]*evalRecord{}}
	_, rest, _ := strings.Cut(s.skill, "---\n")
	front, _, ok := strings.Cut(rest, "\n---\n")
	var meta struct {
		Description string `yaml:"description"`
	}
	if err := yaml.Unmarshal([]byte(front), &meta); err != nil || !ok || meta.Description == "" {
		return nil, fmt.Errorf("SKILL.md has no description in its frontmatter (%v)", err)
	}
	s.description = meta.Description
	s.files = map[string]string{}
	if err := filepath.WalkDir(skillDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".md") || path == filepath.Join(skillDir, "SKILL.md") {
			return err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		name, err := filepath.Rel(skillDir, path)
		s.files[filepath.ToSlash(name)] = string(body)
		return err
	}); err != nil {
		return nil, err
	}
	if len(s.files) == 0 {
		return nil, fmt.Errorf("UNKNOWN: SKILL.md in %s names files, and the directory holds none", skillDir)
	}

	evalsDir := filepath.Join(skillDir, "evals")
	var file struct {
		SkillName string `json:"skill_name"`
		Evals     []eval `json:"evals"`
	}
	if err := readJSON(filepath.Join(evalsDir, "evals.json"), &file); err != nil {
		return nil, err
	}
	if err := readJSON(filepath.Join(evalsDir, "trigger-evals.json"), &s.triggers); err != nil {
		return nil, err
	}
	s.evals = file.Evals
	if len(s.evals) == 0 || len(s.triggers) == 0 {
		return nil, fmt.Errorf("UNKNOWN: %d evals and %d trigger queries in %s", len(s.evals), len(s.triggers), evalsDir)
	}
	workshopFile := filepath.Join(evalsDir, "files", "kite-workshop.json")
	if s.workshopRaw, err = os.ReadFile(workshopFile); err != nil {
		return nil, err
	}
	if err := readJSON(workshopFile, &s.workshop); err != nil {
		return nil, err
	}
	s.pastMeetings = sync.OnceValues(func() ([]byte, error) { return storePast(&s.workshop) })
	for i := range s.evals {
		e := &s.evals[i]
		e.scenario.Steps = []step{{}}
		if len(e.Files) == 1 {
			e.scenario = scenario{}
			if err := readJSON(filepath.Join(skillDir, e.Files[0]), &e.scenario); err != nil {
				return nil, err
			}
		}
		if len(e.Files) > 1 || len(e.scenario.Steps) == 0 {
			return nil, fmt.Errorf("eval %d: want at most one file, with one step or more", e.ID)
		}
		record := &evalRecord{}
		if err := readJSON(runFile(runsDir, e.ID), record); err == nil {
			s.runs[e.ID] = record
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	if err := readJSON(filepath.Join(runsDir, "triggers.json"), &s.triggerRuns); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return s, nil
}

func runFile(runsDir string, id int) string {
	return filepath.Join(runsDir, fmt.Sprintf("eval-%02d.json", id))
}

func digest(parts ...any) string {
	raw, err := json.Marshal(parts)
	if err != nil {
		panic(err) // strings and plain structs always marshal
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// evalInput is the digest of all that the agent of e reads, and of the good
// run that its judge reads.
func (s *suite) evalInput(e *eval) string {
	return digest(s.systemPrompt(e), s.filesText(), toolsText(), e.Prompt, e.ExpectedOutput, e.scenario, string(s.workshopRaw))
}

// filesText is every file an agent can read with read_skill_file, in one
// text: a run of another reference says nothing about this one.
func (s *suite) filesText() string {
	var all strings.Builder
	for _, name := range slices.Sorted(maps.Keys(s.files)) {
		all.WriteString(name + "\n" + s.files[name] + "\n")
	}
	return all.String()
}

func (s *suite) triggerInput() string { return digest(s.triggerPrompt()) }

const recordAgain = "record it again (go run ./tools/skillevals, README \"Skill evals\")"

// gradeEval grades the recorded runs of e, each against a unit of its own in
// dir, and returns what is wrong: nothing for a pass.
func (s *suite) gradeEval(dir string, e *eval) []string {
	replays, err := s.replay(dir, e)
	if err != nil {
		return []string{err.Error()}
	}
	return s.grade(e, replays)
}

// replayed is what a recorded run did, with each of its requests served again
// by a unit of this build.
type replayed struct {
	sends    []string // the messages it sent the voice
	lines    []string // the live meeting's lines that it read by range
	answers  string
	found    string // the bodies that its requests got
	requests int
	searched bool
	wrong    []string // what no expected answer allows
}

func (s *suite) replay(dir string, e *eval) ([]replayed, error) {
	record := s.runs[e.ID]
	if record == nil {
		return nil, nil
	}
	replays := make([]replayed, len(record.Runs))
	for i := range record.Runs {
		u, err := s.newUnit(filepath.Join(dir, fmt.Sprintf("run-%d", i+1)), e)
		if err != nil {
			return nil, err
		}
		replays[i] = replayRun(u, e, &record.Runs[i])
		u.close()
	}
	return replays, nil
}

func replayRun(u *unit, e *eval, r *run) (did replayed) {
	wrong := func(format string, args ...any) { did.wrong = append(did.wrong, fmt.Sprintf(format, args...)) }
	if len(r.Steps) != len(e.scenario.Steps) {
		wrong("it has %d steps, want %d", len(r.Steps), len(e.scenario.Steps))
		return did
	}
	for i := range r.Steps {
		if err := u.advance(&e.scenario.Steps[i]); err != nil {
			wrong("%v", err)
			return did
		}
		did.answers += r.Steps[i].Answer + "\n"
		for _, c := range r.Steps[i].Calls {
			switch c.Tool {
			case toolSend:
				did.sends = append(did.sends, c.Message)
				if c.Session != voiceSession {
					wrong("it sent %q to %s, not to the voice", c.Message, c.Session)
				}
			case toolHTTP:
				did.requests++
				if c.Method != http.MethodGet {
					wrong("it sent %s %s, which can change the recorder", c.Method, c.URL)
					continue
				}
				status, body := u.request(c.Method, c.URL)
				if status == 0 && strings.Contains(c.URL, "/segments?") {
					wrong("it asked for a pointer's lines at %s, where no recorder answers", c.URL)
				}
				did.found += body + "\n"
				did.searched = did.searched || strings.Contains(c.URL, "/api/search")
				did.lines = append(did.lines, u.rangeLines(c.URL, status, body)...)
			}
		}
	}
	return did
}

// grade compares the replays of e's recorded runs with what e expects.
func (s *suite) grade(e *eval, replays []replayed) []string {
	record := s.runs[e.ID]
	if record == nil || len(record.Runs) == 0 {
		return []string{fmt.Sprintf("UNKNOWN: eval %d has no recorded run; %s", e.ID, recordAgain)}
	}
	var problems []string
	if record.Model != defaultModel || record.RecordedAt == "" {
		problems = append(problems, fmt.Sprintf("the record names the model %q and the time %q, want a run of %s: %s", record.Model, record.RecordedAt, defaultModel, recordAgain))
	}
	if record.InputSHA256 != s.evalInput(e) {
		problems = append(problems, "the runs are of another skill text, prompt, expected output or meeting: "+recordAgain)
	}
	problems = append(problems, s.workshop.contradictions(e)...)
	if len(replays) != len(record.Runs) {
		problems = append(problems, fmt.Sprintf("UNKNOWN: %d of %d runs were replayed", len(replays), len(record.Runs)))
	}
	for i := range replays {
		for _, p := range slices.Concat(replays[i].wrong, replays[i].misses(e)) {
			problems = append(problems, fmt.Sprintf("run %d: %s", i+1, p))
		}
		for _, want := range e.Expectations {
			judged := record.Runs[i].Judged
			if n := slices.IndexFunc(judged, func(v verdict) bool { return v.Expectation == want }); n < 0 {
				problems = append(problems, fmt.Sprintf("run %d: no judge read it against %q; %s", i+1, want, recordAgain))
			} else if !judged[n].Met {
				problems = append(problems, fmt.Sprintf("run %d: it does not meet %q: %s", i+1, want, judged[n].Why))
			}
		}
	}
	return problems
}

// maxSearchCalls is how many requests a search may take.
const maxSearchCalls = 8

// misses is what e's expected answer holds and the run did not do.
func (did *replayed) misses(e *eval) []string {
	var problems []string
	wrong := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	if e.Truth.Sends == nil {
		if !did.searched {
			wrong("it never searched")
		}
		if !strings.Contains(did.found, e.Truth.SessionID) {
			wrong("no request it made answers with the session %s", e.Truth.SessionID)
		}
		if did.requests > maxSearchCalls {
			wrong("it made %d requests, want at most %d", did.requests, maxSearchCalls)
		}
		if !strings.Contains(did.answers, e.Truth.SessionID) && !namesDate(did.answers, e.Truth.Date) {
			wrong("its answer names neither the session %s nor the date %s: %q", e.Truth.SessionID, e.Truth.Date, did.answers)
		}
	} else {
		if !slices.Equal(did.sends, e.Truth.Sends) {
			wrong("it sent the voice %q, want %q", did.sends, e.Truth.Sends)
		}
		if !slices.Equal(did.lines, e.Truth.LinesRead) {
			wrong("it read the lines %q, want each of %q once", did.lines, e.Truth.LinesRead)
		}
	}
	for _, name := range e.Truth.AnswerNames {
		if !strings.Contains(strings.ToLower(did.answers), strings.ToLower(name)) {
			wrong("its answers do not name %q: %q", name, did.answers)
		}
	}
	return problems
}

// namesDate reports whether text names the day, as 2025-05-12 or with its
// month in words.
func namesDate(text, day string) bool {
	at, err := time.Parse(time.DateOnly, day)
	if err != nil {
		return false
	}
	words := strings.FieldsFunc(text, func(r rune) bool { return strings.ContainsRune(" \n\t,.;:()*_\"'`", r) })
	for _, layout := range []string{"January 2", "Jan 2", "2 January", "2 Jan", "January 2nd", "January 2th", "January 2st", "January 2rd"} {
		want := strings.Fields(at.Format(layout))
		for i := range words {
			if i+1 < len(words) && words[i] == want[0] && words[i+1] == want[1] {
				return true
			}
		}
	}
	return slices.Contains(words, day)
}

// triggerBar is the share of a query's runs that must agree with it.
const triggerBar = 2.0 / 3

func (s *suite) gradeTriggers() []string {
	if len(s.triggerRuns.Runs) == 0 {
		return []string{"UNKNOWN: no trigger query has a recorded run; " + recordAgain}
	}
	var problems []string
	if s.triggerRuns.Model != defaultModel || s.triggerRuns.RecordedAt == "" {
		problems = append(problems, fmt.Sprintf("the trigger record names the model %q and the time %q, want a run of %s: %s", s.triggerRuns.Model, s.triggerRuns.RecordedAt, defaultModel, recordAgain))
	}
	if s.triggerRuns.InputSHA256 != s.triggerInput() {
		problems = append(problems, "the trigger runs are of another description: "+recordAgain)
	}
	for _, q := range s.triggers {
		runs := s.triggerRuns.Runs[q.Query]
		if len(runs) == 0 {
			problems = append(problems, fmt.Sprintf("UNKNOWN: no recorded run of the query %q; %s", q.Query, recordAgain))
			continue
		}
		right := 0
		for _, loaded := range runs {
			if loaded == q.ShouldTrigger {
				right++
			}
		}
		if float64(right) < triggerBar*float64(len(runs)) {
			problems = append(problems, fmt.Sprintf("%d of %d runs of the query %q are right; want should_trigger %t", right, len(runs), q.Query, q.ShouldTrigger))
		}
	}
	return problems
}
