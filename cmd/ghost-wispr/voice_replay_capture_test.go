package main

import (
	"log"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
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
