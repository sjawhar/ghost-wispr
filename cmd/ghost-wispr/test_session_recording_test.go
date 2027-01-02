package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

// fakeMP3Encoders puts an ffmpeg and a lame on PATH, alone, that each log
// their name to the file it returns, write "fake mp3" to their output (their
// last argument) and succeed. A recording saved through them is an MP3 by
// its name, and the log says whether an MP3 encode ran at all.
func fakeMP3Encoders(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(t.TempDir(), "encoders.log")
	for _, name := range []string{"ffmpeg", "lame"} {
		script := "#!/bin/sh\nprintf '%s\\n' " + name + " >> '" + log + "'\nfor out; do :; done\nprintf 'fake mp3' > \"$out\"\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatalf("write fake %s: %v", name, err)
		}
	}
	t.Setenv("PATH", bin)
	return log
}

// encoderRuns returns the encoders fakeMP3Encoders ran, in order.
func encoderRuns(t *testing.T, log string) []string {
	t.Helper()
	data, err := os.ReadFile(log)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read the encoders' log: %v", err)
	}
	return strings.Fields(string(data))
}

// int16Bytes returns samples as the recorder writes the microphone:
// signed 16-bit little-endian.
func int16Bytes(samples []int16) []byte {
	out := make([]byte, 2*len(samples))
	for i, s := range samples {
		binary.LittleEndian.PutUint16(out[2*i:], uint16(s))
	}
	return out
}

// recordingsHandler is the unit's API on store, with audioDir as its
// audio_dir, as main serves it to a process on the unit.
func recordingsHandler(t *testing.T, store *storage.SQLiteStore, audioDir string) http.Handler {
	t.Helper()
	cfgStore, _, err := config.NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfgStore.Update(func(cfg *config.Config) { cfg.AudioDir = audioDir }); err != nil {
		t.Fatal(err)
	}
	handler, err := piHandler(fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("ok"), Mode: fs.ModePerm}}, server.NewHub(), store, &server.ControlHooks{}, "", nil, cfgStore)
	if err != nil {
		t.Fatal(err)
	}
	return handler
}

// recordOneSession starts a session with manager, as POST
// /api/sessions/start does, records captured into it through recorder and
// ends it, and returns the session as the store then has it.
func recordOneSession(t *testing.T, store *storage.SQLiteStore, manager *session.Manager, mic io.Writer, captured []byte) storage.Session {
	t.Helper()
	id, err := manager.ManualStartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("start a session: %v", err)
	}
	if _, err := mic.Write(captured); err != nil {
		t.Fatalf("record: %v", err)
	}
	if err := manager.ForceEndSession(context.Background()); err != nil {
		t.Fatalf("end session %s: %v", id, err)
	}
	sess, err := store.GetSession(id)
	if err != nil {
		t.Fatalf("read session %s: %v", id, err)
	}
	return sess
}

