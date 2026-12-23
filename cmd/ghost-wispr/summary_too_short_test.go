package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/llm"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/summary"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// Transcripts of invented office talk. A summary needs 20 words
// (summarization.min_summary_words, by default): shortWords has fewer, and so
// has each half of enoughWords, which has enough.
const (
	shortWords  = "Okay, thanks everyone."
	firstHalf   = "Right, the printer on the second floor is jammed again this morning."
	secondHalf  = "Facilities will send someone after lunch, so print in the lobby until then."
	enoughWords = firstHalf + " " + secondHalf
)

// modelSummary is the summary countingModel answers.
const modelSummary = "Facilities fix the jammed printer after lunch."

// countingModel is a summarization model that answers every summary with
// modelSummary, or with fail while it is set, and counts the summaries asked
// of it.
type countingModel struct {
	mu    sync.Mutex
	asked int
	fail  error
}

func (m *countingModel) Complete(context.Context, []llm.Message) (string, error) {
	return "", errors.New("countingModel answers structured summaries only")
}

func (m *countingModel) CompleteJSON(context.Context, []llm.Message, map[string]any) (json.RawMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.asked++
	if m.fail != nil {
		return nil, m.fail
	}
	return json.RawMessage(`{"title":"Printer jam","summary":"` + modelSummary + `","speakers":[]}`), nil
}

func (m *countingModel) summariesAsked() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.asked
}

func (m *countingModel) failWith(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fail = err
}

// summarizerOf is the unit's summarizer with one preset, so no model picks
// one, and model as its model.
func summarizerOf(model *countingModel) *summary.Summarizer {
	presets := map[string]config.Preset{"default": {Description: "general", UserTemplate: "{{transcript}}"}}
	return summary.New(config.Summarization{Model: "gemini/gemini-4-carbon", Presets: presets}, func(string, string) (llm.Client, error) { return model, nil })
}

// summaryUnit is a unit's database, which each step opens and closes again,
// as each run of the app does.
type summaryUnit struct{ path string }

func newSummaryUnit(t *testing.T) *summaryUnit {
	return &summaryUnit{path: filepath.Join(t.TempDir(), "ghost-wispr.db")}
}

// with runs step on the unit's database, open for the step alone.
func (u *summaryUnit) with(t *testing.T, step func(store *storage.SQLiteStore)) {
	t.Helper()
	store, err := storage.NewSQLiteStore(u.path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("close the database: %v", err)
		}
	}()
	step(store)
}

// session reads session id.
func (u *summaryUnit) session(t *testing.T, id string) storage.Session {
	t.Helper()
	var sess storage.Session
	u.with(t, func(store *storage.SQLiteStore) {
		var err error
		if sess, err = store.GetSession(id); err != nil {
			t.Fatal(err)
		}
	})
	return sess
}

// ended adds an ended session id, started at at, whose live transcript is
// text.
func (u *summaryUnit) ended(t *testing.T, id string, at time.Time, text string) {
	t.Helper()
	u.with(t, func(store *storage.SQLiteStore) {
		if err := store.CreateSession(id, at); err != nil {
			t.Fatal(err)
		}
		if err := store.AppendSegment(id, transcribe.Segment{Text: text, StartTime: 0, EndTime: 3, Timestamp: at}); err != nil {
			t.Fatal(err)
		}
		if err := store.EndSession(id, at.Add(time.Minute), "", ""); err != nil {
			t.Fatal(err)
		}
	})
}

