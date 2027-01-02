package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/gdrive"
	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// TestAKeptRecordingIsOwedARefinementOnlyWhenTheUnitRefines fails if the
// pass that gives a session which ended with no recording the one saved from
// its raw recording marks that session's refinement owed on a unit that
// refines no recording, or leaves it unmarked on one that does. The write
// turns the refinement from no_audio, which the page offers a Retry for, to
// pending, which it does not, and the pass starts the refinement only after
// that write commits (keptRecordings.refine): a stop in between leaves it
// pending, not running and not marked, which no start runs. The write marks
// it in its own statement (storage.OwesRefinement) where this unit refines a
// recording at all (keptRecordings.owed, session.Manager.RefinesRecordings);
// where it refines none nothing is owed, as for every refinement of such a
// unit. The pass gives the session a recording a session end saved and no
// session names, which needs no encoder here. It breaks if the pass stops
// reading the refiner, or marks without it.
func TestAKeptRecordingIsOwedARefinementOnlyWhenTheUnitRefines(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name   string
		marked bool
	}{
		{name: "the unit refines recordings", marked: true},
		{name: "no batch transcription"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openKeptStore(t)
			audioDir := t.TempDir()
			const id = "20261106140930"
			started := time.Date(2026, 11, 6, 14, 9, 30, 0, time.UTC)
			if err := store.CreateSession(id, started); err != nil {
				t.Fatal(err)
			}
			// The stop between the end's save and the row that names it:
			// the saved recording is on disk, named by no session, and the
			// next start ends the session with none.
			if err := os.WriteFile(filepath.Join(audioDir, id+".mp3"), []byte("recorded audio"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := store.RecoverStaleSessions(audioDir, ""); err != nil {
				t.Fatal(err)
			}
			var refiner keptRecordingRefiner
			if tc.marked {
				refiner = refinerFunc(func(context.Context, string, string, time.Time) {})
			} else {
				refiner = unrefiningUnit{}
			}

			newKeptRecordings(store, audio.NewRecorder(audioDir), audioDir, nil, refiner).run(context.Background())

			sess, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			if sess.AudioPath == "" {
				t.Fatalf("control: the session names no recording; the pass gives it the recording no session names")
			}
			var resume string
			if err := store.DB().QueryRow(`SELECT refinement_resume FROM sessions WHERE id = ?`, id).Scan(&resume); err != nil {
				t.Fatalf("read refinement_resume: %v", err)
			}
			want := ""
			if tc.marked {
				want = "seal_wait"
			}
			if resume != want {
				t.Errorf("after the recording kept for session %s the row has refinement_resume %q; want %q", id, resume, want)
			}
		})
	}
}

// TestARawRecordingSavedForASessionIsOwedARefinementOnlyWhenTheUnitRefines
// is TestAKeptRecordingIsOwedARefinementOnlyWhenTheUnitRefines for the pass's
// other write: the session kept only its raw recording, which the pass saves
// and makes the session's recording (keptRecordings.save). That write leaves
// the refinement pending as the other does, and the pass refines only after
// it commits, so it must mark the refinement owed where this unit refines a
// recording, and only there. The recorder saves the raw recording as MP3, or
// as WAV where no MP3 encoder runs, so it needs no ffmpeg. It breaks if the
// save stops passing the option, or marks without the refiner.
func TestARawRecordingSavedForASessionIsOwedARefinementOnlyWhenTheUnitRefines(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name   string
		marked bool
	}{
		{name: "the unit refines recordings", marked: true},
		{name: "no batch transcription"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openKeptStore(t)
			audioDir := t.TempDir()
			const id = "20261106140930"
			keptSession(t, store, audioDir, id, 1)
			var refiner keptRecordingRefiner
			if tc.marked {
				refiner = refinerFunc(func(context.Context, string, string, time.Time) {})
			} else {
				refiner = unrefiningUnit{}
			}

			newKeptRecordings(store, audio.NewRecorder(audioDir), audioDir, nil, refiner).run(context.Background())

			sess, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			if saved := []string{filepath.Join(audioDir, id+".mp3"), filepath.Join(audioDir, id+".wav")}; !slices.Contains(saved, sess.AudioPath) {
				t.Fatalf("control: the session names recording %q, want one of %q, saved from its raw recording", sess.AudioPath, saved)
			}
			var resume string
			if err := store.DB().QueryRow(`SELECT refinement_resume FROM sessions WHERE id = ?`, id).Scan(&resume); err != nil {
				t.Fatalf("read refinement_resume: %v", err)
			}
			want := ""
			if tc.marked {
				want = "seal_wait"
			}
			if resume != want {
				t.Errorf("after the raw recording kept for session %s was saved, the row has refinement_resume %q; want %q", id, resume, want)
			}
		})
	}
}