// TestATestSessionsRecordingIsServedAsWAVAndDeletedWithIt fails if a
// session of a test span (POST /api/resume?test_session=true), recorded by
// the real Manager, Recorder and SQLiteStore as main wires them, is saved as
// anything but <id>.wav, or runs an MP3 encoder; if GET
// /api/sessions/{id}/audio serves it with any content type but audio/wav, or
// as a file the measurements' reader (local.ReadWAV, which measure wake
// -phrases, measure labels and measure cut-phrases use) refuses or reads
// other samples from than those captured; or if DELETE /api/sessions/{id}
// leaves any file in the audio directory. It breaks if the manager starts a
// test session's recording with StartSession, if the recorder saves a test
// recording through its MP3 encoders, or if the audio route serves a WAV as
// another type.
func TestATestSessionsRecordingIsServedAsWAVAndDeletedWithIt(t *testing.T) {
	log := fakeMP3Encoders(t)
	// audio_dir is relative, as the Pi's is (data/audio): the audio route
	// serves no recording whose path is absolute.
	t.Chdir(t.TempDir())
	const audioDir = "audio"
	store := openKeptStore(t)
	recorder := newSessionRecorder(audioDir, store)
	manager := session.NewManager(store, recorder, nil, nil, session.NewDetector(1<<62), 0)
	handler := recordingsHandler(t, store, audioDir)

	// The test resume, as the persistent controls run it
	// (ResumeTestSession): the gate closes, the span is armed, the gate opens.
	manager.PauseCapture()
	if err := manager.ArmTestSessions(0); err != nil {
		t.Fatalf("arm the test span: %v", err)
	}
	manager.ResumeCapture()
	captured := tone(2)
	sess := recordOneSession(t, store, manager, recorder.Writer(io.Discard), captured)
	if !sess.TestSession {
		t.Fatalf("control: session %s of the test span is not a test session", sess.ID)
	}
	if want := filepath.Join(audioDir, sess.ID+".wav"); sess.AudioPath != want {
		t.Fatalf("the test session names recording %q, want %q", sess.AudioPath, want)
	}
	if runs := encoderRuns(t, log); len(runs) > 0 {
		t.Errorf("an MP3 encoder ran for the test session: %v", runs)
	}

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/sessions/"+sess.ID+"/audio", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions/%s/audio = %d %s", sess.ID, response.Code, response.Body.String())
	}
	if got := response.Header().Get("Content-Type"); got != "audio/wav" {
		t.Errorf("GET /api/sessions/%s/audio is served as %q, want audio/wav", sess.ID, got)
	}
	fetched := filepath.Join(t.TempDir(), "fetched.wav")
	if err := os.WriteFile(fetched, response.Body.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	samples, err := local.ReadWAV(fetched)
	if err != nil {
		t.Fatalf("the measurements cannot read the test session's recording: %v", err)
	}
	if !bytes.Equal(int16Bytes(samples), captured) {
		t.Errorf("the served recording holds %d samples that are not the %d captured", len(samples), len(captured)/2)
	}

	// Control: the audio directory holds the recording the delete must take.
	entries, err := os.ReadDir(audioDir)
	if err != nil || !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == sess.ID+".wav" }) {
		t.Fatalf("control: the audio directory does not hold %s.wav before the delete (%v)", sess.ID, err)
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/sessions/"+sess.ID, nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("DELETE /api/sessions/%s = %d %s", sess.ID, response.Code, response.Body.String())
	}
	if _, err := store.GetSession(sess.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("after DELETE the store still reads session %s (%v)", sess.ID, err)
	}
	// The delete zeroes the files it took off their names after it answers.
	for deadline := time.Now().Add(testWait); ; time.Sleep(10 * time.Millisecond) {
		entries, err := os.ReadDir(audioDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) == 0 {
			break
		}
		if time.Now().After(deadline) {
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Fatalf("after DELETE /api/sessions/%s the audio directory still holds %v", sess.ID, names)
		}
	}
}

// TestAnOrdinarySessionsRecordingIsStillMP3 is the control of
// TestATestSessionsRecordingIsServedAsWAVAndDeletedWithIt, wired the same
// way: a session of a capture no test resume opened is saved as <id>.mp3 by
// ffmpeg and served as audio/mpeg. It fails if every session is saved as
// WAV, or if the manager starts an ordinary session's recording as a test
// recording.
func TestAnOrdinarySessionsRecordingIsStillMP3(t *testing.T) {
	log := fakeMP3Encoders(t)
	t.Chdir(t.TempDir())
	const audioDir = "audio"
	store := openKeptStore(t)
	recorder := newSessionRecorder(audioDir, store)
	manager := session.NewManager(store, recorder, nil, nil, session.NewDetector(1<<62), 0)

	sess := recordOneSession(t, store, manager, recorder.Writer(io.Discard), tone(1))
	if sess.TestSession {
		t.Fatalf("control: session %s, of no test span, is a test session", sess.ID)
	}
	if want := filepath.Join(audioDir, sess.ID+".mp3"); sess.AudioPath != want {
		t.Fatalf("the ordinary session names recording %q, want %q", sess.AudioPath, want)
	}
	if runs := encoderRuns(t, log); !slices.Equal(runs, []string{"ffmpeg"}) {
		t.Errorf("the encoders that ran = %v, want ffmpeg alone", runs)
	}
	response := httptest.NewRecorder()
	recordingsHandler(t, store, audioDir).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/sessions/"+sess.ID+"/audio", nil))
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "audio/mpeg" {
		t.Errorf("GET /api/sessions/%s/audio = %d as %q, want 200 as audio/mpeg", sess.ID, response.Code, response.Header().Get("Content-Type"))
	}
}

