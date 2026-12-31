package main

import (
	"errors"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// TestTheReplaysCaptureOpensNoDeviceButTheLoopbacks fails if the replay's
// capture of the loopback opens any sound device but the PCM it names.
// PortAudio's initialization, which the unit's microphone (audio.Mic) needs,
// opens and closes every sound card's capture PCM, the Jabra's among them;
// the Jabra then sends Phone Mute by itself, and the unit running beside the
// replay reads that as a tap of the Jabra's mute button, which resumes a
// closed unit (INFRA-4592: four replays on 2026-12-22 each left the paused
// unit capturing). ALSA's null PCM, which is no device, stands for the
// loopback's card, so a test binary opens it, and every other open, the
// PortAudio initialization among them, is refused and counted
// (audio.RealDevicesReached). In the same run the control that the capture
// is the loopback's microphone: it streams the PCM's silence in the mic
// loop's buffers, a Close from another goroutine ends a Stream under way with
// an error (a nil would end the mic loop, as at shutdown), and it opens again.
func TestTheReplaysCaptureOpensNoDeviceButTheLoopbacks(t *testing.T) {
	reached := len(audio.RealDevicesReached())
	const rate, frames = 16000, 4000
	mic, err := alsaLoopback{}.Capture("null", rate, frames)
	if err != nil {
		t.Fatalf("the replay's capture of ALSA's null PCM: %v; want it open, through ALSA alone", err)
	}
	t.Cleanup(func() { _ = mic.Close() })
	if refused := audio.RealDevicesReached()[reached:]; len(refused) > 0 {
		t.Fatalf("the replay's capture opened %d sound devices beside the PCM it names; the first: %s", len(refused), refused[0])
	}
	if err := mic.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	first := &buffersWriter{limit: 3}
	if err := mic.Stream(first); !errors.Is(err, errEnoughBuffers) {
		t.Fatalf("Stream = %v, want the writer's refusal of its fourth buffer", err)
	}
	for i, size := range first.sizes() {
		if size != 2*frames {
			t.Fatalf("buffer %d is %d bytes, want %d: the mic loop's buffers of %d samples", i, size, 2*frames, frames)
		}
	}

	running := &buffersWriter{first: make(chan struct{})}
	streamed := make(chan error, 1)
	go func() { streamed <- mic.Stream(running) }()
	select {
	case <-running.first:
	case <-time.After(5 * time.Second):
		t.Fatal("Stream wrote no buffer within 5 s")
	}
	if err := mic.Close(); err != nil {
		t.Fatalf("Close during a Stream: %v", err)
	}
	select {
	case err := <-streamed:
		if err == nil {
			t.Fatal("a Close ended the Stream under way with nil, which ends the mic loop; want an error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a Close did not end the Stream under way within 5 s")
	}

	if err := mic.Open(); err != nil {
		t.Fatalf("Open after a Close: %v", err)
	}
	if err := mic.Stream(&buffersWriter{limit: 1}); !errors.Is(err, errEnoughBuffers) {
		t.Fatalf("Stream after Open = %v, want the writer's refusal of its second buffer", err)
	}
	if err := mic.Reopen(); err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	if refused := audio.RealDevicesReached()[reached:]; len(refused) > 0 {
		t.Fatalf("the replay's capture opened %d sound devices beside the PCM it names; the first: %s", len(refused), refused[0])
	}
}

var errEnoughBuffers = errors.New("enough buffers")

// buffersWriter keeps the size of each buffer written to it, closes first
// (when set) at the first, and refuses each after the first limit (0: none)
// with errEnoughBuffers.
type buffersWriter struct {
	limit int
	first chan struct{}

	mu      sync.Mutex
	written []int
}

func (w *buffersWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.limit > 0 && len(w.written) == w.limit {
		return 0, errEnoughBuffers
	}
	w.written = append(w.written, len(p))
	if w.first != nil && len(w.written) == 1 {
		close(w.first)
	}
	return len(p), nil
}

func (w *buffersWriter) sizes() []int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]int(nil), w.written...)
}