// summarizedAtItsEnd makes session id's summary as its end does
// (session.Manager.SummarizeSession), with summarizer, or with none while
// summaries are off.
func (u *summaryUnit) summarizedAtItsEnd(t *testing.T, id string, summarizer *summary.Summarizer) {
	t.Helper()
	u.with(t, func(store *storage.SQLiteStore) {
		manager := stopTestManager(t, store)
		if summarizer != nil {
			manager.SetSummarizer(summarizer)
		}
		sess, err := store.GetSession(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := manager.SummarizeSession(t.Context(), id, sess.StartedAt); err != nil {
			t.Fatal(err)
		}
	})
}

// refined publishes a refinement of session id whose words are text's, as a
// batch refinement does.
func (u *summaryUnit) refined(t *testing.T, id, text string) {
	t.Helper()
	var words []storage.RefinedWord
	for i, word := range strings.Fields(text) {
		start := float64(i) / 2
		words = append(words, storage.RefinedWord{RecordingPath: id + ".mp3", RecordingSHA256: "sha-" + id, Ordinal: i, Text: word, Start: start, End: start + 0.4})
	}
	u.with(t, func(store *storage.SQLiteStore) {
		generation, err := store.DeletionGeneration(id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.PublishRefinementAtGeneration(id, storage.RefinedTranscript(words), "nova-3", words, storage.BuildRefinedSegments(words), generation); err != nil {
			t.Fatal(err)
		}
	})
}

// started is what a start of the app does with the summaries it finds
// (main): a summary the last run left running is pending again, and the
// start's backlog makes each summary it takes, online, with summarizer. It
// returns the announcements of those summaries and the sessions it published.
func (u *summaryUnit) started(t *testing.T, summarizer unitSummarizer) (announced []summaryEvent, published []string) {
	t.Helper()
	hub := &recordingBroadcaster{}
	var mu sync.Mutex
	publish := func(id string) {
		mu.Lock()
		defer mu.Unlock()
		published = append(published, id)
	}
	u.with(t, func(store *storage.SQLiteStore) {
		if _, err := store.RecoverInterruptedSummaries(); err != nil {
			t.Fatal(err)
		}
		summaryBackfill{store: store, online: newOnlineSummaries(store, fixedSummarizerOf(summarizer), hub, publish)}.run(t.Context())
	})
	return hub.events, published
}

// startsTakeNothing fails unless each of two more starts leaves every
// session as it is: no summary made, announced or published again, and the
// summary version and Envoy delivery state of each of ids unchanged.
func (u *summaryUnit) startsTakeNothing(t *testing.T, summarizer unitSummarizer, ids ...string) {
	t.Helper()
	before := make(map[string]storage.Session, len(ids))
	for _, id := range ids {
		before[id] = u.session(t, id)
	}
	for start := 1; start <= 2; start++ {
		announced, published := u.started(t, summarizer)
		if len(announced) != 0 || len(published) != 0 {
			t.Fatalf("start %d after the summary was made announced %+v and published %v; want neither", start, announced, published)
		}
		for _, id := range ids {
			after := u.session(t, id)
			if after.SummaryVersion != before[id].SummaryVersion || after.EnvoyPublishStatus != before[id].EnvoyPublishStatus || after.SummaryStatus != before[id].SummaryStatus {
				t.Fatalf("start %d moved session %s's summary from version %d (%s, Envoy %s) to version %d (%s, Envoy %s); want it as it was",
					start, id, before[id].SummaryVersion, before[id].SummaryStatus, before[id].EnvoyPublishStatus,
					after.SummaryVersion, after.SummaryStatus, after.EnvoyPublishStatus)
			}
		}
	}
}

// madeOnce fails unless announced and published are one summary of session
// id made: announced running, then completed, and published once.
func madeOnce(t *testing.T, what, id string, announced []summaryEvent, published []string) {
	t.Helper()
	var statuses []string
	for _, event := range announced {
		if event.sessionID == id {
			statuses = append(statuses, event.status)
		}
	}
	if strings.Join(statuses, ",") != storage.SummaryRunning+","+storage.SummaryCompleted || strings.Count(strings.Join(published, ","), id) != 1 {
		t.Fatalf("%s announced session %s's summary %v and published %v; want it made once: running, completed, one publish", what, id, statuses, published)
	}
}

// TestATooShortSummaryIsMadeOnceAndNotAgainAtTheNextStart fails if a session
// whose transcript has too few words to summarize, once a summarizer made its
// summary (its title alone), is summarized again by a later start, as each
// start did for 20 sessions on the office unit until 2026-12-23: a new
// summary version and two summary_ready announcements every start, for a
// summary that did not change. A session that ended while summaries were off
// is still summarized by the first start with them on, once.
func TestATooShortSummaryIsMadeOnceAndNotAgainAtTheNextStart(t *testing.T) {
	runParallel(t)
	const id = "20261201090000"
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		make func(t *testing.T, u *summaryUnit, summarizer *summary.Summarizer)
	}{
		{"made at its end", func(t *testing.T, u *summaryUnit, summarizer *summary.Summarizer) {
			u.summarizedAtItsEnd(t, id, summarizer)
		}},
		{"made by a start's backlog", func(t *testing.T, u *summaryUnit, summarizer *summary.Summarizer) {
			announced, published := u.started(t, summarizer)
			madeOnce(t, "the first start", id, announced, published)
		}},
		{"ended while summaries were off, made by the first start with them on", func(t *testing.T, u *summaryUnit, summarizer *summary.Summarizer) {
			u.summarizedAtItsEnd(t, id, nil)
			if sess := u.session(t, id); sess.SummaryStatus != storage.SummaryCompleted || sess.Summary != "" {
				t.Fatalf("with summaries off, its end left the summary %q (%s); want it completed empty", sess.Summary, sess.SummaryStatus)
			}
			announced, published := u.started(t, summarizer)
			madeOnce(t, "the first start with summaries on", id, announced, published)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runParallel(t)
			u := newSummaryUnit(t)
			model := &countingModel{}
			summarizer := summarizerOf(model)
			u.ended(t, id, at, shortWords)
			tc.make(t, u, summarizer)
			if sess := u.session(t, id); sess.SummaryStatus != storage.SummaryCompleted || sess.Summary != "" || sess.Title == "" {
				t.Fatalf("the summary made: title %q, summary %q (%s); want a title, no text, completed", sess.Title, sess.Summary, sess.SummaryStatus)
			}
			u.startsTakeNothing(t, summarizer, id)
			if asked := model.summariesAsked(); asked != 0 {
				t.Fatalf("the model was asked %d summaries of a transcript too short to summarize; want none", asked)
			}
		})
	}
}

// TestATooShortSummaryIsMadeAgainOnceItsTranscriptChanges fails if a session
// whose summary a summarizer made from a transcript too short to summarize is
// not summarized again, once, after its transcript changes: a merge or a
// refinement that gives it enough words, or a deletion of some of its text.
func TestATooShortSummaryIsMadeAgainOnceItsTranscriptChanges(t *testing.T) {
	runParallel(t)
	at := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		// sessions are the ended sessions, by id, with their live
		// transcripts, which the first start summarizes.
		sessions map[string]string
		// change makes a transcript change after the first start, and
		// returns the session whose summary the change owes and the summary
		// text the next start makes of it.
		change func(t *testing.T, u *summaryUnit) (id, summaryText string)
	}{
		{
			name:     "merged with another into one with enough words",
			sessions: map[string]string{"a": firstHalf, "b": secondHalf},
			change: func(t *testing.T, u *summaryUnit) (string, string) {
				u.with(t, func(store *storage.SQLiteStore) {
					if err := store.MergeSessions("m", []string{"a", "b"}, at, at.Add(2*time.Hour)); err != nil {
						t.Fatal(err)
					}
				})
				return "m", modelSummary
			},
		},
		{
			name:     "refined into one with enough words",
			sessions: map[string]string{"r": shortWords},
			change: func(t *testing.T, u *summaryUnit) (string, string) {
				u.refined(t, "r", enoughWords)
				return "r", modelSummary
			},
		},
		{
			name:     "a sentence of it deleted",
			sessions: map[string]string{"d": "Okay, thanks. See you tomorrow."},
			change: func(t *testing.T, u *summaryUnit) (string, string) {
				u.refined(t, "d", "Okay, thanks. See you tomorrow.")
				// The refinement changed the transcript too: the start after
				// it makes the summary of the refined text, once.
				model := &countingModel{}
				announced, published := u.started(t, summarizerOf(model))
				madeOnce(t, "the start after the refinement", "d", announced, published)
				u.with(t, func(store *storage.SQLiteStore) {
					sess, err := store.GetSession("d")
					if err != nil {
						t.Fatal(err)
					}
					segments, err := store.GetSegments("d")
					if err != nil || len(segments) != 2 {
						t.Fatalf("the refined session's segments = %d, %v; want its two sentences", len(segments), err)
					}
					if err := store.DeleteRefinedSegmentText("d", segments[0].ID, sess.RefinedRevision); err != nil {
						t.Fatal(err)
					}
				})
				return "d", ""
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runParallel(t)
			u := newSummaryUnit(t)
			model := &countingModel{}
			summarizer := summarizerOf(model)
			i := 0
			for id, text := range tc.sessions {
				u.ended(t, id, at.Add(time.Duration(i)*time.Hour), text)
				i++
			}
			announced, published := u.started(t, summarizer)
			for id := range tc.sessions {
				madeOnce(t, "the first start", id, announced, published)
			}
			asked := model.summariesAsked()
			id, summaryText := tc.change(t, u)

			announced, published = u.started(t, summarizer)
			madeOnce(t, "the start after the change", id, announced, published)
			if sess := u.session(t, id); sess.SummaryStatus != storage.SummaryCompleted || sess.Summary != summaryText {
				t.Fatalf("session %s's summary after the change: %q (%s); want %q, completed", id, sess.Summary, sess.SummaryStatus, summaryText)
			}
			wantAsked := asked
			if summaryText != "" {
				wantAsked++
			}
			if got := model.summariesAsked(); got != wantAsked {
				t.Fatalf("the model was asked %d summaries in all; want %d", got, wantAsked)
			}
			u.startsTakeNothing(t, summarizer, id)
		})
	}
}

