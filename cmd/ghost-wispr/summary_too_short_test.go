package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/llm"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/storage/storagetest"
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
	u.with(t, func(store *storage.SQLiteStore) { publishRefinement(t, store, id, text) })
}

// publishRefinement publishes on store a refinement of session id whose words
// are text's, as a batch refinement does: a start, its claim of the
// session's recording, and the publication under the claim. The publication
// starts the summary the refinement's commit makes, and so takes the
// summary from any summary that read the text before it; here no commit
// makes it, so it is put back to pending, owed, as a stop before the commit
// made it leaves it at the next start.
func publishRefinement(t *testing.T, store *storage.SQLiteStore, id, text string) {
	t.Helper()
	var words []storage.RefinedWord
	for i, word := range strings.Fields(text) {
		start := float64(i) / 2
		words = append(words, storage.RefinedWord{RecordingPath: id + ".mp3", RecordingSHA256: "sha-" + id, Ordinal: i, Text: word, Start: start, End: start + 0.4})
	}
	// A refinement reads the session's recording, and only a session with
	// one starts it: a session that ended with none names the recording the
	// words are of (id.mp3).
	if _, err := store.DB().Exec(`UPDATE sessions SET audio_path = ? WHERE id = ? AND audio_path = ''`, id+".mp3", id); err != nil {
		t.Fatal(err)
	}
	_, summary := storagetest.Refine(t, store, id, storage.RefinedTranscript(words), "nova-3", words, storage.BuildRefinedSegments(words))
	if released, err := store.ReleaseSummary(summary); err != nil || !released {
		t.Fatalf("put the refinement's summary of session %s back to pending: %t, %v", id, released, err)
	}
}

// refiningSummarizer is a unit's summarizer that runs between once each
// summary it makes returns: what happens after a summary read the text and
// before its writer stores the summary.
type refiningSummarizer struct {
	*summary.Summarizer
	between func()
}

func (r *refiningSummarizer) SummarizeReported(ctx context.Context, sessionID, transcript string) (string, string, string, string, string, error) {
	title, summaryText, preset, speakerNames, model, err := r.Summarizer.SummarizeReported(ctx, sessionID, transcript)
	r.between()
	return title, summaryText, preset, speakerNames, model, err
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

// recoveredAtStart is what the start's deletion recovery does after the
// backlog (main; segmentDeleteRunner.recoverAtStart): it makes the summary of
// each session a deletion left owing one (storage's deletionRecoveryOwns),
// with summarizer, through the session manager (SummarizeSession), on a unit
// that refines no recording. It returns the manager's announcements of those
// summaries and the sessions it published.
func (u *summaryUnit) recoveredAtStart(t *testing.T, summarizer *summary.Summarizer) (announced []summaryEvent, published []string) {
	t.Helper()
	hub := unitHub{&recordingBroadcaster{}}
	publisher := &unitPublisher{}
	u.with(t, func(store *storage.SQLiteStore) {
		manager := session.NewManager(store, nil, summarizer, hub, session.NewDetector(time.Hour), 0)
		manager.SetEventPublisher(publisher)
		deletionRunnerOf(t, store, manager, t.TempDir()).recoverAtStart(t.Context(), nil, newWarningsRegistry())
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := manager.StopBackground(ctx); err != nil {
			t.Fatalf("the session manager's background work did not stop: %v", err)
		}
	})
	return hub.events, publisher.published()
}

// unitHub is the session manager's hub in a unit: it keeps the summary
// announcements (recordingBroadcaster) and no other.
type unitHub struct{ *recordingBroadcaster }

func (unitHub) BroadcastLiveTranscript(string, transcribe.Segment)             {}
func (unitHub) BroadcastSessionStarted(string)                                 {}
func (unitHub) BroadcastSessionEnded(string, time.Duration)                    {}
func (unitHub) BroadcastLiveTranscriptInterim(string, int, string, float64)    {}
func (unitHub) BroadcastSessionComponentStatus(string, string, string, string) {}

// unitPublisher is the session manager's Envoy publisher in a unit: it keeps
// the sessions whose summary it sent.
type unitPublisher struct {
	mu  sync.Mutex
	ids []string
}

func (p *unitPublisher) PublishSessionStarted(context.Context, string) error { return nil }
func (p *unitPublisher) PublishSessionEnded(context.Context, string) error   { return nil }
func (p *unitPublisher) PublishSummaryReady(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ids = append(p.ids, id)
	return nil
}

func (p *unitPublisher) published() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.ids)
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
	statuses := summaryStatusesOf(announced, id)
	if strings.Join(statuses, ",") != storage.SummaryRunning+","+storage.SummaryCompleted || strings.Count(strings.Join(published, ","), id) != 1 {
		t.Fatalf("%s announced session %s's summary %v and published %v; want it made once: running, completed, one publish", what, id, statuses, published)
	}
}