// unlistenedPort returns a loopback port that refuses every connection, and
// that no other socket can take, until the test ends: a socket of the test's
// own is bound to it on 127.0.0.1 and never listens. With no SO_REUSEADDR on
// that socket, the kernel refuses every other bind to the port, a listener's
// on every address included. A port found free and closed again can be taken
// before it is dialled: in CI run 53013681092 a websocket listener took the
// one TestTheLiveTranscriptionLogsThroughTheRedactor had closed, and the
// replay's live transcription connected to it.
func unlistenedPort(t *testing.T) string {
	t.Helper()
	syscall.ForkLock.RLock()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fd)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Close(fd) })
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	bound, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatal(err)
	}
	addr, ok := bound.(*syscall.SockaddrInet4)
	if !ok || addr.Port == 0 {
		t.Fatalf("the held socket is bound to %#v, want a port of 127.0.0.1", bound)
	}
	return strconv.Itoa(addr.Port)
}

// TestTheLiveTranscriptionLogsThroughTheRedactor fails if a line the
// replay's live transcription logs goes to the process's logger, past the
// replay's redactor, or reaches the replay's output with a secret of the
// config's in it. The live transcription dials a port the test holds and
// nobody listens on (unlistenedPort), and the transcription's key is that
// port's digits, so each reconnect line ("dial tcp 127.0.0.1:<port>") quotes
// the key. The first dial comes as the replay's capture starts, before the
// room's second of audio plays in real time, and is refused at once, so its
// reconnect line is logged before the replay ends. In the same run the
// controls: no listener can take the port, and the replay's output holds
// those lines, the key taken out. It runs in a process of its own
// (runInOwnProcess): it sets the environment and the process's logger.
func TestTheLiveTranscriptionLogsThroughTheRedactor(t *testing.T) {
	if runInOwnProcess(t) {
		return
	}
	port := unlistenedPort(t)
	// The control that the port stays the test's: a listener on it, the
	// loopback's or every address's, would answer the replay's dial, and the
	// replay would log no reconnect line.
	for _, addr := range []string{":" + port, "127.0.0.1:" + port} {
		other, err := net.Listen("tcp", addr)
		if err == nil {
			_ = other.Close()
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			t.Fatalf("a listener on %s got %v, want EADDRINUSE: another socket can take the port the replay dials", addr, err)
		}
	}
	configPath := replayUnitAt(t, fakeURLs{deepgram: "http://127.0.0.1:" + port}, playUnit)
	t.Setenv("GHOST_WISPR_DEEPGRAM_API_KEY", port)
	// What the process's logger writes while the replay runs.
	process := &cliOutput{}
	previous := log.Writer()
	log.SetOutput(process)
	t.Cleanup(func() { log.SetOutput(previous) })

	session, recording, now := playedExport(t)
	corpus := writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(
		map[string]any{"id": "1", "session": "S1", "from": now.Add(-time.Second), "to": now, "said": "The room talks about a tap."},
		map[string]any{"say_nothing": true})}})
	var stdout, stderr cliOutput
	code := runVoiceReplay(t.Context(), []string{"--session", session, "--audio", recording, "--corpus", corpus, "--dry-run-acts", "--engine", "gptlive", "--backend-model", "gpt-6-luna"},
		configPath, playDeps(), &stdout, &stderr)
	log.SetOutput(previous)
	if code != 0 {
		t.Fatalf("exit %d; stdout %s\nstderr %s", code, stdout.String(), stderr.String())
	}
	dialed := "127.0.0.1:" + port
	for _, line := range strings.Split(process.String(), "\n") {
		if strings.Contains(line, dialed) || strings.Contains(line, "deepgram reconnect") {
			t.Errorf("the process's logger, past the replay's redactor, got the live transcription's line %q", line)
		}
	}
	var reconnects []string
	for _, line := range strings.Split(stderr.String(), "\n") {
		if strings.Contains(line, "deepgram reconnect failed") {
			reconnects = append(reconnects, line)
		}
	}
	switch {
	case len(reconnects) == 0:
		t.Errorf("the replay's output holds no reconnect line of its live transcription; stderr %s", stderr.String())
	case strings.Contains(stderr.String(), dialed):
		t.Errorf("the replay's output holds the transcription key %s; stderr %s", port, stderr.String())
	case !strings.Contains(reconnects[0], "127.0.0.1:<redacted>"):
		t.Errorf("the reconnect line %q does not have the key taken out of it", reconnects[0])
	}
}

