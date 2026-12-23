package gptlive_test

import (
	"errors"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
)

// TestALostConnectionSaysHowItClosed fails if the Err event of a Live connection that ended before
// Close is not ErrDisconnected, or does not carry the WebSocket close code the connection ended
// with, or carries the close frame's text, which may quote what the session sent and the room's
// words are in that (as dgagent keeps it). The D23c run of 2026-12-16 lost its GPT-Live connection
// twice, "gptlive: Live connection ended" and nothing more, so nothing told an OpenAI close from a
// network loss.
func TestALostConnectionSaysHowItClosed(t *testing.T) {
	gptlive.RunParallel(t)
	for _, tc := range []struct {
		name string
		end  func(*gptlivetest.Conn)
		code int
	}{
		{"a close frame", func(c *gptlivetest.Conn) { c.CloseWith(websocket.CloseInternalServerErr, "the room's words") }, websocket.CloseInternalServerErr},
		{"no close frame", func(c *gptlivetest.Conn) { c.Drop() }, websocket.CloseAbnormalClosure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conversation, conn, _, _ := open(t)
			defer closeConversation(t, conversation)
			tc.end(conn)
			event := waitEvent(t, conversation, voice.Err)
			var closeErr *websocket.CloseError
			if !errors.Is(event.Err, gptlive.ErrDisconnected) || !errors.As(event.Err, &closeErr) || closeErr.Code != tc.code || closeErr.Text != "" {
				t.Fatalf("Err = %v; want ErrDisconnected with close code %d and no close text", event.Err, tc.code)
			}
		})
	}
}
