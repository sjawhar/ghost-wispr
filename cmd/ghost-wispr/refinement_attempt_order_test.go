package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// The attempt-order test checks one rule over every pair of attempts at a
// session's refinement the app makes: every write of an attempt's outcome
// (its transcript, its summary, its owed mark, its warnings set and cleared)
// is made only while that attempt owns the refinement. An older attempt is
// held at one step, a newer attempt then runs, and the older one then goes
// on and succeeds, fails or is cancelled. Whichever attempt owns the
// refinement last must leave the session as it would alone: the oracle is
// that attempt run alone on a session in the same state (orderReference).

// orderKind is an entry point of the app that makes an attempt at a
// session's refinement.
type orderKind string

const (
	orderKept     orderKind = "kept"     // RefineSession, as the end and a kept recording's save call it
	orderRetry    orderKind = "retry"    // a person's Retry refinement (segmentDeleteRunner.retryRefinement)
	orderMerge    orderKind = "merge"    // a merge's refinement (mergedSessionHook)
	orderRecovery orderKind = "recovery" // the start's recovery of a segment deletion (refineUnfinishedDeletion)
	orderSweep    orderKind = "sweep"    // the start's retry of a refinement a stop cut off (resumeStoppedRefinements)
)

// restores reports whether the entry point restores a recording removed
// from this unit through the runner's restore before it refines. The
// recovery restores from Drive itself, and is not run on a removed one.
func (k orderKind) restores() bool {
	return k == orderRetry || k == orderMerge || k == orderSweep
}

// orderStep is where the older attempt is held.
type orderStep string

const (
	orderAtRestore     orderStep = "restore"     // the runner's restore of a removed recording
	orderAtMark        orderStep = "mark"        // the owed mark (MarkRefinementSealWait)
	orderAtSealed      orderStep = "sealed"      // the wait for the session's sealed lines
	orderAtTranscriber orderStep = "transcriber" // the batch transcription
	orderAtSummarizer  orderStep = "summarizer"  // the summary
)

// orderOutcome is how the step the older attempt is held at ends.
type orderOutcome string

const (
	orderSucceeds  orderOutcome = "succeeds"
	orderFails     orderOutcome = "fails"
	orderCancelled orderOutcome = "is-cancelled"
)

// orderOutcomes are the ways each step can end: a mark has no context to
// cancel, and the sealed wait has no failure of its own (it waits on).
var orderOutcomes = map[orderStep][]orderOutcome{
	orderAtRestore:     {orderSucceeds, orderFails, orderCancelled},
	orderAtMark:        {orderSucceeds, orderFails},
	orderAtSealed:      {orderSucceeds, orderCancelled},
	orderAtTranscriber: {orderSucceeds, orderFails, orderCancelled},
	orderAtSummarizer:  {orderSucceeds, orderFails, orderCancelled},
}

// orderCase is one pair of attempts.
type orderCase struct {
	removed    bool // the recording was removed from this unit
	older      orderKind
	at         orderStep
	outcome    orderOutcome
	newer      orderKind
	newerFails bool // the newer attempt's transcription fails
}

func (c orderCase) String() string {
	removed := "local"
	if c.removed {
		removed = "removed"
	}
	newer := "succeeds"
	if c.newerFails {
		newer = "fails"
	}
	return fmt.Sprintf("%s/older-%s-at-%s-%s/newer-%s-%s", removed, c.older, c.at, c.outcome, c.newer, newer)
}

// olderRestored reports whether the older attempt restored the removed
// recording before it was held.
func (c *orderCase) olderRestored() bool {
	return c.removed && c.older.restores() && c.at != orderAtRestore
}

// newerBegins reports whether the newer attempt begins its refinement and so
// owns it from then: it does unless it must first restore the recording
// while the older attempt's refinement is under way, and so gives way to it.
func (c *orderCase) newerBegins() bool {
	needsRestore := c.removed && !c.olderRestored() && c.newer != orderKept
	return !needsRestore
}

