package storage

// The seams of the claim tests (outcome_claims_r12_test.go): the only part of
// them that differs between the store before and after the attempt-number
// change. This is the version for the store after it (claims.go): a start
// makes a claim (SummaryClaim, RefinementClaim) that only this package can
// make, and each write of an outcome names one.
//
// The reflection tests there call a writer with the session id as its first
// string and zero values elsewhere (callWriter). That call lands only for the
// summary claim's writes, so seamClaimTypes names SummaryClaim alone. The
// refinement claim's methods each need a setup and arguments of their own: a
// recording path the row names, a claim that is running or that the start's
// automatic retry took, the path read before a restore; and one of them only
// reads. TestEachClaimMethodLandsOnlyUnderTheCurrentClaim gives every
// *SQLiteStore method that takes a claim (seamTakesAClaim) its setup and
// argument list (seamClaimWrites) or its reader check (seamClaimReaders), and
// fails for a method on neither list. The Legacy methods, which take
// LegacySummaryClaim, are not claim methods here: step 6 deletes them.

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"testing"
	"time"
)

// seamClaimTypes are the claim types of the writes the reflection tests
// (callWriter) can land: the summary claim's.
func seamClaimTypes() []reflect.Type {
	return []reflect.Type{reflect.TypeOf(SummaryClaim{})}
}

// seamOwnerNumbers are the sessions columns that hold an owner number.
func seamOwnerNumbers() []string {
	return []string{"summary_attempt", "refinement_attempt"}
}

// seamRowColumns are the outcome and delivery columns a write under a claim
// can change.
func seamRowColumns() []string {
	return []string{"title", "summary", "summary_status", "summary_error", "summary_model", "summary_preset",
		"refinement_status", "refined_transcript", "refinement_resume", "refinement_error", "summary_version", "envoy_publish_status"}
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
	switch typ {
	case reflect.TypeOf(SummaryClaim{}):
		return reflect.ValueOf(seamStartSummary(t, s, id))
	case reflect.TypeOf(RefinementClaim{}):
		return reflect.ValueOf(seamStartRefinement(t, s, id))
	}
	t.Fatalf("no start for claim type %v", typ)
	return reflect.Value{}
}

// seamStartSummary starts session id's summary (StartSummary, with no
// refinement claim) and returns its claim.
func seamStartSummary(t *testing.T, s *SQLiteStore, id string) SummaryClaim {
	t.Helper()
	claim, err := s.StartSummary(id, nil)
	if err != nil {
		t.Fatalf("start the summary: %v", err)
	}
	return claim
}

// seamStartRefinement starts an attempt at session id's refinement on a unit
// that refines recordings (StartRefinement with OwesRefinement) and returns
// its claim.
func seamStartRefinement(t *testing.T, s *SQLiteStore, id string) RefinementClaim {
	t.Helper()
	claim, err := s.StartRefinement(id, OwesRefinement)
	if err != nil {
		t.Fatalf("start the refinement: %v", err)
	}
	return claim
}

// seamRunningRefinement returns the claim of an attempt that claimed session
// id's transcription (StartRefinement, then ClaimRefinement of the row's
// recording), so the refinement runs under it. A refinement already running
// is first cut off by a stop and the next start's recovery
// (RecoverStaleRefinements), since no start takes a running refinement.
func seamRunningRefinement(t *testing.T, s *SQLiteStore, id string) RefinementClaim {
	t.Helper()
	if seamColumn(t, s, id, "refinement_status") == RefinementRunning {
		if err := s.RecoverStaleRefinements(); err != nil {
			t.Fatal(err)
		}
	}
	claim := seamStartRefinement(t, s, id)
	claimed, ok, err := s.ClaimRefinement(claim, seamColumn(t, s, id, "audio_path"))
	if err != nil || !ok {
		t.Fatalf("claim the transcription: claimed=%t, %v", ok, err)
	}
	return claimed
}

