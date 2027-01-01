package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

type pauseStoreFake struct {
	values map[string]string
	err    error
}

func (s *pauseStoreFake) GetAppState(key string) (string, bool, error) {
	if s.err != nil {
		return "", false, s.err
	}
	value, ok := s.values[key]
	return value, ok, nil
}

func (s *pauseStoreFake) SetAppState(key, value string) error {
	if s.err != nil {
		return s.err
	}
	if s.values == nil {
		s.values = make(map[string]string)
	}
	s.values[key] = value
	return nil
}

type pauseGateFake struct{ calls int }

func (g *pauseGateFake) Pause() { g.calls++ }

// resumeFunc is a resume gate (resumeGate) whose resume is f, run after the
// controls' write: no light check, no pause overtakes it, and its switch
// always reads paused, as a gate whose resume has not run yet.
type resumeFunc func() error

func (resumeFunc) prepareResume() (resumeTicket, error) { return resumeTicket{}, nil }

func (resumeFunc) prepareResumeIn(uint64) (resumeTicket, error) { return resumeTicket{}, nil }

func (resumeFunc) pauseRequested() {}

func (resumeFunc) IsPaused() bool { return true }

func (f resumeFunc) resumeWith(_ resumeTicket, persist func() error) error {
	if err := persist(); err != nil {
		return err
	}
	return f()
}

// TestRestorePausePausesWhenStored fails if a persisted pause, of either
// level, is not restored as a pause before capture begins, or restorePause
// does not say which state was saved: a saved listening must come back
// closed, and only the controls may move it to listening later.
func TestRestorePausePausesWhenStored(t *testing.T) {
	for _, tc := range []struct {
		name      string
		values    map[string]string
		wantSaved micState
		wantErr   bool
	}{
		{name: "today's pause", values: map[string]string{storage.AppStateCapturePaused: "1"}, wantSaved: micClosed},
		{name: "listening", values: map[string]string{storage.AppStateCapturePaused: "2"}, wantSaved: micListening},
		{name: "resumed", values: map[string]string{storage.AppStateCapturePaused: "0"}, wantSaved: micRecording},
		{name: "missing", values: map[string]string{}, wantSaved: micRecording},
		{name: "invalid", values: map[string]string{storage.AppStateCapturePaused: "invalid"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := &pauseGateFake{}
			saved, err := restorePause(&pauseStoreFake{values: tc.values}, gate)
			if (err != nil) != tc.wantErr {
				t.Fatalf("restore pause error = %v, want error=%t", err, tc.wantErr)
			}
			if err != nil {
				return
			}
			if saved != tc.wantSaved {
				t.Fatalf("restored saved state = %v, want %v", saved, tc.wantSaved)
			}
			if want := map[bool]int{true: 1, false: 0}[tc.wantSaved != micRecording]; gate.calls != want {
				t.Fatalf("Pause calls = %d, want %d", gate.calls, want)
			}
		})
	}
}

// TestPersistingControlsWritesBeforeReturning fails if a control reply can
// report success before its restart-safe state reaches the store.
func TestPersistingControlsWritesBeforeReturning(t *testing.T) {
	store := &pauseStoreFake{}
	var pauses, resumes int
	controls := newPersistentControls(store, func() { pauses++ }, resumeFunc(func() error {
		resumes++
		return nil
	}), nil)
	pause, resume := controls.Pause, controls.Resume

	if err := pause(); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if got := store.values[storage.AppStateCapturePaused]; got != "1" {
		t.Fatalf("stored state after pause = %q, want 1", got)
	}
	if pauses != 1 {
		t.Fatalf("pause calls = %d, want 1", pauses)
	}
	if err := resume(); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got := store.values[storage.AppStateCapturePaused]; got != "0" {
		t.Fatalf("stored state after resume = %q, want 0", got)
	}
	if resumes != 1 {
		t.Fatalf("resume calls = %d, want 1", resumes)
	}
}