// orderCases are every pair the app can make. With the older attempt held
// in the runner's restore, only an attempt that does not restore runs
// beside it: one that does waits for the runner's lock on the session.
func orderCases() []orderCase {
	var cases []orderCase
	for _, removed := range []bool{false, true} {
		olders := []orderKind{orderKept, orderRetry, orderMerge, orderRecovery, orderSweep}
		if removed {
			olders = []orderKind{orderKept, orderRetry, orderMerge, orderSweep}
		}
		for _, older := range olders {
			for _, at := range []orderStep{orderAtRestore, orderAtMark, orderAtSealed, orderAtTranscriber, orderAtSummarizer} {
				if at == orderAtRestore && (!removed || !older.restores()) {
					continue
				}
				newers := []orderKind{orderKept, orderRetry, orderMerge, orderRecovery}
				if at == orderAtRestore {
					newers = []orderKind{orderKept}
				}
				for _, outcome := range orderOutcomes[at] {
					for _, newer := range newers {
						for _, newerFails := range []bool{false, true} {
							cases = append(cases, orderCase{removed: removed, older: older, at: at, outcome: outcome, newer: newer, newerFails: newerFails})
						}
					}
				}
			}
		}
	}
	return cases
}

// orderLabel names the attempt a context belongs to, so the fakes answer
// each attempt with its own line, title and failure.
type orderLabel struct {
	name  string
	fails bool
}

type orderLabelKey struct{}

func withOrderLabel(ctx context.Context, name string, fails bool) context.Context {
	return context.WithValue(ctx, orderLabelKey{}, orderLabel{name: name, fails: fails})
}

// orderGate holds the first call at its step until release is closed.
type orderGate struct {
	at               orderStep
	outcome          orderOutcome
	entered, release chan struct{}
	taken            atomic.Bool
}

func (g *orderGate) hold(at orderStep) bool {
	if g == nil || g.at != at || !g.taken.CompareAndSwap(false, true) {
		return false
	}
	close(g.entered)
	<-g.release
	return true
}

// orderHarness is an ended session with its recording, refined by a
// session manager and a delete runner wired as the app wires them.
type orderHarness struct {
	db       *storage.SQLiteStore
	manager  *session.Manager
	runner   *segmentDeleteRunner
	warnings *warningsRegistry
	merge    func(context.Context, string)
	gate     *orderGate
	id       string
	started  time.Time
	restored string // where the runner's restore puts the removed recording

	mu        sync.Mutex
	summaries map[string]int // the summaries stored, by the attempt that made them
	unlabeled atomic.Int32   // calls from no attempt: the harness is wrong
}

// orderSessionStore is the manager's store, with the older attempt's mark held.
type orderSessionStore struct {
	*storage.SQLiteStore
	h *orderHarness
}

func (s *orderSessionStore) MarkRefinementSealWait(id string) error {
	if s.h.gate.hold(orderAtMark) && s.h.gate.outcome == orderFails {
		return errors.New("the older attempt's mark fails")
	}
	return s.SQLiteStore.MarkRefinementSealWait(id)
}

func (s *orderSessionStore) UpdateSummaryAtRead(id, title, summary, status, preset, speakerNames, model string, read storage.SummaryRead) error {
	err := s.SQLiteStore.UpdateSummaryAtRead(id, title, summary, status, preset, speakerNames, model, read)
	if err == nil && title != "" {
		s.h.mu.Lock()
		s.h.summaries[strings.TrimSuffix(title, "'s title")]++
		s.h.mu.Unlock()
	}
	return err
}

type orderTranscriber struct{ h *orderHarness }

func (tr orderTranscriber) Transcribe(ctx context.Context, _ string) (transcribe.BatchResult, error) {
	label, ok := ctx.Value(orderLabelKey{}).(orderLabel)
	if !ok {
		tr.h.unlabeled.Add(1)
		return transcribe.BatchResult{}, errors.New("a transcription from no attempt")
	}
	if tr.h.gate.hold(orderAtTranscriber) {
		switch tr.h.gate.outcome {
		case orderFails:
			return transcribe.BatchResult{}, errors.New("the older attempt's transcription fails")
		case orderCancelled:
			return transcribe.BatchResult{}, context.Cause(ctx)
		}
	} else if label.fails {
		return transcribe.BatchResult{}, fmt.Errorf("the %s attempt's transcription fails", label.name)
	}
	line := label.name + "'s line"
	return transcribe.BatchResult{Transcript: line, Words: []transcribe.TimestampedWord{{Text: line, Start: 0, End: 0.5}}}, nil
}