// seamResumedRefinement returns the claim of the start's automatic retry of
// session id's refinement (ClaimRefinementResume): an attempt starts and
// waits, a stop cuts it off, and the next start recovers it
// (RecoverStaleRefinements), which owes the retry.
func seamResumedRefinement(t *testing.T, s *SQLiteStore, id string) RefinementClaim {
	t.Helper()
	seamStartRefinement(t, s, id)
	if err := s.RecoverStaleRefinements(); err != nil {
		t.Fatal(err)
	}
	claim, ok, err := s.ClaimRefinementResume(id)
	if err != nil || !ok {
		t.Fatalf("claim the automatic retry: claimed=%t, %v", ok, err)
	}
	return claim
}

// seamRemovedRecording makes session id's recording one GC removed from the
// unit after a sync, once: a refinement start then restores it first
// (restoring).
func seamRemovedRecording(t *testing.T, s *SQLiteStore, id string) {
	t.Helper()
	if seamColumn(t, s, id, "audio_removed_at") != "" {
		return
	}
	if _, err := s.db.Exec(`UPDATE sessions SET audio_path = '', audio_removed_at = '2026-11-20T09:00:00Z', refinement_status = 'no_audio',
		gdrive_folder_id = 'folder', sync_state = ?, sync_status = ? WHERE id = ?`, SyncStateSynced, SyncSynced, id); err != nil {
		t.Fatal(err)
	}
}