// unrefiningUnit is a unit that refines no recording: a unit with no batch
// transcriber (keptRecordingRefiner).
type unrefiningUnit struct{}

func (unrefiningUnit) RefinesRecordings() bool { return false }

func (unrefiningUnit) RefineSession(context.Context, string, string, time.Time) error { return nil }

// TestARestoredDriveSessionImportsNoRefinementToRun fails if the session a
// Drive restore imports (storage.SQLiteStore.ImportSession, the app's only
// caller) could be left with a refinement that is pending, not running and
// not marked for the next start. That write takes the refinement status it
// is given and writes no mark of an owed refinement, so it is the one write
// of the store that could leave that state; this is why the app's own
// restore cannot. It imports no_audio, which keeps its own Retry, and names
// no recording, with or without the audio a restore found on Drive.
func TestARestoredDriveSessionImportsNoRefinementToRun(t *testing.T) {
	started := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	ended := started.Add(time.Minute)
	for _, hasAudio := range []bool{false, true} {
		rs := gdrive.RestoredSession{
			ID:            "20261120090000",
			StartedAt:     started,
			EndedAt:       &ended,
			DriveFolderID: "folder-1",
			HasAudio:      hasAudio,
		}
		sess := restoredDriveSession(&rs, ended)
		if sess.RefinementStatus != storage.RefinementNoAudio || sess.AudioPath != "" {
			t.Errorf("the session restored from Drive with audio %t has refinement %q and names %q; want %q and no recording",
				hasAudio, sess.RefinementStatus, sess.AudioPath, storage.RefinementNoAudio)
		}
	}
}

// TestTheAppTellsTheMergeRouteWhetherThisUnitRefines fails if the app does
// not give the API the hook that says whether this unit refines a recording
// (wireStoreWork, server.ControlHooks.RefinesRecordings), or gives one that
// does not follow the unit's batch transcriber. The merge route reads it to
// say whether the merged session's refinement is owed to the next start
// (storage.OwesRefinement): with no hook the route owes none, so a merge on
// a unit that refines its recordings would leave that refinement for
// nothing to run if a stop came before the app claimed it. The server's own
// test builds its hooks and cannot see this wiring; this reads the app's.
func TestTheAppTellsTheMergeRouteWhetherThisUnitRefines(t *testing.T) {
	runParallel(t)
	store := openKeptStore(t)
	manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	hooks := &server.ControlHooks{}
	wireStoreWork(hooks, &storeWork{manager: manager, store: store, drive: &driveSync{}, deletion: &segmentDeleteRunner{}})

	if hooks.RefinesRecordings == nil {
		t.Fatal("the app does not tell the API whether this unit refines a recording: every merge would owe its refinement nothing, whatever the unit does")
	}
	if hooks.RefinesRecordings() {
		t.Errorf("control: with no batch transcriber the app says this unit refines its recordings")
	}
	manager.SetBatchTranscriber(batchFunc(func(context.Context, string) (transcribe.BatchResult, error) {
		return transcribe.BatchResult{}, nil
	}))
	if !hooks.RefinesRecordings() {
		t.Error("with a batch transcriber configured the app says this unit refines no recording: a merge would owe its refinement nothing")
	}
}

