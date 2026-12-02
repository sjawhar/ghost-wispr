//go:build callfault

package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// TestTheMeasuringSocketTakesOnlyItsBotAndDropsTheMix holds measure_bot's
// socket as the bridge serves it, on the audio socket's server beside the
// call's bot's (serveAudioSocket's more): at /attendee/measure/<the secret of
// its nonce> it takes the measuring bot's connection alone; it drops the
// call's mix that Attendee sends on it, which reaches neither the call's
// audio nor its own end, and reads on: the bot's close after 50 more
// messages of the mix gets the bridge's answer, which a reader stuck on a
// message it had nowhere to send never gives; and it carries the bot output
// to that bot. The call's socket still takes its own bot, and neither path
// takes the other's secret.
func TestTheMeasuringSocketTakesOnlyItsBotAndDropsTheMix(t *testing.T) {
	now := func() time.Time { return audiosocketNow }
	in := make(chan audioIn, 16)
	callSock := newAudioSocket([]byte(audiosocketKey), in, now)
	callSock.Register("nonce-1")
	measure := newMeasureSocket([]byte(audiosocketKey), now)
	measure.Register("nonce-2")

	certPEM, keyFile, pool := audiosocketCert(t)
	cert, err := loadAudioCert(certPEM, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- serveAudioSocket(ctx, ln, cert, callSock, newLogger(io.Discard, "bridge", slog.LevelDebug), measure)
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("serveAudioSocket: %v", err)
		}
	})
	srv := audiosocketServer{addr: ln.Addr().String(), pool: pool}

	for _, path := range []string{audioSocketPath + audiosocketSecret2, "/attendee/measure/" + audiosocketSecret1} {
		if _, resp, err := audiosocketDial(t, srv, path); err == nil || resp == nil || resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s: dial error %v, want 404: a socket takes only its own bot's secret", path, err)
		}
	}

	conn, _, err := audiosocketDial(t, srv, "/attendee/measure/"+audiosocketSecret2)
	if err != nil {
		t.Fatalf("dial the measuring bot's socket: %v", err)
	}
	clockWaitFor(t, measure.Connected, "the measuring bot's connection")
	mix := `{"trigger": "realtime_audio.mixed", "bot_id": "bot_2", "data": {"chunk": "` + audiosocketBase64(audiosocketRamp(240, 0)) + `", "timestamp_ms": 1764608400000, "sample_rate": 24000}}`
	if err := conn.WriteMessage(websocket.TextMessage, []byte(mix)); err != nil {
		t.Fatal(err)
	}
	frame := audiosocketRamp(2400, 3)
	if err := measure.SendBotOutput(frame, audiosocketNow.Add(2*time.Second)); err != nil {
		t.Fatalf("SendBotOutput: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	kind, data, err := conn.ReadMessage()
	if err != nil || kind != websocket.TextMessage {
		t.Fatalf("the measuring bot read %d %v, want its bot output", kind, err)
	}
	var msg struct {
		Trigger string `json:"trigger"`
		Data    struct {
			Chunk      string `json:"chunk"`
			SampleRate int    `json:"sample_rate"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &msg); err != nil || msg.Trigger != "realtime_audio.bot_output" || msg.Data.SampleRate != 24000 {
		t.Fatalf("the measuring bot read %s, want realtime_audio.bot_output at 24000", data)
	}
	raw, err := base64.StdEncoding.DecodeString(msg.Data.Chunk)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]int16, len(raw)/2)
	for i := range got {
		got[i] = int16(binary.LittleEndian.Uint16(raw[2*i:]))
	}
	if !slices.Equal(got, frame) {
		t.Fatal("the measuring bot's output is not the frame sent")
	}
	select {
	case a := <-in:
		t.Fatalf("the measuring bot's mix reached the call's audio: %+v", a)
	case <-time.After(100 * time.Millisecond):
	}

	for range 50 {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(mix)); err != nil {
			t.Fatal(err)
		}
	}
	if err := conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _, err = conn.ReadMessage()
	var closed *websocket.CloseError
	if !errors.As(err, &closed) {
		t.Fatalf("the bot's close got no answer (%v): the measuring socket's reader no longer reads what its bot sends", err)
	}
	clockWaitFor(t, func() bool { return !measure.Connected() }, "the measuring socket to let its closed bot go")

	if _, _, err := audiosocketDial(t, srv, audioSocketPath+audiosocketSecret1); err != nil {
		t.Fatalf("the call's socket beside it refused its own bot: %v", err)
	}
	clockWaitFor(t, callSock.Connected, "the call's bot's connection")
}