// seamColumn reads one column of session id's row as text.
func seamColumn(t *testing.T, s *SQLiteStore, id, column string) string {
	t.Helper()
	var v string
	if err := s.db.QueryRow(`SELECT CAST(`+column+` AS TEXT) FROM sessions WHERE id = ?`, id).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// seamArgs are a claim method's arguments after the receiver, for claim (a
// value of the method's claim type: the setup's own, a superseded one, or a
// claim no start made) and word, the text the write stores.
type seamArgs func(claim reflect.Value, word string) []reflect.Value

// seamClaimWrite is a claim method that writes the session's outcome.
type seamClaimWrite struct {
	// start brings session id to where the method's write under the claim
	// it returns lands, superseding every claim made before it.
	start func(t *testing.T, s *SQLiteStore, id string) reflect.Value
	// args reads session id's row as the caller does before the write and
	// returns the method's argument list.
	args func(t *testing.T, s *SQLiteStore, id string) seamArgs
	// notOnce, when not "", says why a second call under one claim need not
	// change nothing; the case logs what the second call did.
	notOnce string
}

func seamClaimArgs(t *testing.T, _ *SQLiteStore, _ string) seamArgs {
	t.Helper()
	return func(claim reflect.Value, _ string) []reflect.Value { return []reflect.Value{claim} }
}

func seamClaimAndWord(t *testing.T, _ *SQLiteStore, _ string) seamArgs {
	t.Helper()
	return func(claim reflect.Value, word string) []reflect.Value {
		return []reflect.Value{claim, reflect.ValueOf(word)}
	}
}

// seamClaimWrites are the claim methods that write, each with its setup and
// argument list (reviewer finding CT-1).
func seamClaimWrites() map[string]seamClaimWrite {
	summary := func(t *testing.T, s *SQLiteStore, id string) reflect.Value {
		return reflect.ValueOf(seamStartSummary(t, s, id))
	}
	return map[string]seamClaimWrite{
		"UpdateSummary": {
			start: summary,
			args: func(t *testing.T, s *SQLiteStore, id string) seamArgs {
				t.Helper()
				var generation int
				if err := s.db.QueryRow(`SELECT deletion_generation FROM sessions WHERE id = ?`, id).Scan(&generation); err != nil {
					t.Fatal(err)
				}
				read := SummaryReadAt(generation)
				return func(claim reflect.Value, word string) []reflect.Value {
					return []reflect.Value{claim, reflect.ValueOf(read), reflect.ValueOf(SummaryFields{Title: word, Summary: word, Preset: "preset", Model: "model"})}
				}
			},
		},
		"FailSummary":    {start: summary, args: seamClaimAndWord},
		"ReleaseSummary": {start: summary, args: seamClaimArgs},
		// StartSummary's under: the end's live-words summary, or a merge's,
		// under a refinement claim that has not committed.
		"StartSummary": {
			start: func(t *testing.T, s *SQLiteStore, id string) reflect.Value {
				claim := seamStartRefinement(t, s, id)
				return reflect.ValueOf(&claim)
			},
			args: func(t *testing.T, _ *SQLiteStore, id string) seamArgs {
				t.Helper()
				return func(claim reflect.Value, _ string) []reflect.Value {
					return []reflect.Value{reflect.ValueOf(id), claim}
				}
			},
			notOnce: "a start, not a write: each call under a held refinement claim starts a newer summary",
		},
		// ClaimRefinement: the row's audio path, after StartRefinement on a
		// row with a recording.
		"ClaimRefinement": {
			start: func(t *testing.T, s *SQLiteStore, id string) reflect.Value {
				return reflect.ValueOf(seamStartRefinement(t, s, id))
			},
			args: func(t *testing.T, s *SQLiteStore, id string) seamArgs {
				t.Helper()
				path := seamColumn(t, s, id, "audio_path")
				return func(claim reflect.Value, _ string) []reflect.Value {
					return []reflect.Value{claim, reflect.ValueOf(path)}
				}
			},
		},
		// PublishRefinement: a claim from ClaimRefinement, so the row is
		// running.
		"PublishRefinement": {
			start: func(t *testing.T, s *SQLiteStore, id string) reflect.Value {
				return reflect.ValueOf(seamRunningRefinement(t, s, id))
			},
			args: func(t *testing.T, _ *SQLiteStore, _ string) seamArgs {
				t.Helper()
				return func(claim reflect.Value, word string) []reflect.Value {
					return []reflect.Value{claim, reflect.ValueOf(word), reflect.ValueOf("model"), reflect.ValueOf([]RefinedWord(nil)), reflect.ValueOf([]RefinedSegment(nil))}
				}
			},
		},
		// FailRefinement: the commit of an attempt that claimed the
		// transcription. Its once-condition (running, or a start's mark)
		// refuses a second failure under one claim (R12Reviewer S1-2).
		"FailRefinement": {
			start: func(t *testing.T, s *SQLiteStore, id string) reflect.Value {
				return reflect.ValueOf(seamRunningRefinement(t, s, id))
			},
			args: seamClaimAndWord,
		},
		// RestoreAudioForRefinement: before is the row's path, read before
		// the restore, on an attempt that restores the recording first.
		"RestoreAudioForRefinement": {
			start: func(t *testing.T, s *SQLiteStore, id string) reflect.Value {
				seamRemovedRecording(t, s, id)
				return reflect.ValueOf(seamStartRefinement(t, s, id))
			},
			args: func(t *testing.T, s *SQLiteStore, id string) seamArgs {
				t.Helper()
				before := seamColumn(t, s, id, "audio_path")
				dir := t.TempDir()
				return func(claim reflect.Value, word string) []reflect.Value {
					return []reflect.Value{claim, reflect.ValueOf(before), reflect.ValueOf(filepath.Join(dir, id+"-"+word+".mp3"))}
				}
			},
		},
		// FinishRefinementResume: the attempted claim from
		// ClaimRefinementResume.
		"FinishRefinementResume": {
			start: func(t *testing.T, s *SQLiteStore, id string) reflect.Value {
				return reflect.ValueOf(seamResumedRefinement(t, s, id))
			},
			args: seamClaimArgs,
		},
		// ReleaseRefinementSummary: an attempt that ends with no commit puts
		// back the summary its start took, while that summary is still
		// running at the start's number (plan v5.3): a summary was running
		// when the refinement started.
		"ReleaseRefinementSummary": {
			start: func(t *testing.T, s *SQLiteStore, id string) reflect.Value {
				seamStartSummary(t, s, id)
				return reflect.ValueOf(seamStartRefinement(t, s, id))
			},
			args: seamClaimArgs,
		},
	}
}

// seamClaimRead is a claim method that only reads: under the claim it
// returns true, the result reports that the claim still holds the session.
type seamClaimRead struct {
	start func(t *testing.T, s *SQLiteStore, id string) reflect.Value
}

// seamClaimReaders are the claim methods that only read, each with its
// check: true under the current claim, false under a superseded claim and
// under a claim no start made, and the row unchanged.
func seamClaimReaders() map[string]seamClaimRead {
	return map[string]seamClaimRead{
		// RefinementHeld: the seal wait's check that no newer start took the
		// refinement (D-4).
		"RefinementHeld": {start: func(t *testing.T, s *SQLiteStore, id string) reflect.Value {
			return reflect.ValueOf(seamStartRefinement(t, s, id))
		}},
	}
}

// seamClaimRecorders are the claim methods that keep claims, as their
// starts returned them, for a later write under each, and write no session
// column; each has its check (seamCheckSummaryBatchRecord).
func seamClaimRecorders() map[string]func(*testing.T, reflect.Method) {
	return map[string]func(*testing.T, reflect.Method){
		// RecordSummaryBatch: a batch job's claims, kept for the results
		// (SummaryBatchSessions), also after a restart.
		"RecordSummaryBatch": seamCheckSummaryBatchRecord,
	}
}

// seamTakesAClaim reports whether type in is, or holds, a claim: a claim, or
// a pointer, slice, array or map of one (StartSummary's under; a batch's
// claims).
func seamTakesAClaim(in reflect.Type) bool {
	switch in {
	case reflect.TypeOf(SummaryClaim{}), reflect.TypeOf(RefinementClaim{}):
		return true
	}
	switch in.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array:
		return seamTakesAClaim(in.Elem())
	case reflect.Map:
		return seamTakesAClaim(in.Key()) || seamTakesAClaim(in.Elem())
	}
	return false
}