// TestTheLiveTranscriptionsCallbacksLogThroughTheRedactor fails if a line
// the replay's transcript callback or its socket logs goes to the process's
// loggers, past the replay's redactor, or reaches the replay's output with a
// secret of the config's in it: an Error message whose code and variant
// Deepgram's socket sets to the transcription's key (transcriptCallback.
// Error), the socket's open and close (Open, Close), and the close code the
// socket logs as it ends (deepgramSocket.logSocketEnd). In the same run the
// control: the replay's output holds each of those lines, the key taken out.
// It runs in a process of its own (runInOwnProcess): it sets the environment
// and the process's loggers.
func TestTheLiveTranscriptionsCallbacksLogThroughTheRedactor(t *testing.T) {
	if runInOwnProcess(t) {
		return
	}
	const key = "SyntheticCanaryKey"
	var sockets, errorsSent atomic.Int64
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = ws.Close() }()
		if sockets.Add(1) == 1 {
			// The first socket: an Error naming the key, then a close of
			// Deepgram's own code, so the socket logs its end.
			if ws.WriteJSON(map[string]any{"type": "Error", "err_code": key, "variant": key, "description": "synthetic"}) == nil {
				errorsSent.Add(1)
			}
			time.Sleep(200 * time.Millisecond)
			_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4008, "synthetic "+key), time.Now().Add(time.Second))
		}
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	configPath := replayUnitAt(t, fakeURLs{deepgram: srv.URL}, playUnit)
	t.Setenv("GHOST_WISPR_DEEPGRAM_API_KEY", key)
	// What the process's loggers, the log package's and slog's, write while
	// the replay runs.
	keepDefaultLogger(t)
	process := &cliOutput{}
	log.SetOutput(process)
	slog.SetDefault(slog.New(slog.NewTextHandler(process, nil)))

	session, recording, now := playedExport(t)
	corpus := writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(
		map[string]any{"id": "1", "session": "S1", "from": now.Add(-time.Second), "to": now, "said": "The room talks about a tap."},
		map[string]any{"say_nothing": true})}})
	var stdout, stderr cliOutput
	code := runVoiceReplay(t.Context(), []string{"--session", session, "--audio", recording, "--corpus", corpus, "--dry-run-acts", "--engine", "gptlive", "--backend-model", "gpt-6-luna"},
		configPath, playDeps(), &stdout, &stderr)
	log.SetOutput(&cliOutput{})
	slog.SetDefault(slog.New(slog.NewTextHandler(&cliOutput{}, nil)))
	if code != 0 {
		t.Fatalf("exit %d; stdout %s\nstderr %s", code, stdout.String(), stderr.String())
	}
	if errorsSent.Load() == 0 {
		t.Fatal("the fake socket sent no Error message: the replay's live transcription never connected")
	}
	for _, line := range strings.Split(process.String(), "\n") {
		if strings.Contains(strings.ToLower(line), "deepgram") || strings.Contains(line, key) {
			t.Errorf("the process's logger, past the replay's redactor, got the live transcription's line %q", line)
		}
	}
	replay := stderr.String()
	if strings.Contains(replay+stdout.String(), key) {
		t.Errorf("the replay's output holds the transcription key; stderr %s", replay)
	}
	for _, want := range []string{`"message":"deepgram error","provider":"deepgram","code":"<redacted>","variant":"<redacted>"`, "connected to Deepgram", "disconnected from Deepgram", `"close_code":4008`} {
		if !strings.Contains(replay, want) {
			t.Errorf("the replay's output holds no %s line; stderr %s", want, replay)
		}
	}
}
