package outcomeguard

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
)

// expectedViolations are the guard's findings that the change under way has
// not fixed yet. A finding on this list is logged, not failed, so the guard
// runs in report mode while the writers move to the rule one by one; any
// finding not on the list fails. When the change is complete the list is
// empty, and every finding fails. An entry no test reports fails an unfiltered
// run (TestMain). OUTCOME_GUARD_STRICT=1 ignores the list.
//
// An entry is the finding's text with line and column numbers and the root
// directory removed (keyOf), so it survives edits above it. Run the guard
// with OUTCOME_GUARD_KEYS=1 to print the key of every finding.
var expectedViolations = []string{
	"cmd/ghost-wispr/deletion_restore.go: Clear of a refinement warning in the registry (key part \"retry-refinement-\"); it is read from the session row now",
	"cmd/ghost-wispr/deletion_restore.go: Set of a refinement warning in the registry (key part \"retry-refinement-\"); it is read from the session row now",
	"cmd/ghost-wispr/deletion_restore.go: the key \"retry-refinement-\" of a refinement warning the registry no longer holds",
	"cmd/ghost-wispr/main.go: main calls UpdateTitle, whose no-number reason names only [internal/server/api.go:registerAPIRoutes internal/session/manager.go:ManualStartSession]",
	"cmd/ghost-wispr/pending_splice_warning.go: Clear of a refinement warning in the registry (key part \"segment-deletion-refinement:\"); it is read from the session row now",
	"cmd/ghost-wispr/pending_splice_warning.go: Set of a refinement warning in the registry (key part \"segment-deletion-refinement:\"); it is read from the session row now",
	"cmd/ghost-wispr/pending_splice_warning.go: the key \"segment-deletion-refinement:\" of a refinement warning the registry no longer holds",
	"cmd/ghost-wispr/session_warnings.go: Clear of a refinement warning in the registry (key part \"retry-refinement-\"); it is read from the session row now",
	"cmd/ghost-wispr/session_warnings.go: Clear of a refinement warning in the registry (key part \"segment-deletion-refinement:\"); it is read from the session row now",
	"cmd/ghost-wispr/session_warnings.go: the key \"refinement-model-\" of a refinement warning the registry no longer holds",
	"cmd/ghost-wispr/stop_recovery.go: Set of a refinement warning in the registry (key part \"retry-refinement-\"); it is read from the session row now",
	"cmd/ghost-wispr/summary_batch.go: newSummaryBatchSubmitter makes a SummaryClaim; only a start makes one",
	"internal/storage/kept_recording.go RecordKeptRecording sets refinement_status,refinement_resume: VIOLATION; missing: refinement_attempt",
	"internal/storage/recording_restore.go RestoreAudioForRefinement sets refinement_status,refinement_resume: VIOLATION; missing: refinement_attempt",
	"internal/storage/refined_segments.go PublishRefinementAtGeneration sets refinement_status,refined_transcript,refinement_model,refined_revision: VIOLATION; missing: refinement_attempt",
	"internal/storage/sqlite.go ClaimRefinement sets refinement_status,refined_transcript,refinement_resume,refinement_model,refinement_generation: VIOLATION; missing: refinement_attempt",
	"internal/storage/sqlite.go ClaimRefinementResume sets refinement_resume: VIOLATION; missing: the unheld-mark write ClaimRefinementResume has no top-level refinement_resume = 'pending' conjunct",
	"internal/storage/sqlite.go DiscardSession sets refinement_resume: VIOLATION; missing: refinement_attempt",
	"internal/storage/sqlite.go EndSession sets refinement_status,refinement_resume: VIOLATION; missing: the active-row write EndSession has no top-level status = 'active' conjunct the guard can read",
	"internal/storage/sqlite.go FailRefinementUnlessCompleted sets refinement_status,refined_transcript: VIOLATION; missing: refinement_attempt",
	"internal/storage/sqlite.go FinishRefinementResume sets refinement_resume: VIOLATION; missing: refinement_attempt",
	"internal/storage/sqlite.go MarkRefinementSealWait sets refinement_resume: VIOLATION; missing: refinement_attempt",
	"internal/storage/sqlite.go MergeSessions sets refinement_status,refinement_resume: VIOLATION; missing: refinement_attempt",
	"internal/storage/sqlite.go RecoverInterruptedSummaries sets summary_status: VIOLATION; missing: summary_attempt",
	"internal/storage/sqlite.go RecoverStaleRefinements sets refinement_resume: VIOLATION; missing: refinement_attempt",
	"internal/storage/sqlite.go RecoverStaleRefinements sets refinement_status,refinement_resume: VIOLATION; missing: refinement_attempt",
	"internal/storage/sqlite.go ReleaseSummary sets summary_status: VIOLATION; missing: summary_attempt > 0 beside summary_attempt = ? (a zero claim matches a row no start claimed)",
	"internal/storage/sqlite.go StartEmptySummaryAtGeneration sets summary_status,summary_generation: VIOLATION; missing: a start that takes summary_attempt outside the claim makers (StartEmptySummaryAtGeneration is not one)",
	"internal/storage/sqlite.go UpdateRefinementAtGeneration sets refinement_status,refined_transcript,refinement_model: VIOLATION; missing: refinement_attempt",
	"internal/storage/sqlite.go endStaleSession sets refinement_status: VIOLATION; missing: the active-row write endStaleSession has no top-level status = 'active' conjunct the guard can read",
	"internal/storage/sqlite.go failSummary sets summary_status,summary_error: VIOLATION; missing: summary_attempt (WHERE has a non-constant part)",
	"internal/storage/sqlite.go startSummary sets summary_status,summary_generation: VIOLATION; missing: a start that takes summary_attempt outside the claim makers (startSummary is not one)",
	"internal/storage/sqlite.go updateSummary sets summary,summary_status,summary_error,summary_model,summary_preset,title,summarized_revision,speaker_names: VIOLATION; missing: summary_attempt (WHERE has a non-constant part)",
	"internal/storage/summary_batches.go: SummaryClaim.Attempt is exported: a caller can make a claim up",
	"internal/storage/summary_batches.go: SummaryClaim.Generation is exported: a caller can make a claim up",
	"stale allow-list entry RestoreAudioUnrefined: it writes no outcome statement",
	"stale allow-list entry recordKeptRecordingUnowed: it writes no outcome statement",
	"stale derived entry FillEmptyTitle: it writes no outcome statement",
	"stale derived entry RepairStructuredSummary: it writes no outcome statement",
	"stale unheld-mark entry DropRefinementResume: it writes no outcome statement",
}