// seamClaimParam is the index, in m's parameters, of its claim.
func seamClaimParam(m reflect.Method) int {
	for j := 1; j < m.Type.NumIn(); j++ {
		if seamTakesAClaim(m.Type.In(j)) {
			return j
		}
	}
	return -1
}

// seamUnheldClaims are the claims of type typ that no start made: the zero
// claim, and the claim of session id with no attempt, which only the
// attempt > 0 condition refuses on a row no start has claimed.
func seamUnheldClaims(typ reflect.Type, id string) map[string]reflect.Value {
	switch typ {
	case reflect.TypeOf(SummaryClaim{}):
		return map[string]reflect.Value{"zero": reflect.ValueOf(SummaryClaim{}), "unstarted": reflect.ValueOf(SummaryClaim{sessionID: id})}
	case reflect.TypeOf(RefinementClaim{}):
		return map[string]reflect.Value{"zero": reflect.ValueOf(RefinementClaim{}),
			"unstarted": reflect.ValueOf(RefinementClaim{sessionID: id})}
	case reflect.TypeOf(&RefinementClaim{}):
		return map[string]reflect.Value{"zero": reflect.ValueOf(&RefinementClaim{}),
			"unstarted": reflect.ValueOf(&RefinementClaim{sessionID: id})}
	}
	return nil
}

// seamCall calls method m on s with args, and returns its results.
func seamCall(s *SQLiteStore, m reflect.Method, args []reflect.Value) []reflect.Value {
	return m.Func.Call(append([]reflect.Value{reflect.ValueOf(s)}, args...))
}