// TestAStoreWriteFailureIsReported fails if a failed resume store write lets
// capture resume, or a failed pause write leaves capture running.
func TestAStoreWriteFailureIsReported(t *testing.T) {
	store := &pauseStoreFake{err: errors.New("disk full")}
	var pauses, resumes int
	controls := newPersistentControls(store, func() { pauses++ }, resumeFunc(func() error {
		resumes++
		return nil
	}), nil)
	pause, resume := controls.Pause, controls.Resume

	if err := pause(); err == nil {
		t.Fatal("pause succeeded after storage failure")
	}
	if pauses != 1 {
		t.Fatalf("pause calls = %d, want 1", pauses)
	}
	if err := resume(); err == nil {
		t.Fatal("resume succeeded after storage failure")
	}
	if resumes != 0 {
		t.Fatalf("resume calls = %d, want 0", resumes)
	}
}

// TestPauseHTTPPersists fails if the public pause route bypasses the durable
// controls that the physical button uses.
func TestPauseHTTPPersists(t *testing.T) {
	runParallel(t)
	store, err := storage.NewSQLiteStore(t.TempDir() + "/state.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	capture := newCaptureGate(nil, nil, nil)
	controls := newPersistentControls(store, capture.Pause, capture, nil)
	pause, resume := controls.Pause, controls.Resume
	handler, err := piHandler(
		fstest.MapFS{"index.html": {Data: []byte("ok")}},
		server.NewHub(),
		store,
		&server.ControlHooks{Pause: pause, Resume: resume, IsPaused: capture.IsPaused},
		"", nil,
	)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/pause", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("pause status = %d, want %d: %s", response.Code, http.StatusNoContent, response.Body.String())
	}
	value, ok, err := store.GetAppState(storage.AppStateCapturePaused)
	if err != nil || !ok || value != "1" {
		t.Fatalf("stored pause = (%q, %t, %v), want (1, true, nil)", value, ok, err)
	}
}