var (
	positions = regexp.MustCompile(`(\.go):\d+(?::\d+)?`)
	seenMu    sync.Mutex
	seen      = map[string]bool{}
)

// keyOf is the finding without positions and without the root directory.
func keyOf(msg string) string {
	root := guardRoot()
	prefixes := []string{root + string(filepath.Separator)}
	if abs, err := filepath.Abs(root); err == nil {
		prefixes = append(prefixes, abs+string(filepath.Separator))
	}
	for _, p := range prefixes {
		msg = strings.ReplaceAll(msg, p, "")
	}
	return positions.ReplaceAllString(msg, "$1")
}

// violation reports a finding: logged when it is on expectedViolations,
// failed otherwise.
func violation(t *testing.T, format string, args ...any) {
	t.Helper()
	msg := fmt.Sprintf(format, args...)
	key := keyOf(msg)
	if os.Getenv("OUTCOME_GUARD_KEYS") != "" {
		t.Logf("KEY %q", key)
	}
	if os.Getenv("OUTCOME_GUARD_STRICT") == "" && slices.Contains(expectedViolations, key) {
		seenMu.Lock()
		seen[key] = true
		seenMu.Unlock()
		t.Logf("expected while the change is under way: %s", msg)
		return
	}
	t.Error(msg)
}

// TestMain fails an unfiltered run in which an expected finding was not
// reported: it is fixed, and its entry must go, or it would hide a later
// finding with the same key. A filtered run did not run every test, and
// OUTCOME_GUARD_STRICT=1 reads no entry, so neither checks the list.
func TestMain(m *testing.M) {
	code := m.Run()
	if f := flag.Lookup("test.run"); (f != nil && f.Value.String() != "") || os.Getenv("OUTCOME_GUARD_STRICT") != "" {
		os.Exit(code)
	}
	var fixed []string
	for _, k := range expectedViolations {
		if !seen[k] {
			fixed = append(fixed, k)
		}
	}
	sort.Strings(fixed)
	if len(fixed) > 0 {
		fmt.Printf("FAIL: %d expected findings were not reported (fixed; remove them from expectedViolations):\n", len(fixed))
		for _, k := range fixed {
			fmt.Printf("  %q\n", k)
		}
		if code == 0 {
			code = 1
		}
	}
	if len(expectedViolations) > 0 && testingVerbose() {
		fmt.Printf("report mode: %d findings expected, %d reported\n", len(expectedViolations), len(expectedViolations)-len(fixed))
	}
	os.Exit(code)
}

func testingVerbose() bool {
	f := flag.Lookup("test.v")
	return f != nil && f.Value.String() != "false"
}