// TestEachClaimMethodLandsOnlyUnderTheCurrentClaim: every *SQLiteStore
// method that takes a claim is on seamClaimWrites, seamClaimReaders or
// seamClaimRecorders, or fails here. A write under a superseded claim, or under a claim no start
// made, changes nothing; its control is the same write, with the same
// arguments, under the current claim, which must change the row, or the
// refusals show nothing (UNKNOWN). A second write under one claim changes
// nothing, but where notOnce says why not. A reader reports true under the
// current claim and false under the others, and changes nothing.
func TestEachClaimMethodLandsOnlyUnderTheCurrentClaim(t *testing.T) {
	writes, readers, recorders := seamClaimWrites(), seamClaimReaders(), seamClaimRecorders()
	st := reflect.TypeOf(&SQLiteStore{})
	var found []string
	for i := range st.NumMethod() {
		m := st.Method(i)
		param := seamClaimParam(m)
		if param < 0 {
			continue
		}
		found = append(found, m.Name)
		typ := m.Type.In(param)
		w, isWrite := writes[m.Name]
		r, isReader := readers[m.Name]
		rec, isRecorder := recorders[m.Name]
		switch {
		case btoi(isWrite)+btoi(isReader)+btoi(isRecorder) > 1:
			t.Errorf("%s is on more than one of seamClaimWrites, seamClaimReaders and seamClaimRecorders", m.Name)
		case isWrite:
			seamCheckWrite(t, m, typ, w)
		case isReader:
			seamCheckReader(t, m, typ, r)
		case isRecorder:
			rec(t, m)
		default:
			t.Errorf("%s takes a claim (%v) and is on none of seamClaimWrites, seamClaimReaders and seamClaimRecorders: give it a setup and an argument list, a reader check, or a recorder check", m.Name, typ)
		}
	}
	if len(found) == 0 {
		t.Fatal("UNKNOWN: no *SQLiteStore method takes a claim, so this test checks nothing")
	}
	var listed []string
	for name := range writes {
		listed = append(listed, name)
	}
	for name := range readers {
		listed = append(listed, name)
	}
	for name := range recorders {
		listed = append(listed, name)
	}
	sort.Strings(listed)
	for _, name := range listed {
		if !slices.Contains(found, name) {
			t.Errorf("%s is listed, but no *SQLiteStore method of that name takes a claim", name)
		}
	}
	t.Logf("claim methods: %v", found)
}

func seamCheckWrite(t *testing.T, m reflect.Method, typ reflect.Type, w seamClaimWrite) {
	t.Run(m.Name+"/stale", func(t *testing.T) {
		s := openClaimStore(t)
		stale := w.start(t, s, ownedClaimSession)
		w.start(t, s, ownedClaimSession)
		args := w.args(t, s, ownedClaimSession)
		before := claimRow(t, s, ownedClaimSession)
		seamCall(s, m, args(stale, "stale"))
		if after := claimRow(t, s, ownedClaimSession); after != before {
			t.Errorf("%s under a superseded claim changed the row: %q -> %q", m.Name, before, after)
		}
	})
	t.Run(m.Name+"/zero", func(t *testing.T) {
		claims := seamUnheldClaims(typ, ownedClaimSession)
		if claims == nil {
			t.Fatalf("UNKNOWN: no unheld claim of type %v", typ)
		}
		for _, kind := range []string{"zero", "unstarted"} {
			s := openClaimStore(t)
			args := w.args(t, s, ownedClaimSession)
			before := claimRow(t, s, ownedClaimSession)
			seamCall(s, m, args(claims[kind], kind))
			if after := claimRow(t, s, ownedClaimSession); after != before {
				t.Errorf("%s under the %s claim changed the row: %q -> %q", m.Name, kind, before, after)
			}
		}
	})
	t.Run(m.Name+"/control-current-claim-writes", func(t *testing.T) {
		s := openClaimStore(t)
		current := w.start(t, s, ownedClaimSession)
		args := w.args(t, s, ownedClaimSession)
		before := claimRow(t, s, ownedClaimSession)
		seamCall(s, m, args(current, "completed"))
		if after := claimRow(t, s, ownedClaimSession); after == before {
			t.Errorf("UNKNOWN: %s under the current claim changed nothing (%q), so the stale and zero cases cannot show a refusal", m.Name, before)
		}
	})
	t.Run(m.Name+"/once", func(t *testing.T) {
		s := openClaimStore(t)
		claim := w.start(t, s, ownedClaimSession)
		args := w.args(t, s, ownedClaimSession)
		before := claimRow(t, s, ownedClaimSession)
		seamCall(s, m, args(claim, "completed"))
		first := claimRow(t, s, ownedClaimSession)
		if first == before {
			t.Fatalf("UNKNOWN: %s under its claim changed nothing (%q), so a second write cannot show", m.Name, first)
		}
		seamCall(s, m, args(claim, "second"))
		second := claimRow(t, s, ownedClaimSession)
		switch {
		case second == first:
		case w.notOnce != "":
			t.Logf("%s wrote again under one claim (%s): %q -> %q", m.Name, w.notOnce, first, second)
		default:
			t.Errorf("%s wrote twice under one claim: %q -> %q", m.Name, first, second)
		}
	})
}

