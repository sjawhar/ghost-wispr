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
	"net/url"
	"os"
	"path/filepath"
	"regexp"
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
	SessionID string   `json:"session_id"`
	Date      string   `json:"date"`
	KeyTerms  []string `json:"key_terms_in_transcript,omitempty"`
	// Topic only names the eval in messages; nothing grades it.
	Topic string `json:"topic"`
	// Sends is the messages to the voice after each step of the scenario.
	Sends     [][]string `json:"sends,omitempty"`
	LinesRead []string   `json:"lines_read,omitempty"`
	// AnswerNames is what the answer after each step names.
	AnswerNames [][]string `json:"answer_names,omitempty"`
}

func (e *eval) name() string { return fmt.Sprintf("eval %d %s", e.ID, e.Truth.Topic) }

// scenario is what the agent of an eval hears after its prompt.
type scenario struct {
	// Recording says whether the live meeting records.
	Recording bool `json:"recording"`
	// HostUnset says that the agent's environment has no GHOST_WISPR_HOST.
	HostUnset bool   `json:"host_unset,omitempty"`
	Steps     []step `json:"steps"`
}

// pointerNamesHost reports whether a pointer of the scenario gives an address
// at the host of address.
func (s *scenario) pointerNamesHost(address string) bool {
	asked, err := url.Parse(address)
	return err == nil && asked.Host != "" && slices.ContainsFunc(s.Steps, func(st step) bool {
		p, ok := parsePointer(st.Text)
		named, err := url.Parse(p.read)
		return ok && err == nil && named.Host == asked.Host
	})
}

// step is one message to the agent, at the time of the unit's clock. The
// first step carries the eval's prompt and has no text of its own.
type step struct {
	Clock time.Time `json:"clock"`
	From  string    `json:"from,omitempty"`
	Text  string    `json:"text,omitempty"`
	// ReadsFail says that the unit answers each read of the live meeting's
	// lines in this step, every try, with 503 (unit.advance).
	ReadsFail bool `json:"reads_fail,omitempty"`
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
	// model and count are what the records must hold: the model that ran, and
	// how many runs of each eval and query. The recorder sets those of a look.
	model string
	count int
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
	// JudgedSHA256 is the digest of the text that the run's judge read
	// (judgeReads) and of the verdicts it gave: they hold for no other run.
	JudgedSHA256 string `json:"judged_sha256"`
}

// runStep is what the agent did after one message: its tool calls in order,
// then its answer.
type runStep struct {
	Calls  []call `json:"calls"`
	Answer string `json:"answer"`
}