// TestATooShortSummaryIsMadeOnceAndNotAgainAtTheNextStart fails if a session
// whose transcript has too few words to summarize, once a summarizer made its
// summary (its title alone), is summarized again by a later start. A session
// that ended while summaries were off is still summarized by the first start
// with them on, once.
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

// summaryStatusesOf is the statuses announced of session id's summary, in
// order.
func summaryStatusesOf(announced []summaryEvent, id string) []string {
	var statuses []string
	for _, event := range announced {
		if event.sessionID == id {
			statuses = append(statuses, event.status)
		}
	}
	return statuses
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
		// recovery is set when the start's deletion recovery makes the
		// summary the change owes (storage's deletionRecoveryOwns), and the
		// start's backlog leaves it.
		recovery bool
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
				// The deletion left "See you tomorrow.", too short to
				// summarize; a stop before its summary leaves that to the
				// next start's deletion recovery.
				return "d", ""
			},
			recovery: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			if tc.recovery {
				if statuses := summaryStatusesOf(announced, id); len(statuses) != 0 || slices.Contains(published, id) {
					t.Fatalf("the start's backlog after the change announced session %s's summary %v and published %v; want neither: the start's deletion recovery owns it", id, statuses, published)
				}
				// The manager announces the summary it made, not its start.
				announced, published = u.recoveredAtStart(t, summarizer)
				if statuses := summaryStatusesOf(announced, id); strings.Join(statuses, ",") != storage.SummaryCompleted || strings.Count(strings.Join(published, ","), id) != 1 {
					t.Fatalf("the start's deletion recovery after the change announced session %s's summary %v and published %v; want it made once: completed, one publish", id, statuses, published)
				}
			} else {
				madeOnce(t, "the start after the change", id, announced, published)
			}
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