// TestTheAppTellsTheDeleteRunnerWhetherThisUnitRefines fails if the app's
// delete runner (newAppDeleteRunner) does not ask the session manager
// whether this unit refines a recording (session.Manager.RefinesRecordings),
// or asks something that does not follow the unit's batch transcriber. The
// restore a person's Retry makes reads it to say whether the refinement it
// leaves pending is owed to the next start (restoreRefinementRecording,
// storage.OwesRefinement). The runner cannot be built without the hook, but
// a hook that always says yes, or always no, builds as well; this reads the
// app's.
func TestTheAppTellsTheDeleteRunnerWhetherThisUnitRefines(t *testing.T) {
	runParallel(t)
	store := openKeptStore(t)
	cfgStore, _, err := config.NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	deletion, err := newAppDeleteRunner(store, cfgStore, manager, newRefusedCuts(store), newWarningsRegistry(), discardLogger)
	if err != nil {
		t.Fatal(err)
	}

	if deletion.refines() {
		t.Errorf("with no batch transcriber the delete runner says this unit refines its recordings: a Retry's restore would owe the next start a refinement it cannot run")
	}
	manager.SetBatchTranscriber(batchFunc(func(context.Context, string) (transcribe.BatchResult, error) {
		return transcribe.BatchResult{}, nil
	}))
	if !deletion.refines() {
		t.Errorf("with a batch transcriber configured the delete runner says this unit refines no recording: a Retry's restore would owe its refinement nothing")
	}
}

// TestTheAppsDeleteRunnerWarnsNoRetryFailureWhileAnotherAttemptTranscribes
// fails if a person's press of Retry refinement, made through the app's
// delete runner (newAppDeleteRunner) and the API, is accepted while another
// attempt has claimed the refinement and is transcribing (decision D2). The
// handler runs the press's start before it answers, and the store refuses a
// start while a refinement runs: the press is answered 409 with the text the
// page shows, takes no number, hands no work to run, and warns of nothing;
// the other attempt's outcome stands. The runner's starts are the session
// manager's only when its background is the manager: this reads the app's.
func TestTheAppsDeleteRunnerWarnsNoRetryFailureWhileAnotherAttemptTranscribes(t *testing.T) {
	runParallel(t)
	s := newRefinedSession(t, func(db *storage.SQLiteStore) session.Store { return db })
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	s.manager.SetBatchTranscriber(batchFunc(func(ctx context.Context, path string) (transcribe.BatchResult, error) {
		once.Do(func() { close(entered) })
		select {
		case <-release:
		case <-ctx.Done():
			return transcribe.BatchResult{}, ctx.Err()
		}
		return oneLineTranscriber(supersededLine).Transcribe(ctx, path)
	}))
	cfgStore, _, err := config.NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfgStore.Update(func(c *config.Config) { c.AudioDir, c.GDriveFolderID = s.dir, "" }); err != nil {
		t.Fatal(err)
	}
	warnings := newWarningsRegistry()
	runner, err := newAppDeleteRunner(s.db, cfgStore, s.manager, newRefusedCuts(s.db), warnings, discardLogger)
	if err != nil {
		t.Fatal(err)
	}
	other := make(chan error, 1)
	go func() { other <- s.manager.RefineSession(context.Background(), s.id, s.audio, s.started) }()
	waitSuperseded(t, entered, "the other attempt did not begin its transcription")
	before := marksOf(t, s.db, s.id)
	if before.Status != storage.RefinementRunning {
		t.Fatalf("control: while the other attempt transcribes the refinement is %q; want running", before.Status)
	}

	handed := 0
	handler, err := piHandler(fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("ok"), Mode: fs.ModePerm}}, server.NewHub(), s.db, &server.ControlHooks{
		StartRetryRefinement: runner.pressRetryRefinement,
		GoStoreWork:          func(func(context.Context)) { handed++ },
	}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/sessions/"+s.id+"/retry-refinement", nil))
	t.Logf("the press was answered %d %s", response.Code, response.Body.String())
	want := "Session " + s.id + "'s refinement is running. Retry refinement is offered again when it ends."
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), want) {
		t.Errorf("the press while another attempt transcribes was answered %d %s; want 409 with %q", response.Code, response.Body.String(), want)
	}
	if handed != 0 {
		t.Errorf("the refused press handed %d works to run; want none", handed)
	}
	if after := marksOf(t, s.db, s.id); after.Attempt != before.Attempt {
		t.Errorf("the refused press moved refinement_attempt from %d to %d; want it kept", before.Attempt, after.Attempt)
	}
	close(release)
	if err := <-other; err != nil {
		t.Fatalf("the other attempt: %v", err)
	}
	if status, transcript := s.refinement(t); status != storage.RefinementCompleted || transcript != supersededLine {
		t.Errorf("the other attempt left the refinement %q with %q; want it completed with %q", status, transcript, supersededLine)
	}
	if got := apiStatusWarnings(warnings, newRefusedCuts(s.db), func() string { return s.dir })(); len(got) != 0 {
		t.Errorf("after the refused press GET /api/status warns %q; want nothing", got)
	}
}

