package voice

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

var errTextUpdate = errors.New("injected transcript update failure")

// gatedSQLiteRecorder is a SQLite recorder that holds the inserts of rows of
// insertKind until insertRelease closes, recording each one's error, and fails
// the first textFailures transcript updates, each held until textRelease
// closes.
type gatedSQLiteRecorder struct {
	*storage.SQLiteStore

	mu            sync.Mutex
	insertKind    string
	insertEntered chan struct{}
	insertRelease chan struct{}
	insertErrors  []error
	textFailures  int
	textCalls     int
	textEntered   chan struct{}
	textRelease   chan struct{}
}

func closeOnce(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}

//nolint:gocritic // hugeParam: voice.Recorder passes the item by value
func (s *gatedSQLiteRecorder) AddVoiceItem(row storage.VoiceItem) (int64, bool, error) {
	if row.Kind != s.insertKind || s.insertRelease == nil {
		return s.SQLiteStore.AddVoiceItem(row)
	}
	s.mu.Lock()
	closeOnce(s.insertEntered)
	s.mu.Unlock()
	<-s.insertRelease
	id, added, err := s.SQLiteStore.AddVoiceItem(row)
	s.mu.Lock()
	s.insertErrors = append(s.insertErrors, err)
	s.mu.Unlock()
	return id, added, err
}

func (s *gatedSQLiteRecorder) SetVoiceItemText(id int64, text string) error {
	s.mu.Lock()
	s.textCalls++
	fail := s.textCalls <= s.textFailures
	if s.textEntered != nil {
		closeOnce(s.textEntered)
	}
	release := s.textRelease
	s.mu.Unlock()
	if release != nil {
		<-release
	}
	if fail {
		return errTextUpdate
	}
	return s.SQLiteStore.SetVoiceItemText(id, text)
}

// newSQLiteSettledRig is a loop rig on rec over a real SQLite store with
// session sess-1, whose timing hook sends each delivery_settled line with the
// record read inside the hook.
func newSQLiteSettledRig(t *testing.T, rec *gatedSQLiteRecorder) (*loopRig, <-chan settledLine) {
	t.Helper()
	db, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.CreateSession("sess-1", loopBase.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	rec.SQLiteStore = db
	lines := make(chan settledLine, 8)
	r := newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) {
		cfg.Recorder = rec
		timing := cfg.Timing
		cfg.Timing = func(event, session string, at monoclock.Stamp, kv ...any) {
			timing(event, session, at, kv...)
			if event != "delivery_settled" {
				return
			}
			line := settledLine{sessionID: session, at: at.Mono}
			for i := 0; i+1 < len(kv); i += 2 {
				switch kv[i] {
				case "exchanges":
					line.exchanges = fmt.Sprint(kv[i+1])
				case "complete":
					line.complete = kv[i+1]
				}
			}
			line.rows, _ = db.VoiceItems(session)
			lines <- line
		}
	})
	r.voice.lingers = true
	return r, lines
}

// storeErasures is the spans line deletes erased sess-1's words in, as db
// keeps them: what a line delete's notice carries.
func storeErasures(t *testing.T, db *storage.SQLiteStore) []storage.ErasedSpan {
	t.Helper()
	spans, err := db.VoiceErasures("sess-1")
	if err != nil || len(spans) == 0 {
		t.Fatalf("control: the store's erased spans are %+v (%v), want the delete's", spans, err)
	}
	return spans
}

