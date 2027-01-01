package main

// The attempt-order test checks one rule over every pair of the app's
// outcome writers: a session's refinement outcome and its summary outcome
// each have an owner, the attempt whose start took the session's
// refinement_attempt or summary_attempt last, and only the owner's writes
// land. An older attempt is held at one of its steps while a newer writer
// runs; the held step then ends each way it can end (it succeeds, fails, is
// cancelled by the stop, meets a store error, or the process exits before
// the newer writer runs (restart R-a) or after it ended (restart R-b), and
// the next start runs on the same database file). The session is checked
// while the older attempt is held (M1-M4) and at rest (I1-I8), by fixed
// invariants that do not depend on an oracle; the owner run alone (I6) is a
// second check only.
//
// Each subtest logs its winner (a line starting "winner"); the list of order
// pairs whose winner changed from 8ee957fb is made from that log by the pair
// script, not by hand. Filter one group by name: /refine-refine/,
// /refine-summary/, /summary-refine/, /summary-summary/, /other/.
//
// Every call of an API the round-12 plan changes or deletes is in the seams
// section below, the one part of this file that changes as the plan's steps
// land.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"google.golang.org/api/drive/v3"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	recordingname "github.com/sjawhar/ghost-wispr/internal/recording"
	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/stopping"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/summary"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// ---- the cases

// orderKind is an outcome writer (tests file 3.2).
type orderKind string

const (
	// Refinement attempts: each takes refinement_attempt and summary_attempt.
	orderEnd      orderKind = "end"      // the manager's end of a recording (older only)
	orderKept     orderKind = "kept"     // a kept recording (older only)
	orderRetry    orderKind = "retry"    // POST /retry-refinement, through the handler
	orderMerge    orderKind = "merge"    // the merge hook (onSessionMerged)
	orderRecovery orderKind = "recovery" // refineUnfinishedDeletion
	orderSweep    orderKind = "sweep"    // the start's automatic retry (older, or the restart's pass)
	// Summary attempts: each takes summary_attempt.
	orderBackfill     orderKind = "backfill"     // summarizeBackfillSession
	orderResummary    orderKind = "resummary"    // POST /resummarize with a preset
	orderRetrySummary orderKind = "retrysummary" // POST /retry-summary
	orderBatch        orderKind = "batch"        // a batch job's submit, then the poll's apply
	orderEmpty        orderKind = "empty"        // the empty-transcript path
	orderRepair       orderKind = "repair"       // repairStructuredSummaries
	// Other writers, newer only.
	orderDelete orderKind = "delete" // DeleteRefinedText
	orderGC     orderKind = "gc"     // the disk cleanup's MarkAudioRemoved
	orderTitle  orderKind = "title"  // a person's PATCH of the title
)

func (k orderKind) refines() bool {
	switch k {
	case orderEnd, orderKept, orderRetry, orderMerge, orderRecovery, orderSweep:
		return true
	}
	return false
}

func (k orderKind) repairs() bool { return k == orderRepair }

// orderAt is a step where the older attempt is held (tests file 3.3).
type orderAt string

const (
	orderAtStart       orderAt = "start" // a store error only
	orderAtRestore     orderAt = "restore"
	orderAtSealed      orderAt = "sealed"
	orderAtClaim       orderAt = "claim" // a store error only
	orderAtTranscriber orderAt = "transcriber"
	orderAtCommit      orderAt = "commit" // a store error only
	orderAtSummarizer  orderAt = "summarizer"
	orderAtWrite       orderAt = "write"
	orderAtRelease     orderAt = "release"
)

// beforeCommit: the steps where a refinement attempt holds its
// refinement_attempt and has not yet written its outcome.
func (a orderAt) beforeCommit() bool {
	switch a {
	case orderAtStart, orderAtRestore, orderAtSealed, orderAtClaim, orderAtTranscriber, orderAtCommit:
		return true
	}
	return false
}

// orderEnding is how a held step ends (tests file 3.4, 3.5).
type orderEnding string

const (
	orderSucceeds   orderEnding = "succeeds"
	orderFails      orderEnding = "fails"
	orderCancelled  orderEnding = "is-cancelled"
	orderStoreError orderEnding = "store-error"
	orderRestartA   orderEnding = "restart-a" // the process exits while the older is held, before the newer starts
	orderRestartB   orderEnding = "restart-b" // the newer has ended, the older is still held, then the exit
	orderExit       orderEnding = "exit"      // what a held call gets at an exit
)

// orderCase is one order: the older attempt held at a step, and the newer
// writer.
type orderCase struct {
	group      string
	removed    bool // the recording is removed from the unit (Drive has it)
	older      orderKind
	at         orderAt
	ending     orderEnding
	newer      orderKind
	newerFails bool
}

func (c *orderCase) name() string {
	place, outcome := "local", "succeeds"
	if c.removed {
		place = "removed"
	}
	if c.newerFails {
		outcome = "fails"
	}
	return fmt.Sprintf("%s/%s/older-%s-at-%s-%s/newer-%s-%s", c.group, place, c.older, c.at, c.ending, c.newer, outcome)
}

// hold is where the gate holds the older attempt for the case's step.
func (c *orderCase) hold() orderHold {
	switch c.at {
	case orderAtRestore:
		return holdRestore
	case orderAtSealed, orderAtClaim:
		return holdSealed
	case orderAtTranscriber, orderAtCommit:
		return holdTranscriber
	case orderAtSummarizer:
		return holdSummarizer
	case orderAtWrite:
		if c.older.repairs() {
			return holdRepairWrite
		}
		return holdSummarizer
	case orderAtRelease:
		return holdRelease
	}
	return ""
}

func (c *orderCase) restarts() bool { return c.ending == orderRestartA || c.ending == orderRestartB }

// orderStep is a held step with one of its endings.
type orderStep struct {
	at     orderAt
	ending orderEnding
}

func orderSteps(at orderAt, endings ...orderEnding) []orderStep {
	out := make([]orderStep, 0, len(endings))
	for _, e := range endings {
		out = append(out, orderStep{at, e})
	}
	return out
}

func orderRestartsAt(ats ...orderAt) []orderStep {
	var out []orderStep
	for _, at := range ats {
		out = append(out, orderSteps(at, orderRestartA, orderRestartB)...)
	}
	return out
}

func orderJoinSteps(lists ...[]orderStep) []orderStep {
	var out []orderStep
	for _, l := range lists {
		out = append(out, l...)
	}
	return out
}

// orderNewer is a newer writer and how it ends.
type orderNewer struct {
	kind  orderKind
	fails bool
}

func orderNewers(fails bool, kinds ...orderKind) []orderNewer {
	var out []orderNewer
	for _, k := range kinds {
		out = append(out, orderNewer{k, false})
		if fails {
			out = append(out, orderNewer{k, true})
		}
	}
	return out
}

// orderCases is the matrix, pruned by what can interact (tests file 3.9):
// refinement x refinement at every step; refinement x summary and summary x
// refinement with the older held where the other kind can meet it; summary x
// summary at the summarizer, the write and the release; delete, gc and title
// as the newer writer only. A restart (R-a and R-b) is run at every step
// where the older attempt can be held.
//
// end and kept are never the newer writer against a held row (tests file
// 3.2): the end's start follows EndSession on the active row, which no start
// takes, and a kept recording is taken only by an ended row with no recording
// and none removed (kept_recording.go), which no held row is. Those orders
// cannot occur; TestTheOrdersThatCannotOccur checks the two storage facts
// instead. sweep is the newer writer only as the restart's own pass.
func orderCases() []orderCase {
	var cases []orderCase
	add := func(group string, removed bool, older orderKind, ss []orderStep, ns []orderNewer) {
		for _, s := range ss {
			for _, n := range ns {
				cases = append(cases, orderCase{group: group, removed: removed, older: older, at: s.at, ending: s.ending, newer: n.kind, newerFails: n.fails})
			}
		}
	}
	refinementNewers := orderNewers(true, orderRetry, orderMerge, orderRecovery)
	summaryNewers := append(orderNewers(true, orderBackfill, orderResummary, orderRetrySummary, orderBatch), orderNewers(false, orderEmpty, orderRepair)...)
	otherNewers := orderNewers(false, orderDelete, orderGC, orderTitle)

	refineAll := orderJoinSteps(
		orderSteps(orderAtStart, orderStoreError),
		orderSteps(orderAtSealed, orderSucceeds, orderFails, orderCancelled),
		orderSteps(orderAtClaim, orderStoreError),
		orderSteps(orderAtTranscriber, orderSucceeds, orderFails, orderCancelled),
		orderSteps(orderAtCommit, orderStoreError),
		orderSteps(orderAtSummarizer, orderSucceeds, orderFails, orderCancelled),
		orderSteps(orderAtWrite, orderStoreError),
		orderSteps(orderAtRelease, orderSucceeds),
		orderRestartsAt(orderAtSealed, orderAtTranscriber, orderAtSummarizer, orderAtRelease),
	)
	restoreSteps := orderJoinSteps(orderSteps(orderAtRestore, orderSucceeds, orderFails, orderCancelled), orderRestartsAt(orderAtRestore))
	afterRefinement := orderJoinSteps(
		orderSteps(orderAtSummarizer, orderSucceeds, orderFails, orderCancelled),
		orderSteps(orderAtWrite, orderStoreError),
		orderSteps(orderAtRelease, orderSucceeds),
		orderRestartsAt(orderAtSummarizer, orderAtRelease),
	)
	refinementOlders := []orderKind{orderEnd, orderKept, orderRetry, orderMerge, orderRecovery, orderSweep}
	restoringOlders := []orderKind{orderRetry, orderMerge, orderRecovery, orderSweep}

	// refinement x refinement: every step.
	for _, older := range refinementOlders {
		add("refine-refine", false, older, refineAll, refinementNewers)
	}
	for _, older := range restoringOlders {
		add("refine-refine", true, older, orderJoinSteps(restoreSteps, refineAll), refinementNewers)
	}
	// An end's or a kept recording's refinement found the recording on the
	// unit; the disk cleanup removes it once the refinement is done (R8).
	for _, older := range []orderKind{orderEnd, orderKept} {
		add("refine-refine", true, older, afterRefinement, refinementNewers)
	}

	// refinement x summary: the older held at sealed, transcriber,
	// summarizer, write and release.
	refineSummary := orderJoinSteps(
		orderSteps(orderAtSealed, orderSucceeds, orderCancelled),
		orderSteps(orderAtTranscriber, orderSucceeds, orderFails, orderCancelled),
		orderSteps(orderAtSummarizer, orderSucceeds, orderFails, orderCancelled),
		orderSteps(orderAtWrite, orderStoreError),
		orderSteps(orderAtRelease, orderSucceeds),
		orderRestartsAt(orderAtSealed, orderAtTranscriber, orderAtSummarizer, orderAtRelease),
	)
	for _, older := range refinementOlders {
		add("refine-summary", false, older, refineSummary, summaryNewers)
	}

	// summary x refinement.
	summaryOlders := []orderKind{orderBackfill, orderResummary, orderRetrySummary, orderBatch}
	summarySteps := orderJoinSteps(
		orderSteps(orderAtStart, orderStoreError),
		orderSteps(orderAtSummarizer, orderSucceeds, orderFails, orderCancelled),
		orderSteps(orderAtWrite, orderStoreError),
		orderSteps(orderAtRelease, orderSucceeds),
		orderRestartsAt(orderAtSummarizer, orderAtRelease),
	)
	repairSteps := orderJoinSteps(orderSteps(orderAtWrite, orderSucceeds, orderStoreError), orderSteps(orderAtRelease, orderSucceeds), orderRestartsAt(orderAtWrite))
	emptySteps := orderSteps(orderAtStart, orderStoreError)
	for _, older := range summaryOlders {
		add("summary-refine", false, older, summarySteps, refinementNewers)
	}
	add("summary-refine", false, orderRepair, repairSteps, refinementNewers)
	add("summary-refine", false, orderEmpty, emptySteps, refinementNewers)

	// summary x summary: summarizer, write and release; succeeds, fails
	// and the restarts.
	summarySummary := orderJoinSteps(
		orderSteps(orderAtSummarizer, orderSucceeds, orderFails),
		orderSteps(orderAtWrite, orderStoreError),
		orderSteps(orderAtRelease, orderSucceeds),
		orderRestartsAt(orderAtSummarizer, orderAtRelease),
	)
	for _, older := range summaryOlders {
		add("summary-summary", false, older, summarySummary, summaryNewers)
	}
	add("summary-summary", false, orderRepair, repairSteps, summaryNewers)

	// delete, gc and title, newer only.
	otherRefine := orderJoinSteps(
		orderSteps(orderAtStart, orderStoreError),
		orderSteps(orderAtSealed, orderSucceeds),
		orderSteps(orderAtClaim, orderStoreError),
		orderSteps(orderAtTranscriber, orderSucceeds, orderCancelled),
		orderSteps(orderAtCommit, orderStoreError),
		orderSteps(orderAtSummarizer, orderSucceeds),
		orderSteps(orderAtWrite, orderStoreError),
		orderSteps(orderAtRelease, orderSucceeds),
		orderRestartsAt(orderAtTranscriber),
		orderSteps(orderAtSummarizer, orderRestartB),
	)
	for _, older := range refinementOlders {
		add("other", false, older, otherRefine, otherNewers)
	}
	for _, older := range restoringOlders {
		add("other", true, older, orderJoinSteps(orderSteps(orderAtRestore, orderSucceeds), orderSteps(orderAtSummarizer, orderSucceeds)), otherNewers)
	}
	otherSummary := orderJoinSteps(orderSteps(orderAtSummarizer, orderSucceeds), orderSteps(orderAtWrite, orderStoreError), orderSteps(orderAtRelease, orderSucceeds), orderSteps(orderAtSummarizer, orderRestartB))
	for _, older := range summaryOlders {
		add("other", false, older, otherSummary, otherNewers)
	}
	add("other", false, orderRepair, orderSteps(orderAtWrite, orderSucceeds, orderStoreError), otherNewers)
	add("other", false, orderEmpty, emptySteps, otherNewers)
	kept := cases[:0]
	for _, c := range cases {
		if (c.older == orderBackfill || c.older == orderBatch) && (c.newer == orderEmpty || c.newer == orderRepair) {
			continue
		}
		kept = append(kept, c)
	}
	return kept
}

// orderAllEnv, set to 1, runs the full product of orders.
const orderAllEnv = "GHOST_WISPR_ORDER_ALL"

// orderDefaultCases is the default run's subset of the full product all, in
// all's order: the cases orderNamedCase names, then, in each group, as few
// more as hold every value of each factor that some case of the group has:
// the place (local or removed), the older kind, its held step with its
// ending, the newer kind and the newer's result. Each pick is the case,
// first in all's order, that holds the most values not yet held, so the
// subset is the same on every run. The full product (orderAllEnv) holds
// every combination; it is run locally, and its results are the evidence
// the pull request's body gives. Under -race on a 4-CPU runner the full
// product runs far past the 10 minutes go test gives the package, and a
// cover of every 2-way combination (632 cases) made the package's run 2:41
// longer.
func orderDefaultCases(all []orderCase) []orderCase {
	factors := []func(orderCase) string{
		func(c orderCase) string { return strconv.FormatBool(c.removed) },
		func(c orderCase) string { return string(c.older) },
		func(c orderCase) string { return string(c.at) + "-" + string(c.ending) },
		func(c orderCase) string { return string(c.newer) },
		func(c orderCase) string { return strconv.FormatBool(c.newerFails) },
	}
	index := map[string]int{}
	combos := make([][]int, len(all))
	for i, c := range all {
		for a, factor := range factors {
			key := fmt.Sprintf("%s|%d=%s", c.group, a, factor(c))
			k, ok := index[key]
			if !ok {
				k = len(index)
				index[key] = k
			}
			combos[i] = append(combos[i], k)
		}
	}
	covered := make([]bool, len(index))
	left := len(index)
	picked := make([]bool, len(all))
	pick := func(i int) {
		picked[i] = true
		for _, k := range combos[i] {
			if !covered[k] {
				covered[k] = true
				left--
			}
		}
	}
	for i := range all {
		if orderNamedCase(&all[i]) {
			pick(i)
		}
	}
	for left > 0 {
		best, most := -1, 0
		for i := range all {
			if picked[i] {
				continue
			}
			n := 0
			for _, k := range combos[i] {
				if !covered[k] {
					n++
				}
			}
			if n > most {
				best, most = i, n
			}
		}
		pick(best)
	}
	var out []orderCase
	for i, c := range all {
		if picked[i] {
			out = append(out, c)
		}
	}
	return out
}

// orderNamedCase says whether the default run keeps c whatever the cover
// picks:
//   - tests 3.10's D2 classes: an older held at the transcriber against a
//     newer Retry that succeeds (the merge and the recovery are in the
//     cover), local kept, retry, merge, recovery and sweep, removed retry,
//     merge and sweep, at succeeds, fails and is-cancelled: every class of
//     the changed pairs (the pairs list) has cases here;
//   - its 18 R8 pairs: a removed kept recording held at the summarizer
//     against a newer refinement start;
//   - group B: an older whose claim fails with a store error against a
//     delete;
//   - the disk cleanup against an older held at its start, claim or sealed
//     wait (the gc-no-hold control's cases).
//
// The M1, R4, I8 and R8 controls each fail in cases the cover holds, and the
// entry checks and the batch fence have tests of their own.
func orderNamedCase(c *orderCase) bool {
	refineNewer := c.newer == orderRetry || c.newer == orderMerge || c.newer == orderRecovery
	endings := c.ending == orderSucceeds || c.ending == orderFails || c.ending == orderCancelled
	switch {
	case c.group == "refine-refine" && c.at == orderAtTranscriber && c.newer == orderRetry && endings && !c.newerFails:
		if c.removed {
			return slices.Contains([]orderKind{orderRetry, orderMerge, orderSweep}, c.older)
		}
		return slices.Contains([]orderKind{orderKept, orderRetry, orderMerge, orderRecovery, orderSweep}, c.older)
	case c.group == "refine-refine" && c.removed && c.older == orderKept && c.at == orderAtSummarizer && refineNewer && endings:
		return true
	case c.group == "other" && c.at == orderAtClaim && c.ending == orderStoreError && c.newer == orderDelete:
		return true
	case c.group == "other" && c.newer == orderGC && !c.removed && (c.at == orderAtStart || c.at == orderAtClaim || c.at == orderAtSealed):
		return true
	}
	return false
}

// ---- labels, the gate and store errors

// The labels of the attempts of a run. The restart's passes each have their
// own, so an attempt of the next start is never counted as another's.
const (
	labelOlder           = "older"
	labelNewer           = "newer"
	labelRestart         = "restart"
	labelRestartBackfill = "restart-backfill"
	labelRestartSweep    = "restart-sweep"
	labelRestartRecovery = "restart-recovery"
	labelRestartPoll     = "restart-poll"
	labelFixture         = "fixture"
)

