package contracts

import (
	"errors"
	"strings"
	"time"
)

const (
	CIOKJob = "ci-ok"
	// CIJob is the merge verdict in the one-job CI workflow.
	CIJob = "ci"
)

// ErrCIRecordBound reports that a CI record refused an observation at its own bound and is marked overflowed.
var ErrCIRecordBound = errors.New("CI record bound exceeded")

func CIVerdictJob(hasCIOK, onlyCI bool) string {
	switch {
	case hasCIOK:
		return CIOKJob
	case onlyCI:
		return CIJob
	default:
		return ""
	}
}

func NamesCIOK(name string) bool {
	return name == CIOKJob || strings.HasPrefix(name, CIOKJob+" (")
}

// CIOKEvidenceEnd is the instant from which a ci-ok check run (NamesCIOK) proves no check: a
// Verification check names the job or the test target that proves it, and ci-ok, which judges
// every job of its run, names neither. A ci-ok check run that started at or after it proves no
// check, and one that started before it proves what it always did: Dispatch's selection of a
// check's runs (internal/dispatch/cichecks), which its results read, its check states settler and
// its merge gate share, drops the first and decides among the second, whatever later ci-ok runs
// that head holds. The CI record keeps every run of a name (cistore's State.Runs), so a later run
// does not hide one from before the instant.
//
// The start is the check run's own, GitHub's started_at: a check run has no creation time, and
// Dispatch reads no workflow run. ci-ok needs every other job of its run, so its check run starts
// once they end: a run of ci.yaml that began before the instant, or a re-run of one, posts a ci-ok
// that started after it, and that ci-ok proves no check either. The rule loses those verdicts.
//
// It is code, not a setting: an unset setting reads as no end, and a deployment that left it unset
// would derive results from ci-ok runs again. A check whose ci_check named ci-ok before the instant
// keeps that ci_check (the docs package's ciCheckRuleCIOK), and its ci-ok runs from before the
// instant still decide it.
var CIOKEvidenceEnd = time.Date(2026, time.December, 19, 2, 0, 0, 0, time.UTC)

func CIOKRunProves(started time.Time) bool {
	return !started.IsZero() && started.Before(CIOKEvidenceEnd)
}
