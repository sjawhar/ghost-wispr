package main

// The red team's harness for the outcome-ownership probes of #353
// (outcome_owner_r12_test.go): one run of the app on a store, wired by the
// app's own functions, and GET /api/status read as the person reads it. Each
// call of an API that the round-12 plan deletes or changes goes through
// outcome_probe_seams_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

const rtID = "20261120080131"

func rtPath(id, action string) string { return "/api/sessions/" + id + "/" + action }

type rtTranscriber func(ctx context.Context, path string) (transcribe.BatchResult, error)

func (f rtTranscriber) Transcribe(ctx context.Context, path string) (transcribe.BatchResult, error) {
	return f(ctx, path)
}

func rtWords(line string) (transcribe.BatchResult, error) {
	return transcribe.BatchResult{Transcript: line, Words: []transcribe.TimestampedWord{{Text: line, Start: 0, End: 0.5}}}, nil
}

// rtSummarizer makes a title and summary from the transcript and preset.
type rtSummarizer func(ctx context.Context, transcript, preset string) (title string, err error)

func (f rtSummarizer) Summarize(ctx context.Context, _, transcript string) (string, string, string, string, error) {
	title, err := f(ctx, transcript, "")
	return title, "summary: " + title, "", "", err
}

func (f rtSummarizer) SummarizeReported(ctx context.Context, _, transcript string) (string, string, string, string, string, error) {
	title, err := f(ctx, transcript, "")
	return title, "summary: " + title, "", "", "model", err
}

func (f rtSummarizer) SummarizeWithPreset(ctx context.Context, _, transcript, preset string) (string, string, string, error) {
	title, err := f(ctx, transcript, preset)
	return title, "summary: " + title, "", err
}

// rtTitle titles a transcript by the words it holds.
func rtTitle(transcript string) string {
	switch {
	case strings.Contains(transcript, "refined words"):
		return "refined title"
	case strings.Contains(transcript, "live words"):
		return "live title"
	}
	return "other title: " + transcript
}

type rtOptions struct {
	tr     rtTranscriber
	sum    rtSummarizer
	store  func(*storage.SQLiteStore) session.Store
	sealed func(string) error
	ensure func(context.Context, storage.Session) (deletionRecordingSet, error)
}

// rtUnit is one run of the app's store, manager, delete runner, hooks and API,
// wired by the app's own functions.
type rtUnit struct {
	t        *testing.T
	db       *storage.SQLiteStore
	manager  *session.Manager
	runner   *segmentDeleteRunner
	warnings *warningsRegistry
	recovery *stopRecovery
	handler  http.Handler
	sum      rtSummarizer
	hub      *recordingBroadcaster
	stopped  atomic.Bool
}

// rtStart starts the unit on dbPath in main's order.
func rtStart(t *testing.T, dbPath, dir string, o *rtOptions) *rtUnit {
	t.Helper()
	db, err := storage.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	u := &rtUnit{t: t, db: db, sum: o.sum, warnings: newWarningsRegistry(), hub: &recordingBroadcaster{}}
	if _, err := db.RecoverStaleSessions(dir, ""); err != nil {
		t.Fatal(err)
	}
	u.recovery = probeRecoverAtStart(db, u.warnings)
	if _, err := db.RecoverInterruptedSummaries(); err != nil {
		t.Fatal(err)
	}
	// config.NewStore, not appLogConfigStore: that one sets the environment
	// (t.Setenv), which a test that runs beside others may not (runParallel).
	cfgStore, _, err := config.NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfgStore.Update(func(c *config.Config) { c.AudioDir = dir }); err != nil {
		t.Fatal(err)
	}
	var store session.Store = db
	if o.store != nil {
		store = o.store(db)
	}
	u.manager = session.NewManager(store, nil, o.sum, nil, session.NewDetector(time.Hour), 0)
	u.manager.SetBatchTranscriber(o.tr)
	u.manager.SetRefinementWaitTimeout(300 * time.Millisecond)
	probeWireRefinementWarnings(u.manager, u.warnings)
	if o.sealed != nil {
		u.manager.SetSessionSealedHook(o.sealed)
	}
	refused := newRefusedCuts(db)
	u.runner, err = probeAppDeleteRunner(db, cfgStore, u.manager, refused, u.warnings)
	if err != nil {
		t.Fatal(err)
	}
	u.recovery.retryRefused = u.runner.automaticRetryRefused // as main wires it
	u.recovery.summarizeOwed = u.runner.summarizeOwedAfterRetry
	if o.ensure != nil {
		u.runner.ensureRecordings = o.ensure
	}
	hooks := &server.ControlHooks{Warnings: u.warnings.List}
	var sum unitSummarizer // nil: summaries are off
	if o.sum != nil {
		sum = o.sum
	}
	probeWireStoreWork(hooks, u.manager, db, u.runner, sum, u.hub, cfgStore)
	wireSegmentDeletion(hooks, u.warnings, refused, u.runner)
	u.handler, err = piHandler(fstest.MapFS{"index.html": {Data: []byte("ok")}}, server.NewHub(), db, hooks, "", nil, cfgStore)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(u.stop)
	return u
}