// orderAttemptLabels are the labels a fake gives an attempt's text; any
// other label of a stored text is not an attempt's (the fixture's, the
// repair's derived text, an empty one).
var orderAttemptLabels = []string{labelOlder, labelNewer, labelRestart, labelRestartBackfill, labelRestartSweep, labelRestartRecovery, labelRestartPoll}

// orderID is the session of every run but an end's, whose id its start picks.
const orderID = "20261120080131"

type orderLabelKey struct{}

func withOrderLabel(ctx context.Context, label string) context.Context {
	return context.WithValue(ctx, orderLabelKey{}, label)
}

// labelOfText is the attempt a stored text names: "<label>'s ...".
func labelOfText(text string) string {
	if i := strings.Index(text, "'s "); i > 0 {
		return text[:i]
	}
	return ""
}

// orderErrorLabel is the attempt a stored refinement_error names ("the
// <label> attempt's ..."), or "".
var orderErrorLabel = regexp.MustCompile(`the ([a-z-]+) attempt's`)

// errOrderExited is what a held call returns once its process has exited: a
// real exit kills the attempt, and the closed store refuses any later write.
var errOrderExited = errors.New("the process exited")

// orderHold is where the gate holds the older attempt.
type orderHold string

const (
	holdRestore     orderHold = "restore"     // the runner's restore, or the Drive download of a recovery
	holdSealed      orderHold = "sealed"      // a call of the sealed hook
	holdTranscriber orderHold = "transcriber" // the batch transcription
	holdSummarizer  orderHold = "summarizer"  // the summary's model call, or a batch job's
	holdRelease     orderHold = "release"     // after the outcome's write, before the attempt ends
	holdRepairWrite orderHold = "repair"      // the structured repair's write
)

// orderGate holds the older attempt's first call at its hold point until the
// harness sends the step's ending.
type orderGate struct {
	point   orderHold
	entered chan struct{}
	release chan orderEnding
	taken   atomic.Bool
}

func newOrderGate(point orderHold) *orderGate {
	return &orderGate{point: point, entered: make(chan struct{}), release: make(chan orderEnding, 1)}
}

func (g *orderGate) hold(point orderHold, label string) (orderEnding, bool) {
	if g == nil || g.point != point || label != labelOlder || !g.taken.CompareAndSwap(false, true) {
		return "", false
	}
	close(g.entered)
	return <-g.release, true
}

// orderFault is a store error at one step: a trigger, in the run's own
// database file, that fails the statement of that step. It is armed while only
// the older attempt runs, and dropped once it has ended.
type orderFault string

const (
	faultRefinementStart orderFault = `BEFORE UPDATE ON sessions WHEN OLD.status = 'ended' AND (NEW.refinement_attempt > OLD.refinement_attempt OR (NEW.refinement_resume IN ('seal_wait', 'restoring', 'attempted') AND NEW.refinement_resume != OLD.refinement_resume))`
	faultSummaryStart    orderFault = `BEFORE UPDATE ON sessions WHEN NEW.summary_attempt > OLD.summary_attempt AND NEW.refinement_attempt = OLD.refinement_attempt`
	faultClaim           orderFault = `BEFORE UPDATE ON sessions WHEN NEW.refinement_status = 'running' AND OLD.refinement_status != 'running'`
	faultCommit          orderFault = `BEFORE UPDATE ON sessions WHEN NEW.refinement_status = 'completed' AND OLD.refinement_status != 'completed'`
	faultWrite           orderFault = `BEFORE UPDATE ON sessions WHEN (NEW.summary_status = 'completed' AND OLD.summary_status = 'running') OR NEW.summary != OLD.summary`
)

// startFault is the store error at an older attempt's start.
func startFault(k orderKind) orderFault {
	if k.refines() {
		return faultRefinementStart
	}
	return faultSummaryStart
}

// faultLets reports whether log line l is a write that fault fails.
func faultLets(fault orderFault, l *orderLogLine) bool {
	switch fault {
	case faultRefinementStart:
		return l.OldStatus == storage.SessionEnded && (l.NewRA > l.OldRA || (l.NewResume != l.OldResume && slices.Contains([]string{"seal_wait", "restoring", "attempted"}, l.NewResume)))
	case faultSummaryStart:
		return l.NewSA > l.OldSA && l.NewRA == l.OldRA
	case faultClaim:
		return l.NewRS == storage.RefinementRunning && l.OldRS != storage.RefinementRunning
	case faultCommit:
		return l.NewRS == storage.RefinementCompleted && l.OldRS != storage.RefinementCompleted
	case faultWrite:
		return (l.NewSS == storage.SummaryCompleted && l.OldSS == storage.SummaryRunning) || l.NewSummary != l.OldSummary
	}
	return false
}

func faultName(fault orderFault) string {
	switch fault {
	case faultRefinementStart, faultSummaryStart:
		return "start"
	case faultClaim:
		return "claim"
	case faultCommit:
		return "commit"
	case faultWrite:
		return "write"
	}
	return "?"
}

// ---- the database file

// orderLogSchema logs every change of a session row, in order, with what the
// invariants read: the owner numbers, the statuses, the texts, the title. It
// is a trigger of the file, so it sees every write of every connection and
// process, and a write that rolls back leaves no line. I5's trigger is a
// normal one, not TEMP: a TEMP trigger binds only the pooled connection that
// made it.
const orderLogSchema = `
CREATE TABLE order_log (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	old_status TEXT, new_status TEXT,
	old_ra INTEGER, new_ra INTEGER, old_sa INTEGER, new_sa INTEGER, old_dg INTEGER, new_dg INTEGER,
	old_rs TEXT, new_rs TEXT, old_ss TEXT, new_ss TEXT,
	old_summary TEXT, new_summary TEXT, old_title TEXT, new_title TEXT,
	old_refined TEXT, new_refined TEXT, old_resume TEXT, new_resume TEXT,
	old_version INTEGER, new_version INTEGER
);
CREATE TRIGGER order_log_update AFTER UPDATE ON sessions BEGIN
	INSERT INTO order_log (old_status, new_status, old_ra, new_ra, old_sa, new_sa, old_dg, new_dg, old_rs, new_rs, old_ss, new_ss,
		old_summary, new_summary, old_title, new_title, old_refined, new_refined, old_resume, new_resume, old_version, new_version)
	VALUES (OLD.status, NEW.status, OLD.refinement_attempt, NEW.refinement_attempt, OLD.summary_attempt, NEW.summary_attempt,
		OLD.deletion_generation, NEW.deletion_generation, OLD.refinement_status, NEW.refinement_status,
		OLD.summary_status, NEW.summary_status, OLD.summary, NEW.summary, OLD.title, NEW.title,
		OLD.refined_transcript, NEW.refined_transcript, OLD.refinement_resume, NEW.refinement_resume,
		OLD.summary_version, NEW.summary_version);
END;
CREATE TRIGGER order_numbers_never_decrease BEFORE UPDATE ON sessions
WHEN NEW.refinement_attempt < OLD.refinement_attempt OR NEW.summary_attempt < OLD.summary_attempt
BEGIN
	SELECT RAISE(ABORT, 'order I5: an owner number decreased');
END;
`

// orderTemplate is a database file with the schema, the log and I5's
// trigger, which each run copies: a copy opens far faster than a new store.
var orderTemplate struct {
	once  sync.Once
	bytes []byte
	err   error
}

func orderTemplateBytes(dir string) ([]byte, error) {
	orderTemplate.once.Do(func() {
		path := filepath.Join(dir, "order-template.db")
		db, err := storage.NewSQLiteStore(path)
		if err != nil {
			orderTemplate.err = err
			return
		}
		if _, err := db.DB().Exec(orderLogSchema); err != nil {
			_ = db.Close()
			orderTemplate.err = fmt.Errorf("the order test's log and I5 trigger: %w", err)
			return
		}
		if err := db.Close(); err != nil {
			orderTemplate.err = err
			return
		}
		if _, err := os.Stat(path + "-wal"); err == nil {
			orderTemplate.err = errors.New("the template's write-ahead log was left after its close")
			return
		}
		orderTemplate.bytes, orderTemplate.err = os.ReadFile(path)
	})
	return orderTemplate.bytes, orderTemplate.err
}

// ---- one run of a case

var orderRunIDs atomic.Int64

// orderRun is one run of a case: its files, its fakes' counts and its
// processes.
type orderRun struct {
	t      *testing.T
	c      *orderCase
	dir    string // the unit's audio directory
	dbPath string
	id     string
	gate   *orderGate
	runID  string // the pprof label of the run's goroutines
	entry  string // the /entry/ check this run is, or ""

	phase    atomic.Pointer[string] // the label of a call that carries none
	reqLabel atomic.Pointer[string] // the label of an API request's background work

	mu          sync.Mutex
	notes       []string
	transcribed map[string]int
	summarized  map[string]int
	delivered   map[string]int
	// envoyRead is the summary Envoy's publisher read at each version, and
	// envoySent the versions it sent (orderEnvoyStore).
	envoyRead   map[int]string
	envoySent   map[int]bool
	sealedCalls map[string]int
	entered     map[string]int
	work        map[string]*sync.WaitGroup
	refAttempt  map[string]int // the refinement_attempt each attempt's first call saw
	refGen      map[string]int // the deletion_generation each attempt's first call saw
	sumAttempt  map[string]int // the summary_attempt each attempt's model call saw
	returns     []orderRefineReturn
	codes       []orderCode
	gcMarked    []orderGCMark
	calls       atomic.Int64
	sealedOnce  atomic.Bool // the alone run's sealed wait: unsealed once, then sealed

	ctxs map[string]context.Context
	stop map[string]context.CancelCauseFunc

	unit     *orderUnit
	units    []*orderUnit
	batches  int
	oldBatch string // the older's batch job, which a restart polls late

	// The alone run of I6: the attempt and its label; and, in a case, the
	// session as the newer writer found it.
	alone      *orderCase
	aloneLabel string
	found      *orderFound

	// What the invariants read: the session after the fixture and at rest,
	// the log's sequence number after the fixture.
	before, final       orderRow
	beforeSeq           int
	atRest, unreached   bool
	newerBlocked        bool
	deleteDone          bool                       // the delete writer removed its segment
	repairWrote         bool                       // the repair newer rewrote the raw summary
	nextPoll            func()                     // the batch poller's next poll of a job whose apply failed
	atNewerStart        int                        // refinement_attempt as the newer writer started
	batchClaims         map[string]orderBatchClaim // each batch job's claim, by label
	newerDone           <-chan struct{}
	winner              orderWinner
	midChecked, stopped bool // stopped: the process exited or stopped (R-a, R-b, is-cancelled)
	refinesNothing      bool // the unit has no batch transcription (an entry check)

	// The store error armed, and the log's sequence number then.
	armed    orderFault
	armedSeq int
}

// orderWinner is the per-subtest winner line: whose refinement outcome and
// whose summary the session shows at rest.
type orderWinner struct {
	owner, transcript, summary string
}

// orderRefineReturn is what RefineSession returned to an attempt, with the
// row as it was then (I7).
type orderRefineReturn struct {
	label   string
	err     error
	outcome string
	row     orderRow
	readErr error
}

// orderCode is an HTTP answer to an attempt's request.
type orderCode struct {
	label, path string
	code        int
	body        string
}

// orderBatchClaim is a batch job's claim of the summary as its start took
// it: the summary_attempt and the deletion generation it read.
type orderBatchClaim struct{ attempt, generation int }

// orderGCMark is one disk cleanup's mark of the recording as removed
// (MarkAudioRemoved), with the row before it.
type orderGCMark struct {
	before orderRow
	// synced is whether the Drive sync run just before the mark finished
	// (orderFinishSync), so the row was removable but for an attempt's hold.
	synced  bool
	syncErr error
	marked  bool
	err     error
}

func newOrderRun(t *testing.T, root string, c *orderCase) *orderRun {
	t.Helper()
	dir := t.TempDir()
	r := &orderRun{
		t: t, c: c, dir: dir, dbPath: filepath.Join(dir, "order.db"), id: orderID,
		transcribed: map[string]int{}, summarized: map[string]int{}, delivered: map[string]int{},
		envoyRead: map[int]string{}, envoySent: map[int]bool{},
		sealedCalls: map[string]int{}, entered: map[string]int{}, work: map[string]*sync.WaitGroup{},
		refAttempt: map[string]int{}, refGen: map[string]int{}, sumAttempt: map[string]int{},
		ctxs: map[string]context.Context{}, stop: map[string]context.CancelCauseFunc{},
		runID: strconv.FormatInt(orderRunIDs.Add(1), 10),
	}
	r.setPhase(labelFixture)
	r.setRequestLabel(labelFixture)
	bytes, err := orderTemplateBytes(root)
	if err != nil {
		t.Fatalf("harness: %v", err)
	}
	if err := os.WriteFile(r.dbPath, bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	// Every label's context is made here, and the map is only read after.
	for _, label := range append([]string{labelFixture}, orderAttemptLabels...) {
		ctx, cancel := context.WithCancelCause(withOrderLabel(context.Background(), label))
		r.ctxs[label], r.stop[label] = ctx, cancel
	}
	t.Cleanup(func() {
		for _, cancel := range r.stop {
			cancel(errors.New("the run ended"))
		}
		for _, u := range r.units {
			u.close()
		}
	})
	return r
}

func (r *orderRun) note(format string, args ...any) {
	r.mu.Lock()
	r.notes = append(r.notes, fmt.Sprintf(format, args...))
	r.mu.Unlock()
}

func (r *orderRun) setPhase(label string) { r.phase.Store(&label) }

func (r *orderRun) phaseLabel() string { return *r.phase.Load() }

func (r *orderRun) setRequestLabel(label string) { r.reqLabel.Store(&label) }

// label is the attempt a call is for: its context's label, or, for a call
// whose context carries none (the end's own goroutines; the sealed hook), the
// phase's.
func (r *orderRun) label(ctx context.Context) string {
	if ctx != nil {
		if label, ok := ctx.Value(orderLabelKey{}).(string); ok {
			return label
		}
	}
	return r.phaseLabel()
}

func (r *orderRun) count(m map[string]int, label string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	m[label]++
	r.calls.Add(1)
	return m[label]
}

func (r *orderRun) counted(m map[string]int) map[string]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]int, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (r *orderRun) wg(label string) *sync.WaitGroup {
	r.mu.Lock()
	defer r.mu.Unlock()
	wg := r.work[label]
	if wg == nil {
		wg = &sync.WaitGroup{}
		r.work[label] = wg
	}
	return wg
}

func (r *orderRun) enteredCount(label string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.entered[label]
}

// see records, at an attempt's first call of a fake, the owner number the
// row holds then: the attempt's own, since nothing else runs while it makes
// its first call (the older is held after it; the newer runs while the older
// is held; the restart's passes run one after another).
func (r *orderRun) see(u *orderUnit, label string, numbers map[string]int, summary bool) {
	if u == nil || u.closed.Load() {
		return
	}
	r.mu.Lock()
	n, seen := numbers[label]
	r.mu.Unlock()
	if seen && n != 0 {
		return
	}
	row, err := readOrderRow(u.db, r.id)
	if err != nil {
		return
	}
	n = row.RefinementAttempt
	if summary {
		n = row.SummaryAttempt
	}
	r.mu.Lock()
	if old, seen := numbers[label]; !seen || old == 0 {
		numbers[label] = n
		if !summary {
			r.refGen[label] = row.DeletionGeneration
		}
	}
	r.mu.Unlock()
}

func (r *orderRun) seen(numbers map[string]int, label string) (int, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n, ok := numbers[label]
	return n, ok
}

// cutOff is what label's held call returns when the stop cuts its attempt
// off. A real call returns its stop error once the stop has cancelled the
// context it was given, so cutOff waits (at most 10 s) for ctx to end and
// returns its cause, which the attempt reads as a stop (stopping.CutOff). The
// stop cancels that context while the gate releases the call: returned at
// once, the stop's error met a context not yet cancelled, and the attempt
// recorded a failure the stop never causes.
func (r *orderRun) cutOff(ctx context.Context, label string) error {
	if ctx != nil {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(10 * time.Second):
		}
	}
	r.note("UNKNOWN: the stop did not end the %s attempt's call within 10 s", label)
	return fmt.Errorf("the attempt was cut off: %w", stopping.ErrStopped)
}

// arm puts fault on the run's database file until disarm.
func (r *orderRun) arm(fault orderFault) {
	db := r.unit.db
	if _, err := db.DB().Exec(`DROP TRIGGER IF EXISTS order_fault`); err != nil {
		r.t.Errorf("harness: drop the fault: %v", err)
	}
	if _, err := db.DB().Exec(`CREATE TRIGGER order_fault ` + string(fault) + ` BEGIN SELECT RAISE(ABORT, 'order: the store fails this write'); END`); err != nil {
		r.t.Errorf("harness: arm the fault: %v", err)
	}
	r.mu.Lock()
	r.armed, r.armedSeq = fault, lastLogSeq(db)
	r.mu.Unlock()
}

// disarmChecked drops the armed store error, and checks from the log that
// no write it should have failed went through while it was armed: a fault
// that holds nothing would make its cases the plain ones.
func (r *orderRun) disarmChecked() {
	r.mu.Lock()
	fault, seq := r.armed, r.armedSeq
	r.armed = ""
	r.mu.Unlock()
	if fault == "" || r.unit == nil || r.unit.closed.Load() {
		return
	}
	lines, err := readOrderLog(r.unit.db, seq)
	if _, dropErr := r.unit.db.DB().Exec(`DROP TRIGGER IF EXISTS order_fault`); dropErr != nil {
		r.t.Errorf("harness: drop the fault: %v", dropErr)
	}
	if err != nil {
		r.t.Errorf("harness: read the log: %v", err)
		return
	}
	for i := range lines {
		l := &lines[i]
		if faultLets(fault, l) {
			r.t.Errorf("UNKNOWN: the store error at %s let write %d through: %+v", faultName(fault), l.Seq, *l)
		}
	}
}

// step is how the call of label at point ends: the gate's ending for the
// held older call; for the alone run of I6, the owner's failure at its
// step; else the newer writer's failure (newer-fails) at its kind's step.
func (r *orderRun) step(point orderHold, label string) (orderEnding, bool) {
	if ending, held := r.gate.hold(point, label); held {
		return ending, true
	}
	if a := r.alone; a != nil {
		if label != r.aloneLabel {
			return "", false
		}
		if a.ending == orderFails && a.hold() == point && (point != holdSealed || r.sealedOnce.CompareAndSwap(false, true)) {
			return orderFails, true
		}
		if a.newerFails && point == newerFailPoint(a.older) {
			return orderFails, true
		}
		return "", false
	}
	if label == labelNewer && r.c.newerFails && point == newerFailPoint(r.c.newer) {
		return orderFails, true
	}
	return "", false
}

// newerFailPoint is where an attempt of kind k that fails fails: a
// refinement's transcription, a summary's model call.
func newerFailPoint(k orderKind) orderHold {
	if k.refines() {
		return holdTranscriber
	}
	return holdSummarizer
}

// ---- the fakes

