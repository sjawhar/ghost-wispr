package main

import (
	"context"
	"encoding/json"
	"fmt"
	stdlog "log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// TestTheVoicesDiagnosticsPassTheReplaysRedactor (Sol's fourth review of the
// audio replay, finding 7) replays voice B against a GPT-Live that refuses
// the session with HTTP 401 and an error body. It fails if the refusal's
// diagnostics, the Supervisor's and the engine's, reach the process's own
// loggers (log and slog's defaults), outside the command's redacted output,
// or if the invented key the provider echoes in its error code reaches any
// output. Its control: the refusal reaches the command's stderr, so the
// case exercised it; with a plain refusal code, the key appears nowhere
// either.
func TestTheVoicesDiagnosticsPassTheReplaysRedactor(t *testing.T) {
	for _, echo := range []bool{false, true} {
		t.Run(fmt.Sprintf("the provider echoes the key %v", echo), func(t *testing.T) {
			code := "synthetic_refusal"
			if echo {
				code = liveFakeKey
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": "invented credential " + liveFakeKey}})
			}))
			t.Cleanup(srv.Close)
			wake := streamSegment("Wispr, what is new on ABC-12?", 1, 2)
			configPath := wakeUnit(t, srv.URL+"/v1", []transcribe.Segment{wake}, 4*time.Second)
			corpus := writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(
				map[string]any{"id": "1", "session": voiceBSession, "from": wake.Timestamp, "to": wake.Timestamp},
				map[string]any{"say_nothing": true})}})
			var process, stdout, stderr cliOutput
			defaultSlog, defaultLog := slog.Default(), stdlog.Writer()
			slog.SetDefault(slog.New(slog.NewTextHandler(&process, nil)))
			stdlog.SetOutput(&process)
			defer func() { slog.SetDefault(defaultSlog); stdlog.SetOutput(defaultLog) }()
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			exit := runVoiceReplay(ctx, []string{"--session", voiceBSession, "--corpus", corpus, "--dry-run-acts", "--json"}, configPath, &replayDeps{tail: time.Second, generator: replayGenerator{}}, &stdout, &stderr)
			t.Logf("exit %d; the process's loggers: %q; stderr: %q", exit, process.String(), stderr.String())
			if !strings.Contains(stderr.String(), "connect: HTTP 401") {
				t.Errorf("UNKNOWN: the refusal did not reach the command's stderr, so the case did not exercise it there")
			}
			if strings.Contains(process.String(), "HTTP 401") {
				t.Errorf("the refusal's diagnostics reached the process's own loggers, outside the replay's redactor: %q", process.String())
			}
			for name, text := range map[string]string{"the process's loggers": process.String(), "stdout": stdout.String(), "stderr": stderr.String()} {
				if strings.Contains(text, liveFakeKey) {
					t.Errorf("the invented key reached %s: %q", name, text)
				}
			}
		})
	}
}