// TestASummaryOfTextARefinementReplacedSinceItWasReadIsStillOwed fails if an
// empty summary, of a transcript too short to summarize or of no words, is
// taken for the summary of a refinement that gives the session enough words
// and was published after the summary read the text and before it was
// stored: the publication starts the refinement's own summary, so the empty
// one is refused, and the session must still be owed
// (GetSessionsForBackfill), and the next start must make the refined text's
// summary, once. Each path that
// reads the text and then stores an empty summary is raced so: the session's
// end, a start's backlog, a merged session's summary, Resummarize, and a
// summary batch job's empty transcripts. A refinement published once the
// summary was stored is the control: the summary is owed then too.
func TestASummaryOfTextARefinementReplacedSinceItWasReadIsStillOwed(t *testing.T) {
	runParallel(t)
	at := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	for _, path := range []struct {
		name string
		// ended adds the ended session whose summary summarize makes, and
		// returns its id.
		ended func(t *testing.T, u *summaryUnit) string
		// summarize makes session id's summary on store, empty, and runs
		// between after it read the text and before it stores the summary.
		summarize func(t *testing.T, store *storage.SQLiteStore, id string, between func())
	}{
		{
			name: "the session's end",
			ended: func(t *testing.T, u *summaryUnit) string {
				u.ended(t, "n", at, shortWords)
				return "n"
			},
			summarize: func(t *testing.T, store *storage.SQLiteStore, id string, between func()) {
				manager := stopTestManager(t, store)
				manager.SetSummarizer(&refiningSummarizer{Summarizer: summarizerOf(&countingModel{}), between: between})
				sess, err := store.GetSession(id)
				if err != nil {
					t.Fatal(err)
				}
				if err := manager.SummarizeSession(t.Context(), id, sess.StartedAt); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "a start's backlog",
			ended: func(t *testing.T, u *summaryUnit) string {
				u.ended(t, "s", at, shortWords)
				return "s"
			},
			summarize: func(t *testing.T, store *storage.SQLiteStore, id string, between func()) {
				summarizer := &refiningSummarizer{Summarizer: summarizerOf(&countingModel{}), between: between}
				summarizeBackfillSession(t.Context(), store, summarizer, &recordingBroadcaster{}, func(string) {}, id)
			},
		},
		{
			name: "a merged session",
			ended: func(t *testing.T, u *summaryUnit) string {
				u.ended(t, "a", at, shortWords)
				u.ended(t, "b", at.Add(time.Hour), shortWords)
				u.with(t, func(store *storage.SQLiteStore) {
					if err := store.MergeSessions("m", []string{"a", "b"}, at, at.Add(2*time.Hour)); err != nil {
						t.Fatal(err)
					}
				})
				return "m"
			},
			summarize: func(t *testing.T, store *storage.SQLiteStore, id string, between func()) {
				summarizer := &refiningSummarizer{Summarizer: summarizerOf(&countingModel{}), between: between}
				summarizeMergedSession(t.Context(), store, summarizer, &recordingBroadcaster{}, func(string) {}, id)
			},
		},
		{
			name: "Resummarize",
			ended: func(t *testing.T, u *summaryUnit) string {
				u.ended(t, "r", at, shortWords)
				return "r"
			},
			summarize: func(t *testing.T, store *storage.SQLiteStore, id string, between func()) {
				summarizer := &refiningSummarizer{Summarizer: summarizerOf(&countingModel{}), between: between}
				// A refinement published while it ran took the summary: its
				// write is refused (ErrSuperseded).
				if err := resummarize(t.Context(), store, summarizer, &recordingBroadcaster{}, func(string) {}, id, ""); err != nil && !errors.Is(err, storage.ErrSuperseded) {
					t.Fatal(err)
				}
			},
		},
		{
			name: "a summary batch job's empty transcript",
			ended: func(t *testing.T, u *summaryUnit) string {
				u.with(t, func(store *storage.SQLiteStore) {
					if err := store.CreateSession("e", at); err != nil {
						t.Fatal(err)
					}
					if err := store.EndSession("e", at.Add(time.Minute), "", ""); err != nil {
						t.Fatal(err)
					}
				})
				return "e"
			},
			summarize: func(t *testing.T, store *storage.SQLiteStore, id string, between func()) {
				batch, err := startBatchSummaries(store, []string{id})
				if err != nil || len(batch.sessions) != 0 || len(batch.empty) != 1 {
					t.Fatalf("batch input: %+v, %v; want one empty transcript", batch, err)
				}
				between()
				completeEmptySummaries(store, nil, nil, batch.empty)
			},
		},
	} {
		for _, refined := range []struct {
			name   string
			during bool
		}{
			{"refined while the summary was made", true},
			{"refined once it was stored, the control", false},
		} {
			t.Run(path.name+", "+refined.name, func(t *testing.T) {
				u := newSummaryUnit(t)
				id := path.ended(t, u)
				u.with(t, func(store *storage.SQLiteStore) {
					refine := func() { publishRefinement(t, store, id, enoughWords) }
					between := func() {}
					if refined.during {
						between = refine
					}
					path.summarize(t, store, id, between)
					if !refined.during {
						refine()
					}
					sess, err := store.GetSession(id)
					if err != nil {
						t.Fatal(err)
					}
					if sess.SummaryStatus != storage.SummaryPending || sess.Summary != "" {
						t.Fatalf("the summary after the refinement: %q (%s); want no text, pending: the refinement's summary is owed", sess.Summary, sess.SummaryStatus)
					}
					if owed, err := store.GetSessionsForBackfill(); err != nil || !slices.Equal(owed, []string{id}) {
						t.Fatalf("the backlog after the refinement = %v, %v; want [%s]: the empty summary is of the text before it", owed, err, id)
					}
				})

				model := &countingModel{}
				summarizer := summarizerOf(model)
				announced, published := u.started(t, summarizer)
				madeOnce(t, "the next start", id, announced, published)
				if sess := u.session(t, id); sess.SummaryStatus != storage.SummaryCompleted || sess.Summary != modelSummary {
					t.Fatalf("session %s's summary after the next start: %q (%s); want %q, completed", id, sess.Summary, sess.SummaryStatus, modelSummary)
				}
				if got := model.summariesAsked(); got != 1 {
					t.Fatalf("the model was asked %d summaries; want 1", got)
				}
				u.startsTakeNothing(t, summarizer, id)
			})
		}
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
