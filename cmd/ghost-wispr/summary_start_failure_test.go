package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// startFailure is the error every summary start returns while the trigger
// failSummaryStarts installs is in place.
const startFailure = "planted: the summary start failed"

// TestAFailedSummaryStartWritesNothing: a summary whose start fails with an
// error other than "not this row's" (sql.ErrNoRows) calls no summarizer and
// writes nothing to the session, and the failure still shows: the manager's
// summary and the API's resummary return the start's error, and the backfill
// logs it with the session id (decision D5 = A). Each path's control runs it
// with the start working, and must call the summarizer and change the row, so
// a path that returns early for another reason cannot pass.
func TestAFailedSummaryStartWritesNothing(t *testing.T) {
	// Not parallel: the backfill's log is read from slog's default logger.
	paths := []struct {
		name string
		// run summarizes session id once; err is what the path returns, if
		// it returns anything.
		run func(ctx context.Context, store *storage.SQLiteStore, summarizer *countingSummarizer, id string, started time.Time) error
		// returns is true when the path returns the start's error; false
		// when it logs it.
		returns bool
	}{
		{"manager", func(ctx context.Context, store *storage.SQLiteStore, summarizer *countingSummarizer, id string, started time.Time) error {
			manager := session.NewManager(store, nil, summarizer, nil, session.NewDetector(time.Hour), 0)
			return manager.SummarizeSession(ctx, id, started)
		}, true},
		{"resummarize", func(ctx context.Context, store *storage.SQLiteStore, summarizer *countingSummarizer, id string, _ time.Time) error {
			return resummarize(ctx, store, summarizer, silentSummaryHub{}, func(string) {}, id, "")
		}, true},
		{"backfill", func(ctx context.Context, store *storage.SQLiteStore, summarizer *countingSummarizer, id string, _ time.Time) error {
			summarizeBackfillSession(ctx, store, summarizer, silentSummaryHub{}, func(string) {}, id)
			return nil
		}, false},
		{"merge", func(ctx context.Context, store *storage.SQLiteStore, summarizer *countingSummarizer, id string, _ time.Time) error {
			summarizeMergedSession(ctx, store, summarizer, silentSummaryHub{}, func(string) {}, id)
			return nil
		}, false},
	}
	for _, path := range paths {
		for _, startFails := range []bool{true, false} {
			name := path.name + "/start-fails"
			if !startFails {
				name = path.name + "/control-start-works"
			}
			t.Run(name, func(t *testing.T) {
				store, id, started := summaryStartFixture(t)
				if startFails {
					failSummaryStarts(t, store)
				}
				logs := captureDefaultLog(t)
				summarizer := &countingSummarizer{}
				before := summaryRow(t, store, id)
				err := path.run(t.Context(), store, summarizer, id, started)
				after := summaryRow(t, store, id)
				calls := summarizer.calls.Load()
				if !startFails {
					if calls == 0 || after == before {
						t.Fatalf("control: with the start working the path called the summarizer %d times and the row went %q -> %q; want a call and a change", calls, before, after)
					}
					return
				}
				if calls != 0 {
					t.Errorf("the summarizer was called %d times after the start failed", calls)
				}
				if after != before {
					t.Errorf("the path wrote after its start failed: %q -> %q", before, after)
				}
				if path.returns {
					if err == nil || !strings.Contains(err.Error(), startFailure) {
						t.Errorf("the path returned %v; want the start's error (%q)", err, startFailure)
					}
					return
				}
				if !logs.has(id, startFailure) {
					t.Errorf("no log line names session %s and the start's error %q; the log:\n%s", id, startFailure, logs.String())
				}
			})
		}
	}
}

// summaryStartFixture is an ended session with words, whose last summary
// failed after an earlier one was stored: every summary path starts on it,
// the backfill's too.
func summaryStartFixture(t *testing.T) (*storage.SQLiteStore, string, time.Time) {
	t.Helper()
	return summaryStartFixtureAt(t, filepath.Join(t.TempDir(), "summary-start.db"))
}

