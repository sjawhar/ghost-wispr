// Command skillevals records model runs of the Ghost Wispr skill's evals.
//
//	ANTHROPIC_BASE_URL=... ANTHROPIC_AUTH_TOKEN=... go run ./tools/skillevals [-model M] [-runs N] [-parallel N] [-only 15,20,triggers]
//
// CI holds no model credential, so it calls no model. This command does: it
// gives a model the skill, an eval's prompt and messages, and tools that reach
// only an invented unit (unit.go), and writes what the model did under
// testdata/runs. The package's tests grade those runs in CI against what the
// evals expect now. A run of another skill text, prompt, expected output,
// meeting or model is refused there until this command records it again.
//
// A second model call judges each run against the eval's expectations, which
// are prose. Everything else is graded without a model.
//
// It records every eval whose recorded input or model is out of date, or those
// -only names. It writes each eval and each query as it ends, and a new start
// goes on from there. It writes all runs of an eval, right or wrong: a run
// that fails is a finding about the skill, not a run to repeat until it passes.
package main

import (
	"context"
	"encoding/json"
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

func main() {
	skill := flag.String("skill", ".opencode/skills/ghost-wispr", "the skill's directory")
	runs := flag.String("out", "tools/skillevals/testdata/runs", "where the runs go")
	model := flag.String("model", defaultModel, "the model that runs and judges; CI refuses runs of another")
	count := flag.Int("runs", 3, "runs of each eval and query")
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
	s, err := readSuite(skillDir, runsDir)
	if err != nil {
		return err
	}
	var chosen []string
	if only != "" {
		chosen = strings.Split(only, ",")
	}
	var headers []option.RequestOption
	if tags := os.Getenv("SKILLEVALS_TAGS"); tags != "" {
		headers = append(headers, option.WithHeader("x-litellm-tags", tags))
	}
	r := &recorder{suite: s, client: anthropic.NewClient(headers...), model: model, slots: make(chan struct{}, parallel)}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Hour)
	defer cancel()
	if err := os.MkdirAll(runsDir, 0o755); err != nil {
		return err
	}
	for i := range s.evals {
		e := &s.evals[i]
		current := s.runs[e.ID] != nil && s.runs[e.ID].InputSHA256 == s.evalInput(e) && s.runs[e.ID].Model == model
		if chosen == nil && current || chosen != nil && !slices.Contains(chosen, strconv.Itoa(e.ID)) {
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
		dir, err := os.MkdirTemp("", "skillevals")
		if err != nil {
			return err
		}
		problems := s.gradeEval(dir, e)
		_ = os.RemoveAll(dir)
		fmt.Printf("%s: %d runs, %d problems\n", e.name(), count, len(problems))
		for _, p := range problems {
			fmt.Println("  " + p)
		}
	}
	if chosen != nil && !slices.Contains(chosen, "triggers") {
		return nil
	}
	return r.recordTriggers(ctx, filepath.Join(runsDir, "triggers.json"), count, chosen != nil)
}

// recordTriggers records the trigger queries that file has no run of for this
// description and model, or all of them when it has each one and again is set.
// It writes file after each query, so that a run that stops goes on from there.
func (r *recorder) recordTriggers(ctx context.Context, file string, count int, again bool) error {
	s := r.suite
	missing := s.triggers
	if s.triggerRuns.InputSHA256 == s.triggerInput() && s.triggerRuns.Model == r.model {
		missing = slices.DeleteFunc(slices.Clone(s.triggers), func(q trigger) bool { return len(s.triggerRuns.Runs[q.Query]) > 0 })
		if len(missing) == 0 && !again {
			return nil
		}
	}
	if len(missing) == 0 || len(missing) == len(s.triggers) {
		missing = s.triggers
		s.triggerRuns = triggerRecord{Model: r.model, InputSHA256: s.triggerInput(), Runs: map[string][]bool{}}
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
		return fmt.Errorf("trigger queries: %w", err)
	}
	problems := s.gradeTriggers()
	fmt.Printf("%d trigger queries: %d problems\n  %s\n", len(s.triggers), len(problems), strings.Join(problems, "\n  "))
	return nil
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
	return os.WriteFile(path, append(raw, '\n'), 0o644)
}
