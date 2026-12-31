// Command skillevals records model runs of the Ghost Wispr skill's evals.
//
//	ANTHROPIC_BASE_URL=... ANTHROPIC_AUTH_TOKEN=... go run ./tools/skillevals [-model M] [-runs N] [-parallel N] [-only 15,20,triggers]
//
// CI holds no model credential, so it calls no model. This command does: it
// gives a model the skill, an eval's prompt and messages, and tools that reach
// only an invented unit (unit.go), and writes what the model did under
// testdata/runs. The package's tests grade those runs in CI. The README's
// section "Skill evals" says what they refuse and how to record again.
//
// A second model call judges each run against the eval's expectations, which
// are prose. Everything else is graded without a model.
//
// It records every eval and query whose record CI refuses as out of date, or
// those -only names. It writes each eval and each query as it ends, and a new
// start goes on from there. It writes all runs of an eval, right or wrong: a
// run that fails is a finding about the skill, not a run to repeat until it
// passes.
// The command stops with an error, and writes nothing for that eval, when an
// agent does not end its turn (maxTurns), when the judge leaves an expectation
// out three times, when another model than the one it asked for answers, or
// when the provider refuses a call for another reason than its rate limit.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

// defaultModel is the model whose runs CI grades: the one the agents that use
// the skill run on. -model records another one, for a look with -out.
const defaultModel = "claude-opus-5-6"

// runsEach is how many runs of each eval and of each query CI wants: one run
// can pass by luck.
const runsEach = 3

// committedRuns is where the runs that CI grades are.
const committedRuns = "tools/skillevals/testdata/runs"

func main() {
	skill := flag.String("skill", ".opencode/skills/ghost-wispr", "the skill's directory")
	runs := flag.String("out", committedRuns, "where the runs go")
	model := flag.String("model", defaultModel, "the model that runs and judges; CI refuses runs of another")
	count := flag.Int("runs", runsEach, "runs of each eval and query; CI refuses fewer than the default")
	parallel := flag.Int("parallel", 3, "model calls in flight at once")
	only := flag.String("only", "", "eval ids to record, and triggers, separated by commas; default: each one whose record is out of date")
	flag.Parse()
	slog.SetDefault(slog.New(slog.DiscardHandler)) // each run opens a store and serves requests, which log
	if err := record(*skill, *runs, *model, *count, *parallel, *only); err != nil {
		fmt.Fprintln(os.Stderr, "skillevals:", err)
		os.Exit(1)
	}
}