// TestStatusSaysWhetherAPauseWouldListen fails if /api/status's
// listener_ready is not what Pause decides by (canListen): false with no
// listener and with one not ready yet, true once it is ready. A pause before
// then closes the microphone, and nothing moves it to listening later.
func TestStatusSaysWhetherAPauseWouldListen(t *testing.T) {
	runParallel(t)
	store, err := storage.NewSQLiteStore(t.TempDir() + "/state.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	capture := newCaptureGate(nil, nil, nil)
	controls := newPersistentControls(store, capture.Pause, capture, nil)
	hooks := &server.ControlHooks{IsPaused: capture.IsPaused}
	hardware := &hardwareControl{light: &reconnectingLight{light: &pluggableLight{present: true}, warnings: newWarningsRegistry()}}
	wirePauseControls(hooks, controls, capture, hardware, newWarningsRegistry())
	handler, err := piHandler(fstest.MapFS{"index.html": {Data: []byte("ok")}}, server.NewHub(), store, hooks, "", nil)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	listenerReady := func() any {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/status", nil))
		var status map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil {
			t.Fatalf("decode status: %v (body=%s)", err, response.Body.String())
		}
		return status["listener_ready"]
	}
	if got := listenerReady(); got != false {
		t.Fatalf("no listener: listener_ready = %#v, want false", got)
	}
	var ready atomic.Bool
	controls.useListener(capture, func() {}, ready.Load, newCaptureDevice(capture.inClosedState))
	if got := listenerReady(); got != false {
		t.Fatalf("a listener not ready: listener_ready = %#v, want false", got)
	}
	ready.Store(true)
	if got := listenerReady(); got != true {
		t.Fatalf("a ready listener: listener_ready = %#v, want true", got)
	}
}

// TestRestoredPauseOpensNoMicrophone fails if a persisted pause starts audio
// capture before a person explicitly resumes it.
func TestRestoredPauseOpensNoMicrophone(t *testing.T) {
	capture := newCaptureGate(nil, nil, nil)
	saved, err := restorePause(&pauseStoreFake{values: map[string]string{storage.AppStateCapturePaused: "1"}}, capture)
	if err != nil || saved != micClosed {
		t.Fatalf("restore pause = (%v, %v), want (closed, nil)", saved, err)
	}
	mic := newScriptedMic()
	if err := startMicIfUnpaused(capture, mic.Start); err != nil {
		t.Fatalf("start while restored paused: %v", err)
	}
	mic.expectNoEvents(t)
	capture.Resume()
	if err := startMicIfUnpaused(capture, mic.Start); err != nil {
		t.Fatalf("start after resume: %v", err)
	}
	mic.expectEvents(t, "start")
}

// TestStartMicIfUnpausedConfirmsRedBeforeStarting fails if boot can start
// capture before the indicator has confirmed red.
func TestStartMicIfUnpausedConfirmsRedBeforeStarting(t *testing.T) {
	capture := newCaptureGate(nil, nil, nil)
	var calls []string
	capture.beforeMicStart = func() error {
		calls = append(calls, "confirm-red")
		return nil
	}
	capture.afterMicStart = func() { calls = append(calls, "finish-start") }
	if err := startMicIfUnpaused(capture, func() error {
		calls = append(calls, "start")
		return nil
	}); err != nil {
		t.Fatalf("start microphone: %v", err)
	}
	if got, want := calls, []string{"confirm-red", "start", "finish-start"}; !slices.Equal(got, want) {
		t.Fatalf("microphone startup calls = %v, want %v", got, want)
	}
}

// TestStartMicIfUnpausedRefusesAnUnconfirmedLight fails if boot starts capture
// after the red check reports an error.
func TestStartMicIfUnpausedRefusesAnUnconfirmedLight(t *testing.T) {
	capture := newCaptureGate(nil, nil, nil)
	capture.beforeMicStart = func() error { return errors.New("light stayed off") }
	started := false
	if err := startMicIfUnpaused(capture, func() error {
		started = true
		return nil
	}); err == nil {
		t.Fatal("microphone start succeeded without a confirmed red light")
	}
	if started {
		t.Fatal("microphone start ran without a confirmed red light")
	}
}

// TestFailedMicStartClosesTheDevice fails if a microphone start that fails,
// because the light could not be confirmed red or the device did not start,
// leaves the capture stream it opened open: the input device then stays held
// with nothing recording, until a later retry happens to close it. A start
// that succeeds, and one a pause skips, keep the device for the mic loop.
func TestFailedMicStartClosesTheDevice(t *testing.T) {
	for _, tc := range []struct {
		name      string
		lightErr  error
		startErr  error
		paused    bool
		wantErr   bool
		wantCalls []string
	}{
		{name: "light refused", lightErr: errors.New("light stayed off"), wantErr: true, wantCalls: []string{"close"}},
		{name: "start failed", startErr: errors.New("device busy"), wantErr: true, wantCalls: []string{"start", "close"}},
		{name: "started", wantCalls: []string{"start"}},
		{name: "paused", paused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := newCaptureGate(nil, nil, nil)
			if tc.paused {
				capture.Pause()
			}
			capture.beforeMicStart = func() error { return tc.lightErr }
			mic := newScriptedMic()
			if tc.startErr != nil {
				mic.startErrs = []error{tc.startErr}
			}
			withdrawn := false
			err := startOpenedMic(capture, mic, func() { withdrawn = true })
			if (err != nil) != tc.wantErr {
				t.Fatalf("start = %v, want an error: %t", err, tc.wantErr)
			}
			if withdrawn != tc.wantErr {
				t.Errorf("microphone withdrawn = %t, want %t", withdrawn, tc.wantErr)
			}
			var calls []string
			for len(mic.events) > 0 {
				calls = append(calls, <-mic.events)
			}
			if !slices.Equal(calls, tc.wantCalls) {
				t.Fatalf("device calls = %v, want %v", calls, tc.wantCalls)
			}
		})
	}
}