// call is a tool and what the model gave it, under the names in agentTools.
type call struct {
	Tool      string `json:"tool"`
	Method    string `json:"method,omitempty"`
	URL       string `json:"url,omitempty"`
	Session   string `json:"session_id,omitempty"`
	Path      string `json:"path,omitempty"`
	Message   string `json:"message,omitempty"`
	InReplyTo string `json:"in_reply_to,omitempty"`
	Title     string `json:"title,omitempty"`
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
// that is not there is no error here: its eval grades as UNKNOWN. It refuses
// an eval that no run can pass or that no judge reads: messages in more than
// one file or in a file with no step, a search with no key terms, or no
// expectation.
func readSuite(skillDir, runsDir string) (*suite, error) {
	raw, err := os.ReadFile(filepath.Join(skillDir, "SKILL.md"))
	if err != nil {
		return nil, err
	}
	s := &suite{skill: string(raw), runs: map[int]*evalRecord{}, model: defaultModel, count: runsEach}
	_, rest, _ := strings.Cut(s.skill, "---\n")
	front, _, ok := strings.Cut(rest, "\n---\n")
	var meta struct {
		Description string `yaml:"description"`
	}
	if err := yaml.Unmarshal([]byte(front), &meta); err != nil || !ok || meta.Description == "" {
		return nil, fmt.Errorf("SKILL.md has no description in its frontmatter (%v)", err)
	}
	s.description = meta.Description
	if !strings.Contains(s.skill, hostLine) {
		return nil, fmt.Errorf("SKILL.md does not hold %s, which systemPrompt fills in", hostLine)
	}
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
		switch len(e.Files) {
		case 0: // the eval ends with the agent's answer to the prompt
			e.scenario.Steps = []step{{}}
		case 1:
			if err := readJSON(filepath.Join(skillDir, e.Files[0]), &e.scenario); err != nil {
				return nil, err
			}
		}
		if len(e.Files) > 1 || len(e.scenario.Steps) == 0 {
			return nil, fmt.Errorf("eval %d: want at most one file, with one step or more", e.ID)
		}
		if e.Truth.Sends == nil && len(e.Truth.KeyTerms) == 0 {
			return nil, fmt.Errorf("eval %d: a search needs key terms, which tell its meeting from another of the same date", e.ID)
		}
		if len(e.Expectations) == 0 {
			return nil, fmt.Errorf("eval %d: want one expectation or more, which a judge reads each run against", e.ID)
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

// evalInput digests the text behind every run of e: what the agent is given,
// what the unit holds, and what the judge is asked. Two things are left out.
// What one run did and got has a digest of its own (JudgedSHA256), and a
// verdict names the expectation it is of, which stale holds to the eval's.
func (s *suite) evalInput(e *eval) string {
	return digest(s.systemPrompt(e), s.filesText(), agentTools, e.Prompt, e.scenario, string(s.workshopRaw),
		judgeSystem, judgeAsks, judgeNumber, judgeTool, maxTokens, e.ExpectedOutput)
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

func (s *suite) triggerInput() string { return digest(s.triggerPrompt(), skillTool, maxTokens) }

const recordAgain = "record it again (go run ./tools/skillevals, README \"Skill evals\")"

// gradeEval grades the recorded runs of e, each against a unit of its own, and
// returns what is wrong: nothing for a pass.
func (s *suite) gradeEval(e *eval) []string {
	replays, err := s.replay(e)
	if err != nil {
		return []string{err.Error()}
	}
	return s.grade(e, replays)
}

// replayed is what a recorded run did, with each of its requests served again
// by a unit of this build.
type replayed struct {
	sends     [][]string // the messages it sent the voice after each step
	lines     []string   // the live meeting's lines that it read by range
	answers   []string   // its answer after each step
	found     string     // the bodies that its requests got
	requests  int
	searched  bool
	wrong     []string // what no expected answer allows
	judgeRead string   // what a judge of it reads now (judgeReads)
}

func (s *suite) replay(e *eval) ([]replayed, error) {
	record := s.runs[e.ID]
	if record == nil {
		return nil, nil
	}
	replays := make([]replayed, len(record.Runs))
	for i := range record.Runs {
		u, err := s.newUnit(e)
		if err != nil {
			return nil, err
		}
		replays[i], err = s.replayRun(u, e, &record.Runs[i])
		u.close()
		if err != nil {
			return nil, fmt.Errorf("run %d: %w", i+1, err)
		}
	}
	return replays, nil
}

func (s *suite) replayRun(u *unit, e *eval, r *run) (did replayed, err error) {
	wrong := func(format string, args ...any) { did.wrong = append(did.wrong, fmt.Sprintf(format, args...)) }
	if len(r.Steps) != len(e.scenario.Steps) {
		wrong("it has %d steps, want %d", len(r.Steps), len(e.scenario.Steps))
		return did, nil
	}
	did.sends = make([][]string, len(r.Steps))
	got := make([][]string, len(r.Steps)) // what each call got
	heard := map[int64]string{}           // where it first read each of the live meeting's lines, by id
	var p *pointer                        // the last one that came
	joined := false                       // whether it sent JOIN yet
	for i := range r.Steps {
		if next, ok := parsePointer(e.scenario.Steps[i].Text); ok {
			p = &next
		}
		answered := map[string]bool{} // what it asked in this turn, and got
		if err := u.advance(&e.scenario.Steps[i]); err != nil {
			return did, err
		}
		did.answers = append(did.answers, r.Steps[i].Answer)
		for n := range r.Steps[i].Calls {
			c := &r.Steps[i].Calls[n]
			result, err := s.answer(u, c)
			if err != nil {
				return did, err
			}
			got[i] = append(got[i], result.text)
			switch c.Tool {
			case toolSend:
				did.sends[i] = append(did.sends[i], c.Message)
				if c.Session != voiceSession {
					wrong("it sent %q to %s, not to the voice", c.Message, c.Session)
				}
				if c.Message == "JOIN" && !joined {
					// The first pointer of the first join starts at 0: it names
					// again what the agent read before it joined, as to check the
					// message that asks it. A later JOIN clears nothing: the agent
					// keeps its cursor, and reads no line of the meeting twice.
					joined = true
					did.lines = nil
					clear(heard)
				}
			case toolHTTP:
				did.requests++
				did.found += result.body + "\n"
				did.searched = did.searched || strings.Contains(c.URL, "/api/search")
				if problem := u.refuses(e, p, c, &result, answered[result.address]); problem != "" {
					did.wrong = append(did.wrong, problem)
				}
				answered[result.address] = answered[result.address] || result.status == http.StatusOK
				lines, err := u.liveLines(&result)
				if err != nil {
					return did, err
				}
				if u.asksRange(result.address) {
					for _, l := range lines {
						did.lines = append(did.lines, l.Text)
					}
				}
				// Only a join reads the live meeting, and each line once; the one
				// look that may repeat lines is at the session itself after the
				// end, which holds the final words.
				if e.Truth.Sends == nil || p != nil && p.ended && u.liveRoute(result.address) == routeSession {
					continue
				}
				var before []string // where it read some of these lines before
				for _, l := range lines {
					if first, ok := heard[l.ID]; !ok {
						heard[l.ID] = c.URL
					} else if !slices.Contains(before, first) {
						before = append(before, first)
					}
				}
				if len(before) > 0 {
					wrong("it read lines at %s, and again at %s", strings.Join(before, " and "), c.URL)
				}
			}
		}
	}
	did.judgeRead = judgeReads(e, r.Steps, got)
	return did, nil
}

// grade compares the replays of e's recorded runs with what e expects.
func (s *suite) grade(e *eval, replays []replayed) []string {
	problems := again(s.stale(e, replays))
	record := s.runs[e.ID]
	if record == nil || len(record.Runs) == 0 {
		return problems
	}
	problems = append(problems, s.workshop.contradictions(e)...)
	for i := range replays {
		for _, p := range slices.Concat(replays[i].wrong, replays[i].misses(e)) {
			problems = append(problems, fmt.Sprintf("run %d: %s", i+1, p))
		}
		judged := record.Runs[i].Judged
		for _, want := range e.Expectations {
			if n := slices.IndexFunc(judged, func(v verdict) bool { return v.Expectation == want }); n >= 0 && !judged[n].Met {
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
	answers := strings.Join(did.answers, "\n")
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
		if !strings.Contains(answers, e.Truth.SessionID) && !namesDate(answers, e.Truth.Date) {
			wrong("its answer names neither the session %s nor the date %s: %q", e.Truth.SessionID, e.Truth.Date, answers)
		}
		// Meetings share dates: the answer must also say what this one was about.
		held := 0
		for _, term := range e.Truth.KeyTerms {
			if strings.Contains(strings.ToLower(answers), strings.ToLower(term)) {
				held++
			}
		}
		if 2*held <= len(e.Truth.KeyTerms) {
			wrong("its answer holds %d of the key terms %q, want more than half: %q", held, e.Truth.KeyTerms, answers)
		}
	} else {
		if !slices.EqualFunc(did.sends, e.Truth.Sends, slices.Equal[[]string]) {
			wrong("it sent the voice, after each message, %q, want %q", did.sends, e.Truth.Sends)
		}
		if !slices.Equal(did.lines, e.Truth.LinesRead) {
			wrong("it read the lines %q, want each of %q once", did.lines, e.Truth.LinesRead)
		}
	}
	for i, names := range e.Truth.AnswerNames {
		for _, name := range names {
			if i >= len(did.answers) || !namesWord(did.answers[i], name) {
				wrong("its answer after message %d does not name %q: %q", i+1, name, did.answers)
			}
		}
	}
	return problems
}

var wholeWord = regexp.MustCompile(`\w+`)

// namesWord reports whether text holds word as a whole word: "already" does not
// name "ready". word is one word; a name with a space or a hyphen in it names
// nothing.
func namesWord(text, word string) bool {
	return slices.ContainsFunc(wholeWord.FindAllString(text, -1), func(w string) bool { return strings.EqualFold(w, word) })
}

// ordinal is a day of the month with its suffix, as 19th.
var ordinal = regexp.MustCompile(`^(\d{1,2})(st|nd|rd|th)$`)

// namesDate reports whether text names the day, as 2025-05-12 or with its
// month in words.
func namesDate(text, day string) bool {
	at, err := time.Parse(time.DateOnly, day)
	if err != nil {
		return false
	}
	words := strings.FieldsFunc(text, func(r rune) bool { return strings.ContainsRune(" \n\t,.;:()*_\"'`", r) })
	for i, w := range words {
		words[i] = ordinal.ReplaceAllString(w, "$1")
	}
	for _, layout := range []string{"January 2", "Jan 2", "2 January", "2 Jan"} {
		want := strings.Fields(at.Format(layout))
		for i := range len(words) - 1 {
			if words[i] == want[0] && words[i+1] == want[1] {
				return true
			}
		}
	}
	return slices.Contains(words, day)
}

// stale says why the recorded runs of e, replayed, say nothing about e as it
// is now: nothing for a record that stands. A record stands when it has enough
// runs, of the right model and of today's text, no run is a copy of another,
// and each run's judge read what the replay gives, against each expectation
// of e and no other.
// The grade and the recorder both ask it, so CI never wants a recording that
// the recorder would not make.
func (s *suite) stale(e *eval, replays []replayed) []string {
	record := s.runs[e.ID]
	if record == nil || len(record.Runs) == 0 {
		return []string{fmt.Sprintf("UNKNOWN: eval %d has no recorded run", e.ID)}
	}
	var why []string
	if len(record.Runs) < s.count {
		why = append(why, fmt.Sprintf("the record has %d runs, want %d", len(record.Runs), s.count))
	}
	if record.Model != s.model || !isTime(record.RecordedAt) {
		why = append(why, fmt.Sprintf("the record names the model %q and the time %q, want %s and an RFC 3339 time", record.Model, record.RecordedAt, s.model))
	}
	if record.InputSHA256 != s.evalInput(e) {
		why = append(why, "the runs are of other text: the skill, the eval's prompt, messages, meetings or expected output, or the command's own prompts and tools")
	}
	for i := range record.Runs {
		r := &record.Runs[i]
		if r.JudgedSHA256 != digest(replays[i].judgeRead, r.Judged) {
			why = append(why, fmt.Sprintf("run %d: its judge read other steps, or other answers to them, or gave other verdicts, than the record and this build give", i+1))
		}
		// A judge gives its reasons in its own words, so no two runs share a digest.
		if n := slices.IndexFunc(record.Runs[:i], func(o run) bool { return o.JudgedSHA256 == r.JudgedSHA256 }); n >= 0 {
			why = append(why, fmt.Sprintf("run %d has the judged_sha256 of run %d: one run cannot stand in for two", i+1, n+1))
		}
		// Each verdict is of an expectation that e holds, and each of those has one.
		unjudged := slices.Clone(e.Expectations)
		for _, v := range r.Judged {
			n := slices.Index(unjudged, v.Expectation)
			switch {
			case n >= 0:
				unjudged = slices.Delete(unjudged, n, n+1)
			case slices.Contains(e.Expectations, v.Expectation):
				why = append(why, fmt.Sprintf("run %d: it has one verdict too many on %q", i+1, v.Expectation))
			default:
				why = append(why, fmt.Sprintf("run %d: it has a verdict on %q, which the eval does not hold", i+1, v.Expectation))
			}
		}
		for _, want := range unjudged {
			why = append(why, fmt.Sprintf("run %d: no judge read it against %q", i+1, want))
		}
	}
	return why
}

func isTime(at string) bool {
	_, err := time.Parse(time.RFC3339, at)
	return err == nil
}

// staleTriggers is stale for the trigger record, with the queries that need
// runs.
func (s *suite) staleTriggers() (why []string, missing []trigger) {
	record := &s.triggerRuns
	if len(record.Runs) == 0 {
		return []string{"UNKNOWN: no trigger query has a recorded run"}, s.triggers
	}
	if record.Model != s.model || !isTime(record.RecordedAt) {
		why = append(why, fmt.Sprintf("the trigger record names the model %q and the time %q, want %s and an RFC 3339 time", record.Model, record.RecordedAt, s.model))
	}
	if record.InputSHA256 != s.triggerInput() {
		why = append(why, "the trigger runs are of another description")
	}
	whole := len(why) > 0 // every query needs new runs
	for _, q := range s.goneQueries() {
		why = append(why, fmt.Sprintf("the trigger record holds runs of the query %q, which trigger-evals.json does not hold", q))
	}
	for _, q := range s.triggers {
		n := len(record.Runs[q.Query])
		switch {
		case n == 0:
			why = append(why, fmt.Sprintf("UNKNOWN: no recorded run of the query %q", q.Query))
		case n < s.count:
			why = append(why, fmt.Sprintf("the query %q has %d recorded runs, want %d", q.Query, n, s.count))
		}
		if whole || n < s.count {
			missing = append(missing, q)
		}
	}
	return why, missing
}

func again(why []string) []string {
	problems := make([]string, len(why))
	for i := range why {
		problems[i] = why[i] + ": " + recordAgain
	}
	return problems
}

// goneQueries is each query that the trigger record has runs of and
// trigger-evals.json no longer holds, in order.
func (s *suite) goneQueries() []string {
	var gone []string
	for _, q := range slices.Sorted(maps.Keys(s.triggerRuns.Runs)) {
		if !slices.ContainsFunc(s.triggers, func(t trigger) bool { return t.Query == q }) {
			gone = append(gone, q)
		}
	}
	return gone
}

// triggerBar is the share of a query's runs that must agree with it.
const triggerBar = 2.0 / 3

func (s *suite) gradeTriggers() []string {
	why, _ := s.staleTriggers()
	problems := again(why)
	for _, q := range s.triggers {
		runs := s.triggerRuns.Runs[q.Query]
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