func record(skillDir, runsDir, model string, count, parallel int, only string) error {
	if count < 1 || parallel < 1 {
		return fmt.Errorf("-runs %d and -parallel %d must both be 1 or more", count, parallel)
	}
	if err := os.MkdirAll(runsDir, 0o755); err != nil {
		return err
	}
	// The committed runs are the same directory from any place and by any link:
	// a link in the working directory's own path counts too, so Abs is first.
	runsDir, err := filepath.Abs(runsDir)
	if err != nil {
		return err
	}
	if runsDir, err = filepath.EvalSymlinks(runsDir); err != nil {
		return err
	}
	if strings.HasSuffix(filepath.ToSlash(runsDir), "/"+committedRuns) && (model != defaultModel || count != runsEach) {
		return fmt.Errorf("-model and -runs need another -out: the committed runs are %d of %s", runsEach, defaultModel)
	}
	s, err := readSuite(skillDir, runsDir)
	if err != nil {
		return err
	}
	s.model, s.count = model, count
	var chosen []string
	if only != "" {
		chosen = strings.Split(only, ",")
	}
	for _, name := range chosen {
		if name != "triggers" && !slices.ContainsFunc(s.evals, func(e eval) bool { return strconv.Itoa(e.ID) == name }) {
			return fmt.Errorf("-only names %q, which is neither an eval's id nor triggers", name)
		}
	}
	var headers []option.RequestOption
	if tags := os.Getenv("SKILLEVALS_TAGS"); tags != "" {
		headers = append(headers, option.WithHeader("x-litellm-tags", tags))
	}
	r := &recorder{suite: s, client: anthropic.NewClient(headers...), slots: make(chan struct{}, parallel)}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Hour)
	defer cancel()
	wrong := 0
	for i := range s.evals {
		e := &s.evals[i]
		wanted := slices.Contains(chosen, strconv.Itoa(e.ID)) // -only named it
		if chosen == nil {
			replays, err := s.replay(e)
			// A record that no unit can replay is no record of e as it is now.
			wanted = err != nil || len(s.stale(e, replays)) > 0
		}
		if !wanted {
			continue
		}
		out := &evalRecord{Model: model, RecordedAt: time.Now().UTC().Format(time.RFC3339), InputSHA256: s.evalInput(e), Runs: make([]run, count)}
		if err := each(count, func(n int) error { return r.runEval(ctx, e, &out.Runs[n]) }); err != nil {
			return fmt.Errorf("eval %d: %w", e.ID, err)
		}
		if err := writeJSON(runFile(runsDir, e.ID), out); err != nil {
			return err
		}
		s.runs[e.ID] = out
		problems := s.gradeEval(e)
		fmt.Printf("%s: %d runs, %d problems\n", e.name(), count, len(problems))
		for _, p := range problems {
			fmt.Println("  " + p)
		}
		wrong += len(problems)
	}
	if chosen == nil || slices.Contains(chosen, "triggers") {
		problems, err := r.recordTriggers(ctx, filepath.Join(runsDir, "triggers.json"), count, chosen != nil)
		if err != nil {
			return err
		}
		wrong += len(problems)
	}
	if wrong > 0 {
		return fmt.Errorf("the runs recorded now have %d problems", wrong)
	}
	return nil
}

// recordTriggers records the trigger queries that need runs, or each one when
// none does and all is set, drops the runs of a query that trigger-evals.json
// no longer holds, and returns what the grade finds wrong. It writes file after
// each query, so that a run that stops goes on from there.
func (r *recorder) recordTriggers(ctx context.Context, file string, count int, all bool) ([]string, error) {
	s := r.suite
	why, missing := s.staleTriggers()
	if len(why) == 0 && !all {
		return nil, nil
	}
	if len(why) == 0 {
		missing = s.triggers
	}
	if len(missing) == len(s.triggers) {
		s.triggerRuns = triggerRecord{Model: s.model, InputSHA256: s.triggerInput(), Runs: map[string][]bool{}}
	}
	for _, q := range s.goneQueries() {
		delete(s.triggerRuns.Runs, q)
	}
	var mu sync.Mutex
	if err := each(len(missing), func(i int) error {
		loaded := make([]bool, count)
		if err := each(count, func(n int) (err error) {
			loaded[n], err = r.runTrigger(ctx, missing[i].Query)
			return err
		}); err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		s.triggerRuns.Runs[missing[i].Query] = loaded
		s.triggerRuns.RecordedAt = time.Now().UTC().Format(time.RFC3339)
		return writeJSON(file, &s.triggerRuns)
	}); err != nil {
		return nil, fmt.Errorf("trigger queries: %w", err)
	}
	problems := s.gradeTriggers()
	fmt.Printf("%d trigger queries: %d problems\n", len(s.triggers), len(problems))
	for _, p := range problems {
		fmt.Println("  " + p)
	}
	return problems, writeJSON(file, &s.triggerRuns)
}

// each calls do for 0 to n-1 at once, and returns the first error.
func each(n int, do func(int) error) error {
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { errs[i] = do(i) })
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func writeJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	// Renamed into place: a run that stops here leaves the old file whole, and
	// two commands never write into one new file.
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".new-*")
	if err != nil {
		return err
	}
	_, err = f.Write(append(raw, '\n'))
	if err = errors.Join(err, f.Chmod(0o644), f.Close()); err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}