// TestAPauseDuringAStartsOpenCancelsTheStart fails if a pause and a resume
// that land while a start opens the device (audio.NewMic), before the start's
// own light check, make that check anything but a cancelled start: the switch
// is on but the gate is still closed until the pause settles, so the check
// refuses with errMicStartPaused, the device is closed and withdrawn, nothing
// starts, and the error the start returns is still errMicStartPaused once
// wrapped. startMicPipeline returns that error before it sets a "Microphone
// failed to start" warning or start-up status, and startMicrophone starts
// again at the next resume. (Review 5975477041 of #93, finding 1; the branch
// in startMicPipeline is in main's closure, which no test reaches.)
func TestAPauseDuringAStartsOpenCancelsTheStart(t *testing.T) {
	settle := make(chan struct{})
	t.Cleanup(sync.OnceFunc(func() { close(settle) }))
	capture := newCaptureGate(nil, settleWith(func() { <-settle }), nil)
	// As wireLightConsent wires it: the open's red confirmation consults the gate.
	capture.beforeMicOpenRed = func(allowed func() error) error { return allowed() }
	capture.Pause() // during audio.NewMic
	capture.Resume()
	if capture.IsPaused() || !capture.isClosed() {
		t.Fatalf("setup: paused %v closed %v, want the switch on and the gate closed", capture.IsPaused(), capture.isClosed())
	}
	mic := newScriptedMic()
	withdrawn := false
	err := startOpenedMic(capture, mic, func() { withdrawn = true })
	if !errors.Is(err, errMicStartPaused) {
		t.Fatalf("a start whose open a pause and a resume overlapped = %v, want errMicStartPaused", err)
	}
	if !withdrawn {
		t.Error("the device a cancelled start opened was not withdrawn")
	}
	mic.expectEvents(t, "close")
	if wrapped := fmt.Errorf("microphone start failed at %d Hz: %w", 16000, err); !errors.Is(wrapped, errMicStartPaused) {
		t.Fatalf("the start's error once wrapped = %v, want errMicStartPaused, which startMicrophone takes as a cancelled start", wrapped)
	}
}