type orderTranscriber struct{ u *orderUnit }

func (tr orderTranscriber) Transcribe(ctx context.Context, _ string) (transcribe.BatchResult, error) {
	r := tr.u.r
	label := r.label(ctx)
	r.see(tr.u, label, r.refAttempt, false)
	n := r.count(r.transcribed, label)
	if ending, ok := r.step(holdTranscriber, label); ok {
		switch ending {
		case orderExit:
			return transcribe.BatchResult{}, errOrderExited
		case orderCancelled:
			return transcribe.BatchResult{}, r.cutOff(ctx, label)
		case orderFails:
			return transcribe.BatchResult{}, fmt.Errorf("the %s attempt's transcription fails", label)
		case orderStoreError: // the commit's
			r.arm(faultCommit)
		}
	}
	line := fmt.Sprintf("%s's line %d", label, n)
	return transcribe.BatchResult{Transcript: line, Words: []transcribe.TimestampedWord{{Text: line, Start: 0, End: 0.5}}}, nil
}

// orderSummarizer is every summarizer the app has: the manager's, the
// requested summaries', the backlog's and a merged session's.
type orderSummarizer struct{ u *orderUnit }

func (s orderSummarizer) summarize(ctx context.Context) (title, text string, err error) {
	r := s.u.r
	label := r.label(ctx)
	r.see(s.u, label, r.sumAttempt, true)
	n := r.count(r.summarized, label)
	if label == labelOlder && r.alone == nil && r.c.at == orderAtRelease && !r.c.older.repairs() {
		// The release is held after the failure's write: the summary fails
		// at once.
		return "", "", errors.New("the older attempt's summary fails")
	}
	if ending, ok := r.step(holdSummarizer, label); ok {
		switch ending {
		case orderExit:
			return "", "", errOrderExited
		case orderCancelled:
			return "", "", r.cutOff(ctx, label)
		case orderFails:
			return "", "", fmt.Errorf("the %s attempt's summary fails", label)
		case orderStoreError: // the write's
			r.arm(faultWrite)
		}
	}
	return label + "'s title", fmt.Sprintf("%s's summary %d", label, n), nil
}

func (s orderSummarizer) Summarize(ctx context.Context, _, _ string) (string, string, string, string, error) {
	title, text, err := s.summarize(ctx)
	return title, text, "order-preset", "{}", err
}

func (s orderSummarizer) SummarizeReported(ctx context.Context, _, _ string) (string, string, string, string, string, error) {
	title, text, err := s.summarize(ctx)
	return title, text, "order-preset", "{}", "order-model", err
}

func (s orderSummarizer) SummarizeWithPreset(ctx context.Context, _, _, _ string) (string, string, string, error) {
	title, text, err := s.summarize(ctx)
	return title, text, "{}", err
}

func (s orderSummarizer) SummarizeWithPresetReported(ctx context.Context, _, _, _ string) (string, string, string, string, error) {
	title, text, err := s.summarize(ctx)
	return title, text, "{}", "order-model", err
}

// orderHub is the manager's and the summary paths' announcements. The
// release is held in the announcement of the older attempt's failed summary,
// after its write and before the attempt ends.
type orderHub struct{ r *orderRun }

func (h orderHub) BroadcastLiveTranscript(string, transcribe.Segment)             {}
func (h orderHub) BroadcastSessionStarted(string)                                 {}
func (h orderHub) BroadcastSessionEnded(string, time.Duration)                    {}
func (h orderHub) BroadcastLiveTranscriptInterim(string, int, string, float64)    {}
func (h orderHub) BroadcastSessionComponentStatus(string, string, string, string) {}
func (h orderHub) BroadcastSummaryReady(string, string, string, string, string)   {}
func (h orderHub) BroadcastSummaryFailed(_, _, _, _, _ string) {
	if ending, held := h.r.gate.hold(holdRelease, h.r.phaseLabel()); held {
		h.r.note("the older attempt's release went on (%s)", ending)
	}
}

// summaryLabel is the attempt a stored summary text is of: the label a fake
// wrote in it, "(empty)" for none, "(raw)" for a structured summary not yet
// repaired.
func summaryLabel(text string) string {
	switch {
	case strings.TrimSpace(text) == "":
		return "(empty)"
	case strings.HasPrefix(strings.TrimSpace(text), "{"):
		return "(raw)"
	}
	if label := labelOfText(text); label != "" {
		return label
	}
	return "(other)"
}

// deliver is a summary_ready publish (the manager's PublishSummaryReady, and
// the summary paths' publish), made by Envoy's own publisher: a send is
// counted for the attempt whose summary the publisher read, which is what
// Envoy gets.
func (r *orderRun) deliver(u *orderUnit, id string) {
	if u.closed.Load() {
		return
	}
	// Envoy's own publisher decides what it sends: a sendable summary of a
	// version Envoy does not have (PublishSummaryReady). orderEnvoyStore
	// counts each send.
	_ = u.publisher.PublishSummaryReady(context.Background(), id)
	if r.alone == nil && r.c.older.repairs() && r.c.at == orderAtRelease && r.phaseLabel() == labelOlder {
		if ending, held := r.gate.hold(holdRelease, labelOlder); held {
			r.note("the older repair's publish went on (%s)", ending)
		}
	}
}

// deliveryFaults is I4's count of summary_ready deliveries: per label, the
// deliveries equal the summaries stored (stored), by the rules in it. It
// returns a fault for each label that breaks them.
func (r *orderRun) deliveryFaults(stored, delivered map[string]int, lines []orderLogLine, row *orderRow) []string {
	stores := maps.Clone(stored)
	for label := range delivered {
		if _, ok := stores[label]; !ok {
			stores[label] = 0
		}
	}
	// A delivery sends what the session holds as it is sent: a summary
	// replaced before its delivery went out is delivered as the summary that
	// replaced it, which then has one delivery more than it stored for each
	// earlier summary with one fewer.
	firstStore, lastStore := map[string]int{}, map[string]int{}
	for i := range lines {
		l := &lines[i]
		if !orderSummaryStore(l) {
			continue
		}
		label := summaryLabel(l.NewSummary)
		if _, ok := firstStore[label]; !ok {
			firstStore[label] = i
		}
		lastStore[label] = i
	}
	deficit, excess := map[string]int{}, map[string]int{}
	for label, n := range stores {
		if d := delivered[label]; d < n {
			deficit[label] = n - d
		} else if d > n {
			excess[label] = d - n
		}
	}
	for label := range deficit {
		for other := range excess {
			for deficit[label] > 0 && excess[other] > 0 && lastStore[other] > firstStore[label] {
				deficit[label]--
				excess[other]--
			}
		}
	}
	// A summary that a later write replaced or cleared before its delivery
	// read the session is not sent: the delivery sends what the session
	// holds, and nothing for an empty or unfinished summary.
	replacedAfter := map[string]bool{}
	for i := range lines {
		l := &lines[i]
		old := summaryLabel(l.OldSummary)
		if last, ok := lastStore[old]; ok && i > last && l.NewSummary != l.OldSummary {
			replacedAfter[old] = true
		}
	}
	var faults []string
	for label, n := range stores {
		d := delivered[label]
		switch {
		case deficit[label] == 0 && excess[label] == 0:
		case deficit[label] > 0 && excess[label] == 0 && replacedAfter[label]:
		case r.stopped && deficit[label] > 0 && excess[label] == 0 && summaryLabel(row.Summary) == label && row.EnvoyPublishStatus == "pending" &&
			orderSummarySendable(row.Status, row.SummaryStatus, row.Summary):
		default:
			faults = append(faults, fmt.Sprintf("I4: %d summary_ready deliveries of the %s summary, and %d stored (%d not delivered, %d delivered more than stored, after a replaced summary's)", d, label, n, deficit[label], excess[label]))
		}
	}
	slices.Sort(faults)
	return faults
}

// orderSummarySendable is Envoy's rule for a summary it may be sent
// (summarySendable in internal/envoy/publisher.go), for a session whose
// ended_at is set: an ended session's summary with text, completed, or
// failed with the text it kept. A running summary, or one with no text, is
// never sent.
func orderSummarySendable(status, summaryStatus, summary string) bool {
	return status == storage.SessionEnded && strings.TrimSpace(summary) != "" &&
		(summaryStatus == storage.SummaryCompleted || summaryStatus == storage.SummaryFailed)
}

// orderEnvoyStore is the store Envoy's publisher reads and marks in the
// harness (envoy.Store). The publisher marks a version published only after
// the hub took its send, and every send of a version carries one idempotency
// key (the session and version, envoy's eventDelivery), which the hub stores
// once (envoyHub). So the first such mark of a version is a summary_ready
// delivery, of the summary the publisher read at that version.
type orderEnvoyStore struct {
	*storage.SQLiteStore
	r *orderRun
}

func (s orderEnvoyStore) GetSession(id string) (storage.Session, error) {
	sess, err := s.SQLiteStore.GetSession(id)
	if err == nil {
		s.r.mu.Lock()
		s.r.envoyRead[sess.SummaryVersion] = summaryLabel(sess.Summary)
		s.r.mu.Unlock()
	}
	return sess, err
}

func (s orderEnvoyStore) UpdateEnvoyPublishStatusAtVersion(id string, version int, status string) (bool, error) {
	if status == storage.EnvoyPublishPublished {
		s.r.mu.Lock()
		label, first := s.r.envoyRead[version], !s.r.envoySent[version]
		s.r.envoySent[version] = true
		s.r.mu.Unlock()
		if first {
			s.r.count(s.r.delivered, label)
		}
	}
	return s.SQLiteStore.UpdateEnvoyPublishStatusAtVersion(id, version, status)
}

// envoyQueue is a row's Envoy delivery state, with a summary this run's
// publisher sent (published at a version it sent) read as the queued one it
// was: Envoy's publisher takes a queued summary off the queue as it sends it.
func (r *orderRun) envoyQueue(status string, version int) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if status == storage.EnvoyPublishPublished && r.envoySent[version] {
		return storage.EnvoyPublishPending
	}
	return status
}

type orderPublisher struct{ u *orderUnit }

func (p orderPublisher) PublishSessionStarted(context.Context, string) error { return nil }
func (p orderPublisher) PublishSessionEnded(context.Context, string) error   { return nil }
func (p orderPublisher) PublishSummaryReady(_ context.Context, id string) error {
	p.u.r.deliver(p.u, id)
	return nil
}

// sealed is the sealed hook of unit u: it carries no context, so its label
// is the phase's.
func (u *orderUnit) sealed(string) error {
	r := u.r
	label := r.phaseLabel()
	r.see(u, label, r.refAttempt, false)
	r.count(r.sealedCalls, label)
	ending, ok := r.step(holdSealed, label)
	if !ok {
		return nil
	}
	switch ending {
	case orderExit:
		return errOrderExited
	case orderFails, orderCancelled:
		// Unsealed: the attempt waits (awaitSessionSealed), and reads
		// whether it still holds the refinement before its next call,
		// which finds the lines sealed.
		return errors.New("a join of the meeting is still open")
	case orderStoreError: // the claim's
		r.arm(faultClaim)
	}
	return nil
}

// restore is the runner's restore of a recording removed from unit u.
func (u *orderUnit) restore(ctx context.Context, _ storage.Session) (deletionRecordingSet, error) { //nolint:gocritic // the signature of segmentDeleteRunner.ensureRecordings
	r := u.r
	label := r.label(ctx)
	r.see(u, label, r.refAttempt, false)
	if err := r.holdRestore(ctx, label); err != nil {
		return deletionRecordingSet{}, err
	}
	path := filepath.Join(r.dir, r.id+".mp3")
	if err := os.WriteFile(path, []byte("restored synthetic audio"), 0o600); err != nil {
		return deletionRecordingSet{}, err
	}
	return deletionRecordingSet{Paths: []string{path}, Downloaded: []string{path}}, nil
}

func (r *orderRun) holdRestore(ctx context.Context, label string) error {
	ending, ok := r.step(holdRestore, label)
	if !ok {
		return nil
	}
	switch ending {
	case orderExit:
		return errOrderExited
	case orderCancelled:
		return r.cutOff(ctx, label)
	case orderFails:
		return errors.New("the Drive restore failed: the download was refused")
	}
	return nil
}

// orderDrive is the Drive a recovery restores a removed recording from.
type orderDrive struct {
	u    *orderUnit
	fail bool
}

func (d orderDrive) ListFolderFiles(context.Context, string) ([]*drive.File, error) {
	if d.fail {
		return nil, errors.New("the Drive restore failed: Drive is unavailable")
	}
	return []*drive.File{{Name: recordingname.FileName(d.u.r.id + ".mp3"), MimeType: "audio/mpeg"}}, nil
}

func (d orderDrive) DownloadRecording(ctx context.Context, _, _, destination string) error {
	r := d.u.r
	label := r.label(ctx)
	r.see(d.u, label, r.refAttempt, false)
	if err := r.holdRestore(ctx, label); err != nil {
		return err
	}
	return os.WriteFile(destination, []byte("restored synthetic audio"), 0o600)
}

// ---- a process of the app

// orderUnit is one process of the app on the run's database file, wired by the
// app's own functions as main wires them.
type orderUnit struct {
	r        *orderRun
	label    string
	db       *storage.SQLiteStore
	manager  *session.Manager
	runner   *segmentDeleteRunner
	warnings *warningsRegistry
	recovery *stopRecovery
	hooks    *server.ControlHooks
	handler  http.Handler
	kept     *keptRecordings
	hub      orderHub
	cfgStore *config.Store
	// publisher is Envoy's own publisher, on orderEnvoyStore and a hub that
	// takes every send.
	publisher *envoy.Publisher
	closed    atomic.Bool
}

// open starts a process on the run's file. A restart's runs the start's
// recoveries first, in main's order.
func (r *orderRun) open(label string) *orderUnit {
	r.t.Helper()
	db, err := storage.NewSQLiteStore(r.dbPath)
	if err != nil {
		r.t.Fatalf("harness: open the store: %v", err)
	}
	u := &orderUnit{r: r, label: label, db: db, warnings: newWarningsRegistry(), hub: orderHub{r: r}}
	r.unit = u
	r.units = append(r.units, u)
	if label != labelOlder {
		if _, err := db.RecoverStaleSessions(r.dir, ""); err != nil {
			r.t.Fatal(err)
		}
		u.recovery = orderRecoverAtStart(db, u.warnings)
		if _, err := db.RecoverInterruptedSummaries(); err != nil {
			r.t.Fatal(err)
		}
	}
	if u.cfgStore, _, err = config.NewStore(""); err != nil {
		r.t.Fatal(err)
	}
	if err := u.cfgStore.Update(func(c *config.Config) { c.AudioDir = r.dir }); err != nil {
		r.t.Fatal(err)
	}
	sum := orderSummarizer{u: u}
	u.manager = session.NewManager(db, &recordingAt{dir: r.dir}, nil, u.hub, session.NewDetector(time.Hour), 0, discardLogger)
	u.manager.SetBatchTranscriber(orderTranscriber{u: u})
	u.manager.SetSummarizer(sum)
	u.manager.SetSessionSealedHook(u.sealed)
	u.manager.SetEventPublisher(orderPublisher{u: u})
	if u.publisher, err = envoy.NewPublisher("http://envoy-hub.order.invalid", orderEnvoyStore{SQLiteStore: db, r: r},
		envoy.WithLogger(discardLogger), envoy.WithHTTPClient(&http.Client{Transport: &countingHub{}})); err != nil {
		r.t.Fatal(err)
	}
	u.manager.SetRefinementWaitTimeout(time.Minute)
	refused := newRefusedCuts(db)
	if u.runner, err = orderDeleteRunner(db, u.cfgStore, u.manager, refused, u.warnings); err != nil {
		r.t.Fatal(err)
	}
	u.runner.ensureRecordings = u.restore
	u.runner.refine = u.recordRefine(u.manager.RefineSession)
	u.hooks = &server.ControlHooks{}
	orderWireStoreWork(u.hooks, u.manager, db, u.runner, sum, u.hub, func(id string) { r.deliver(u, id) }, u.cfgStore)
	wireSegmentDeletion(u.hooks, u.warnings, refused, u.runner)
	orderTrackHooks(u.hooks, u.bind)
	if u.handler, err = piHandler(fstest.MapFS{"index.html": {Data: []byte("ok")}}, server.NewHub(), db, u.hooks, "", nil, u.cfgStore); err != nil {
		r.t.Fatal(err)
	}
	u.kept = newKeptRecordings(db, nil, r.dir, nil, orderKeptFinish{u: u})
	return u
}

// bind is put around each hook whose work a request starts now and runs
// later (orderTrackHooks): it takes the request's attempt and counts the
// work at once, and the function it returns runs the work as that attempt,
// on its context, and ends the count. A request whose start fails calls it
// with nothing to run.
func (u *orderUnit) bind() func(run func(context.Context) error) error {
	r := u.r
	label := *r.reqLabel.Load()
	wg := r.wg(label)
	wg.Add(1)
	r.mu.Lock()
	r.entered[label]++
	ctx := r.ctxs[label]
	r.mu.Unlock()
	if ctx == nil {
		ctx = withOrderLabel(context.Background(), label)
	}
	return func(run func(context.Context) error) error {
		defer wg.Done()
		if run == nil {
			return nil
		}
		return run(ctx)
	}
}

// recordRefine is the runner's refine (RefineSession), with what it returned
// to each attempt and the row as it was then (I7).
func (u *orderUnit) recordRefine(refine func(context.Context, string, string, time.Time) error) func(context.Context, string, string, time.Time) error {
	return func(ctx context.Context, id, audioPath string, startedAt time.Time) error {
		err := refine(ctx, id, audioPath, startedAt)
		ret := orderRefineReturn{label: u.r.label(ctx), err: err, outcome: orderRefineOutcome(err)}
		if !u.closed.Load() {
			ret.row, ret.readErr = readOrderRow(u.db, id)
		} else {
			ret.readErr = errOrderExited
		}
		u.r.mu.Lock()
		u.r.returns = append(u.r.returns, ret)
		u.r.mu.Unlock()
		return err
	}
}

// orderKeptFinish is the kept recordings' refiner (the manager), with the
// refinement counted as the older attempt's work.
type orderKeptFinish struct{ u *orderUnit }

func (f orderKeptFinish) RefinesRecordings() bool { return f.u.manager.RefinesRecordings() }

func (f orderKeptFinish) RefineSession(ctx context.Context, id, audioPath string, startedAt time.Time) error {
	return f.u.bind()(func(labeled context.Context) error {
		// The kept recording's context may carry its start's claim: the
		// label goes on top of it, and the run's stop reaches it.
		label, _ := labeled.Value(orderLabelKey{}).(string)
		merged, stop := mergeCancel(withOrderLabel(ctx, label), labeled)
		defer stop()
		return f.u.recordRefine(f.u.manager.RefineSession)(merged, id, audioPath, startedAt)
	})
}

// mergeCancel is ctx, cancelled also when other is, with other's cause.
func mergeCancel(ctx, other context.Context) (context.Context, func()) {
	merged, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(other, func() { cancel(context.Cause(other)) })
	return merged, func() { stop(); cancel(nil) }
}