// eraseHeardIn erases sess-1's words heard from from to to, as a segment
// deletion's transaction does (storage.eraseQuestionsHeardIn): it records the
// erased span and deletes the heard and said rows in it, so a later insert in
// the span is refused with storage.ErrVoiceItemErased.
func eraseHeardIn(t *testing.T, db *storage.SQLiteStore, from, to time.Time) {
	t.Helper()
	const layout = "2006-01-02T15:04:05.000000000Z07:00"
	lower, upper := from.Add(-time.Second).UTC().Format(layout), to.Add(time.Second).UTC().Format(layout)
	tx, err := db.DB().Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO voice_question_erasures(session_id, heard_from, heard_to) VALUES(?, ?, ?)`, "sess-1", lower, upper); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if _, err := tx.Exec(`DELETE FROM voice_record WHERE session_id = ? AND kind IN ('heard', 'said') AND heard_from <= ? AND heard_to >= ?`, "sess-1", upper, lower); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// TestAnErasedDeliveryInsertIsNotLost fails unless a said or heard row whose
// insert a segment erasure refuses leaves delivery_settled complete (Sol's
// ninth review of #274): the erasure removed the words on purpose, so the row
// is gone, not lost. The insert is held while the reader ends and the line is
// queued, the span is erased, then the insert runs. Control: with no erasure
// both rows are stored and the line says complete.
func TestAnErasedDeliveryInsertIsNotLost(t *testing.T) {
	for _, kind := range []string{"said", "heard"} {
		for _, erased := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/erased=%v", kind, erased), func(t *testing.T) {
				rec := &gatedSQLiteRecorder{insertKind: kind, insertEntered: make(chan struct{}), insertRelease: make(chan struct{})}
				release := sync.OnceFunc(func() { close(rec.insertRelease) })
				t.Cleanup(release)
				r, lines := newSQLiteSettledRig(t, rec)
				c := r.wake("please answer")
				t.Cleanup(c.endEvents)
				c.setPending(1)
				r.l.mu.Lock()
				tk, from, to := r.l.ex.talk, r.l.ex.heardFrom, r.l.ex.heardTo
				r.l.mu.Unlock()
				if !c.send(TalkEvent{Kind: Said, Speech: 41, Fragment: "answer", Text: "Answer words."}) ||
					!c.send(TalkEvent{Kind: Delivered, Speech: 41, Fragments: []string{"answer"}, Outcome: OutcomeConfirmed}) {
					t.Fatal("control: the reader did not take the answer")
				}
				c.endEvents()
				waitClosed(t, "the talk's event reader", tk.eventsDone)
				waitClosed(t, "the "+kind+" row's insert", rec.insertEntered)
				if erased {
					eraseHeardIn(t, rec.SQLiteStore, from, to)
					r.l.SegmentsDeleted("sess-1", storeErasures(t, rec.SQLiteStore))
				}
				select {
				case line := <-lines:
					t.Fatalf("delivery_settled came before the %s row's insert: %+v", kind, line)
				case <-time.After(50 * time.Millisecond):
				}
				release()
				line := nextSettled(t, lines)
				rec.mu.Lock()
				errs := slices.Clone(rec.insertErrors)
				rec.mu.Unlock()
				if len(errs) == 0 {
					t.Fatal("control: no insert of the row was made")
				}
				for _, err := range errs {
					if erased != errors.Is(err, storage.ErrVoiceItemErased) {
						t.Fatalf("control: insert error %v with erased=%v", err, erased)
					}
				}
				switch {
				case erased && len(line.rows) != 0:
					t.Fatalf("erased rows were written: %+v", line.rows)
				case !erased && len(line.rows) != 2:
					t.Fatalf("control: rows at delivery_settled = %+v, want the said and heard rows", line.rows)
				}
				if line.complete != true {
					t.Fatalf("delivery_settled complete = %v after %d inserts refused by erasure=%v, want true", line.complete, len(errs), erased)
				}
			})
		}
	}
}

// TestAFailedTranscriptUpdateIsRetried fails unless a said row's transcript
// update that fails is tried once more before it counts as a lost delivery
// write (Sol's ninth review of #274): one failure is retried and the line
// says complete; two say incomplete. Control: with no failure the line says
// complete after one update.
func TestAFailedTranscriptUpdateIsRetried(t *testing.T) {
	for _, failures := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("failures=%d", failures), func(t *testing.T) {
			rec := &gatedSQLiteRecorder{textFailures: failures, textEntered: make(chan struct{}), textRelease: make(chan struct{})}
			release := sync.OnceFunc(func() { close(rec.textRelease) })
			t.Cleanup(release)
			r, lines := newSQLiteSettledRig(t, rec)
			c := r.wake("please answer")
			t.Cleanup(c.endEvents)
			c.setPending(1)
			r.l.mu.Lock()
			tk := r.l.ex.talk
			r.l.mu.Unlock()
			if !c.send(TalkEvent{Kind: Said, Speech: 11, Fragment: "answer", Text: "The answer."}) ||
				!c.send(TalkEvent{Kind: SpeechEnded, Speech: 11}) {
				t.Fatal("control: the reader did not take the answer")
			}
			r.quietPastWork()
			drainRecord(t, r)
			rows, err := rec.VoiceItems("sess-1")
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(rows, func(row storage.VoiceItem) bool {
				return row.Kind == "said" && row.Status == storage.VoiceDeliveryPending
			}) {
				t.Fatalf("control: no pending said row: %+v", rows)
			}
			// A late fragment of the pending run: its row's transcript update.
			if !c.send(TalkEvent{Kind: Said, Speech: 11, Fragment: "suffix", Text: " The suffix."}) {
				t.Fatal("control: the reader did not take the suffix")
			}
			r.clock.Advance(loopSaidSettle)
			waitClosed(t, "the transcript update", rec.textEntered)
			c.endEvents()
			waitClosed(t, "the talk's event reader", tk.eventsDone)
			release()
			line := nextSettled(t, lines)
			rec.mu.Lock()
			calls := rec.textCalls
			rec.mu.Unlock()
			if want := min(failures+1, 2); calls != want {
				t.Errorf("transcript updates = %d, want %d", calls, want)
			}
			if line.complete != (failures < 2) {
				t.Errorf("delivery_settled complete = %v after %d failed transcript updates, want %v", line.complete, failures, failures < 2)
			}
		})
	}
}