// keptRaw records captured as session id's raw recording with a recorder
// that then stops inside the session, as a power cut stops the app: a test
// session's when test. The next start ends the session with no recording
// (storage.RecoverStaleSessions). It returns the raw recording's path.
func keptRaw(t *testing.T, store *storage.SQLiteStore, audioDir, id string, test bool, captured []byte) string {
	t.Helper()
	started := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	stopped := newSessionRecorder(audioDir, store)
	create, start := store.CreateSession, stopped.StartSession
	if test {
		create, start = store.CreateTestSession, stopped.StartTestSession
	}
	if err := create(id, started); err != nil {
		t.Fatalf("create session %s: %v", id, err)
	}
	if err := start(id); err != nil {
		t.Fatalf("start recording %s: %v", id, err)
	}
	if _, err := stopped.Writer(io.Discard).Write(captured); err != nil {
		t.Fatalf("record %s: %v", id, err)
	}
	if _, err := store.RecoverStaleSessions(audioDir, ""); err != nil {
		t.Fatalf("recover stale sessions: %v", err)
	}
	return filepath.Join(audioDir, id+".pcm")
}

// TestATestSessionsKeptRawIsRecoveredAsWAV fails if the kept recordings
// pass saves the raw recording of a test session the app stopped inside as
// anything but <id>.wav holding the samples captured, or runs an MP3 encoder
// for it; or, its control, if it saves an ordinary session's as anything but
// <id>.mp3. It breaks if keptRecordings.save does not hand the session's
// stored test flag (storage.Session.TestSession) to SaveKept, or if SaveKept
// ignores it.
func TestATestSessionsKeptRawIsRecoveredAsWAV(t *testing.T) {
	log := fakeMP3Encoders(t)
	store := openKeptStore(t)
	audioDir := t.TempDir()
	const test, ordinary = "20261204100000", "20261204110000"
	captured := tone(1)
	keptRaw(t, store, audioDir, test, true, captured)
	keptRaw(t, store, audioDir, ordinary, false, captured)

	newKeptRecordings(store, newSessionRecorder(audioDir, store), audioDir, nil, nil).run(context.Background())

	sess, err := store.GetSession(test)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(audioDir, test+".wav"); sess.AudioPath != want {
		t.Fatalf("the recovered test session names %q, want %q", sess.AudioPath, want)
	}
	samples, err := local.ReadWAV(sess.AudioPath)
	if err != nil {
		t.Fatalf("the measurements cannot read the recovered test session's recording: %v", err)
	}
	if !bytes.Equal(int16Bytes(samples), captured) {
		t.Errorf("the recovered test session's WAV holds %d samples that are not the %d captured", len(samples), len(captured)/2)
	}
	if sess, err = store.GetSession(ordinary); err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(audioDir, ordinary+".mp3"); sess.AudioPath != want {
		t.Errorf("the recovered ordinary session names %q, want %q", sess.AudioPath, want)
	}
	if runs := encoderRuns(t, log); !slices.Equal(runs, []string{"ffmpeg"}) {
		t.Errorf("the encoders that ran = %v, want ffmpeg once, for the ordinary session alone", runs)
	}
}

// TestATestSessionsKeptRawGoesOnceItsWAVIsSaved fails if, with Drive sync
// on, the kept recordings pass keeps a test session's raw recording beside
// the WAV it saved for it, waiting for a Drive upload that never comes: no
// Drive sync takes a test session (storage.SQLiteStore.ClaimSync). Its
// control: an ordinary session's raw recording stays until Drive has its
// recording. It breaks if driveWillTake says Drive takes a test session.
func TestATestSessionsKeptRawGoesOnceItsWAVIsSaved(t *testing.T) {
	fakeMP3Encoders(t)
	store := openKeptStore(t)
	audioDir := t.TempDir()
	const test, ordinary = "20261204100000", "20261204110000"
	testRaw := keptRaw(t, store, audioDir, test, true, tone(1))
	ordinaryRaw := keptRaw(t, store, audioDir, ordinary, false, tone(1))

	kept := newKeptRecordings(store, newSessionRecorder(audioDir, store), audioDir, syncingDrive(t, store, audioDir, ordinaryRaw), nil)
	kept.run(context.Background())

	for id, want := range map[string]string{test: ".wav", ordinary: ".mp3"} {
		if sess, err := store.GetSession(id); err != nil || sess.AudioPath != filepath.Join(audioDir, id+want) {
			t.Fatalf("control: session %s names %q (%v), want its saved %s", id, sess.AudioPath, err, want)
		}
	}
	if _, err := os.Stat(testRaw); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the test session's raw recording is still beside its saved WAV (%v): no Drive upload ever takes it", err)
	}
	if _, err := os.Stat(ordinaryRaw); err != nil {
		t.Errorf("control: the ordinary session's raw recording went before Drive had its recording: %v", err)
	}
}