// TestASummaryThatFailedOrWasNeverMadeIsTakenAtEachStartUntilMade fails if a
// start's backlog leaves a session with enough words whose summary failed,
// was never made, or completed empty while summaries were off, or takes it
// again once its summary is made.
func TestASummaryThatFailedOrWasNeverMadeIsTakenAtEachStartUntilMade(t *testing.T) {
	runParallel(t)
	const id = "20261203090000"
	at := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		// before leaves the session's summary as the next start finds it,
		// and returns the summaries it asked of the model.
		before func(t *testing.T, u *summaryUnit, model *countingModel, summarizer *summary.Summarizer) int
	}{
		{"failed", func(t *testing.T, u *summaryUnit, model *countingModel, summarizer *summary.Summarizer) int {
			model.failWith(errors.New("403 forbidden: the key was revoked"))
			u.started(t, summarizer)
			if sess := u.session(t, id); sess.SummaryStatus != storage.SummaryFailed {
				t.Fatalf("the summary the model refused is %s; want failed", sess.SummaryStatus)
			}
			model.failWith(nil)
			return 1
		}},
		{"never made", func(*testing.T, *summaryUnit, *countingModel, *summary.Summarizer) int { return 0 }},
		{"completed empty while summaries were off", func(t *testing.T, u *summaryUnit, _ *countingModel, _ *summary.Summarizer) int {
			u.summarizedAtItsEnd(t, id, nil)
			return 0
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runParallel(t)
			u := newSummaryUnit(t)
			model := &countingModel{}
			summarizer := summarizerOf(model)
			u.ended(t, id, at, enoughWords)
			asked := tc.before(t, u, model, summarizer)

			announced, published := u.started(t, summarizer)
			madeOnce(t, "the next start", id, announced, published)
			if sess := u.session(t, id); sess.SummaryStatus != storage.SummaryCompleted || sess.Summary != modelSummary {
				t.Fatalf("the summary after the next start: %q (%s); want %q, completed", sess.Summary, sess.SummaryStatus, modelSummary)
			}
			if got := model.summariesAsked(); got != asked+1 {
				t.Fatalf("the model was asked %d summaries; want %d", got, asked+1)
			}
			u.startsTakeNothing(t, summarizer, id)
		})
	}
}
