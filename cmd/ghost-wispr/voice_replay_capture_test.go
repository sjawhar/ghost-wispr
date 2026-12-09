package main

import (
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// TestTheLiveTranscriptionLogsThroughTheRedactor fails if a line the
// replay's live transcription logs goes to the process's logger, past the
// replay's redactor, or reaches the replay's output with a secret of the
// config's in it. The live transcription dials a port nobody listens on,
// and the transcription's key is that port's digits, so each reconnect line
// ("dial tcp 127.0.0.1:<port>") quotes the key. In the same run the
// control: the replay's output holds those lines, the key taken out.
func TestTheLiveTranscriptionLogsThroughTheRedactor(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	configPath := firstAudioUnitAt(t, fakeURLs{deepgram: "http://127.0.0.1:" + port}, playUnit)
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
func TestTheLiveTranscriptionsCallbacksLogThroughTheRedactor(t *testing.T) {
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
	configPath := firstAudioUnitAt(t, fakeURLs{deepgram: srv.URL}, playUnit)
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