// passes starts the start's summary backfill and automatic retries, in
// main's order.
func (u *rtUnit) passes(ctx context.Context) {
	u.backfillPass(ctx)
	u.retryAtStart(ctx)
}

// backfillPass starts the start's summary backfill in the background, as
// main does.
func (u *rtUnit) backfillPass(ctx context.Context) {
	startSummaryBackfill(ctx, u.manager, summaryBackfill{
		store:     u.db,
		online:    newOnlineSummaries(u.db, fixedSummarizerOf(u.sum), u.hub, func(string) {}),
		pollEvery: time.Second,
	})
}

// retryAtStart starts the start's automatic retries alone.
func (u *rtUnit) retryAtStart(ctx context.Context) {
	probeRetryAtStart(ctx, u.recovery, u.warnings, u.runner.retryRefinement)
}

// waitRetries waits for the start's automatic retries to end.
func (u *rtUnit) waitRetries() { u.recovery.retries.Wait() }

// retriesEnded reports whether the start's automatic retries ended within d.
func (u *rtUnit) retriesEnded(d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		u.waitRetries()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// stop is the stop of the background work, then the store's close.
func (u *rtUnit) stop() {
	if !u.stopped.CompareAndSwap(false, true) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := u.manager.StopBackground(ctx); err != nil {
		u.t.Errorf("harness: the background work did not end: %v", err)
	}
	_ = u.db.Close()
}

func (u *rtUnit) request(method, path, body string) (int, string) {
	u.t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	u.handler.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

func (u *rtUnit) post(path, body string) {
	u.t.Helper()
	if code, answer := u.request(http.MethodPost, path, body); code/100 != 2 {
		u.t.Fatalf("harness: POST %s = %d %s", path, code, answer)
	}
}

// statusWarnings is GET /api/status's warnings.
func (u *rtUnit) statusWarnings() []string {
	u.t.Helper()
	code, body := u.request(http.MethodGet, "/api/status", "")
	var status struct {
		Warnings []string `json:"warnings"`
	}
	if code != http.StatusOK {
		u.t.Fatalf("harness: GET /api/status = %d %s", code, body)
	}
	if err := json.Unmarshal([]byte(body), &status); err != nil {
		u.t.Fatal(err)
	}
	return status.Warnings
}

type rtState struct {
	Refinement, Transcript, Resume, SummaryStatus, Title, SummaryError, RefinementError string
}

func (u *rtUnit) state(id string) rtState {
	u.t.Helper()
	s, err := u.db.GetSession(id)
	if err != nil {
		u.t.Fatal(err)
	}
	st := rtState{Refinement: s.RefinementStatus, Transcript: s.RefinedTranscript, SummaryStatus: s.SummaryStatus, Title: s.Title, SummaryError: s.SummaryError, RefinementError: s.RefinementError}
	if err := u.db.DB().QueryRow(`SELECT refinement_resume FROM sessions WHERE id = ?`, id).Scan(&st.Resume); err != nil {
		u.t.Fatal(err)
	}
	return st
}

// within polls cond until it holds, and reports whether it did within d.
func within(d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
	return true
}

func rtMust(t *testing.T, what string, cond func() bool) {
	t.Helper()
	if !within(20*time.Second, cond) {
		t.Fatalf("harness: UNKNOWN: %s did not happen within 20 s", what)
	}
}

func rtEntered(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(20 * time.Second):
		t.Fatalf("harness: UNKNOWN: %s did not happen within 20 s", what)
	}
}

// rtSession makes an ended session with one live line and its recording on
// this unit, in a store it closes: the state the last run left. owed marks its
// refinement owed, as an end on a unit that refines does; else the refinement
// is failed, and owes nothing.
func rtSession(t *testing.T, dbPath, dir, id string, owed bool) {
	t.Helper()
	db, err := storage.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	started, err := time.Parse("20060102150405", id)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, id+".mp3")
	if err := os.WriteFile(path, []byte("synthetic fixture; no room audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateSession(id, started); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendSegment(id, transcribe.Segment{Text: "live words", StartTime: 0, EndTime: 1, Timestamp: started}); err != nil {
		t.Fatal(err)
	}
	if err := db.EndSession(id, started.Add(time.Minute), path, "", storage.RefinementOwed(owed)...); err != nil {
		t.Fatal(err)
	}
	if !owed {
		if _, err := db.DB().Exec(`UPDATE sessions SET refinement_status = ? WHERE id = ?`, storage.RefinementFailed, id); err != nil {
			t.Fatal(err)
		}
	}
}

type rtOnce struct {
	entered, release chan struct{}
	taken            atomic.Bool
}

func newRTOnce() *rtOnce { return &rtOnce{entered: make(chan struct{}), release: make(chan struct{})} }

// hold holds the first call until release is closed or ctx ends, and reports
// whether it held this call. A later call returns at once.
func (o *rtOnce) hold(ctx context.Context) (held bool, err error) {
	if !o.taken.CompareAndSwap(false, true) {
		return false, nil
	}
	close(o.entered)
	select {
	case <-o.release:
		return true, nil
	case <-ctx.Done():
		return true, context.Cause(ctx)
	}
}

var errRTModel = errors.New("the model timed out")
