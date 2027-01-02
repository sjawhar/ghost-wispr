package tts

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// spokenText is a line Wispr is asked to say, which may quote the room.
const spokenText = "purple elephant on the roof of the office"

// TestGeminiWithholdsAMessageThatQuotesTheText fails if Vertex AI's message
// that quotes the text to speak, on a refused request or inside the stream,
// reaches the error, which the unit writes to the journal.
func TestGeminiWithholdsAMessageThatQuotesTheText(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"refused request": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"code":400,"message":"Sentence starts with \"purple ELEPHANT\" is too long","status":"INVALID_ARGUMENT"}}`)
		},
		"raw body": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "bad request for: "+spokenText)
		},
		"stream error": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"error":{"code":400,"message":"cannot speak: purple elephant","status":"INVALID_ARGUMENT"}}`+"\r\n\r\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(handler)
			t.Cleanup(srv.Close)
			g := newTestGemini(t, srv.URL, nil)
			err := g.Stream(context.Background(), spokenText, func([]byte) error { return nil })
			if err == nil {
				t.Fatal("Stream succeeded on a refusal")
			}
			if msg := strings.ToLower(err.Error()); strings.Contains(msg, "purple") || strings.Contains(msg, "elephant") {
				t.Fatalf("the error quotes the text to speak: %v", err)
			}
		})
	}
}

// TestAuraWithholdsAWarningThatQuotesTheText fails if Deepgram's warning that
// quotes the text to speak reaches the Stream's error.
func TestAuraWithholdsAWarningThatQuotesTheText(t *testing.T) {
	stall := auraStallTimeout
	auraStallTimeout = 200 * time.Millisecond
	t.Cleanup(func() { auraStallTimeout = stall })
	f := startSpeak(t, func(c *speakConn, typ, _ string) {
		if typ == "Flush" {
			_ = c.send(`{"type":"Warning","description":"Text purple elephant on the roof was cut","code":"TEXT_CUT"}`)
		}
	})
	a := newTestAura(t, f)
	said := make(chan error, 1)
	go func() {
		_, err := streamed(context.Background(), a, spokenText)
		said <- err
	}()
	select {
	case err := <-said:
		if err == nil {
			t.Fatal("Stream succeeded on a stall")
		}
		if msg := strings.ToLower(err.Error()); strings.Contains(msg, "purple") || strings.Contains(msg, "elephant") {
			t.Fatalf("the error quotes the text to speak: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Stream still waiting 3 s")
	}
}

// TestAuraWithholdsACloseReasonThatQuotesTheText fails if the reason with
// which Deepgram closes the socket, when it quotes the text to speak, reaches
// the Stream's error (the review of #89, round 3).
func TestAuraWithholdsACloseReasonThatQuotesTheText(t *testing.T) {
	f := startSpeak(t, func(c *speakConn, typ, _ string) {
		if typ == "Flush" {
			c.closeWith(websocket.CloseUnsupportedData, "cannot speak purple elephant")
		}
	})
	_, err := streamed(context.Background(), newTestAura(t, f), spokenText)
	if err == nil {
		t.Fatal("Stream succeeded on a closed socket")
	}
	if msg := strings.ToLower(err.Error()); strings.Contains(msg, "purple") || strings.Contains(msg, "elephant") {
		t.Fatalf("the error quotes the text to speak: %v", err)
	}
}