// close ends the process: its background work, then its store.
func (u *orderUnit) close() {
	if !u.closed.CompareAndSwap(false, true) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = u.manager.StopBackground(ctx)
	closeOrderStore(u.db)
}

// crash is a process exit while the older attempt is held: the store closes
// first, so nothing the held attempt does after reaches it, then its contexts
// end with the stop's cause and its held call returns. The newer writer's
// context ends with it once the newer has run in that process (R-b); in R-a
// the newer runs in the next one.
func (r *orderRun) crash(u *orderUnit, newerRan bool) {
	r.stopped = true
	u.closed.Store(true)
	closeOrderStore(u.db)
	r.stop[labelOlder](stopping.ErrStopped)
	if newerRan {
		r.stop[labelNewer](stopping.ErrStopped)
	}
	if r.gate != nil {
		select {
		case r.gate.release <- orderExit:
		default:
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := u.manager.StopBackground(ctx); err != nil {
		r.note("the exited process's background work did not end: %v", err)
	}
	r.waitNewer()
}

// waitNewer waits for a newer writer that could not end while the older
// held the deletion lock.
func (r *orderRun) waitNewer() {
	if r.newerDone != nil && !orderWaitDone(r.newerDone, 10*time.Second) {
		r.note("UNKNOWN: the newer writer did not end within 10 s of the older's release")
	}
}

// stopGracefully is the app's stop while the older attempt is held
// (is-cancelled): the stop's cause reaches its contexts and the manager's
// background work, the held call returns it, the work ends, and the store
// closes.
func (r *orderRun) stopGracefully(u *orderUnit) {
	r.stopped = true
	for _, label := range []string{labelOlder, labelNewer} {
		r.stop[label](stopping.ErrStopped)
	}
	stopped := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		stopped <- u.manager.StopBackground(ctx)
	}()
	r.gate.release <- orderCancelled
	if err := <-stopped; err != nil {
		r.note("the stop's background work did not end: %v", err)
	}
	r.waitNewer()
	u.closed.Store(true)
	closeOrderStore(u.db)
}

// request is an HTTP request to the process's API.
func (u *orderUnit) request(method, path, body string) (int, string) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	u.handler.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

// statusWarnings is GET /api/status's warnings that name the run's session,
// with its id replaced by <session>.
func (u *orderUnit) statusWarnings() ([]string, error) {
	code, body := u.request(http.MethodGet, "/api/status", "")
	if code != http.StatusOK {
		return nil, fmt.Errorf("GET /api/status = %d %s", code, body)
	}
	var status struct {
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(body), &status); err != nil {
		return nil, err
	}
	var mine []string
	for _, w := range status.Warnings {
		if strings.Contains(w, u.r.id) {
			mine = append(mine, strings.ReplaceAll(w, u.r.id, "<session>"))
		}
	}
	return mine, nil
}

// waitStarted waits until a request's background work for label has entered
// its hook (the handler starts it in a goroutine of its own), then until it
// ends.
func (r *orderRun) waitStarted(label string, before int) {
	deadline := time.Now().Add(5 * time.Second)
	for r.enteredCount(label) == before {
		if time.Now().After(deadline) {
			r.note("UNKNOWN: the %s attempt's background work never started", label)
			return
		}
		time.Sleep(time.Millisecond)
	}
	r.wg(label).Wait()
}

// ---- the attempts

// runKind makes one attempt of kind as label on u, and returns once its work
// has ended. An end's work goes on in the manager's goroutines; settle waits
// for them.
func (r *orderRun) runKind(u *orderUnit, kind orderKind, label string) {
	ctx := r.ctxs[label]
	if ctx == nil {
		ctx = withOrderLabel(context.Background(), label)
	}
	switch kind {
	case orderEnd:
		if err := u.manager.ForceEndSession(ctx); err != nil {
			r.note("%s end: %v", label, err)
		}
	case orderKept:
		saved := filepath.Join(r.dir, r.id+".mp3")
		if err := os.WriteFile(saved, []byte("kept synthetic audio"), 0o600); err != nil {
			r.t.Error(err)
			return
		}
		sess, err := u.db.GetSession(r.id)
		if err != nil {
			r.note("%s kept: %v", label, err)
			return
		}
		r.setRequestLabel(label)
		before := r.enteredCount(label)
		orderAdoptKept(u.kept, &sess, saved)
		if now, err := u.db.GetSession(r.id); err == nil && now.AudioPath != "" {
			r.waitStarted(label, before)
		}
	case orderRetry:
		r.post(u, label, "/api/sessions/"+r.id+"/retry-refinement", "")
	case orderMerge:
		u.hooks.OnSessionMerged(ctx, r.id)
	case orderRecovery:
		orderRefineUnfinishedDeletion(ctx, u.runner, orderDrive{u: u}, r.dir, r.id, u.warnings)
	case orderSweep:
		orderResumeStopped(ctx, u.db, u.warnings, u.runner)
	case orderBackfill, orderEmpty:
		summarizeBackfillSession(ctx, u.db, orderSummarizer{u: u}, u.hub, func(id string) { r.deliver(u, id) }, r.id)
	case orderResummary:
		r.post(u, label, "/api/sessions/"+r.id+"/resummarize", `{"preset":"order-preset"}`)
	case orderRetrySummary:
		r.post(u, label, "/api/sessions/"+r.id+"/retry-summary", "")
	case orderBatch:
		r.batches++
		name := fmt.Sprintf("batches/order-%s-%d", label, r.batches)
		took, err := orderSubmitBatch(u.db, name, r.id)
		if err != nil || !took {
			r.note("%s batch job took the session: %t (%v)", label, took, err)
			return
		}
		if row, err := readOrderRow(u.db, r.id); err == nil {
			r.mu.Lock()
			if r.batchClaims == nil {
				r.batchClaims = map[string]orderBatchClaim{}
			}
			r.batchClaims[label] = orderBatchClaim{attempt: row.SummaryAttempt, generation: row.DeletionGeneration}
			r.mu.Unlock()
		}
		if label == labelOlder {
			r.oldBatch = name
		}
		r.applyBatch(ctx, u, name)
	case orderRepair:
		store := orderRepairStore{SQLiteStore: u.db, beforeWrite: func() error {
			ending, held := r.gate.hold(holdRepairWrite, r.label(ctx))
			switch {
			case !held:
				return nil
			case ending == orderExit:
				return errOrderExited
			case ending == orderStoreError:
				return errors.New("order: the store fails this write")
			}
			return nil
		}}
		repaired, err := repairStructuredSummaries(ctx, store, func(id string) { r.deliver(u, id) })
		if err != nil {
			r.note("%s repair: %v", label, err)
		}
		if repaired > 0 {
			r.mu.Lock()
			r.repairWrote = true
			r.mu.Unlock()
		}
	case orderDelete:
		segments, err := u.db.GetSegments(r.id)
		if err != nil || len(segments) == 0 {
			r.note("%s delete: no segment (%v)", label, err)
			return
		}
		// A refined segment when the session is refined, else the untimed one.
		pick := segments[0]
		for _, seg := range segments {
			if seg.TranscriptRevision > 0 {
				pick = seg
				break
			}
			if seg.Untimed {
				pick = seg
			}
		}
		if err := u.runner.DeleteRefinedText(ctx, r.id, pick.ID, pick.TranscriptRevision); err != nil {
			r.note("%s delete refused: %v", label, err)
		} else {
			r.mu.Lock()
			r.deleteDone = true
			r.mu.Unlock()
		}
	case orderGC:
		// The cleanup marks only a synced session, and the older's writes
		// leave the sync pending: a Drive sync of the session finishes first,
		// during the attempt, so the mark's refusal can come only from the
		// attempt's hold (planner D).
		synced, syncErr := orderFinishSync(u.db, r.id)
		row, err := readOrderRow(u.db, r.id)
		if err != nil {
			r.note("%s gc: %v", label, err)
			return
		}
		_, marked, err := u.db.MarkAudioRemoved(r.id, row.AudioPath, "", false, time.Now())
		r.mu.Lock()
		r.gcMarked = append(r.gcMarked, orderGCMark{before: row, synced: synced, syncErr: syncErr, marked: marked, err: err})
		r.mu.Unlock()
		if marked {
			for _, entry := range recordingname.Entries(row.AudioPath) {
				_ = os.Remove(recordingname.Resolve(entry, r.dir))
			}
		}
	case orderTitle:
		r.setRequestLabel(label)
		code, body := u.request(http.MethodPatch, "/api/sessions/"+r.id, `{"title":"a person's title"}`)
		r.mu.Lock()
		r.codes = append(r.codes, orderCode{label: label, path: "PATCH title", code: code, body: body})
		r.mu.Unlock()
		if code != http.StatusOK {
			r.note("%s title edit = %d %s", label, code, body)
		}
	}
}

// post is a request of label's attempt whose work the handler starts in the
// background: it returns once that work has ended.
func (r *orderRun) post(u *orderUnit, label, path, body string) {
	r.setRequestLabel(label)
	entered := r.enteredCount(label)
	code, answer := u.request(http.MethodPost, path, body)
	r.mu.Lock()
	r.codes = append(r.codes, orderCode{label: label, path: path, code: code, body: answer})
	r.mu.Unlock()
	if code/100 == 2 {
		r.waitStarted(label, entered)
	}
}

// applyBatch is the summary batch job of name: its model call (the
// summarizer, where the older is held), then the poll's apply of its result.
func (r *orderRun) applyBatch(ctx context.Context, u *orderUnit, name string) {
	label := r.label(ctx)
	result := summary.BatchResult{SessionID: r.id, PresetName: "order-preset", SpeakerNames: "{}", Model: "order-model"}
	title, text, err := orderSummarizer{u: u}.summarize(ctx)
	result.Title, result.Summary, result.Error = title, text, err
	if err != nil && stopping.CutOff(ctx) {
		r.note("%s batch job's poll was cut off by the stop", label)
		return
	}
	if errors.Is(err, errOrderExited) || u.closed.Load() {
		return
	}
	if _, _, err := applySummaryBatchResults(u.db, u.hub, func(id string) { r.deliver(u, id) }, name, []summary.BatchResult{result}); err != nil {
		r.note("%s batch apply: %v", label, err)
		// The job's session is still pending in its batch: the poller's next
		// poll applies the result again (pollSummaryBatches), once the store
		// error has passed (runNextPoll, after the fault is disarmed).
		r.mu.Lock()
		r.nextPoll = func() {
			if _, _, err := applySummaryBatchResults(u.db, u.hub, func(id string) { r.deliver(u, id) }, name, []summary.BatchResult{result}); err != nil {
				r.note("%s batch apply at the next poll: %v", label, err)
			}
		}
		r.mu.Unlock()
	}
}

// runNextPoll is the batch poller's next poll of a job whose apply a store
// error failed, on the process that polled it. A process that exited leaves
// the job to the next start's poll (restart).
func (r *orderRun) runNextPoll(u *orderUnit) {
	r.mu.Lock()
	poll := r.nextPoll
	r.nextPoll = nil
	r.mu.Unlock()
	if poll == nil || u.closed.Load() {
		return
	}
	poll()
}

// settle waits until the session is at rest: nothing running, nothing held,
// and no fake called for a moment. It returns false when that does not come
// within 5 s.
func (r *orderRun) settle(u *orderUnit) bool { return r.settleWithin(u, 5*time.Second) }

// owedToTheNextStart reports whether row is an end's refinement that its
// start could not take (a store error): the end's own write marked it owed
// (seal_wait), its start took no number, and the next start's recovery owes
// it one automatic retry (session.Manager's end, manager.go:948-954).
// Nothing of this process runs it: the row is at rest, as I1 allows.
func (r *orderRun) owedToTheNextStart(row *orderRow) bool {
	c := r.c
	return c.older == orderEnd && c.at == orderAtStart && c.ending == orderStoreError &&
		row.RefinementStatus == storage.RefinementPending && row.Resume == "seal_wait" &&
		row.RefinementAttempt == r.before.RefinementAttempt
}

// settleWithin is settle with its own deadline.
func (r *orderRun) settleWithin(u *orderUnit, within time.Duration) bool {
	deadline := time.Now().Add(within)
	last, quietSince := r.calls.Load(), time.Now()
	var lastSummary [3]string
	for {
		row, err := readOrderRow(u.db, r.id)
		if err != nil {
			return false
		}
		// A summary's write starts the quiet moment again, as a fake's call
		// does: a summary path stores its summary, then sends its delivery.
		summary := [3]string{row.Summary, row.SummaryStatus, strconv.Itoa(row.SummaryVersion)}
		if n := r.calls.Load(); n != last || summary != lastSummary {
			last, lastSummary, quietSince = n, summary, time.Now()
		}
		atRest := row.RefinementStatus != storage.RefinementRunning && row.SummaryStatus != storage.SummaryRunning &&
			(!slices.Contains([]string{"seal_wait", "restoring", "attempted"}, row.Resume) || r.owedToTheNextStart(&row))
		if atRest && time.Since(quietSince) > 20*time.Millisecond {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// restart is the next start on the run's file: its recoveries (open), the
// start's passes to their end with labels of their own, in the order main
// starts them (the backlog, the automatic retries, then the deletions'
// recovery; the backlog leaves the sessions that recovery owns to it:
// storage's GetSessionsForStartBackfill), and, after a batch job of the
// exited process, that job's late poll.
func (r *orderRun) restart() *orderUnit {
	r.setPhase(labelRestart)
	u := r.open(labelRestart)
	r.setPhase(labelRestartBackfill)
	summaryBackfill{store: u.db, online: newOnlineSummaries(u.db, fixedSummarizerOf(orderSummarizer{u: u}), u.hub, func(id string) { r.deliver(u, id) }), pollEvery: time.Second}.run(r.ctxs[labelRestartBackfill])
	r.setPhase(labelRestartSweep)
	orderRetryAtStart(r.ctxs[labelRestartSweep], u.recovery, u.warnings, u.runner)
	u.recovery.retries.Wait()
	r.setPhase(labelRestartRecovery)
	orderRecoverDeletionsAtStart(r.ctxs[labelRestartRecovery], u.runner, orderDrive{u: u}, u.warnings)
	if r.oldBatch != "" {
		r.setPhase(labelRestartPoll)
		r.applyBatch(r.ctxs[labelRestartPoll], u, r.oldBatch)
	}
	r.setPhase(labelRestart)
	return u
}

func orderWaitDone(done <-chan struct{}, within time.Duration) bool {
	select {
	case <-done:
		return true
	case <-time.After(within):
		return false
	}
}

// goKind runs kind as label in a goroutine of its own, with the run's pprof
// label (so a wait on the deletion lock is found as this run's), and closes
// the channel it returns when the call returns.
func (r *orderRun) goKind(u *orderUnit, kind orderKind, label string) <-chan struct{} {
	done := make(chan struct{})
	go pprof.Do(context.Background(), pprof.Labels("order-run", r.runID), func(context.Context) {
		defer close(done)
		r.runKind(u, kind, label)
	})
	return done
}

// quiet waits until label's tracked work has ended and no fake was called
// for a moment (at most 2 s).
func (r *orderRun) quiet(label string) {
	r.wg(label).Wait()
	deadline := time.Now().Add(2 * time.Second)
	last, since := r.calls.Load(), time.Now()
	for time.Now().Before(deadline) {
		if n := r.calls.Load(); n != last {
			last, since = n, time.Now()
		}
		if time.Since(since) > 20*time.Millisecond {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// fixture writes the session as the case finds it (in the fixture phase):
// ended with a recording on the unit (none for a kept recording), its
// refinement failed with no reason (no_audio for a kept recording), its
// summary completed and delivered (failed for the backfill, the empty path
// and a batch job; a raw structured summary for the repair), synced to Drive.
func (r *orderRun) fixture(u *orderUnit) {
	t, c, db := r.t, r.c, u.db
	r.setPhase(labelFixture)
	kinds := []orderKind{c.older, c.newer}
	has := func(k orderKind) bool { return kinds[0] == k || kinds[1] == k }
	if c.older == orderEnd {
		id, err := u.manager.ManualStartSession(withOrderLabel(context.Background(), labelFixture), "")
		if err != nil {
			t.Fatalf("harness: the end's session: %v", err)
		}
		r.id = id
		r.appendSegments(db)
		if has(orderDelete) {
			r.untimeLastSegment(db)
		}
		return
	}
	started := time.Date(2026, 11, 20, 8, 1, 31, 0, time.UTC)
	if err := db.CreateSession(r.id, started); err != nil {
		t.Fatal(err)
	}
	if !has(orderEmpty) {
		r.appendSegments(db)
	}
	if has(orderDelete) {
		r.untimeLastSegment(db)
	}
	audio := filepath.Join(r.dir, r.id+".mp3")
	if c.older == orderKept {
		audio = ""
	} else if err := os.WriteFile(audio, []byte("recorded synthetic audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := orderEndSession(db, r.id, started.Add(time.Minute), audio); err != nil {
		t.Fatal(err)
	}
	refinement, summaryStatus, text, title := storage.RefinementFailed, storage.SummaryCompleted, "fixture's summary", "fixture's title"
	if c.older == orderKept {
		refinement = storage.RefinementNoAudio
	}
	switch {
	case has(orderRepair):
		text = `{"title":"repair's title","summary":"repair's summary"}`
	case has(orderEmpty), has(orderBackfill), has(orderBatch):
		// The backfill, the empty path and a batch job take only a session
		// whose summary is owed.
		summaryStatus = storage.SummaryFailed
	}
	if _, err := db.DB().Exec(`UPDATE sessions SET refinement_status = ?, refinement_resume = '', summary = ?, summary_status = ?, title = ?,
		summarized_revision = refined_revision, envoy_publish_status = 'published', summary_version = 1 WHERE id = ?`,
		refinement, text, summaryStatus, title, r.id); err != nil {
		t.Fatal(err)
	}
	// The session is synced to Drive as it now is. A write of its documents
	// on a synced row sets the sync pending again (the sessions_documents_changed
	// trigger), so the sync is its own write, after them.
	if _, err := db.DB().Exec(`UPDATE sessions SET sync_status = ?, sync_state = ?, gdrive_folder_id = 'folder-order' WHERE id = ?`,
		storage.SyncSynced, storage.SyncStateSynced, r.id); err != nil {
		t.Fatal(err)
	}
	if row := r.mustRow(u); row.SyncStatus != storage.SyncSynced {
		t.Fatalf("harness: the fixture is not synced: sync %s/%s", row.SyncStatus, row.SyncState)
	}
	if c.older == orderSweep {
		if _, err := db.DB().Exec(`UPDATE sessions SET refinement_resume = 'pending', refinement_resume_generation = deletion_generation WHERE id = ?`, r.id); err != nil {
			t.Fatal(err)
		}
		// The start's recovery reads the retries the start owes (storage's
		// StartRetries), as main runs it before any pass; it leaves this
		// failed row's mark as it is.
		if err := db.RecoverStaleRefinements(); err != nil {
			t.Fatal(err)
		}
	}
	if c.removed && c.older != orderKept && c.older != orderEnd {
		r.removeRecording(db)
	}
}

// untimeLastSegment makes the session's last segment untimed, as one whose
// live result came with no capture time: the delete writer's Delete text
// removes it whether or not the session is refined (a refined segment needs
// a completed refinement), and either deletion moves deletion_generation.
func (r *orderRun) untimeLastSegment(db *storage.SQLiteStore) {
	if _, err := db.DB().Exec(`UPDATE segments SET untimed = 1, transcript_revision = 0
		WHERE id = (SELECT MAX(id) FROM segments WHERE session_id = ?)`, r.id); err != nil {
		r.t.Fatalf("harness: make a segment untimed: %v", err)
	}
}

func (r *orderRun) appendSegments(db *storage.SQLiteStore) {
	at := time.Date(2026, 11, 20, 8, 1, 40, 0, time.UTC)
	for i, text := range []string{"the first live line", "the second live line"} {
		if err := db.AppendSegment(r.id, transcribe.Segment{Speaker: i, Text: text, StartTime: float64(i), EndTime: float64(i) + 0.9, Timestamp: at.Add(time.Duration(i) * time.Second)}); err != nil {
			r.t.Fatal(err)
		}
	}
}

// removeRecording is the disk cleanup's removal of the recording (the real
// MarkAudioRemoved), then of its file. The cleanup marks only a synced
// session, and an end's or a kept recording's writes leave the sync pending:
// a Drive sync of the session finishes first (orderFinishSync).
func (r *orderRun) removeRecording(db *storage.SQLiteStore) {
	if synced, err := orderFinishSync(db, r.id); !synced {
		r.t.Fatalf("harness: sync the session before removing its recording: %v", err)
	}
	row, err := readOrderRow(db, r.id)
	if err != nil {
		r.t.Fatal(err)
	}
	_, marked, err := db.MarkAudioRemoved(r.id, row.AudioPath, "", false, time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC))
	if err != nil || !marked {
		r.t.Fatalf("harness: remove the recording: marked=%t err=%v (row %+v)", marked, err, row)
	}
	if err := os.Remove(filepath.Join(r.dir, r.id+".mp3")); err != nil && !os.IsNotExist(err) {
		r.t.Fatal(err)
	}
}

// waitEndSummary waits, at most 5 s, for the end's own summary to end: an
// end whose refinement could not start summarizes its live words in the
// manager's background (endSummary with no claim, generateSummary). Its
// calls carry no label of their own and take the phase's (label), so the
// newer phase must not begin before they end: a summary started after it
// would count as the newer attempt's.
func (r *orderRun) waitEndSummary(u *orderUnit) {
	deadline := time.Now().Add(5 * time.Second)
	for {
		row, err := readOrderRow(u.db, r.id)
		if err == nil && row.SummaryAttempt > r.before.SummaryAttempt && row.SummaryStatus != storage.SummaryRunning {
			return
		}
		if err != nil || time.Now().After(deadline) {
			r.t.Errorf("UNKNOWN: the end's own summary did not end within 5 s of its call's return (row summary_attempt %d, status %q, before %d; %v)", row.SummaryAttempt, row.SummaryStatus, r.before.SummaryAttempt, err)
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// runOrderCase runs case c once and returns the run at rest.
func runOrderCase(t *testing.T, root string, c *orderCase) *orderRun {
	r := newOrderRun(t, root, c)
	u := r.open(labelOlder)
	r.fixture(u)
	r.before, r.beforeSeq = r.mustRow(u), lastLogSeq(u.db)
	r.setPhase(labelOlder)

	if c.at == orderAtStart {
		r.arm(startFault(c.older))
		if !orderWaitDone(r.goKind(u, c.older, labelOlder), 10*time.Second) {
			r.note("UNKNOWN: the older attempt did not return within 10 s")
		}
		r.wg(labelOlder).Wait()
		if c.older == orderEnd {
			r.waitEndSummary(u)
		}
		r.settle(u)
		r.disarmChecked()
		r.runNextPoll(u)
		r.runNewer(u)
		r.waitNewer()
		r.atRest = r.settle(u)
		r.final = r.mustRow(u)
		return r
	}

	r.gate = newOrderGate(c.hold())
	olderDone := r.goKind(u, c.older, labelOlder)
	returned, deadline := olderDone, time.After(10*time.Second)
	for entered := false; !entered && !r.unreached; {
		select {
		case <-r.gate.entered:
			entered = true
		case <-returned:
			if c.older != orderEnd {
				r.unreached = true
			}
			// The end's call returns once it has started its work in the
			// manager's background, which goes on to the step.
			returned = nil
		case <-deadline:
			r.unreached = true
		}
	}
	if r.unreached {
		// The older never reached the step: the order is not the one the
		// name says. It is reported, and its run is not checked.
		return r
	}
	if c.removed && (c.older == orderEnd || c.older == orderKept) {
		r.removeRecording(u.db)
	}

	switch c.ending {
	case orderRestartA:
		r.crash(u, false)
		orderWaitDone(olderDone, 10*time.Second)
		u = r.restart()
		r.runNewer(u)
		r.waitNewer()
	case orderRestartB:
		r.runNewer(u)
		r.midState(u)
		r.crash(u, true)
		orderWaitDone(olderDone, 10*time.Second)
		u = r.restart()
	case orderCancelled:
		r.runNewer(u)
		r.midState(u)
		r.setPhase(labelOlder)
		r.stopGracefully(u)
		orderWaitDone(olderDone, 10*time.Second)
		u = r.restart()
	default:
		r.runNewer(u)
		r.midState(u)
		r.setPhase(labelOlder)
		r.gate.release <- c.ending
		if !orderWaitDone(olderDone, 10*time.Second) {
			r.note("UNKNOWN: the older attempt did not return within 10 s of its release")
		}
		r.wg(labelOlder).Wait()
		r.waitNewer()
		r.settle(u)
		r.disarmChecked()
		r.runNextPoll(u)
	}
	r.atRest = r.settle(u)
	r.final = r.mustRow(u)
	return r
}

// runNewer runs the newer writer to its end. A newer writer that waits for
// the deletion lock the held older one holds (a restore) cannot end first:
// the run notes it and goes on, and the newer ends after the older's release.
func (r *orderRun) runNewer(u *orderUnit) {
	r.setPhase(labelNewer)
	if r.alone == nil && r.entry == "" && !r.c.restarts() {
		r.takeFound(u)
	}
	if row, err := readOrderRow(u.db, r.id); err == nil {
		r.atNewerStart = row.RefinementAttempt
	}
	done := r.goKind(u, r.c.newer, labelNewer)
	deadline := time.Now().Add(5 * time.Second)
	polls := 0
	for {
		select {
		case <-done:
			r.quiet(labelNewer)
			return
		default:
		}
		polls++
		if polls > 100 && polls%25 == 0 && r.blockedOnTheDeletionLock() {
			r.newerBlocked = true
			r.note("the newer writer waits for the deletion lock the held older one holds")
			r.newerDone = done
			return
		}
		if time.Now().After(deadline) {
			r.newerBlocked = true
			r.note("UNKNOWN: the newer writer did not end within 5 s")
			r.newerDone = done
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// blockedOnTheDeletionLock reports whether a goroutine of this run waits for a
// session's deletion lock (sessionDeletionLocks.lock).
func (r *orderRun) blockedOnTheDeletionLock() bool {
	var b strings.Builder
	if err := pprof.Lookup("goroutine").WriteTo(&b, 1); err != nil {
		return false
	}
	mine := `"order-run":"` + r.runID + `"`
	for _, g := range strings.Split(b.String(), "\n\n") {
		if strings.Contains(g, mine) && strings.Contains(g, "(*sessionDeletionLocks).lock") {
			return true
		}
	}
	return false
}

func (r *orderRun) mustRow(u *orderUnit) orderRow {
	row, err := readOrderRow(u.db, r.id)
	if err != nil {
		r.t.Fatalf("harness: read the session: %v", err)
	}
	return row
}

// ---- reading the session

// orderRow is the session's row as the invariants read it.
type orderRow struct {
	Status, RefinementStatus, Resume, RefinementError, RefinedTranscript string
	SummaryStatus, Summary, Title, EnvoyPublishStatus                    string
	AudioPath, AudioRemovedAt, GDriveFolderID, SyncStatus, SyncState     string
	RefinementAttempt, SummaryAttempt, DeletionGeneration                int
	SummaryVersion, SummarizedRevision, RefinedRevision                  int
	TestSession                                                          bool
}

const orderRowQuery = `SELECT status, refinement_status, refinement_resume, refinement_error, refined_transcript,
		summary_status, COALESCE(summary, ''), title, envoy_publish_status,
		audio_path, audio_removed_at, gdrive_folder_id, sync_status, sync_state,
		refinement_attempt, summary_attempt, deletion_generation, summary_version, summarized_revision, refined_revision, test_session
		FROM sessions WHERE id = ?`

// orderRowStmts holds each open store's prepared orderRowQuery: a run reads
// the row every few milliseconds while it waits, and SQLite parsed the
// query again for each read. closeOrderStore drops it with its store.
var orderRowStmts sync.Map // *sql.DB -> *sql.Stmt

func orderRowStmt(db *storage.SQLiteStore) (*sql.Stmt, error) {
	if st, ok := orderRowStmts.Load(db.DB()); ok {
		return st.(*sql.Stmt), nil
	}
	st, err := db.DB().Prepare(orderRowQuery)
	if err != nil {
		return nil, err
	}
	if prev, loaded := orderRowStmts.LoadOrStore(db.DB(), st); loaded {
		_ = st.Close()
		return prev.(*sql.Stmt), nil
	}
	return st, nil
}

// closeOrderStore closes a unit's store and its prepared statement.
func closeOrderStore(db *storage.SQLiteStore) {
	if st, ok := orderRowStmts.LoadAndDelete(db.DB()); ok {
		_ = st.(*sql.Stmt).Close()
	}
	_ = db.Close()
}

func readOrderRow(db *storage.SQLiteStore, id string) (orderRow, error) {
	var row orderRow
	st, err := orderRowStmt(db)
	if err != nil {
		return row, err
	}
	err = st.QueryRow(id).Scan(&row.Status, &row.RefinementStatus, &row.Resume, &row.RefinementError, &row.RefinedTranscript,
		&row.SummaryStatus, &row.Summary, &row.Title, &row.EnvoyPublishStatus,
		&row.AudioPath, &row.AudioRemovedAt, &row.GDriveFolderID, &row.SyncStatus, &row.SyncState,
		&row.RefinementAttempt, &row.SummaryAttempt, &row.DeletionGeneration, &row.SummaryVersion, &row.SummarizedRevision, &row.RefinedRevision, &row.TestSession)
	return row, err
}

// orderLogLine is one change of the session's row (orderLogSchema).
type orderLogLine struct {
	Seq                    int
	OldStatus, NewStatus   string
	OldRA, NewRA           int
	OldSA, NewSA           int
	OldDG, NewDG           int
	OldRS, NewRS           string
	OldSS, NewSS           string
	OldSummary, NewSummary string
	OldTitle, NewTitle     string
	OldRefined, NewRefined string
	OldResume, NewResume   string
	OldVersion, NewVersion int
}

func readOrderLog(db *storage.SQLiteStore, after int) ([]orderLogLine, error) {
	rows, err := db.DB().Query(`SELECT seq, old_status, new_status, old_ra, new_ra, old_sa, new_sa, old_dg, new_dg, old_rs, new_rs, old_ss, new_ss,
		COALESCE(old_summary, ''), COALESCE(new_summary, ''), old_title, new_title, old_refined, new_refined, old_resume, new_resume, old_version, new_version
		FROM order_log WHERE seq > ? ORDER BY seq`, after)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var lines []orderLogLine
	for rows.Next() {
		var l orderLogLine
		if err := rows.Scan(&l.Seq, &l.OldStatus, &l.NewStatus, &l.OldRA, &l.NewRA, &l.OldSA, &l.NewSA, &l.OldDG, &l.NewDG, &l.OldRS, &l.NewRS, &l.OldSS, &l.NewSS,
			&l.OldSummary, &l.NewSummary, &l.OldTitle, &l.NewTitle, &l.OldRefined, &l.NewRefined, &l.OldResume, &l.NewResume, &l.OldVersion, &l.NewVersion); err != nil {
			return nil, err
		}
		lines = append(lines, l)
	}
	return lines, rows.Err()
}

func lastLogSeq(db *storage.SQLiteStore) int {
	var seq int
	_ = db.DB().QueryRow(`SELECT COALESCE(MAX(seq), 0) FROM order_log`).Scan(&seq)
	return seq
}

// backfillCandidate reports whether the session is among the backfill's
// candidates (GetSessionsForBackfill).
func backfillCandidate(db *storage.SQLiteStore, id string) (bool, error) {
	ids, err := db.GetSessionsForBackfill()
	if err != nil {
		return false, err
	}
	return slices.Contains(ids, id), nil
}

// ---- the invariants

// orderWarningText is GET /api/status's warning for a row that plan 2.7's
// query lists, per decision D3: this test's own table, not production's text
// builder. The reason is the first of the stored refinement_error, "its
// automatic retry was cut off" for an exhausted retry, and "its refinement
// failed"; whether Retry can run is the check Retry runs (a recording on this
// unit, or one removed from it whose synced Drive folder still exists).
func orderWarningText(row *orderRow, local bool) string {
	reason := row.RefinementError
	switch {
	case reason != "":
	case row.Resume == "exhausted":
		reason = "its automatic retry was cut off"
	default:
		reason = "its refinement failed"
	}
	if strings.HasPrefix(reason, "refinement refused") {
		return "Session <session> was not refined, and keeps its deleted text out: " + reason
	}
	text := "Session <session> is not refined: " + reason + "."
	if row.RefinementStatus == storage.RefinementCompleted {
		// Ruling (b): a Retry that failed before its claim on a completed
		// row keeps the refinement and stores why.
		text = "Session <session> keeps its earlier refinement, but Retry refinement failed: " + reason + "."
	}
	switch {
	case local:
		return text + " Press Retry refinement."
	case row.AudioRemovedAt == "":
		return text + " It cannot be refined again: no recording is available on this unit or Drive."
	case strings.TrimSpace(row.GDriveFolderID) == "":
		return text + " It cannot be refined again: the recording was removed from this unit, but no Drive folder is listed."
	case row.SyncState == storage.SyncStateRemoteDeleted:
		return text + " It cannot be refined again: the recording was removed from this unit and its Drive folder is deleted."
	case row.SyncStatus != storage.SyncSynced:
		return text + " It cannot be refined again: the recording was removed from this unit and its Drive copy is not synced."
	}
	return text + " Press Retry refinement."
}

// wantWarnings is I3: exactly one refinement warning for a row that plan
// 2.7's query lists, and none otherwise.
func (r *orderRun) wantWarnings(row *orderRow) []string {
	notRefined := (row.RefinementStatus == storage.RefinementFailed || row.RefinementStatus == storage.RefinementNoAudio) &&
		(row.RefinementStatus == storage.RefinementFailed || row.RefinementError != "" || row.Resume == "exhausted")
	// Ruling (b): a completed row whose Retry failed before its claim.
	retryFailed := row.RefinementStatus == storage.RefinementCompleted && row.RefinementError != ""
	listed := (notRefined || retryFailed) &&
		(row.Resume == "" || row.Resume == "exhausted") &&
		row.Status != storage.SessionMerged && row.Status != storage.SessionDiscarded && !row.TestSession
	if !listed {
		return nil
	}
	local := false
	if row.AudioRemovedAt == "" {
		entries := 0
		local = true
		for _, entry := range recordingname.Entries(row.AudioPath) {
			entries++
			if info, err := os.Stat(recordingname.Resolve(entry, r.dir)); err != nil || info.IsDir() {
				local = false
			}
		}
		local = local && entries > 0
	}
	return []string{strings.ReplaceAll(orderWarningText(row, local), r.id, "<session>")}
}

// checkWarnings compares GET /api/status's warnings of the session with I3's
// (M4 while the older is held).
func (r *orderRun) checkWarnings(u *orderUnit, row *orderRow, what string) {
	got, err := u.statusWarnings()
	if err != nil {
		r.t.Errorf("%s: %v", what, err)
		return
	}
	want := r.wantWarnings(row)
	if !slices.Equal(got, want) {
		r.t.Errorf("%s: GET /api/status warns %q, want %q (refinement=%s resume=%q error=%q status=%s)", what, got, want, row.RefinementStatus, row.Resume, row.RefinementError, row.Status)
	}
}

// orderI1 is I1 for row at rest on a unit that refines recordings
// (refines) or not: "" when it holds, else what breaks it. On a unit that
// refines, a pending refinement needs an owed mark. On a unit that refines
// nothing, pending with no mark is the steady state (the column default,
// recordKeptRecordingUnowed and a merge without OwesRefinement leave it so,
// and no start runs it), and every mark is a violation. Running is one on
// both.
func orderI1(row *orderRow, refines bool) string {
	switch row.RefinementStatus {
	case storage.RefinementCompleted, storage.RefinementFailed, storage.RefinementNoAudio, storage.RefinementPending:
	default:
		return fmt.Sprintf("the refinement is %s at rest", row.RefinementStatus)
	}
	switch {
	case !refines && row.Resume != "":
		return fmt.Sprintf("the unit refines nothing, and the row holds the mark %q (refinement %s)", row.Resume, row.RefinementStatus)
	case refines && row.RefinementStatus == storage.RefinementPending && !slices.Contains([]string{"seal_wait", "restoring", "pending"}, row.Resume):
		return fmt.Sprintf("the refinement is pending with no owed mark (resume %q)", row.Resume)
	}
	return ""
}

// checkRow is I1-I3 for row, read at rest on u.
func (r *orderRun) checkRow(u *orderUnit, row *orderRow, when string) {
	t := r.t
	// I1.
	if v := orderI1(row, !r.refinesNothing); v != "" {
		t.Errorf("I1 %s: %s", when, v)
	}
	// I2.
	candidate, err := backfillCandidate(u.db, r.id)
	if err != nil {
		t.Errorf("I2 %s: %v", when, err)
	}
	switch row.SummaryStatus {
	case storage.SummaryCompleted:
		owedEmpty := strings.TrimSpace(row.Summary) == "" && candidate
		// A batch job's summary keeps no revision (-1, by design); its fence
		// is checked instead (checkBatchFence), per the round-12 ruling.
		r.mu.Lock()
		_, byBatch := r.batchClaims[summaryLabel(row.Summary)]
		r.mu.Unlock()
		if byBatch && row.SummarizedRevision == -1 {
			break
		}
		if row.SummarizedRevision != row.RefinedRevision && !owedEmpty {
			t.Errorf("I2 %s: the completed summary is of revision %d, the session shows revision %d", when, row.SummarizedRevision, row.RefinedRevision)
		}
	case storage.SummaryFailed:
	case storage.SummaryPending:
		if !candidate && !row.TestSession {
			t.Errorf("I2 %s: the summary is pending and the backfill does not list the session", when)
		}
	default:
		t.Errorf("I2 %s: the summary is %s at rest", when, row.SummaryStatus)
	}
	// I3.
	r.checkWarnings(u, row, "I3 "+when)
}

// midState is M1-M4, read while the older attempt is held and after the
// newer writer ended (or was refused).
func (r *orderRun) midState(u *orderUnit) {
	if r.newerBlocked {
		return // the newer has not ended: the state is not the one M reads
	}
	r.midChecked = true
	t, c := r.t, r.c
	row := r.mustRow(u)
	candidate, err := backfillCandidate(u.db, r.id)
	if err != nil {
		t.Errorf("M1: %v", err)
	}
	refNumber, refSeen := r.seen(r.refAttempt, labelOlder)
	sumNumber, sumSeen := r.seen(r.sumAttempt, labelOlder)
	if c.older.refines() && (!refSeen || refNumber == 0) {
		// Its first call saw no number: read it from the row at the
		// newer's start; none above the fixture's then, and the older had
		// not started (an end held at its sealed wait), so it owns nothing.
		refNumber, refSeen = 0, false
		if r.atNewerStart > r.before.RefinementAttempt {
			refNumber, refSeen = r.atNewerStart, true
		}
	}
	refOwner := c.older.refines() && refSeen && refNumber > 0 && row.RefinementAttempt == refNumber
	sumOwner := sumSeen && sumNumber > 0 && row.SummaryAttempt == sumNumber
	// M1: while the older holds the row (its refinement runs, or its mark is
	// on the row). Past its commit the row is not held, the older makes no
	// refinement write any more, and plan S1's backfillable lists the row by
	// design when its summary is owed; the summary's ownership is M2's.
	held := row.RefinementStatus == storage.RefinementRunning || slices.Contains([]string{"seal_wait", "restoring", "attempted"}, row.Resume)
	if refOwner && held && candidate {
		t.Errorf("M1: the backfill lists the session while the older %s attempt holds refinement_attempt %d at %s", c.older, refNumber, c.at)
	}
	// M2.
	if row.SummaryStatus == storage.SummaryRunning && !sumOwner && (!refOwner || !c.at.beforeCommit()) {
		t.Errorf("M2: the summary is running (summary_attempt %d) and no held attempt owns it (older saw refinement %d/%t, summary %d/%t)", row.SummaryAttempt, refNumber, refSeen, sumNumber, sumSeen)
	}
	// M3.
	if row.RefinementStatus == storage.RefinementRunning && !refOwner {
		t.Errorf("M3: the refinement is running (refinement_attempt %d) and the held older attempt does not own it (it saw %d)", row.RefinementAttempt, refNumber)
	}
	// M4.
	r.checkWarnings(u, &row, "M4")
}

// checkBatchFence is I2 for a batch job's summary (the round-12 ruling): its
// write landed only while the job's claim still held the session's
// summary_attempt, at the deletion generation the job's start read, so no
// newer summary and no transcript change came after its start.
func (r *orderRun) checkBatchFence(lines []orderLogLine) {
	r.mu.Lock()
	claims := maps.Clone(r.batchClaims)
	r.mu.Unlock()
	for i := range lines {
		l := &lines[i]
		if !orderSummaryStore(l) {
			continue
		}
		label := summaryLabel(l.NewSummary)
		claim, ok := claims[label]
		if !ok {
			continue
		}
		if l.OldSA != claim.attempt || l.OldDG != claim.generation || l.NewDG != claim.generation {
			r.t.Errorf("I2: the %s batch job's summary landed at summary_attempt %d, deletion_generation %d->%d; its claim holds summary_attempt %d at generation %d", label, l.OldSA, l.OldDG, l.NewDG, claim.attempt, claim.generation)
		}
	}
}

// orderSummaryStore is a log line's summary write: one that changed the text, or
// completed a running summary.
func orderSummaryStore(l *orderLogLine) bool {
	// A write that clears the text (a deletion owes a new summary) or
	// completes a running summary with the text it had (the empty path,
	// whose summary Envoy has) stores no new summary and owes no delivery;
	// I8 checks the delivery columns of both.
	return l.NewSummary != l.OldSummary && strings.TrimSpace(l.NewSummary) != ""
}

// numbersDecrease is I5 over the log: every line where an owner number went
// down.
func numbersDecrease(lines []orderLogLine) []string {
	var out []string
	for i := range lines {
		l := &lines[i]
		if l.NewRA < l.OldRA || l.NewSA < l.OldSA {
			out = append(out, fmt.Sprintf("line %d: refinement_attempt %d->%d, summary_attempt %d->%d", l.Seq, l.OldRA, l.NewRA, l.OldSA, l.NewSA))
		}
	}
	return out
}

// checkAtRest is I1-I5, I7 and I8 on the session at rest.
func (r *orderRun) checkAtRest() {
	t, u, row := r.t, r.unit, r.final
	if !r.atRest {
		t.Errorf("UNKNOWN: the session did not come to rest within 5 s: refinement=%s resume=%q summary=%s", row.RefinementStatus, row.Resume, row.SummaryStatus)
	}
	r.checkRow(u, &row, "at rest")
	lines, err := readOrderLog(u.db, r.beforeSeq)
	if err != nil {
		t.Errorf("harness: read the log: %v", err)
		return
	}

	// I4.
	stores := map[string]int{}
	for i := range lines {
		l := &lines[i]
		if !orderSummaryStore(l) {
			continue
		}
		label := summaryLabel(l.NewSummary)
		stores[label]++
		if !slices.Contains(orderAttemptLabels, label) {
			continue
		}
		if n, ok := r.seen(r.sumAttempt, label); !ok {
			t.Errorf("I4: log line %d stores %q, and the %s attempt's model call saw no summary_attempt", l.Seq, l.NewSummary, label)
		} else if l.NewSA != n {
			t.Errorf("I4: the %s attempt stored its summary %q at summary_attempt %d, after it lost: its model call saw %d", label, l.NewSummary, l.NewSA, n)
		}
	}
	for _, label := range orderAttemptLabels {
		if stores[label] > 1 {
			t.Errorf("I4: the %s attempt stored %d summaries, want at most 1", label, stores[label])
		}
	}
	if row.SummaryStatus == storage.SummaryCompleted {
		if label := summaryLabel(row.Summary); slices.Contains(orderAttemptLabels, label) && stores[label] != 1 {
			t.Errorf("I4: the session shows the %s attempt's summary, which stored %d, want exactly 1", label, stores[label])
		}
	}
	// summary_ready deliveries per label equal the summaries stored. A
	// process that exited or stopped may not send the last one it stored:
	// that one must then still be queued for Envoy, and sendable, so that
	// the next start's publish sweep (GetSessionsNeedingEnvoyPublish) sends
	// it.
	// The summary path sends its delivery after it stores the summary, on a
	// goroutine the rest (settle) does not wait for: a count that fails is
	// taken again, for at most 1 s, while deliveries still come.
	delivered := r.counted(r.delivered)
	faults := r.deliveryFaults(stores, delivered, lines, &row)
	for deadline := time.Now().Add(time.Second); len(faults) > 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
		if now := r.counted(r.delivered); !maps.Equal(now, delivered) {
			delivered = now
			faults = r.deliveryFaults(stores, delivered, lines, &row)
		}
	}
	for _, fault := range faults {
		t.Error(fault)
	}
	for label, n := range r.counted(r.transcribed) {
		if n > 1 {
			t.Errorf("I4: the %s attempt transcribed %d times, want at most once", label, n)
		}
	}
	for label, n := range r.counted(r.summarized) {
		if n > 1 {
			t.Errorf("I4: the %s attempt called the summarizer %d times, want at most once", label, n)
		}
	}

	r.checkBatchFence(lines)

	// I5.
	if violations := numbersDecrease(lines); len(violations) != 0 {
		t.Errorf("I5: an owner number decreased: %v", violations)
	}

	// I7.
	r.mu.Lock()
	returns := slices.Clone(r.returns)
	r.mu.Unlock()
	for i := range returns {
		r.checkReturn(&returns[i])
	}

	// I8.
	changed := false
	for i := range lines {
		l := &lines[i]
		if l.NewSummary != l.OldSummary {
			changed = true
		}
	}
	b := r.before
	// A session whose summary was never sent (a live one: no summary, not
	// completed, queued) keeps its first version for its first summary:
	// Envoy has no version of it yet. summaryVersionChanges
	// (internal/storage/sqlite.go:2344 at 4c946962) returns false for it:
	//	if current.SummaryStatus != SummaryCompleted && current.Summary == "" && current.EnvoyPublishStatus == EnvoyPublishPending {
	unsent := b.Summary == "" && b.SummaryStatus != storage.SummaryCompleted && b.EnvoyPublishStatus == "pending"
	higher := row.SummaryVersion > b.SummaryVersion || unsent && row.SummaryVersion == b.SummaryVersion
	queue := r.envoyQueue(row.EnvoyPublishStatus, row.SummaryVersion)
	switch {
	case !changed && (row.SummaryVersion != b.SummaryVersion || queue != b.EnvoyPublishStatus):
		t.Errorf("I8: no write changed the summary text, and the delivery moved: version %d->%d, Envoy %s->%s", b.SummaryVersion, row.SummaryVersion, b.EnvoyPublishStatus, row.EnvoyPublishStatus)
	case changed && (!higher || queue != storage.EnvoyPublishPending):
		t.Errorf("I8: a write changed the summary text, and it is not queued for Envoy at a higher version: version %d->%d, Envoy %s->%s", b.SummaryVersion, row.SummaryVersion, b.EnvoyPublishStatus, row.EnvoyPublishStatus)
	}
}

// checkReturn is I7: RefineSession's return is one of its outcomes, and the
// one the row shows while the attempt still owns the refinement.
// orderDeletionReason is the reason a segment deletion stores on a running
// refinement (internal/storage/refined_delete.go).
const orderDeletionReason = "a segment deletion changed the text while it was refined"

func (r *orderRun) checkReturn(ret *orderRefineReturn) {
	t := r.t
	if ret.outcome == "other" {
		t.Errorf("I7: RefineSession returned %v to the %s attempt, which is no outcome", ret.err, ret.label)
		return
	}
	if ret.readErr != nil {
		return // the process exited: the row is the next start's
	}
	n, seen := r.seen(r.refAttempt, ret.label)
	if !seen || n == 0 || ret.row.RefinementAttempt != n {
		return // the attempt does not own the refinement: any outcome of the list
	}
	switch ret.outcome {
	case "completed":
		if ret.row.RefinementStatus != storage.RefinementCompleted {
			t.Errorf("I7: RefineSession returned nil to the %s attempt, and the row it owns shows refinement %s", ret.label, ret.row.RefinementStatus)
		}
	case "failed":
		if ret.row.RefinementStatus == storage.RefinementCompleted || !strings.Contains(ret.err.Error(), ret.row.RefinementError) || ret.row.RefinementError == "" {
			t.Errorf("I7: RefineSession returned %q to the %s attempt, and the row it owns shows refinement %s with error %q", ret.err, ret.label, ret.row.RefinementStatus, ret.row.RefinementError)
		}
	case "superseded":
		// A deletion after the claim takes no number; it fences the commit
		// and leaves its own reason (the round-12 I7 ruling, group A).
		r.mu.Lock()
		gen, genSeen := r.refGen[ret.label]
		r.mu.Unlock()
		if genSeen && ret.row.DeletionGeneration > gen && ret.row.RefinementError == orderDeletionReason {
			return
		}
		t.Errorf("I7: RefineSession returned Superseded to the %s attempt, which still owns refinement_attempt %d", ret.label, n)
	}
}

// owner is whose refinement outcome the row shows: the attempt whose
// transcript is published, else the one whose failure it stores, else the
// one whose summary it holds.
func orderOwner(row *orderRow) string {
	if row.RefinementStatus == storage.RefinementCompleted {
		if label := labelOfText(row.RefinedTranscript); label != "" {
			return label
		}
	}
	if m := orderErrorLabel.FindStringSubmatch(row.RefinementError); m != nil {
		return m[1]
	}
	return summaryLabel(row.Summary)
}

// logWinner logs the winner line the pair script reads.
func (r *orderRun) logWinner() {
	row := r.final
	transcript := labelOfText(row.RefinedTranscript)
	if transcript == "" {
		transcript = "-"
	}
	r.winner = orderWinner{owner: orderOwner(&row), transcript: transcript, summary: summaryLabel(row.Summary)}
	r.mu.Lock()
	var codes []string
	for _, c := range r.codes {
		codes = append(codes, fmt.Sprintf("%s=%d", c.label, c.code))
	}
	r.mu.Unlock()
	r.t.Logf("winner %s owner=%s transcript=%s summary=%s refinement=%s summary_status=%s resume=%q codes=%s",
		r.c.name(), r.winner.owner, r.winner.transcript, r.winner.summary, row.RefinementStatus, row.SummaryStatus, row.Resume, strings.Join(codes, ","))
}

// checkGC is the gc writer's check (planner D): the disk cleanup takes no
// recording while an attempt holds the row (a seal_wait, restoring or
// attempted mark).
func (r *orderRun) checkGC() {
	r.mu.Lock()
	marks := slices.Clone(r.gcMarked)
	r.mu.Unlock()
	for i := range marks {
		m := &marks[i]
		if !m.synced {
			r.t.Errorf("UNKNOWN: gc: the Drive sync before the disk cleanup's mark did not finish (%v), so the mark's refusal tells nothing (refinement %s, resume %q)", m.syncErr, m.before.RefinementStatus, m.before.Resume)
			continue
		}
		if m.err != nil {
			r.t.Errorf("gc: the disk cleanup's mark failed: %v", m.err)
		}
		held := slices.Contains([]string{"seal_wait", "restoring", "attempted"}, m.before.Resume)
		if held && m.marked {
			r.t.Errorf("gc: the disk cleanup took the recording of a row an attempt holds (refinement %s, resume %q)", m.before.RefinementStatus, m.before.Resume)
		}
	}
}

// checkD2 is the start's rule (decision D2, tests file 3.10): a newer
// refinement entry (retry, merge, recovery) is refused only while the older
// attempt's refinement runs: the held steps transcriber and commit. At any
// other step the older holds, a summary writer's included, the newer's start
// takes the row: its first call sees a refinement_attempt above the
// fixture's that is not the older's (an end held at sealed has not started
// yet, and starts after the newer). R8's pairs (the newer at an older kept
// recording's summarizer) are of the second kind.
func (r *orderRun) checkD2() {
	c := r.c
	// The newer runs on the first process before the stop or the exit in
	// every ending but restart-a, which runs it after the exit.
	if c.ending == orderRestartA || c.at == orderAtStart || r.newerBlocked || !r.atRest {
		return
	}
	switch c.newer {
	case orderRetry, orderMerge, orderRecovery:
	default:
		return
	}
	r.mu.Lock()
	older, olderSeen := r.refAttempt[labelOlder]
	newer, newerSeen := r.refAttempt[labelNewer]
	r.mu.Unlock()
	if !olderSeen {
		older = 0
	}
	started := newerSeen && newer > r.before.RefinementAttempt && newer != older
	running := c.older.refines() && (c.at == orderAtTranscriber || c.at == orderAtCommit)
	switch {
	case running && started:
		r.t.Errorf("D2: the newer %s started while the older %s attempt's refinement ran (the newer saw refinement_attempt %d; the older's %d)", c.newer, c.older, newer, older)
	case !running && !started:
		r.t.Errorf("D2: the newer %s did not start while the older %s attempt held the row at %s, where no refinement runs (the newer saw refinement_attempt %d, seen=%t; the older's %d)", c.newer, c.older, c.at, newer, newerSeen, older)
	}
}

// orderFinishSync runs a Drive sync of session id to its end, as the sync
// sweep's claim and mark do (ClaimSync, MarkSynced), with no upload: the
// session reads synced. It reports whether the mark held.
func orderFinishSync(db *storage.SQLiteStore, id string) (bool, error) {
	row, err := readOrderRow(db, id)
	if err != nil {
		return false, err
	}
	if row.SyncStatus == storage.SyncSynced {
		return true, nil
	}
	const claim = "order-gc-sync"
	if _, claimed, err := db.ClaimSync(id, row.SyncState, claim, time.Now()); err != nil || !claimed {
		return false, fmt.Errorf("claim the sync from %s: claimed=%t err=%v", row.SyncState, claimed, err)
	}
	marked, err := db.MarkSynced(id, claim, "folder-order", func(storage.Session, []transcribe.Segment) bool { return true })
	if err != nil || !marked {
		return false, fmt.Errorf("mark synced: marked=%t err=%v", marked, err)
	}
	return true, nil
}

// ---- the test

// TestEveryAttemptOrderLeavesTheOwningAttemptsOutcome: for each order of two
// outcome writers, the session is left with one owner's outcome, by the fixed
// invariants. By default it runs orderDefaultCases, a subset of the full
// product that holds every check; GHOST_WISPR_ORDER_ALL=1 runs the full
// product (orderCases), the evidence the pull request's body gives. Filter
// one group with its name: /refine-refine/, /refine-summary/,
// /summary-refine/, /summary-summary/, /other/; the entry checks are
// TestTheOrderEntryChecks.
func TestEveryAttemptOrderLeavesTheOwningAttemptsOutcome(t *testing.T) {
	runParallel(t)
	root := t.TempDir()
	cases := orderCases()
	if os.Getenv(orderAllEnv) != "1" {
		cases = orderDefaultCases(cases)
	}
	seen := map[string]bool{}
	for _, c := range cases {
		if seen[c.name()] {
			t.Fatalf("harness: two cases named %s", c.name())
		}
		seen[c.name()] = true
	}
	var ran, oracleRuns, unreached atomic.Int64
	oracle := newOrderOracle(root, &oracleRuns)
	t.Cleanup(func() {
		t.Logf("%d attempt orders run of %d, %d oracle runs", ran.Load(), len(cases), oracleRuns.Load())
		if n := unreached.Load(); n > 0 {
			t.Logf("UNKNOWN: in %d orders the older attempt never reached its step", n)
		}
		if ran.Load() == 0 {
			t.Errorf("UNKNOWN: no attempt order ran: the filter selected none")
		}
	})
	// The cases run from the test's own workers, not as parallel subtests:
	// go test's -parallel (cap(parallelSlots) in this package) bounds the
	// tests that mostly wait, and a case here is mostly CPU, all the more
	// under -race, whose instrumented SQLite left most of a 4-CPU runner idle
	// at 6 cases at once.
	jobs := make(chan orderCase)
	var workers sync.WaitGroup
	for range orderWorkers() {
		workers.Go(func() {
			for c := range jobs {
				runOrderSubtest(t, root, &c, oracle, &ran, &unreached)
			}
		})
	}
	for _, c := range cases {
		jobs <- c
	}
	close(jobs)
	workers.Wait()
}

// orderWorkers is how many order cases run at once: three per CPU Go uses,
// at least as many as the package's parallel slots and at most 24.
func orderWorkers() int {
	return max(cap(parallelSlots), min(3*runtime.GOMAXPROCS(0), 24))
}

// runOrderSubtest runs case c as a subtest of t.
func runOrderSubtest(t *testing.T, root string, c *orderCase, oracle *orderOracle, ran, unreached *atomic.Int64) {
	t.Run(c.name(), func(t *testing.T) {
		ran.Add(1)
		r := runOrderCase(t, root, c)
		defer func() {
			for _, n := range r.notes {
				t.Log(n)
			}
		}()
		if r.unreached {
			unreached.Add(1)
			r.mu.Lock()
			codes := slices.Clone(r.codes)
			r.mu.Unlock()
			t.Errorf("UNKNOWN: the older %s attempt never reached its %s step (%s): the order was not run (answers %+v)", c.older, c.at, c.hold(), codes)
			return
		}
		r.checkAtRest()
		r.checkGC()
		r.checkD2()
		r.logWinner()
		oracle.check(r)
	})
}

// TestTheOrderBatchFenceSeesAStaleBatchWrite is the control of I2's batch
// fence (checkBatchFence, the round-12 I2 ruling): a batch job's result
// applied after a newer start took the summary must land nowhere, and the
// fence check must see it if it lands. In the matrix a newer writer runs to
// its end before the held older is released, so a newer claim is never still
// running when the batch writes; this order is written out here. Control:
// the batch write without `summary_attempt = ?` (the i2fence mutant of
// storage's UpdateSummary) makes this test fail.
func TestTheOrderBatchFenceSeesAStaleBatchWrite(t *testing.T) {
	runParallel(t)
	r := newOrderRun(t, t.TempDir(), &orderCase{group: "summary-summary", older: orderBatch, newer: orderResummary})
	u := r.open(labelOlder)
	r.fixture(u)
	seq := lastLogSeq(u.db)
	const name = "batches/order-fence"
	took, err := orderSubmitBatch(u.db, name, r.id)
	if err != nil || !took {
		t.Fatalf("harness: the batch job took the session: %t (%v)", took, err)
	}
	row := r.mustRow(u)
	r.batchClaims = map[string]orderBatchClaim{labelOlder: {attempt: row.SummaryAttempt, generation: row.DeletionGeneration}}
	// A newer start takes the summary (StartSummary's write) and is still
	// running when the batch's result is applied.
	if _, err := u.db.DB().Exec(`UPDATE sessions SET summary_status = 'running', summary_generation = deletion_generation,
		summary_attempt = summary_attempt + 1 WHERE id = ?`, r.id); err != nil {
		t.Fatal(err)
	}
	result := summary.BatchResult{SessionID: r.id, Title: "older's title", Summary: "older's summary 1", PresetName: "order-preset", SpeakerNames: "{}", Model: "order-model"}
	if _, _, err := applySummaryBatchResults(u.db, nil, nil, name, []summary.BatchResult{result}); err != nil {
		t.Logf("the batch apply: %v", err)
	}
	lines, err := readOrderLog(u.db, seq)
	if err != nil {
		t.Fatal(err)
	}
	r.checkBatchFence(lines)
	if final := r.mustRow(u); summaryLabel(final.Summary) == labelOlder {
		t.Errorf("I2: the batch job's result landed over the newer start's claim (summary_attempt %d, its claim %d)", final.SummaryAttempt, row.SummaryAttempt)
	}
}

// TestTheOrderI4CountsWhatEnvoyStores is I4's control for what Envoy gets.
// Every send of a summary carries the idempotency key of its session and
// version, and the hub stores a key once (envoyHub): two sends of one
// version are one delivery, even two out at once, which Envoy's publisher
// allows (it checks for a published version before it sends, and marks it
// after). The hub here holds the first send until the second has come. The
// same summary queued again at a higher version, its text unchanged, is a
// second delivery, and I4 fails the count.
func TestTheOrderI4CountsWhatEnvoyStores(t *testing.T) {
	runParallel(t)
	r := newOrderRun(t, t.TempDir(), &orderCase{group: "summary-summary", older: orderResummary, newer: orderResummary})
	u := r.open(labelOlder)
	r.fixture(u)
	// The fixture's summary (completed, delivered), queued for Envoy again
	// at its version: one send is owed.
	if _, err := u.db.DB().Exec(`UPDATE sessions SET envoy_publish_status = 'pending' WHERE id = ?`, r.id); err != nil {
		t.Fatal(err)
	}
	label := summaryLabel(r.mustRow(u).Summary)
	faults := func() []string {
		row := r.mustRow(u)
		return r.deliveryFaults(map[string]int{label: 1}, r.counted(r.delivered), nil, &row)
	}

	hub := &orderHoldingHub{second: make(chan struct{})}
	publisher, err := envoy.NewPublisher("http://envoy-hub.order.invalid", orderEnvoyStore{SQLiteStore: u.db, r: r},
		envoy.WithLogger(discardLogger), envoy.WithHTTPClient(&http.Client{Transport: hub}))
	if err != nil {
		t.Fatal(err)
	}
	var both sync.WaitGroup
	for range 2 {
		both.Go(func() { _ = publisher.PublishSummaryReady(context.Background(), r.id) })
	}
	both.Wait()
	if !hub.overlapped.Load() {
		t.Fatalf("UNKNOWN: the second publish did not send while the first send was held (%d sends): the control tells nothing", hub.sends.Load())
	}
	if delivered := r.counted(r.delivered)[label]; delivered != 1 {
		t.Errorf("control: two sends of one version count %d deliveries, want 1: the hub stores one event per idempotency key", delivered)
	}
	if f := faults(); len(f) != 0 {
		t.Errorf("control: I4 fails two sends of one version, which Envoy stores once: %v", f)
	}

	if _, err := u.db.DB().Exec(`UPDATE sessions SET summary_version = summary_version + 1, envoy_publish_status = 'pending' WHERE id = ?`, r.id); err != nil {
		t.Fatal(err)
	}
	r.deliver(u, r.id)
	f := faults()
	if !slices.ContainsFunc(f, func(fault string) bool { return strings.Contains(fault, "1 delivered more than stored") }) {
		t.Errorf("control: the same summary sent at two versions (%d counted), and I4 does not fail the count: %v", r.counted(r.delivered)[label], f)
	} else {
		t.Logf("control: the same summary sent at two versions fails I4: %v", f)
	}
}

// orderHoldingHub takes Envoy publishes as countingHub does, but holds the
// first until a second has come (at most 5 s), so that two sends are out at
// once.
type orderHoldingHub struct {
	sends      atomic.Int32
	second     chan struct{}
	secondOnce sync.Once
	overlapped atomic.Bool
}

func (h *orderHoldingHub) RoundTrip(req *http.Request) (*http.Response, error) {
	if h.sends.Add(1) == 1 {
		select {
		case <-h.second:
			h.overlapped.Store(true)
		case <-time.After(5 * time.Second):
		}
	} else {
		h.secondOnce.Do(func() { close(h.second) })
	}
	return (&countingHub{}).RoundTrip(req)
}

// TestTheOrderEntryChecks: the starts that must not take a session (tests
// file 3.2, the /entry/ group), each run to rest and through a restart.
func TestTheOrderEntryChecks(t *testing.T) {
	runParallel(t)
	root := t.TempDir()
	for _, name := range []string{"merge-on-a-unit-that-refines-nothing", "merge-of-a-session-with-no-recording", "retry-on-a-test-session", "recovery-whose-drive-restore-fails"} {
		t.Run("entry/"+name, func(t *testing.T) {
			t.Parallel()
			runOrderEntry(t, root, name)
		})
	}
}

func runOrderEntry(t *testing.T, root, name string) {
	c := &orderCase{group: "entry", older: orderMerge, newer: orderMerge}
	switch name {
	case "retry-on-a-test-session":
		c.older = orderRetry
	case "recovery-whose-drive-restore-fails":
		c.older, c.removed = orderRecovery, true
	}
	r := newOrderRun(t, root, c)
	r.entry = name
	u := r.open(labelOlder)
	refinesNothing := name == "merge-on-a-unit-that-refines-nothing"
	r.refinesNothing = refinesNothing
	if refinesNothing {
		u.manager.SetBatchTranscriber(nil)
	}
	r.fixture(u)
	switch name {
	case "merge-of-a-session-with-no-recording":
		if _, err := u.db.DB().Exec(`UPDATE sessions SET audio_path = '', refinement_status = ? WHERE id = ?`, storage.RefinementNoAudio, r.id); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(r.dir, r.id+".mp3")); err != nil {
			t.Fatal(err)
		}
	case "retry-on-a-test-session":
		if _, err := u.db.DB().Exec(`UPDATE sessions SET test_session = 1 WHERE id = ?`, r.id); err != nil {
			t.Fatal(err)
		}
	case "merge-on-a-unit-that-refines-nothing":
		if _, err := u.db.DB().Exec(`UPDATE sessions SET refinement_status = ? WHERE id = ?`, storage.RefinementPending, r.id); err != nil {
			t.Fatal(err)
		}
	}
	r.before, r.beforeSeq = r.mustRow(u), lastLogSeq(u.db)
	r.setPhase(labelOlder)
	if name == "recovery-whose-drive-restore-fails" {
		orderRefineUnfinishedDeletion(r.ctxs[labelOlder], u.runner, orderDrive{u: u, fail: true}, r.dir, r.id, u.warnings)
	} else {
		r.runKind(u, c.older, labelOlder)
	}
	r.atRest = r.settle(u)
	r.checkEntry(u, "at rest")
	r.crash(u, false)
	u = r.restart()
	if refinesNothing {
		// The next start is of the same unit, which refines nothing; the
		// restart's passes ran before this, and refine nothing either way
		// (nothing is owed).
		u.manager.SetBatchTranscriber(nil)
	}
	r.atRest = r.settle(u)
	r.checkEntry(u, "after the restart")
	if refinesNothing {
		r.controlI1OnAUnitThatRefinesNothing(u)
	}
	for _, n := range r.notes {
		t.Log(n)
	}
}

// controlI1OnAUnitThatRefinesNothing shows that I1's allowance for a unit
// that refines nothing can fail: the merged row with a mark written, or
// running, breaks I1 there, and the same pending row with no mark breaks it
// on a unit that refines.
func (r *orderRun) controlI1OnAUnitThatRefinesNothing(u *orderUnit) {
	t := r.t
	row := r.mustRow(u)
	if row.RefinementStatus == storage.RefinementPending && row.Resume == "" && orderI1(&row, true) == "" {
		t.Error("control: I1 on a unit that refines lets a pending refinement with no mark pass")
	}
	for _, write := range []string{`refinement_resume = 'seal_wait'`, `refinement_status = 'running'`} {
		if _, err := u.db.DB().Exec(`UPDATE sessions SET `+write+` WHERE id = ?`, r.id); err != nil {
			t.Fatal(err)
		}
		if v := orderI1(new(r.mustRow(u)), false); v == "" {
			t.Errorf("control: with %s, I1 on a unit that refines nothing passes the row", write)
		} else {
			t.Logf("control: with %s, I1 on a unit that refines nothing fails: %s", write, v)
		}
	}
}

// checkEntry is the entry check's own expectation, then I1-I3.
func (r *orderRun) checkEntry(u *orderUnit, when string) {
	t, b := r.t, r.before
	row := r.mustRow(u)
	if !r.atRest {
		t.Errorf("UNKNOWN %s: the session did not come to rest within 5 s", when)
	}
	switch r.entry {
	case "merge-on-a-unit-that-refines-nothing", "merge-of-a-session-with-no-recording":
		if row.RefinementAttempt != b.RefinementAttempt || row.Resume != "" {
			t.Errorf("%s: the merge took the session it cannot refine: refinement_attempt %d->%d, resume %q", when, b.RefinementAttempt, row.RefinementAttempt, row.Resume)
		}
		if row.SummaryStatus != storage.SummaryCompleted || summaryLabel(row.Summary) != labelOlder {
			t.Errorf("%s: the merge made no summary of its own: summary %s %q", when, row.SummaryStatus, row.Summary)
		}
	case "retry-on-a-test-session":
		if row.RefinementAttempt != b.RefinementAttempt || row.SummaryAttempt != b.SummaryAttempt || row.Resume != b.Resume {
			t.Errorf("%s: the Retry took a test session: refinement_attempt %d->%d, summary_attempt %d->%d, resume %q->%q", when, b.RefinementAttempt, row.RefinementAttempt, b.SummaryAttempt, row.SummaryAttempt, b.Resume, row.Resume)
		}
		// The press may be accepted or refused (tests file 3.2 asks only for
		// no mark and no number); I3 below checks it leaves no warning.
	case "recovery-whose-drive-restore-fails":
		if row.RefinementAttempt <= b.RefinementAttempt {
			t.Errorf("%s: the recovery took no refinement_attempt before its restore (%d->%d)", when, b.RefinementAttempt, row.RefinementAttempt)
		}
		if !strings.Contains(row.RefinementError, "Drive") {
			t.Errorf("%s: the failed restore stored no reason: refinement %s, error %q", when, row.RefinementStatus, row.RefinementError)
		}
	}
	r.checkRow(u, &row, when)
}

// TestTheOrdersThatCannotOccur: the newer end and the newer kept recording
// cannot meet a held row (tests file 3.2), as storage facts.
func TestTheOrdersThatCannotOccur(t *testing.T) {
	runParallel(t)
	open := func(t *testing.T) (*storage.SQLiteStore, string, string) {
		dir := t.TempDir()
		db, err := storage.NewSQLiteStore(filepath.Join(dir, "order.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		started := time.Date(2026, 11, 20, 8, 1, 31, 0, time.UTC)
		audio := filepath.Join(dir, orderID+".mp3")
		if err := os.WriteFile(audio, []byte("recorded synthetic audio"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateSession(orderID, started); err != nil {
			t.Fatal(err)
		}
		if err := orderEndSession(db, orderID, started.Add(time.Minute), audio); err != nil {
			t.Fatal(err)
		}
		return db, dir, audio
	}
	for _, removed := range []bool{false, true} {
		place := "local"
		if removed {
			place = "removed"
		}
		t.Run("a kept recording takes nothing from a held row/"+place, func(t *testing.T) {
			t.Parallel()
			db, dir, audio := open(t)
			if removed {
				if _, _, err := db.MarkAudioRemoved(orderID, audio, "", false, time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)); err != nil {
					t.Fatal(err)
				}
			}
			if err := orderStartRefinement(db, orderID); err != nil {
				t.Fatalf("the start that holds the row: %v", err)
			}
			before, err := readOrderRow(db, orderID)
			if err != nil {
				t.Fatal(err)
			}
			kept := filepath.Join(dir, orderID+"-kept.mp3")
			if err := os.WriteFile(kept, []byte("kept synthetic audio"), 0o600); err != nil {
				t.Fatal(err)
			}
			took, started, err := orderRecordKept(db, orderID, kept)
			after, readErr := readOrderRow(db, orderID)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if took || started || after != before {
				t.Errorf("a kept recording on a held row: took=%t started=%t err=%v\nbefore %+v\nafter  %+v", took, started, err, before, after)
			}
		})
	}
	t.Run("an end changes nothing on a row that is not active", func(t *testing.T) {
		t.Parallel()
		db, _, audio := open(t)
		if err := orderStartRefinement(db, orderID); err != nil {
			t.Fatalf("the start that holds the row: %v", err)
		}
		before, err := readOrderRow(db, orderID)
		if err != nil {
			t.Fatal(err)
		}
		endErr := orderEndSession(db, orderID, time.Date(2026, 11, 20, 8, 3, 0, 0, time.UTC), audio)
		after, err := readOrderRow(db, orderID)
		if err != nil {
			t.Fatal(err)
		}
		if after != before {
			t.Errorf("an end on a held, ended row (err=%v) changed it\nbefore %+v\nafter  %+v", endErr, before, after)
		}
	})
}

// TestTheOrderTestsNumbersTriggerRefusesADecrease is I5's control: the
// trigger the order test's database file has refuses a write that moves
// either owner number down, from any connection, and the log check sees an
// injected decrease. The store keeps one connection (SetMaxOpenConns(1)), so
// the four connections are handles of their own on the same file, as another
// process's: a TEMP trigger would bind none of them.
func TestTheOrderTestsNumbersTriggerRefusesADecrease(t *testing.T) {
	runParallel(t)
	c := &orderCase{group: "i5", older: orderRetry, newer: orderRetry}
	r := newOrderRun(t, t.TempDir(), c)
	u := r.open(labelOlder)
	r.fixture(u)
	conns := make([]*sql.DB, 4)
	defer func() {
		for _, conn := range conns {
			if conn != nil {
				_ = conn.Close()
			}
		}
	}()
	for i := range conns {
		conn, err := sql.Open("sqlite", r.dbPath+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		conn.SetMaxOpenConns(1)
		conns[i] = conn
	}
	for i, conn := range conns {
		for _, column := range []string{"refinement_attempt", "summary_attempt"} {
			high := 10 * (i + 1)
			if _, err := conn.Exec(`UPDATE sessions SET `+column+` = ? WHERE id = ?`, high, r.id); err != nil {
				t.Fatal(err)
			}
			_, err := conn.Exec(`UPDATE sessions SET `+column+` = ? WHERE id = ?`, high-1, r.id)
			if err == nil || !strings.Contains(err.Error(), "order I5") {
				t.Errorf("a decrease of %s on connection %d: err = %v, want the trigger's refusal", column, i+1, err)
			}
		}
	}
	lines, err := readOrderLog(u.db, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) == 0 {
		t.Error("UNKNOWN: the log read no line: the I5 check over it would see nothing")
	}
	if violations := numbersDecrease(lines); len(violations) != 0 {
		t.Errorf("the log shows a decrease the trigger let through: %v", violations)
	}
	if violations := numbersDecrease([]orderLogLine{{Seq: 1, OldRA: 3, NewRA: 2}}); len(violations) != 1 {
		t.Errorf("the log check missed an injected decrease: %v", violations)
	}
}

// ---- I6, the oracle

// orderOracle is I6: the session at rest compared with its owner run alone
// on the session as the case found it, cached by what that run depends on.
type orderOracle struct {
	root  string
	runs  *atomic.Int64
	mu    sync.Mutex
	cache map[string]*orderOutcome
}

// orderOutcome is what I6 compares.
type orderOutcome struct {
	Refinement, Transcript, SummaryStatus, Summary string
}

func (o orderOutcome) String() string {
	return fmt.Sprintf("refinement=%s transcript=%q summary=%s %q", o.Refinement, o.Transcript, o.SummaryStatus, o.Summary)
}

func newOrderOracle(root string, runs *atomic.Int64) *orderOracle {
	return &orderOracle{root: root, runs: runs, cache: map[string]*orderOutcome{}}
}

func outcomeOf(row *orderRow) orderOutcome {
	return orderOutcome{row.RefinementStatus, row.RefinedTranscript, row.SummaryStatus, row.Summary}
}

// check compares r's session with its final owner's alone run. The owner
// is the attempt of the case whose refinement outcome the session shows,
// when that attempt refines; else the one whose summary it shows. A
// refining owner is compared on its whole outcome, a summary writer on its
// summary. The newer one runs alone on the session as it found it (the copy
// runNewer took); the older one, which ended succeeds or fails, on the
// fixture, with its own failure at its step.
func (o *orderOracle) check(r *orderRun) {
	c := r.c
	if c.restarts() || c.at == orderAtStart || r.newerBlocked || c.ending == orderCancelled || !r.atRest {
		return
	}
	kinds := map[string]orderKind{labelOlder: c.older, labelNewer: c.newer}
	owner, whole := refinementLabel(&r.final), true
	if owner != labelOlder && owner != labelNewer || !kinds[owner].refines() {
		owner, whole = summaryLabel(r.final.Summary), false
	}
	// The summary may be another attempt's than the refinement: a summary
	// writer that started after the older's commit takes the summary
	// (its summary_attempt is the row's). Each part is compared with its own
	// owner's alone run.
	if whole {
		if sumOwner := r.summaryOwner(); sumOwner != "" && sumOwner != owner {
			o.compare(r, owner, "refinement")
			o.compare(r, sumOwner, "summary")
			return
		}
	}
	part := "whole"
	if !whole {
		part = "summary"
	}
	o.compare(r, owner, part)
}

// summaryOwner is the case's attempt whose summary_attempt the row holds:
// the one whose summarizer call saw it, or else the newer when the row's
// number is above the older's (a summary writer with no summarizer call,
// the repair), or "".
func (r *orderRun) summaryOwner() string {
	r.mu.Lock()
	older, olderSeen := r.sumAttempt[labelOlder]
	newer, newerSeen := r.sumAttempt[labelNewer]
	r.mu.Unlock()
	n := r.final.SummaryAttempt
	switch {
	case newerSeen && newer > 0 && n == newer:
		return labelNewer
	case olderSeen && older > 0 && n == older:
		return labelOlder
	case olderSeen && older > 0 && n > older && slices.Contains([]orderKind{orderBackfill, orderResummary, orderRetrySummary, orderBatch, orderEmpty, orderRepair}, r.c.newer):
		return labelNewer
	}
	return ""
}

// compare is I6 for one owner and one part of the outcome: "whole",
// "refinement" (status and transcript) or "summary" (status and text).
func (o *orderOracle) compare(r *orderRun, owner, part string) {
	c := r.c
	var (
		alone orderCase
		key   string
		run   func() orderOutcome
	)
	switch {
	case owner == labelNewer && r.found != nil:
		alone = orderCase{group: c.group, removed: c.removed, older: c.newer, at: "alone", ending: orderSucceeds, newerFails: c.newerFails}
		key = fmt.Sprintf("newer|%s|%t|%s", c.newer, c.newerFails, r.found.digest)
		run = func() orderOutcome { return runOrderAloneFrom(r.t, o.root, &alone, r.found) }
	case owner == labelOlder && (c.ending == orderSucceeds || c.ending == orderFails) && c.at != orderAtRelease:
		alone = orderCase{group: c.group, removed: c.removed, older: c.older, at: c.at, ending: c.ending}
		fixtureNewer := orderFixtureNewer(c.newer)
		key = fmt.Sprintf("older|%t|%s|%s|%s|%s", c.removed, c.older, c.at, c.ending, fixtureNewer)
		run = func() orderOutcome { return runOrderAlone(r.t, o.root, &alone, c.older, fixtureNewer) }
	default:
		return
	}
	o.mu.Lock()
	want, ok := o.cache[key]
	o.mu.Unlock()
	if !ok {
		o.runs.Add(1)
		got := run()
		want = &got
		o.mu.Lock()
		o.cache[key] = want
		o.mu.Unlock()
	}
	exp := *want
	r.mu.Lock()
	deleted, repaired := r.deleteDone, r.repairWrote
	r.mu.Unlock()
	if owner == labelOlder && c.newer == orderDelete && deleted {
		// The delete removed the untimed live line before the older refined:
		// the older's alone run on the fixture still has it.
		exp.Transcript = strings.Replace(exp.Transcript, "\n\nthe second live line", "", 1)
	}
	if owner == labelOlder && c.newer == orderRepair && repaired && summaryLabel(exp.Summary) == "(raw)" {
		// The repair rewrote the raw summary the older found while the older
		// ran, and wrote no status (repairStructuredSummaries): an older
		// whose summary failed keeps the repaired text. Its alone run has no
		// repair.
		if _, text, _, err := parseStoredStructuredSummary(strings.TrimSpace(exp.Summary)); err == nil {
			exp.Summary = text
		}
	}
	got := outcomeOf(&r.final)
	switch part {
	case "summary":
		got.Refinement, got.Transcript = exp.Refinement, exp.Transcript
	case "refinement":
		got.SummaryStatus, got.Summary = exp.SummaryStatus, exp.Summary
	}
	if got != exp {
		r.t.Errorf("I6: the session's %s is not its owner's (%s) run alone\ngot   %s\nalone %s", part, owner, got, exp)
	}
}

// refinementLabel is the attempt whose refinement outcome the row shows:
// the one whose transcript is published, else the one whose failure it
// stores, or "".
func refinementLabel(row *orderRow) string {
	if row.RefinementStatus == storage.RefinementCompleted {
		if label := labelOfText(row.RefinedTranscript); label != "" {
			return label
		}
	}
	if m := orderErrorLabel.FindStringSubmatch(row.RefinementError); m != nil {
		return m[1]
	}
	return ""
}

// orderFound is the session as the newer writer found it: a copy of the
// database file, the recordings on the unit then, and a digest of what the
// writer reads, which keys the alone run's cache.
type orderFound struct {
	db     []byte
	id     string
	dir    string
	audio  map[string][]byte
	digest string
}

// takeFound copies the session as the newer writer finds it, for I6.
func (r *orderRun) takeFound(u *orderUnit) {
	path := filepath.Join(r.dir, "found-"+strconv.Itoa(len(r.units))+".db")
	if _, err := u.db.DB().Exec(`VACUUM INTO ?`, path); err != nil {
		r.note("I6: the session as the newer writer found it could not be copied: %v", err)
		return
	}
	defer func() { _ = os.Remove(path) }()
	data, err := os.ReadFile(path)
	if err != nil {
		r.note("I6: read the copy of the session: %v", err)
		return
	}
	row, err := readOrderRow(u.db, r.id)
	if err != nil {
		r.note("I6: read the session the newer writer found: %v", err)
		return
	}
	segments, err := u.db.GetSegments(r.id)
	if err != nil {
		r.note("I6: read the segments the newer writer found: %v", err)
		return
	}
	found := &orderFound{db: data, id: r.id, dir: r.dir, audio: map[string][]byte{}}
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		r.note("I6: list the recordings the newer writer found: %v", err)
		return
	}
	var names []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".mp3") {
			if b, err := os.ReadFile(filepath.Join(r.dir, e.Name())); err == nil {
				found.audio[e.Name()] = b
				names = append(names, e.Name())
			}
		}
	}
	row.RefinementAttempt, row.SummaryAttempt = 0, 0 // the alone run's numbers are its own
	found.digest = fmt.Sprintf("%+v|segments=%d|recordings=%v|ended=%t", row, len(segments), names, r.c.older == orderEnd)
	r.found = found
}

// runOrderAlone runs one attempt alone, labelled older, on the fixture of a
// case of fixtureOlder and fixtureNewer, and returns the session at rest.
// orderFixtureNewer is the newer kind of newer's fixture class: the fixture
// depends on the newer writer only through a delete (an untimed segment), a
// repair (a raw summary), the empty path (no text) and the owed summary of a
// backfill or a batch job (fixture). The older's alone run builds the
// fixture of the class, so one run serves every newer of it.
func orderFixtureNewer(k orderKind) orderKind {
	switch k {
	case orderDelete, orderRepair, orderEmpty:
		return k
	case orderBackfill, orderBatch:
		return orderBackfill
	}
	return orderRetry
}

func runOrderAlone(t *testing.T, root string, alone *orderCase, fixtureOlder, fixtureNewer orderKind) orderOutcome {
	t.Helper()
	r := newOrderRun(t, root, &orderCase{group: alone.group, removed: alone.removed, older: fixtureOlder, newer: fixtureNewer})
	r.alone, r.aloneLabel = new(*alone), labelOlder
	u := r.open(labelOlder)
	r.fixture(u)
	r.setPhase(labelOlder)
	r.runKind(u, alone.older, labelOlder)
	r.wg(labelOlder).Wait()
	if !r.settle(u) {
		t.Logf("I6: the alone run of the older attempt did not come to rest")
	}
	return outcomeOf(new(r.mustRow(u)))
}

// runOrderAloneFrom runs the newer attempt alone on the session as it found
// it, and returns the session once that attempt's work has ended. A claim
// the held older attempt had taken stays in the copy, as the newer one found
// it, and nothing ends it.
func runOrderAloneFrom(t *testing.T, root string, alone *orderCase, found *orderFound) orderOutcome {
	t.Helper()
	r := newOrderRun(t, root, &orderCase{group: alone.group, removed: alone.removed, older: alone.older, newer: alone.older})
	r.alone, r.aloneLabel, r.id = new(*alone), labelNewer, found.id
	if err := os.WriteFile(r.dbPath, found.db, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, data := range found.audio {
		if err := os.WriteFile(filepath.Join(r.dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	u := r.open(labelNewer)
	if _, err := u.db.DB().Exec(`UPDATE sessions SET audio_path = replace(audio_path, ?, ?) WHERE id = ?`, found.dir, r.dir, r.id); err != nil {
		t.Fatalf("harness: move the copy's recordings: %v", err)
	}
	r.setPhase(labelNewer)
	r.runKind(u, alone.older, labelNewer)
	r.quiet(labelNewer)
	r.settleWithin(u, time.Second)
	return outcomeOf(new(r.mustRow(u)))
}

// ---- the seams: every call of an API the round-12 plan changes or deletes,
// in the version for the tree of plan step 1 (storage's claims and starts,
// with the manager and cmd still on the Legacy names). Each says what a later
// step changes.

// orderRefineOutcome names the outcome an error RefineSession returned says
// (I7): completed (nil), failed, superseded, wait-ended, cut-off,
// not-configured, running (a start refused while another attempt runs),
// not-started (an entry refused, or a start the store failed), or other,
// which no outcome is. A failure wraps session.ErrRefinementFailed (step 2)
// and holds the stored refinement_error.
func orderRefineOutcome(err error) string {
	switch {
	case err == nil:
		return "completed"
	case errors.Is(err, session.ErrRefinementFailed):
		return "failed"
	case errors.Is(err, session.ErrRefinementSuperseded):
		return "superseded"
	case errors.Is(err, session.ErrRefinementWaitEnded):
		return "wait-ended"
	case errors.Is(err, stopping.ErrStopped), errors.Is(err, errOrderExited):
		return "cut-off"
	case errors.Is(err, storage.ErrRefinementRunning):
		return "running"
	case strings.Contains(err.Error(), "batch transcription not configured"):
		return "not-configured"
	case errors.Is(err, storage.ErrTestSession), errors.Is(err, storage.ErrRefinementNotOwed),
		strings.Contains(err.Error(), "has no audio to refine"), strings.Contains(err.Error(), "start its refinement"):
		return "not-started" // an entry refused before any start, or a start the store failed: nothing written
	}
	return "other"
}

// orderDeleteRunner is the app's delete runner (newAppDeleteRunner), which also
// runs the person's Retry refinement and the start's recovery of a deletion.
func orderDeleteRunner(db *storage.SQLiteStore, cfgStore *config.Store, manager *session.Manager, refused *refusedCuts, warnings *warningsRegistry) (*segmentDeleteRunner, error) {
	return newAppDeleteRunner(db, cfgStore, manager, refused, warnings, discardLogger)
}

// orderWireStoreWork gives hooks the API requests' work on the store, as main
// wires it (wireStoreWork), with summarizer as the unit's summarizer and
// publish as its summary_ready delivery.
func orderWireStoreWork(hooks *server.ControlHooks, manager *session.Manager, db *storage.SQLiteStore, runner *segmentDeleteRunner, summarizer unitSummarizer, hub summaryBroadcaster, publish func(string), cfgStore *config.Store) {
	wireStoreWork(hooks, &storeWork{
		manager: manager, store: db, drive: &driveSync{}, deletion: runner,
		summarizer:          fixedSummarizerOf(summarizer),
		hub:                 hub,
		publishSummaryReady: publish,
		cfgStore:            cfgStore,
	})
}

// orderTrackHooks puts bind around each hook whose work an API request starts
// in the background, so the test knows the attempt the work is (its label)
// and when it ends. The Retry's hook (D2) and the summaries' (D5) are
// two-phase: the start runs in the request, and bind wraps only the work it
// returns.
func orderTrackHooks(hooks *server.ControlHooks, bind func() func(run func(context.Context) error) error) {
	if start := hooks.StartRetryRefinement; start != nil {
		hooks.StartRetryRefinement = func(ctx context.Context, sessionID string) (func(context.Context), error) {
			bound := bind()
			retry, err := start(ctx, sessionID)
			if err != nil || retry == nil {
				_ = bound(nil)
				return retry, err
			}
			return func(context.Context) {
				_ = bound(func(ctx context.Context) error { retry(ctx); return nil })
			}, nil
		}
	}
	if resummarize := hooks.Resummarize; resummarize != nil {
		hooks.Resummarize = func(ctx context.Context, sessionID, preset string) (func(context.Context), error) {
			bound := bind()
			summarize, err := resummarize(ctx, sessionID, preset)
			if err != nil || summarize == nil {
				_ = bound(nil)
				return summarize, err
			}
			return func(context.Context) {
				_ = bound(func(ctx context.Context) error { summarize(ctx); return nil })
			}, nil
		}
	}
}

// orderRecoverAtStart is the start's recovery of the refinements the last
// stop cut off (recoverAtStart), as main runs it before anything can start a
// refinement. Its warnings are the rows (step 5).
func orderRecoverAtStart(db *storage.SQLiteStore, _ *warningsRegistry) *stopRecovery {
	return recoverAtStart(db)
}

// orderRetryAtStart starts the start's automatic retries (stopRecovery.retry),
// with the runner's entry check and owed summary, as main wires them;
// recovery.retries waits for them. Step 5 drops the warnings registry.
func orderRetryAtStart(ctx context.Context, recovery *stopRecovery, warnings *warningsRegistry, runner *segmentDeleteRunner) {
	recovery.retryRefused = runner.automaticRetryRefused
	recovery.summarizeOwed = runner.summarizeOwedAfterRetry
	recovery.retry(ctx, warnings, runner.retryRefinement)
}

// orderResumeStopped is the start's automatic retry of the refinements a stop
// cut off (resumeStoppedRefinementsChecked, with the runner's entry check
// and owed summary as main wires them), run to its end.
func orderResumeStopped(ctx context.Context, db *storage.SQLiteStore, _ *warningsRegistry, runner *segmentDeleteRunner) {
	resumeStoppedRefinementsChecked(ctx, db, runner.retryRefinement, runner.automaticRetryRefused, runner.summarizeOwedAfterRetry)
}

// orderRefineUnfinishedDeletion is the start's recovery of session id's refinement after a
// segment deletion (refineUnfinishedDeletion), restoring from source, with its
// outcome applied as the start applies it. Step 5 deletes the outcome's
// warning key (segment-deletion-refinement:): the failure is a row.
func orderRefineUnfinishedDeletion(ctx context.Context, runner *segmentDeleteRunner, source deletionRecordingSource, audioDir, id string, warnings *warningsRegistry) {
	outcome := runner.refineUnfinishedDeletion(ctx, source, audioDir, id)
	applyPendingSpliceRecoveryWarnings(warnings, []pendingSpliceOutcome{outcome})
}

// orderRecoverDeletionsAtStart is the start's recovery of the segment
// deletions the last process left (segmentDeleteRunner.recoverAtStart), run
// to its end.
func orderRecoverDeletionsAtStart(ctx context.Context, runner *segmentDeleteRunner, source deletionRecordingSource, warnings *warningsRegistry) {
	runner.recoverAtStart(ctx, source, warnings)
}

// orderAdoptKept gives session sess the recording saved from its kept raw
// recording, and starts its refinement (keptRecordings.adopt) under the claim
// RecordKeptRecording started.
func orderAdoptKept(kept *keptRecordings, sess *storage.Session, saved string) {
	kept.adopt(sess, saved)
}

// orderSubmitBatch is a summary batch job's submit of session id (the
// submitter's start, then its read and record, newSummaryBatchSubmitter): it
// reports whether the job took the session. The job keeps the start's claim
// (RecordSummaryBatch), which its results are stored under.
func orderSubmitBatch(db *storage.SQLiteStore, batchName, id string) (bool, error) {
	claim, err := db.StartBatchSummary(id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, _, _, err := db.CanonicalizeForSummaryAt(id); err != nil {
		return true, err
	}
	return true, db.RecordSummaryBatch(batchName, "gemini", []storage.SummaryClaim{claim})
}

// orderRepairStore is the store of the structured-summary repair
// (repairStructuredSummaries), with its write held: beforeWrite runs before
// each write (RepairStructuredSummary, plan S8) and fails it with its error.
type orderRepairStore struct {
	*storage.SQLiteStore
	beforeWrite func() error
}

func (s orderRepairStore) RepairStructuredSummary(id, readSummary, readTitle string, generation int, title, text, speakerNames string) (bool, error) {
	if err := s.beforeWrite(); err != nil {
		return false, err
	}
	return s.SQLiteStore.RepairStructuredSummary(id, readSummary, readTitle, generation, title, text, speakerNames)
}

// orderStartRefinement is a refinement start on a unit that refines a
// recording (storage's StartRefinement), for the direct storage checks.
func orderStartRefinement(db *storage.SQLiteStore, id string) error {
	_, err := db.StartRefinement(id, storage.OwesRefinement)
	return err
}

// orderRecordKept is a kept recording's write on a unit that refines
// (storage's RecordKeptRecording): whether the session took path, and
// whether the write started a refinement attempt (its claim).
func orderRecordKept(db *storage.SQLiteStore, id, path string) (took, started bool, err error) {
	claim, took, err := db.RecordKeptRecording(id, path, nil, storage.OwesRefinement)
	return took, claim != nil && claim.Held(), err
}

// orderEndSession is the session end's write (storage's EndSession) on a unit
// that refines a recording.
func orderEndSession(db *storage.SQLiteStore, id string, at time.Time, audioPath string) error {
	return db.EndSession(id, at, audioPath, "", storage.OwesRefinement)
}

// ---- kept for refinement_superseded_test.go

// waitsOnTheManager reports whether goroutine id waits for a lock the
// session manager holds. The order test no longer uses it (no attempt waits
// on the manager's lock once the start statement writes the mark);
// newerAttemptRanOrWaits in refinement_superseded_test.go still calls it,
// until that test is replaced by its row-level form.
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