// refiningFinisher is a kept recordings refiner on a unit that refines its
// recordings, whose refinement returns err.
type refiningFinisher struct{ err error }

func (refiningFinisher) RefinesRecordings() bool { return true }
func (f refiningFinisher) RefineSession(context.Context, string, string, time.Time) error {
	return f.err
}

// TestASupersededRefinementOfAKeptRecordingLogsNoFailure fails if the kept
// recordings pass logs that the recording it saved for a session is not
// refined when its refinement gave way to a newer attempt at it
// (session.ErrRefinementSuperseded, wrapped): the newer attempt refines the
// session, and its outcome stands (keptRecordings.refine). The control: a
// refinement that failed otherwise is still logged as not refined.
func TestASupersededRefinementOfAKeptRecordingLogsNoFailure(t *testing.T) {
	keepDefaultLogger(t)
	logged := &cliOutput{}
	log.SetOutput(logged)
	slog.SetDefault(slog.New(slog.NewTextHandler(logged, nil)))
	started := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, id   string
		err        error
		superseded bool
	}{
		{name: "a newer attempt refines the session", id: "20261120080011", err: fmt.Errorf("refine session: %w", session.ErrRefinementSuperseded), superseded: true},
		{name: "another attempt's refinement runs", id: "20261120080013", err: fmt.Errorf("refine session: start its refinement: %w", storage.ErrRefinementRunning), superseded: true},
		{name: "control: the refinement failed", id: "20261120080012", err: errors.New("synthetic failure of the batch transcription")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			notRefined := "the recording saved for session " + tc.id + " is not refined"
			gaveWay := "gave way to a newer attempt"
			(&keptRecordings{finish: refiningFinisher{err: tc.err}}).refine(&storage.Session{ID: tc.id, StartedAt: started}, filepath.Join(t.TempDir(), tc.id+".mp3"), nil)
			// refine logs from its own goroutine: wait for either line.
			var lines string
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				lines = ""
				for _, line := range strings.Split(logged.String(), "\n") {
					if strings.Contains(line, tc.id) {
						lines += line + "\n"
					}
				}
				if strings.Contains(lines, notRefined) || strings.Contains(lines, gaveWay) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the pass logged nothing of session %s's refinement within 10 s", tc.id)
				}
			}
			if tc.superseded {
				if strings.Contains(lines, notRefined) || !strings.Contains(lines, gaveWay) {
					t.Errorf("for a refinement that gave way to a newer attempt the pass logged %q; want that a newer attempt refines the session, and no failure", lines)
				}
				return
			}
			if !strings.Contains(lines, notRefined) || strings.Contains(lines, gaveWay) {
				t.Errorf("control: for a refinement that failed the pass logged %q; want %q", lines, notRefined)
			}
		})
	}
}