// TestRefusedResumeHTTPReturns500 fails if the public resume route reports
// success after the pre-resume light confirmation refuses it.
func TestRefusedResumeHTTPReturns500(t *testing.T) {
	runParallel(t)
	store, err := storage.NewSQLiteStore(t.TempDir() + "/state.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	capture := newCaptureGate(nil, nil, nil)
	capture.Pause()
	capture.beforeResumeRequest = func() error { return errors.New("recording light stayed off") }
	controls := newPersistentControls(store, capture.Pause, capture, nil)
	handler, err := piHandler(
		fstest.MapFS{"index.html": {Data: []byte("ok")}},
		server.NewHub(),
		store,
		&server.ControlHooks{Resume: controls.Resume, IsPaused: capture.IsPaused},
		"", nil,
	)
	if err != nil {
		t.Fatalf("build handler: %v", err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/resume", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("refused resume status = %d, want %d: %s", response.Code, http.StatusInternalServerError, response.Body.String())
	}
	value, ok, err := store.GetAppState(storage.AppStateCapturePaused)
	if !capture.IsPaused() || err != nil || !ok || value != "1" {
		t.Fatalf("refused resume left paused=%t stored=(%q, %t, %v), want true and (1, true, nil)", capture.IsPaused(), value, ok, err)
	}
}

type blockingPauseStore struct {
	pauseStoreFake
	zeroStarted chan struct{}
	releaseZero chan struct{}
	once        sync.Once
}

func (s *blockingPauseStore) SetAppState(key, value string) error {
	if value == "0" {
		s.once.Do(func() { close(s.zeroStarted) })
		<-s.releaseZero
	}
	return s.pauseStoreFake.SetAppState(key, value)
}

// TestPersistentControlsSerializePauseAgainstResume fails if a shutdown pause
// can write state while a resume transaction is still in flight.
func TestPersistentControlsSerializePauseAgainstResume(t *testing.T) {
	store := &blockingPauseStore{
		zeroStarted: make(chan struct{}),
		releaseZero: make(chan struct{}),
	}
	controls := newPersistentControls(store, func() {}, resumeFunc(func() error { return nil }), nil)
	resumeDone := make(chan error, 1)
	go func() { resumeDone <- controls.Resume() }()
	select {
	case <-store.zeroStarted:
	case <-time.After(time.Second):
		t.Fatal("resume did not begin its durable write")
	}
	pauseDone := make(chan error, 1)
	go func() { pauseDone <- controls.Pause() }()
	select {
	case err := <-pauseDone:
		t.Fatalf("pause wrote during a resume transaction: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(store.releaseZero)
	if err := <-resumeDone; err != nil {
		t.Fatalf("resume: %v", err)
	}
	if err := <-pauseDone; err != nil {
		t.Fatalf("pause: %v", err)
	}
	if got := store.values[storage.AppStateCapturePaused]; got != "1" {
		t.Fatalf("final persisted state = %q, want 1", got)
	}
}

type refusedResumeWriteStore struct {
	pauseStoreFake
	writes int
}

func (s *refusedResumeWriteStore) SetAppState(key, value string) error {
	s.writes++
	if s.writes == 2 && value == "1" {
		return errors.New("disk full")
	}
	return s.pauseStoreFake.SetAppState(key, value)
}

// TestRefusedResumeWriteBackFailureIsReported fails if a refusal cannot restore
// the persisted pause yet callers cannot distinguish that restart risk.
func TestRefusedResumeWriteBackFailureIsReported(t *testing.T) {
	store := &refusedResumeWriteStore{}
	capture := newCaptureGate(nil, nil, nil)
	capture.Pause()
	capture.beforeResumeRequest = func() error { return errors.New("recording light stayed off") }
	var statuses []bool
	controls := newPersistentControls(
		store,
		capture.Pause,
		capture,
		func(paused bool) { statuses = append(statuses, paused) },
	)
	err := controls.Resume()
	if !errors.Is(err, errRefusedResumeNotPersisted) {
		t.Fatalf("resume error = %v, want errRefusedResumeNotPersisted", err)
	}
	if !capture.IsPaused() || store.values[storage.AppStateCapturePaused] != "0" {
		t.Fatalf("failed write-back left paused=%t stored=%q, want true and 0", capture.IsPaused(), store.values[storage.AppStateCapturePaused])
	}
	if got, want := statuses, []bool{true}; !slices.Equal(got, want) {
		t.Fatalf("status broadcasts = %v, want %v", got, want)
	}
}

// TestPersistentControlsAnnounceHTTPAndPowerTransitions fails if either public
// pause surface bypasses the controls' serialized status callback.
func TestPersistentControlsAnnounceHTTPAndPowerTransitions(t *testing.T) {
	t.Run("HTTP", func(t *testing.T) {
		store := &pauseStoreFake{}
		capture := newCaptureGate(nil, nil, nil)
		var statuses []bool
		controls := newPersistentControls(
			store,
			capture.Pause,
			capture,
			func(paused bool) { statuses = append(statuses, paused) },
		)
		handler, err := piHandler(
			fstest.MapFS{"index.html": {Data: []byte("ok")}},
			server.NewHub(),
			&storage.SQLiteStore{},
			&server.ControlHooks{Pause: controls.Pause, Resume: controls.Resume},
			"", nil,
		)
		if err != nil {
			t.Fatalf("build handler: %v", err)
		}
		for _, path := range []string{"/api/pause", "/api/resume"} {
			request := httptest.NewRequest(http.MethodPost, path, nil)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusNoContent {
				t.Fatalf("%s status = %d, want 204", path, response.Code)
			}
		}
		if got, want := statuses, []bool{true, false}; !slices.Equal(got, want) {
			t.Fatalf("HTTP status broadcasts = %v, want %v", got, want)
		}
	})

	t.Run("power button", func(t *testing.T) {
		store := &pauseStoreFake{}
		capture := newCaptureGate(nil, nil, nil)
		var statuses []bool
		controls := newPersistentControls(
			store,
			capture.Pause,
			capture,
			func(paused bool) { statuses = append(statuses, paused) },
		)
		for range 2 {
			if err := toggleCapture(capture.IsPaused, controls.Pause, controls.Resume, nil); err != nil {
				t.Fatalf("toggle capture: %v", err)
			}
		}
		if got, want := statuses, []bool{true, false}; !slices.Equal(got, want) {
			t.Fatalf("power button status broadcasts = %v, want %v", got, want)
		}
	})
}

func TestSeedPausedStatePersistsBeforeTestInstanceStarts(t *testing.T) {
	runParallel(t)
	dbPath := filepath.Join(t.TempDir(), "ghost-wispr.db")
	configPath := filepath.Join(t.TempDir(), "ghost-wispr.yaml")
	if err := os.WriteFile(configPath, []byte("db_path: "+dbPath+"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	var out bytes.Buffer
	if _, err := seedPausedState(configPath, &out); err != nil {
		t.Fatalf("seed paused state: %v", err)
	}
	store, err := storage.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("open seeded database: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	value, ok, err := store.GetAppState(storage.AppStateCapturePaused)
	if err != nil {
		t.Fatalf("read pause state: %v", err)
	}
	if !ok || value != "1" {
		t.Errorf("capture pause = %q, found %v; want 1, true", value, ok)
	}
}

// seed-paused-state and the recorder resolve the configuration and database
// with one resolver, so a relative config and a relative db_path from the same
// working directory name the same database file. The config sits in its own
// directory, so resolving db_path against the config's directory instead of
// the working directory names a different file and fails this test.
func TestSeedPausedStateWritesTheDatabaseTheRecorderOpens(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	if err := os.Mkdir("conf", 0o700); err != nil {
		t.Fatalf("make config directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join("conf", "ghost-wispr.yaml"), []byte("db_path: data/ghost-wispr.db\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv(config.EnvPrefix+"CONFIG", filepath.Join("conf", "ghost-wispr.yaml"))
	t.Setenv(config.EnvPrefix+"DB_PATH", "")

	recorderStore, _, err := loadRuntimeConfig(config.PathFromEnvironment())
	if err != nil {
		t.Fatalf("load recorder configuration: %v", err)
	}
	recorderDB, err := databasePath(recorderStore.Get().DBPath)
	if err != nil {
		t.Fatalf("resolve recorder database: %v", err)
	}

	var out bytes.Buffer
	seededDB, err := seedPausedState(config.PathFromEnvironment(), &out)
	if err != nil {
		t.Fatalf("seed paused state: %v", err)
	}
	if seededDB != recorderDB {
		t.Fatalf("seed-paused-state wrote %s, the recorder opens %s", seededDB, recorderDB)
	}
	if want := filepath.Join(root, "data", "ghost-wispr.db"); recorderDB != want {
		t.Fatalf("recorder database = %s, want %s", recorderDB, want)
	}
	if !strings.Contains(out.String(), recorderDB) {
		t.Fatalf("seed-paused-state printed %q, want the absolute database path %s", out.String(), recorderDB)
	}
	store, err := storage.NewSQLiteStore(recorderDB)
	if err != nil {
		t.Fatalf("open recorder database: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if value, ok, err := store.GetAppState(storage.AppStateCapturePaused); err != nil || !ok || value != "1" {
		t.Fatalf("recorder database capture pause = %q, %v, %v; want 1", value, ok, err)
	}
}