// summaryStartFixtureAt is summaryStartFixture in the database file dbPath.
func summaryStartFixtureAt(t *testing.T, dbPath string) (*storage.SQLiteStore, string, time.Time) {
	t.Helper()
	store, err := storage.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const id = "summary-start"
	started := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession(id, started); err != nil {
		t.Fatal(err)
	}
	for i, text := range []string{"we agreed to ship on friday", "and to write the release notes first"} {
		if err := store.AppendSegment(id, transcribe.Segment{Speaker: i, Text: text, StartTime: float64(i), EndTime: float64(i) + 1, Timestamp: started.Add(time.Duration(i) * time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.EndSession(id, started.Add(time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET title = 'old title', summary = 'old summary', summary_status = ?, summary_error = 'an earlier failure' WHERE id = ?`,
		storage.SummaryFailed, id); err != nil {
		t.Fatal(err)
	}
	return store, id, started
}

// failSummaryStarts makes every summary start of the store fail: a start is
// the one statement that raises summary_attempt.
func failSummaryStarts(t *testing.T, store *storage.SQLiteStore) {
	t.Helper()
	if _, err := store.DB().Exec(`CREATE TRIGGER planted_summary_start_failure BEFORE UPDATE OF summary_attempt ON sessions
		WHEN NEW.summary_attempt > OLD.summary_attempt
		BEGIN SELECT RAISE(ABORT, '` + startFailure + `'); END`); err != nil {
		t.Fatal(err)
	}
}

// summaryRow is the session's summary columns and its delivery state.
func summaryRow(t *testing.T, store *storage.SQLiteStore, id string) string {
	t.Helper()
	var row string
	if err := store.DB().QueryRow(`SELECT title || '|' || summary || '|' || summary_status || '|' || summary_error || '|' || summary_model || '|' ||
		summary_preset || '|' || summary_version || '|' || envoy_publish_status || '|' || summary_attempt FROM sessions WHERE id = ?`, id).Scan(&row); err != nil {
		t.Fatal(err)
	}
	return row
}

// countingSummarizer answers every summary call, and counts them.
type countingSummarizer struct{ calls atomic.Int32 }

func (s *countingSummarizer) Summarize(context.Context, string, string) (string, string, string, string, error) {
	s.calls.Add(1)
	return "new title", "new summary", "general", "{}", nil
}

func (s *countingSummarizer) SummarizeWithPreset(_ context.Context, _, _, _ string) (string, string, string, error) {
	s.calls.Add(1)
	return "new title", "new summary", "{}", nil
}

func (s *countingSummarizer) SummarizeReported(context.Context, string, string) (string, string, string, string, string, error) {
	s.calls.Add(1)
	return "new title", "new summary", "general", "{}", "model", nil
}

// silentSummaryHub announces nothing.
type silentSummaryHub struct{}

func (silentSummaryHub) BroadcastSummaryReady(string, string, string, string, string) {}

func (silentSummaryHub) BroadcastSummaryFailed(string, string, string, string, string) {}

// defaultLog is what slog's default logger (and with it the log package)
// wrote while a test ran.
type defaultLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *defaultLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *defaultLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// has reports whether one line holds every part.
func (l *defaultLog) has(parts ...string) bool {
	for _, line := range strings.Split(l.String(), "\n") {
		all := true
		for _, part := range parts {
			all = all && strings.Contains(line, part)
		}
		if all {
			return true
		}
	}
	return false
}

// captureDefaultLog sends slog's default logger, and the log package's, to a
// buffer until the test ends. slog.SetDefault moves the log package's output
// and flags, and setting the previous logger back does not move them back, so
// both are restored. The test must not be parallel.
func captureDefaultLog(t *testing.T) *defaultLog {
	t.Helper()
	logs := &defaultLog{}
	previous, writer, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(writer)
		log.SetFlags(flags)
	})
	return logs
}

// TestTheSummaryRoutesAnswerTheirStart: POST /api/sessions/{id}/resummarize
// and /retry-summary start the summary before they answer (plan v5.1 D5). A
// start the store fails answers 500 with the start's error; a start the row
// refuses (a merged session) answers 404; with summaries off they answer 503.
// None of these calls a summarizer or changes the row. A summary that starts
// answers as today (202 and 200) and is stored, which is each route's
// control. At the parent commit the routes answer 202 and 200 before the
// start, whatever it does.
func TestTheSummaryRoutesAnswerTheirStart(t *testing.T) {
	// Not parallel: the unit's config store sets the environment (rtStart).
	routes := []struct {
		action, body string
		started      int
	}{
		{"resummarize", `{"preset":""}`, http.StatusAccepted},
		{"retry-summary", "", http.StatusOK},
	}
	cases := []struct {
		name   string
		setup  func(t *testing.T, store *storage.SQLiteStore, id string)
		off    bool
		status int    // 0: the summary starts
		text   string // what the answer's error must hold
	}{
		{name: "store-fault", setup: func(t *testing.T, store *storage.SQLiteStore, _ string) { failSummaryStarts(t, store) },
			status: http.StatusInternalServerError, text: startFailure},
		{name: "merged", setup: func(t *testing.T, store *storage.SQLiteStore, id string) {
			if _, err := store.DB().Exec(`UPDATE sessions SET status = ? WHERE id = ?`, storage.SessionMerged, id); err != nil {
				t.Fatal(err)
			}
		}, status: http.StatusNotFound},
		{name: "summaries-off", off: true, status: http.StatusServiceUnavailable},
		{name: "control-started"},
	}
	for _, route := range routes {
		for _, c := range cases {
			t.Run(route.action+"/"+c.name, func(t *testing.T) {
				dir := t.TempDir()
				dbPath := filepath.Join(dir, "routes.db")
				store, id, _ := summaryStartFixtureAt(t, dbPath)
				if c.setup != nil {
					c.setup(t, store, id)
				}
				before := summaryRow(t, store, id)
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				var calls atomic.Int32
				var sum rtSummarizer
				if !c.off {
					sum = func(context.Context, string, string) (string, error) {
						calls.Add(1)
						return "new title", nil
					}
				}
				u := rtStart(t, dbPath, dir, &rtOptions{sum: sum})
				code, body := u.request(http.MethodPost, rtPath(id, route.action), route.body)
				if c.status == 0 {
					// Today's handler starts its work after it answers: wait for the
					// stored summary, or the stop below could come first.
					within(10*time.Second, func() bool { return u.state(id).SummaryStatus == storage.SummaryCompleted })
				}
				u.stop() // the summary's work ends with the unit's background work
				reopened, err := storage.NewSQLiteStore(dbPath)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = reopened.Close() })
				after := summaryRow(t, reopened, id)
				t.Logf("POST %s = %d %s; row %q -> %q; summarizer calls %d", route.action, code, strings.TrimSpace(body), before, after, calls.Load())
				if c.status == 0 {
					if code != route.started || calls.Load() == 0 || after == before {
						t.Fatalf("control: a summary that starts answered %d (want %d), called the summarizer %d times and left the row %q -> %q; want a call and a stored summary",
							code, route.started, calls.Load(), before, after)
					}
					return
				}
				if code != c.status {
					t.Errorf("answered %d; want %d", code, c.status)
				}
				var answer struct {
					Error string `json:"error"`
				}
				if err := json.Unmarshal([]byte(body), &answer); err != nil || answer.Error == "" {
					t.Errorf("the answer %q holds no error text (%v)", body, err)
				} else if c.text != "" && !strings.Contains(answer.Error, c.text) {
					t.Errorf("the answer's error %q does not hold the start's error %q", answer.Error, c.text)
				}
				if calls.Load() != 0 {
					t.Errorf("the summarizer was called %d times", calls.Load())
				}
				if after != before {
					t.Errorf("the row changed: %q -> %q", before, after)
				}
			})
		}
	}
}
