package storage

// The seams of the claim tests (outcome_claims_r12_test.go): the only part of
// them that differs between the store before and after the attempt-number
// change. This is the version for the store before it: a summary claim is
// the attempt StartSummary returns and the generation it started at, and no
// refinement number exists yet.

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// seamClaimTypes are the claim types a write can take.
func seamClaimTypes() []reflect.Type {
	return []reflect.Type{reflect.TypeOf(SummaryClaim{})}
}

// seamOwnerNumbers are the sessions columns that hold an owner number.
func seamOwnerNumbers() []string {
	return []string{"summary_attempt"}
}

// seamRowColumns are the outcome and delivery columns a write under a claim
// can change.
func seamRowColumns() []string {
	return []string{"title", "summary", "summary_status", "summary_error", "summary_model", "summary_preset",
		"refinement_status", "refined_transcript", "refinement_resume", "summary_version", "envoy_publish_status"}
}

// seamEndedSession makes session id, ended with a recording, so that either
// kind of attempt can start on it.
func seamEndedSession(t *testing.T, s *SQLiteStore, id string) {
	t.Helper()
	start := time.Date(2026, 11, 20, 8, 1, 31, 0, time.UTC)
	if err := s.CreateSession(id, start); err != nil {
		t.Fatal(err)
	}
	recording := filepath.Join(t.TempDir(), id+".mp3")
	if err := os.WriteFile(recording, []byte("synthetic fixture; no room audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.EndSession(id, start.Add(time.Minute), recording, ""); err != nil {
		t.Fatal(err)
	}
}

// seamStart starts an attempt of the kind claim type typ is for, and returns
// its claim.
func seamStart(t *testing.T, s *SQLiteStore, id string, typ reflect.Type) reflect.Value {
	t.Helper()
	if typ != reflect.TypeOf(SummaryClaim{}) {
		t.Fatalf("no start for claim type %v", typ)
	}
	attempt, err := s.StartSummary(id)
	if err != nil {
		t.Fatal(err)
	}
	var generation int
	if err := s.db.QueryRow(`SELECT summary_generation FROM sessions WHERE id = ?`, id).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	return reflect.ValueOf(SummaryClaim{Generation: generation, Attempt: attempt})
}