func seamCheckReader(t *testing.T, m reflect.Method, typ reflect.Type, r seamClaimRead) {
	read := func(t *testing.T, s *SQLiteStore, claim reflect.Value) bool {
		t.Helper()
		before := claimRow(t, s, ownedClaimSession)
		out := seamCall(s, m, []reflect.Value{claim})
		if after := claimRow(t, s, ownedClaimSession); after != before {
			t.Errorf("the reader %s changed the row: %q -> %q", m.Name, before, after)
		}
		if len(out) != 2 || out[0].Kind() != reflect.Bool {
			t.Fatalf("UNKNOWN: the reader %s does not return (bool, error)", m.Name)
		}
		if err, _ := out[1].Interface().(error); err != nil {
			t.Fatalf("%s: %v", m.Name, err)
		}
		return out[0].Bool()
	}
	t.Run(m.Name+"/reader-current", func(t *testing.T) {
		s := openClaimStore(t)
		if !read(t, s, r.start(t, s, ownedClaimSession)) {
			t.Errorf("%s is false under the current claim", m.Name)
		}
	})
	t.Run(m.Name+"/reader-stale", func(t *testing.T) {
		s := openClaimStore(t)
		stale := r.start(t, s, ownedClaimSession)
		current := r.start(t, s, ownedClaimSession)
		if read(t, s, stale) {
			t.Errorf("%s is true under a superseded claim", m.Name)
		}
		if !read(t, s, current) {
			t.Errorf("control: %s is false under the claim that superseded it", m.Name)
		}
	})
	t.Run(m.Name+"/reader-zero", func(t *testing.T) {
		claims := seamUnheldClaims(typ, ownedClaimSession)
		if claims == nil {
			t.Fatalf("UNKNOWN: no unheld claim of type %v", typ)
		}
		for _, kind := range []string{"zero", "unstarted"} {
			s := openClaimStore(t)
			if read(t, s, claims[kind]) {
				t.Errorf("%s is true under the %s claim", m.Name, kind)
			}
		}
	})
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// seamCheckSummaryBatchRecord: RecordSummaryBatch keeps a batch job's summary
// claims as their starts returned them and writes no session column, under
// any claim. A kept claim that a newer start overtook writes nothing later:
// UpdateSummary and FailSummary under it return ErrSuperseded and leave the
// row. Control: the kept claim with no newer start writes.
func seamCheckSummaryBatchRecord(t *testing.T, m reflect.Method) {
	// record keeps claim in batch and checks that the session row did not
	// change; it returns the method's error.
	record := func(t *testing.T, s *SQLiteStore, batch string, claim SummaryClaim) error {
		t.Helper()
		before := claimRow(t, s, ownedClaimSession)
		out := seamCall(s, m, []reflect.Value{reflect.ValueOf(batch), reflect.ValueOf("provider"), reflect.ValueOf([]SummaryClaim{claim})})
		err, _ := out[len(out)-1].Interface().(error)
		if after := claimRow(t, s, ownedClaimSession); after != before {
			t.Errorf("%s changed the session row: %q -> %q", m.Name, before, after)
		}
		return err
	}
	mustRecord := func(t *testing.T, s *SQLiteStore, batch string, claim SummaryClaim) {
		t.Helper()
		if err := record(t, s, batch, claim); err != nil {
			t.Fatalf("UNKNOWN: %s of a started claim: %v", m.Name, err)
		}
	}
	kept := func(t *testing.T, s *SQLiteStore, batch string) SummaryBatchSession {
		t.Helper()
		sessions, err := s.SummaryBatchSessions(batch)
		if err != nil {
			t.Fatal(err)
		}
		b, ok := sessions[ownedClaimSession]
		if !ok {
			t.Fatalf("UNKNOWN: batch %s keeps no claim for session %s (%v)", batch, ownedClaimSession, sessions)
		}
		return b
	}
	fields := SummaryFields{Title: "batch title", Summary: "batch summary", Preset: "preset", Model: "model"}
	t.Run(m.Name+"/recorder-writes-no-session-column", func(t *testing.T) {
		s := openClaimStore(t)
		stale := seamStartSummary(t, s, ownedClaimSession)
		current := seamStartSummary(t, s, ownedClaimSession)
		// The zero claim names no session, so the store may refuse to keep
		// it; either way the session row stays as it was.
		for _, kind := range []string{"current", "stale", "zero", "unstarted"} {
			claim := map[string]SummaryClaim{"current": current, "stale": stale, "zero": {}, "unstarted": {sessionID: ownedClaimSession}}[kind]
			t.Logf("%s of the %s claim: %v", m.Name, kind, record(t, s, "batches/"+kind, claim))
		}
	})
	for _, write := range []string{"UpdateSummary", "FailSummary"} {
		call := func(s *SQLiteStore, b SummaryBatchSession) error {
			if write == "UpdateSummary" {
				return s.UpdateSummary(b.Claim, b.Read(), fields)
			}
			_, err := s.FailSummary(b.Claim, "the batch failed")
			return err
		}
		t.Run(m.Name+"/overtaken-"+write, func(t *testing.T) {
			s := openClaimStore(t)
			mustRecord(t, s, "batches/b-1", seamStartSummary(t, s, ownedClaimSession))
			seamStartSummary(t, s, ownedClaimSession) // a newer start overtakes it
			before := claimRow(t, s, ownedClaimSession)
			err := call(s, kept(t, s, "batches/b-1"))
			if !errors.Is(err, ErrSuperseded) {
				t.Errorf("%s under a kept claim a newer start overtook returned %v; want ErrSuperseded", write, err)
			}
			if after := claimRow(t, s, ownedClaimSession); after != before {
				t.Errorf("%s under a kept claim a newer start overtook changed the row: %q -> %q", write, before, after)
			}
		})
		t.Run(m.Name+"/control-kept-claim-"+write, func(t *testing.T) {
			s := openClaimStore(t)
			mustRecord(t, s, "batches/b-1", seamStartSummary(t, s, ownedClaimSession))
			before := claimRow(t, s, ownedClaimSession)
			if err := call(s, kept(t, s, "batches/b-1")); err != nil {
				t.Fatalf("UNKNOWN: %s under the kept current claim: %v", write, err)
			}
			if after := claimRow(t, s, ownedClaimSession); after == before {
				t.Errorf("UNKNOWN: %s under the kept current claim changed nothing (%q), so the overtaken case cannot show a refusal", write, before)
			}
		})
	}
}