type orderSummarizer struct{ h *orderHarness }

func (s orderSummarizer) Summarize(ctx context.Context, _, _ string) (string, string, string, string, error) {
	label, ok := ctx.Value(orderLabelKey{}).(orderLabel)
	if !ok {
		s.h.unlabeled.Add(1)
		return "", "", "", "", errors.New("a summary from no attempt")
	}
	if s.h.gate.hold(orderAtSummarizer) {
		switch s.h.gate.outcome {
		case orderFails:
			return "", "", "", "", errors.New("the older attempt's summary fails")
		case orderCancelled:
			return "", "", "", "", context.Cause(ctx)
		}
	}
	return label.name + "'s title", label.name + "'s summary", "", "", nil
}

// newOrderHarness makes the n-th session in db: its recording removed from
// this unit when removed, and its refinement owed one automatic retry a
// stop cut off when sweepOwed. Every run has a session of its own in one
// store, which a run opens far faster than a store of its own; the start's
// retries are filtered to it (orderSweepStore).
func newOrderHarness(t *testing.T, db *storage.SQLiteStore, n int, removed, sweepOwed bool, gate *orderGate) *orderHarness {
	t.Helper()
	dir, restoredDir := t.TempDir(), t.TempDir()
	started := time.Date(2026, 11, 20, 8, 1, 31, 0, time.UTC).Add(time.Duration(n) * time.Hour)
	h := &orderHarness{db: db, gate: gate, id: started.Format("20060102150405"), started: started, summaries: map[string]int{}}
	audio := filepath.Join(dir, h.id+".mp3")
	h.restored = filepath.Join(restoredDir, h.id+".mp3")
	for _, path := range []string{audio, h.restored} {
		if err := os.WriteFile(path, []byte("recorded audio"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.db.CreateSession(h.id, h.started); err != nil {
		t.Fatal(err)
	}
	if err := h.db.EndSession(h.id, h.started.Add(time.Minute), audio, ""); err != nil {
		t.Fatal(err)
	}
	if removed {
		if _, err := h.db.DB().Exec(`UPDATE sessions SET audio_removed_at = ? WHERE id = ?`, "2026-11-20T09:00:00Z", h.id); err != nil {
			t.Fatal(err)
		}
	}
	if sweepOwed {
		if _, err := h.db.DB().Exec(`UPDATE sessions SET refinement_status = ?, refinement_resume = 'pending', refinement_resume_generation = deletion_generation WHERE id = ?`, storage.RefinementFailed, h.id); err != nil {
			t.Fatal(err)
		}
	}
	h.manager = session.NewManager(&orderSessionStore{SQLiteStore: h.db, h: h}, nil, nil, nil, session.NewDetector(time.Hour), 0)
	h.manager.SetBatchTranscriber(orderTranscriber{h: h})
	h.manager.SetSummarizer(orderSummarizer{h: h})
	h.manager.SetSessionSealedHook(func(string) error {
		if gate.hold(orderAtSealed) && gate.outcome == orderCancelled {
			return errors.New("the lines are still unsealed")
		}
		return nil
	})
	h.warnings = newWarningsRegistry()
	h.manager.SetRefinementWarningHook(refinementWarningHook(h.warnings))
	t.Cleanup(func() { _ = h.manager.StopBackground(context.Background()) })
	h.runner = retryRunner(h.db, func() string { return dir }, h.restore, h.manager.RefineSession, h.warnings)
	h.runner.background = h.manager
	h.merge = mergedSessionHook(h.manager, h.db, func() unitSummarizer { return nil }, &recordingBroadcaster{}, func(string) {}, h.runner.retryRefinement, newMergedRefinementFailureRecorder(h.db))
	return h
}

// orderSweepStore is the store, with the refinements a stop cut off read
// for one session: the sessions of the store's other runs are not this
// run's.
type orderSweepStore struct {
	*storage.SQLiteStore
	id string
}

func (s orderSweepStore) RefinementResumes() (pending, exhausted []string, err error) {
	pending, exhausted, err = s.SQLiteStore.RefinementResumes()
	mine := func(ids []string) []string {
		if slices.Contains(ids, s.id) {
			return []string{s.id}
		}
		return nil
	}
	return mine(pending), mine(exhausted), err
}

// restore is the runner's restore of a removed recording from Drive.
func (h *orderHarness) restore(ctx context.Context, _ storage.Session) (deletionRecordingSet, error) { //nolint:gocritic // the signature of segmentDeleteRunner.ensureRecordings
	if h.gate.hold(orderAtRestore) {
		switch h.gate.outcome {
		case orderFails:
			return deletionRecordingSet{}, errors.New("the older attempt's restore fails")
		case orderCancelled:
			return deletionRecordingSet{}, context.Cause(ctx)
		}
	}
	return deletionRecordingSet{Paths: []string{h.restored}}, nil
}

// run makes one attempt of kind at the refinement, and returns the outcome
// a recovery applies once every recovery ran.
func (h *orderHarness) run(ctx context.Context, kind orderKind) *pendingSpliceOutcome {
	switch kind {
	case orderKept:
		if sess, err := h.db.GetSession(h.id); err == nil {
			_ = h.manager.RefineSession(ctx, h.id, sess.AudioPath, h.started)
		}
	case orderRetry:
		_ = h.runner.retryRefinement(ctx, h.id)
	case orderMerge:
		h.merge(ctx, h.id)
	case orderRecovery:
		outcome := h.runner.refineUnfinishedDeletion(ctx, nil, filepath.Dir(h.restored), h.id)
		return &outcome
	case orderSweep:
		resumeStoppedRefinements(ctx, orderSweepStore{SQLiteStore: h.db, id: h.id}, h.warnings, h.runner.retryRefinement)
	}
	return nil
}

// orderState is what the session shows: its refinement, its transcript
// once refined, its summary and the warnings on /api/status, then its
// refinement after a restart (the stop, and the next start's recovery).
type orderState struct {
	Refinement, Transcript    string
	Title, SummaryStatus      string
	WinnerSummaries           int
	Warnings                  string // the keys of /api/status's warnings
	AfterRestart, TranscriptR string
}

func (h *orderHarness) observe(t *testing.T, winner string) orderState {
	t.Helper()
	sess, err := h.db.GetSession(h.id)
	if err != nil {
		t.Fatal(err)
	}
	// Each run has a session of its own: its warnings are compared with the
	// session's ID taken out.
	state := orderState{Refinement: sess.RefinementStatus, Title: sess.Title, SummaryStatus: sess.SummaryStatus, Warnings: strings.ReplaceAll(strings.Join(h.warnings.KeysWithPrefix(""), ", "), h.id, "<session>")}
	if sess.RefinementStatus == storage.RefinementCompleted {
		state.Transcript = sess.RefinedTranscript
	}
	h.mu.Lock()
	state.WinnerSummaries = h.summaries[winner]
	h.mu.Unlock()
	if err := h.manager.StopBackground(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := h.db.RecoverStaleRefinements(); err != nil {
		t.Fatal(err)
	}
	if sess, err = h.db.GetSession(h.id); err != nil {
		t.Fatal(err)
	}
	state.AfterRestart = sess.RefinementStatus
	if sess.RefinementStatus == storage.RefinementCompleted {
		state.TranscriptR = sess.RefinedTranscript
	}
	return state
}

// waitsOnTheManager reports whether goroutine id waits for a lock the
// session manager holds: the newer attempt does while the older one's
// owed mark, made under the manager's lock on refinements, is held.
func waitsOnTheManager(id string) bool {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	for _, g := range strings.Split(string(buf), "\n\n") {
		if !strings.HasPrefix(g, "goroutine "+id+" [") {
			continue
		}
		lines := strings.Split(g, "\n")
		for i, line := range lines {
			if strings.HasPrefix(line, "sync.(*Mutex).Lock(") && i+2 < len(lines) && strings.Contains(lines[i+2], "ghost-wispr/internal/session.") {
				return true
			}
		}
	}
	return false
}

// orderRun is what one run of a case saw.
type orderRun struct {
	state orderState
	// newerWaited: the newer attempt had not ended when the older one went
	// on, and waited on the manager instead.
	newerWaited  bool
	loserSummary int
}

// orderMode is how runOrder runs a case's two attempts.
type orderMode int

const (
	orderTogether       orderMode = iota // the newer attempt runs while the older is held
	orderOlderAlone                      // the older attempt only, held and then going on
	orderNewerAlone                      // the newer attempt only
	orderOlderThenNewer                  // the older attempt to its end, then the newer
)

// runOrder runs the case's attempts as mode says, on a session whose
// recording is removed from this unit when removed. Together, the older
// attempt is held at its step, the newer one runs until it ends or waits on
// the manager, and then the older one goes on.
func runOrder(t *testing.T, db *storage.SQLiteStore, n int, c *orderCase, removed bool, mode orderMode, winner, loser string) orderRun {
	t.Helper()
	withOlder, withNewer := mode != orderNewerAlone, mode != orderOlderAlone
	gate := &orderGate{entered: make(chan struct{}), release: make(chan struct{})}
	if withOlder {
		gate.at, gate.outcome = c.at, c.outcome
	}
	h := newOrderHarness(t, db, n, removed, c.older == orderSweep, gate)
	var (
		outcomes   []pendingSpliceOutcome
		outcomesMu sync.Mutex
		run        orderRun
	)
	keep := func(o *pendingSpliceOutcome) {
		if o != nil {
			outcomesMu.Lock()
			outcomes = append(outcomes, *o)
			outcomesMu.Unlock()
		}
	}
	wait := func(done <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatalf("%s did not end within 30 s", what)
		}
	}
	olderCtx, cancelOlder := context.WithCancel(withOrderLabel(context.Background(), "older", false))
	defer cancelOlder()
	goOn := func() {
		if withOlder && c.outcome == orderCancelled {
			cancelOlder()
		}
		close(gate.release)
	}
	olderDone := make(chan struct{})
	if withOlder {
		go func() {
			defer close(olderDone)
			keep(h.run(olderCtx, c.older))
		}()
		select {
		case <-gate.entered:
		case <-olderDone:
			t.Fatalf("the older %s attempt ended before it reached its %s", c.older, c.at)
		case <-time.After(30 * time.Second):
			t.Fatalf("the older %s attempt did not reach its %s within 30 s", c.older, c.at)
		}
	} else {
		close(olderDone)
	}
	if mode == orderOlderThenNewer {
		goOn()
		wait(olderDone, "the older attempt")
	}
	newerDone := make(chan struct{})
	if withNewer {
		newerID := make(chan string, 1)
		go func() {
			defer close(newerDone)
			newerID <- fmt.Sprint(goroutineID())
			keep(h.run(withOrderLabel(context.Background(), "newer", c.newerFails), c.newer))
		}()
		id := <-newerID
		deadline := time.Now().Add(30 * time.Second)
	waiting:
		for mode == orderTogether {
			select {
			case <-newerDone:
				break waiting
			default:
			}
			// Only the older attempt's owed mark is written under the
			// manager's lock; held anywhere else, a wait on the manager is
			// another goroutine's brief hold, and the newer attempt goes on.
			if c.at == orderAtMark && waitsOnTheManager(id) {
				run.newerWaited = true
				break waiting
			}
			if time.Now().After(deadline) {
				t.Fatalf("the newer %s attempt did not end within 30 s while the older one was held at its %s", c.newer, c.at)
			}
			time.Sleep(2 * time.Millisecond)
		}
	} else {
		close(newerDone)
	}
	if mode != orderOlderThenNewer {
		goOn()
	}
	wait(olderDone, "the older attempt")
	wait(newerDone, "the newer attempt")
	// The start applies its recoveries' outcomes once every recovery ran.
	applyPendingSpliceRecoveryWarnings(h.warnings, outcomes)
	if n := h.unlabeled.Load(); n != 0 {
		t.Fatalf("%d transcription(s) or summaries came from no attempt", n)
	}
	h.mu.Lock()
	run.loserSummary = h.summaries[loser]
	h.mu.Unlock()
	run.state = h.observe(t, winner)
	return run
}

// outcome is the state without its warnings and its count of summaries.
func (s *orderState) outcome() orderState {
	o := *s
	o.Warnings, o.WinnerSummaries = "", 0
	return o
}

// TestEveryAttemptOrderLeavesTheOwningAttemptsOutcome fails if any pair of
// attempts at a session's refinement leaves the session other than the
// attempt that owns the refinement last leaves it alone: an older attempt's
// transcript, summary, failure, warning or owed mark written after a newer
// attempt began, or a newer one's after it gave way. The attempt that owns
// the refinement last is the newer one if it began its refinement, and the
// older one if the newer had to restore the recording while the older's
// refinement was under way, and so gave way (orderCase.newerBegins). Its
// run alone (the oracle) is on a session in the state it found: with the
// recording on this unit when the older attempt had restored it. A stored
// summary of the attempt that gave way is a failure too.
//
// The older attempt's owed mark is written under the manager's lock on
// refinements, so a newer attempt waits for it, and the older one's mark is
// written before the newer one begins, or starts. With the older attempt
// held in its mark, the order of the rest is then the scheduler's: the
// newer attempt starts while the older one is still under way, or after it
// ended. The session must then be left as one of those orders leaves it,
// the older attempt alone or the older and then the newer, with no failure
// warning beside a completed refinement unless the older and then the newer
// leave that same session and warnings, and no warning neither of them
// sets. The older and then the newer can: a kept recording's refinement
// completes on a removed recording, and the start's recovery of a segment
// deletion that comes after it fails while it owns the refinement, and
// warns. At any other step the newer attempt must end while the older one
// is held: the manager holds its lock only around a write.
func TestEveryAttemptOrderLeavesTheOwningAttemptsOutcome(t *testing.T) {
	runParallel(t)
	db := openTestStore(t, filepath.Join(t.TempDir(), "order.db"))
	runs := 0
	next := func() int { runs++; return runs }
	references := map[string]orderState{}
	reference := func(t *testing.T, key string, c orderCase, removed bool, mode orderMode, winner, loser string) orderState {
		t.Helper()
		want, ok := references[key]
		if !ok {
			want = runOrder(t, db, next(), &c, removed, mode, winner, loser).state
			references[key] = want
		}
		return want
	}
	cases := orderCases()
	for _, c := range cases {
		t.Run(c.String(), func(t *testing.T) {
			winner, loser := "newer", "older"
			if !c.newerBegins() {
				winner, loser = "older", "newer"
			}
			got := runOrder(t, db, next(), &c, c.removed, orderTogether, winner, loser)
			if got.newerWaited {
				alone := reference(t, fmt.Sprintf("older/%s/%s/%s/%t", c.older, c.at, c.outcome, c.removed), c, c.removed, orderOlderAlone, "older", "newer")
				both := reference(t, "both/"+c.String(), c, c.removed, orderOlderThenNewer, "newer", "older")
				if o := got.state.outcome(); o != alone.outcome() && o != both.outcome() {
					t.Errorf("the session is\n\t%+v\nthe older attempt alone leaves it\n\t%+v\nand the older and then the newer\n\t%+v", got.state, alone, both)
				}
				sequential := got.state.outcome() == both.outcome() && got.state.Warnings == both.Warnings
				if got.state.Refinement == storage.RefinementCompleted && got.state.Warnings != "" && !sequential {
					t.Errorf("a completed refinement, with the warnings %s, which the older and then the newer attempt do not leave (%q)", got.state.Warnings, both.Warnings)
				}
				known := strings.Split(alone.Warnings+", "+both.Warnings, ", ")
				for _, warning := range strings.Split(got.state.Warnings, ", ") {
					if warning != "" && !slices.Contains(known, warning) {
						t.Errorf("the warning %s, which neither order sets; the older alone sets %q, the older and then the newer %q", warning, alone.Warnings, both.Warnings)
					}
				}
				return
			}
			var want orderState
			if c.newerBegins() {
				refRemoved := c.removed && !c.olderRestored()
				want = reference(t, fmt.Sprintf("newer/%s/%t/%t/%t", c.newer, c.newerFails, refRemoved, c.older == orderSweep), c, refRemoved, orderNewerAlone, winner, loser)
			} else {
				want = reference(t, fmt.Sprintf("older/%s/%s/%s/%t", c.older, c.at, c.outcome, c.removed), c, c.removed, orderOlderAlone, winner, loser)
			}
			if got.state != want {
				t.Errorf("the session is\n\t%+v\nthe %s attempt alone leaves it\n\t%+v", got.state, winner, want)
			}
			if got.loserSummary != 0 {
				t.Errorf("the %s attempt, which gave way, stored %d summary(ies)", loser, got.loserSummary)
			}
		})
	}
	t.Logf("%d attempt orders, %d oracle runs", len(cases), len(references))
}
