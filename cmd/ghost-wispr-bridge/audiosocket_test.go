package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/memnet"
)

const audiosocketKey = "bridge-test-key"

// The secrets, hex of HMAC-SHA256 under audiosocketKey, made with
// `printf '%s' nonce-1 | openssl dgst -sha256 -hmac bridge-test-key`.
const (
	audiosocketSecret1        = "079d86f12e9f109daf585d58d03ea0e61fdb72b1b45a8a4dffc2eefa3f26a3c5" // nonce-1
	audiosocketSecret2        = "e33ea119a3a39c98e9de761c2a8a5f179f872100ad956f9f40f912629c1bf1a0" // nonce-2
	audiosocketSecretOtherKey = "9824b387b5b809ddd1d31a1958b9a40640ab59432a88f98c99a8336103d1107c" // nonce-1 under "another-key"
)

var audiosocketNow = time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC)

// audiosocketInTime is the end of a slot that a send at audiosocketNow meets:
// far enough that no stop of the host brings it on.
var audiosocketInTime = audiosocketNow.Add(time.Minute)

// audiosocketPEM makes a certificate for localhost, as the program's CA gives
// the bridge, with its key, and the pool that trusts it, as Attendee's worker
// does through SSL_CERT_FILE.
func audiosocketPEM(t *testing.T) (certPEM, keyPEM []byte, pool *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:         true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool = x509.NewCertPool()
	pool.AddCert(cert)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), pool
}

// audiosocketCert is audiosocketPEM's certificate with its key, in no file: a
// test in a bubble writes none (bubble).
func audiosocketCert(t *testing.T) (*tls.Certificate, *x509.CertPool) {
	t.Helper()
	certPEM, keyPEM, pool := audiosocketPEM(t)
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return &cert, pool
}

type audiosocketServer struct {
	ln   *memnet.Listener
	pool *x509.CertPool
}

// audiosocketServe serves sock, and each socket of more, over TLS on the
// in-memory network (internal/memnet) until the test ends. Call it inside a
// testing/synctest bubble: there the 10 s that the server gives a request's
// header (newServer) do not count a time in which the host stops the process.
func audiosocketServe(t *testing.T, sock *audioSocket, more ...*audioSocket) audiosocketServer {
	t.Helper()
	cert, pool := audiosocketCert(t)
	ln := memnet.Listen()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- serveAudioSocket(ctx, ln, cert, sock, newLogger(io.Discard, "bridge", slog.LevelDebug), more...)
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("serveAudioSocket: %v", err)
		}
	})
	return audiosocketServer{ln: ln, pool: pool}
}

// audiosocketDial opens the socket as Attendee's bot does: wss to localhost,
// checking the certificate, with no Origin. The test's end closes the
// in-memory connection under it, whatever still waits on it.
func audiosocketDial(t *testing.T, s audiosocketServer, path string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	d := websocket.Dialer{
		NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := s.ln.Dial(ctx, network, addr)
			if err == nil {
				t.Cleanup(func() { _ = conn.Close() })
			}
			return conn, err
		},
		TLSClientConfig: &tls.Config{RootCAs: s.pool, ServerName: "localhost", MinVersion: tls.VersionTLS12},
	}
	var conn *websocket.Conn
	var resp *http.Response
	var err error
	clockDo(t, 5*time.Second, func() { conn, resp, err = d.Dial("wss://localhost"+path, nil) }, "the dial of %s", path)
	return conn, resp, err
}

func audiosocketBase64(pcm []int16) string {
	b := make([]byte, 2*len(pcm))
	for i, v := range pcm {
		binary.LittleEndian.PutUint16(b[2*i:], uint16(v))
	}
	return base64.StdEncoding.EncodeToString(b)
}

// audiosocketRamp is n samples from start, both extremes included when n is
// large enough.
func audiosocketRamp(n int, start int) []int16 {
	pcm := make([]int16, n)
	for i := range pcm {
		v := start + i*137
		pcm[i] = int16(v)
	}
	pcm[0], pcm[n-1] = 32767, -32768
	return pcm
}

func audiosocketReceive(t *testing.T, in <-chan audioIn) audioIn {
	t.Helper()
	return clockRecv(t, in, 5*time.Second, "audio from the socket")
}

// audiosocketMessage is what one ReadMessage gave.
type audiosocketMessage struct {
	kind int
	data []byte
	err  error
}

// audiosocketReads reads conn until a read fails, as Attendee's bot does, and
// gives what each read gave. The in-memory network buffers nothing: a write of
// the bridge ends only when the bot reads it.
func audiosocketReads(conn *websocket.Conn) <-chan audiosocketMessage {
	reads := make(chan audiosocketMessage, 256)
	go func() {
		for {
			kind, data, err := conn.ReadMessage()
			reads <- audiosocketMessage{kind, data, err}
			if err != nil {
				return
			}
		}
	}()
	return reads
}

// audiosocketWrite writes a message as the bot, and fails the test when the
// bridge does not read it.
func audiosocketWrite(t *testing.T, conn *websocket.Conn, kind int, data string) {
	t.Helper()
	_ = conn.SetWriteDeadline(time.Now().Add(clockWaitLimit))
	if err := conn.WriteMessage(kind, []byte(data)); err != nil {
		t.Fatalf("the bridge did not read the bot's message %.60q: %v", data, err)
	}
}

// TestTheBridgeSendsOnlyAudioOnTheSocket holds that every message the bridge
// writes on Attendee's socket is a JSON text message with trigger
// realtime_audio.bot_output and data holding only chunk, base64 PCM16 of what
// the bridge sent, and sample_rate 24000. Attendee logs any other message it
// reads there at ERROR, the message included (bots/bot_controller/
// bot_controller.py:1946-1967). Attendee's own messages to the bridge, audio
// and otherwise, get no answer.
func TestTheBridgeSendsOnlyAudioOnTheSocket(t *testing.T) {
	bubble(t, func(t *testing.T) {
		in := make(chan audioIn, 16)
		sock := newAudioSocket([]byte(audiosocketKey), in, func() time.Time { return audiosocketNow })
		sock.Register("nonce-1")
		srv := audiosocketServe(t, sock)
		conn, _, err := audiosocketDial(t, srv, audioSocketPath+audiosocketSecret1)
		if err != nil {
			t.Fatalf("dial the registered bot's socket: %v", err)
		}
		reads := audiosocketReads(conn)
		attendeeSays := []string{
			`{"trigger": "realtime_audio.mixed", "bot_id": "bot_1", "data": {"chunk": "` + audiosocketBase64(audiosocketRamp(240, 0)) + `", "timestamp_ms": 1764608400000, "sample_rate": 24000}}`,
			`{"trigger": "realtime_audio.per_participant", "bot_id": "bot_1", "data": {"participant_uuid": "spaces/s/devices/7", "chunk": "` + audiosocketBase64(audiosocketRamp(160, 5)) + `", "timestamp_ms": 1764608400010, "sample_rate": 16000}}`,
			`{"trigger": "realtime_video.per_participant", "bot_id": "bot_1", "data": {"frame": "", "format": "jpeg"}}`,
			`not json`,
		}
		for _, m := range attendeeSays {
			audiosocketWrite(t, conn, websocket.TextMessage, m)
		}
		audiosocketReceive(t, in)
		audiosocketReceive(t, in)
		synctest.Wait() // an answer to any of them has come by now, and overlaps no frame

		frames := [][]int16{audiosocketRamp(480, 1), audiosocketRamp(480, -9000), make([]int16, 480)}
		for i, f := range frames {
			if err := sock.SendBotOutput(f, audiosocketInTime); err != nil {
				t.Fatalf("SendBotOutput %d: %v", i, err)
			}
		}

		// Everything the bridge wrote: the frames, and what else comes until it is
		// quiet for 300 ms.
		var got []audiosocketMessage
		for quiet := false; !quiet; {
			wait := clockWaitLimit
			if len(got) >= len(frames) {
				wait = 300 * time.Millisecond
			}
			select {
			case m := <-reads:
				if m.err != nil {
					t.Fatalf("read from the bridge: %v", m.err)
				}
				got = append(got, m)
			case <-time.After(wait):
				quiet = true
			}
		}

		var sent [][]int16
		for i, m := range got {
			if m.kind != websocket.TextMessage {
				t.Errorf("message %d is not a text message (type %d): %q", i, m.kind, m.data)
				continue
			}
			var top map[string]json.RawMessage
			if err := json.Unmarshal(m.data, &top); err != nil {
				t.Errorf("message %d is not a JSON object: %s", i, m.data)
				continue
			}
			var data map[string]json.RawMessage
			_ = json.Unmarshal(top["data"], &data)
			var trigger, chunk string
			var rate int
			_ = json.Unmarshal(top["trigger"], &trigger)
			_ = json.Unmarshal(data["chunk"], &chunk)
			_ = json.Unmarshal(data["sample_rate"], &rate)
			if len(top) != 2 || trigger != "realtime_audio.bot_output" || len(data) != 2 || chunk == "" || rate != 24000 {
				t.Errorf("message %d is not bot audio at 24000 alone: %s", i, m.data)
				continue
			}
			raw, err := base64.StdEncoding.DecodeString(chunk)
			if err != nil || len(raw)%2 != 0 {
				t.Errorf("message %d's chunk is not base64 PCM16: %s", i, m.data)
				continue
			}
			pcm := make([]int16, len(raw)/2)
			for j := range pcm {
				pcm[j] = int16(binary.LittleEndian.Uint16(raw[2*j:]))
			}
			sent = append(sent, pcm)
		}
		if len(got) != len(frames) {
			t.Errorf("the bridge wrote %d messages, want the %d frames it sent", len(got), len(frames))
		}
		if !slices.EqualFunc(sent, frames, slices.Equal[[]int16]) {
			t.Errorf("the chunks the bridge wrote are not the frames it was given, in order")
		}
	})
}

// TestTheAudioSocketTakesOnlyARegisteredBotsSecret holds that the socket
// takes a connection only on /attendee/audio/<the secret of a registered
// nonce>, also one registered after the server started, as after a restart,
// and that Connected tells whether such a connection is open.
func TestTheAudioSocketTakesOnlyARegisteredBotsSecret(t *testing.T) {
	bubble(t, func(t *testing.T) {
		in := make(chan audioIn, 16)
		sock := newAudioSocket([]byte(audiosocketKey), in, func() time.Time { return audiosocketNow })
		sock.Register("nonce-1")
		srv := audiosocketServe(t, sock)
		if sock.Connected() {
			t.Fatal("Connected before any connection")
		}
		if err := sock.SendBotOutput(make([]int16, 480), audiosocketNow.Add(2*time.Second)); err == nil {
			t.Error("SendBotOutput with no connection returned no error")
		}
		for _, path := range []string{
			audioSocketPath + audiosocketSecret2,        // a nonce not registered
			audioSocketPath + audiosocketSecretOtherKey, // a registered nonce under another key
			audioSocketPath,
			audioSocketPath + audiosocketSecret1 + "/x",
			audioSocketPath + audiosocketSecret1[:63],
			"/attendee/webhook",
		} {
			conn, resp, err := audiosocketDial(t, srv, path)
			if err == nil {
				_ = conn.Close()
				t.Errorf("the socket took %s", path)
				continue
			}
			if resp == nil || resp.StatusCode != http.StatusNotFound {
				t.Errorf("dial %s: %v, want 404", path, err)
			}
		}
		if sock.Connected() {
			t.Fatal("Connected after refusals only")
		}

		sock.Register("nonce-2")
		conn, _, err := audiosocketDial(t, srv, audioSocketPath+audiosocketSecret2)
		if err != nil {
			t.Fatalf("dial a nonce registered after the start: %v", err)
		}
		clockWaitFor(t, sock.Connected, "Connected after the connection")
		audiosocketReads(conn)
		if err := sock.SendBotOutput(make([]int16, 480), audiosocketInTime); err != nil {
			t.Errorf("SendBotOutput on the connection: %v", err)
		}
		_ = conn.Close()
		clockWaitFor(t, func() bool { return !sock.Connected() }, "not Connected after the close")
	})
}

// TestASendWhoseDeadlineHasPassedLeavesTheSocketOpen holds that a send whose
// deadline has passed before it begins fails, writes nothing and leaves the
// bot's connection open, so the next send in time reaches the bot: the
// measuring bot's pacer checks the clock before it sends, and can be held up
// past the slot's end between that check and the send.
func TestASendWhoseDeadlineHasPassedLeavesTheSocketOpen(t *testing.T) {
	bubble(t, func(t *testing.T) {
		sock := newAudioSocket([]byte(audiosocketKey), nil, func() time.Time { return audiosocketNow })
		sock.Register("nonce-1")
		srv := audiosocketServe(t, sock)
		conn, _, err := audiosocketDial(t, srv, audioSocketPath+audiosocketSecret1)
		if err != nil {
			t.Fatalf("dial the registered bot's socket: %v", err)
		}
		clockWaitFor(t, sock.Connected, "Connected after the connection")
		reads := audiosocketReads(conn)

		for _, by := range []time.Time{audiosocketNow, audiosocketNow.Add(-time.Second)} {
			if err := sock.SendBotOutput(audiosocketRamp(480, 1), by); err == nil {
				t.Fatalf("a send due by %v, begun at %v, returned no error", by, audiosocketNow)
			}
		}
		inTime := audiosocketRamp(480, -9000)
		if err := sock.SendBotOutput(inTime, audiosocketInTime); err != nil {
			t.Fatalf("the send in time after the late ones: %v; want the connection still open", err)
		}

		got := clockRecv(t, reads, 5*time.Second, "the send in time at the bot")
		if got.err != nil {
			t.Fatalf("read from the bridge: %v", got.err)
		}
		if want := `{"trigger":"realtime_audio.bot_output","data":{"chunk":"` + audiosocketBase64(inTime) + `","sample_rate":24000}}`; string(got.data) != want {
			t.Fatalf("the bot's first message is not the send in time: a late send wrote %d bytes", len(got.data))
		}
	})
}

// TestAWriteThatFailsClosesTheSocket holds that a write that fails once it
// has begun closes the bot's connection, which a cut-off frame leaves
// unusable: here the bot reads nothing, and the in-memory network buffers
// nothing, so the first write cannot end by its deadline.
func TestAWriteThatFailsClosesTheSocket(t *testing.T) {
	bubble(t, func(t *testing.T) {
		sock := newAudioSocket([]byte(audiosocketKey), nil, func() time.Time { return audiosocketNow })
		sock.Register("nonce-1")
		srv := audiosocketServe(t, sock)
		if _, _, err := audiosocketDial(t, srv, audioSocketPath+audiosocketSecret1); err != nil {
			t.Fatalf("dial the registered bot's socket: %v", err)
		}
		clockWaitFor(t, sock.Connected, "Connected after the connection")

		second := make([]int16, botMixedRate) // about 64 KB a message
		failed := sock.SendBotOutput(second, audiosocketNow.Add(100*time.Millisecond))
		if failed == nil {
			t.Fatal("a send of 1 s to a bot that reads nothing ended in time")
		}
		clockWaitFor(t, func() bool { return !sock.Connected() }, "not Connected after a write that failed (%v)", failed)
	})
}

// TestASendToABotThatReadsNothingEndsAtItsDeadline holds that a send that has
// begun may take until its deadline, by the bridge's clock, no more and no
// less. This connection has no TLS, so the write alone takes time here.
func TestASendToABotThatReadsNothingEndsAtItsDeadline(t *testing.T) {
	bubble(t, func(t *testing.T) {
		sock := newAudioSocket([]byte(audiosocketKey), nil, func() time.Time { return audiosocketNow })
		sock.Register("nonce-1")
		ln := memnet.Listen()
		srv := memServer(ln)(sock)
		srv.Start()
		t.Cleanup(srv.Close)
		d := websocket.Dialer{NetDialContext: ln.Dial}
		conn, _, err := d.Dial("ws://localhost"+audioSocketPath+audiosocketSecret1, nil)
		if err != nil {
			t.Fatalf("dial the registered bot's socket: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		clockWaitFor(t, sock.Connected, "Connected after the connection")

		const limit = 2 * time.Second
		clockLimit(t, limit, func(ctx context.Context) error {
			defer context.AfterFunc(ctx, func() { _ = conn.Close() })() // the end of a send with no limit
			return sock.SendBotOutput(audiosocketRamp(480, 1), audiosocketNow.Add(limit))
		})
	})
}

// TestASendOverTLSToABotThatReadsNothingEndsAtItsDeadline holds that the
// close after a write that failed adds nothing to the send, over TLS as the
// bridge serves the socket: a TLS goodbye would wait 5 s for the bot to read it.
func TestASendOverTLSToABotThatReadsNothingEndsAtItsDeadline(t *testing.T) {
	bubble(t, func(t *testing.T) {
		sock := newAudioSocket([]byte(audiosocketKey), nil, func() time.Time { return audiosocketNow })
		sock.Register("nonce-1")
		srv := audiosocketServe(t, sock)
		conn, _, err := audiosocketDial(t, srv, audioSocketPath+audiosocketSecret1)
		if err != nil {
			t.Fatalf("dial the registered bot's socket: %v", err)
		}
		clockWaitFor(t, sock.Connected, "Connected after the connection")

		const limit = 2 * time.Second
		clockLimit(t, limit, func(ctx context.Context) error {
			defer context.AfterFunc(ctx, func() { closeSocket(conn) })() // the end of a send with no limit
			return sock.SendBotOutput(audiosocketRamp(480, 1), audiosocketNow.Add(limit))
		})
	})
}

// TestTheEndOfABotsSocketDoesNotWaitForTheBot holds that the bridge's loop,
// which ends a bot's socket at the bot's end and at the next bot's, does not
// wait there for a bot that reads nothing, nor does the bot's next connection:
// a TLS goodbye would have 5 s.
func TestTheEndOfABotsSocketDoesNotWaitForTheBot(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, sock *audioSocket, srv audiosocketServer, in <-chan audioIn)
	}{
		{"the bot's end", func(_ *testing.T, sock *audioSocket, _ audiosocketServer, _ <-chan audioIn) { sock.Retire("nonce-1") }},
		{"the next bot", func(_ *testing.T, sock *audioSocket, _ audiosocketServer, _ <-chan audioIn) { sock.Register("nonce-2") }},
		{"the bot's next connection", func(t *testing.T, _ *audioSocket, srv audiosocketServer, in <-chan audioIn) {
			conn, _, err := audiosocketDial(t, srv, audioSocketPath+audiosocketSecret1)
			if err != nil {
				t.Fatalf("dial the bot's next connection: %v", err)
			}
			audiosocketWrite(t, conn, websocket.TextMessage, `{"trigger": "realtime_audio.mixed", "bot_id": "bot_1", "data": {"chunk": "`+audiosocketBase64(audiosocketRamp(240, 0))+`", "sample_rate": 24000}}`)
			<-in
		}},
	} {
		runInBubble(t, tc.name, func(t *testing.T) {
			in := make(chan audioIn, 1)
			sock := newAudioSocket([]byte(audiosocketKey), in, func() time.Time { return audiosocketNow })
			sock.Register("nonce-1")
			srv := audiosocketServe(t, sock)
			if _, _, err := audiosocketDial(t, srv, audioSocketPath+audiosocketSecret1); err != nil {
				t.Fatalf("dial the registered bot's socket: %v", err)
			}
			clockWaitFor(t, sock.Connected, "Connected after the connection")
			began := time.Now()
			tc.end(t, sock, srv, in)
			if took := time.Since(began); took != 0 {
				t.Fatalf("the end of a socket whose bot reads nothing took %v, want no wait for the bot", took)
			}
		})
	}
}

// TestAConnectionThatEndsItselfDoesNotWaitForTheBot holds that the audio socket
// closes, at once, a connection that ends with nobody of the bridge at it, also
// when the bot reads nothing: a TLS goodbye would keep it and its goroutine for
// 5 s, and a close left out would keep the connection until the bot ends it.
func TestAConnectionThatEndsItselfDoesNotWaitForTheBot(t *testing.T) {
	for _, tc := range []struct {
		name      string
		handshake func(sock *audioSocket)
		end       func(conn *tls.Conn) error
	}{
		{"a bot retired during its handshake", func(sock *audioSocket) { sock.Retire("nonce-1") }, func(*tls.Conn) error { return nil }},
		{"a bot that has sent its last message", func(*audioSocket) {}, (*tls.Conn).CloseWrite},
	} {
		runInBubble(t, tc.name, func(t *testing.T) {
			sock := newAudioSocket([]byte(audiosocketKey), nil, func() time.Time { return audiosocketNow })
			sock.Register("nonce-1")
			sock.upgrader.CheckOrigin = func(*http.Request) bool { tc.handshake(sock); return true }
			cert, pool := audiosocketCert(t)
			ln := memnet.Listen()
			ended := make(chan struct{})
			srv := memServer(ln)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sock.ServeHTTP(w, r)
				close(ended)
			}))
			srv.TLS = &tls.Config{Certificates: []tls.Certificate{*cert}, MinVersion: tls.VersionTLS12}
			srv.StartTLS()
			t.Cleanup(srv.Close)

			began := time.Now()
			conn, _, err := audiosocketDial(t, audiosocketServer{ln: ln, pool: pool}, audioSocketPath+audiosocketSecret1)
			if err != nil {
				t.Fatalf("dial the registered bot's socket: %v", err)
			}
			bot := conn.NetConn().(*tls.Conn)
			if err := tc.end(bot); err != nil {
				t.Fatal(err)
			}
			<-ended
			if took := time.Since(began); took != 0 {
				t.Fatalf("a connection whose bot reads nothing took %v to end, want no wait for the bot", took)
			}
			clockDo(t, time.Second, func() { _, err = io.Copy(io.Discard, bot.NetConn()) }, "the end of the connection at the bot")
			if err != nil {
				t.Fatalf("the bot's end of the connection: %v, want its end", err)
			}
		})
	}
}

// One call at a time, one bot's socket (PC14): the registration of a newer
// bot retires the older bot's secret and closes its connection, so the older
// bot's reconnect is refused and cannot stand in for the newer bot's socket.
func TestOnlyTheCurrentBotsSocketIsTaken(t *testing.T) {
	bubble(t, func(t *testing.T) {
		in := make(chan audioIn, 16)
		sock := newAudioSocket([]byte(audiosocketKey), in, func() time.Time { return audiosocketNow })
		sock.Register("nonce-1")
		srv := audiosocketServe(t, sock)
		older, _, err := audiosocketDial(t, srv, audioSocketPath+audiosocketSecret1)
		if err != nil {
			t.Fatalf("dial the first bot's socket: %v", err)
		}
		clockWaitFor(t, sock.Connected, "Connected with the first bot's socket")
		reads := audiosocketReads(older)

		sock.Register("nonce-2")
		if sock.Connected() {
			t.Fatal("Connected while only the older bot's socket is open")
		}
		if m := clockRecv(t, reads, 2*time.Second, "the end of the older bot's connection after the newer bot's registration"); m.err == nil {
			t.Fatal("the older bot's connection carried a message after the newer bot's registration")
		}
		if conn, resp, err := audiosocketDial(t, srv, audioSocketPath+audiosocketSecret1); err == nil {
			_ = conn.Close()
			t.Fatal("the socket took the older bot's reconnect")
		} else if resp == nil || resp.StatusCode != http.StatusNotFound {
			t.Fatalf("the older bot's reconnect: %v, want 404", err)
		}
		newer, _, err := audiosocketDial(t, srv, audioSocketPath+audiosocketSecret2)
		if err != nil {
			t.Fatalf("dial the newer bot's socket: %v", err)
		}
		clockWaitFor(t, sock.Connected, "Connected with the newer bot's socket")
		mixed := `{"trigger": "realtime_audio.mixed", "bot_id": "bot_2", "data": {"chunk": "` + audiosocketBase64(audiosocketRamp(240, 0)) + `", "sample_rate": 24000}}`
		audiosocketWrite(t, newer, websocket.TextMessage, mixed)
		if a := audiosocketReceive(t, in); a.Nonce != "nonce-2" {
			t.Fatalf("the newer bot's audio names nonce %q, want nonce-2", a.Nonce)
		}
		// The bot's end retires its secret and closes its connection.
		reads = audiosocketReads(newer)
		sock.Retire("nonce-2")
		if sock.Connected() {
			t.Fatal("Connected after the newer bot was retired")
		}
		if m := clockRecv(t, reads, 2*time.Second, "the end of the retired bot's connection"); m.err == nil {
			t.Fatal("the retired bot's connection carried a message")
		}
	})
}

// TestTheAudioSocketDecodesMixedAndPerParticipantAudio holds that each audio
// message of Attendee (bots/websocket_payloads.py:35-67) comes out as one
// audioIn with its PCM, its kind, its participant's Meet id and the bridge's
// time of receipt, and that a chunk of an odd byte count and a message of
// another trigger give nothing.
func TestTheAudioSocketDecodesMixedAndPerParticipantAudio(t *testing.T) {
	bubble(t, func(t *testing.T) {
		in := make(chan audioIn, 16)
		sock := newAudioSocket([]byte(audiosocketKey), in, func() time.Time { return audiosocketNow })
		sock.Register("nonce-1")
		srv := audiosocketServe(t, sock)
		conn, _, err := audiosocketDial(t, srv, audioSocketPath+audiosocketSecret1)
		if err != nil {
			t.Fatal(err)
		}
		mixed1, voice, mixed2 := audiosocketRamp(240, 3), audiosocketRamp(160, -40), audiosocketRamp(240, 900)
		for _, m := range []string{
			`{"trigger": "realtime_audio.mixed", "bot_id": "bot_1", "data": {"chunk": "` + audiosocketBase64(mixed1) + `", "timestamp_ms": 1764608400000, "sample_rate": 24000}}`,
			`{"trigger": "realtime_audio.mixed", "bot_id": "bot_1", "data": {"chunk": "AAAA", "timestamp_ms": 1764608400005, "sample_rate": 24000}}`, // 3 bytes: not PCM16
			`{"trigger": "realtime_audio.per_participant", "bot_id": "bot_1", "data": {"participant_uuid": "spaces/s/devices/7", "chunk": "` + audiosocketBase64(voice) + `", "timestamp_ms": 1764608400010, "sample_rate": 16000}}`,
			`{"trigger": "realtime_video.per_participant", "bot_id": "bot_1", "data": {"frame": "", "format": "jpeg", "participant_uuid": "spaces/s/devices/7", "source": "webcam"}}`,
			`{"trigger": "realtime_audio.mixed", "bot_id": "bot_1", "data": {"chunk": "` + audiosocketBase64(mixed2) + `", "timestamp_ms": 1764608400020, "sample_rate": 24000}}`,
		} {
			audiosocketWrite(t, conn, websocket.TextMessage, m)
		}
		want := []audioIn{
			{Mixed: true, PCM: mixed1, At: audiosocketNow},
			{Mixed: false, ParticipantID: "spaces/s/devices/7", PCM: voice, At: audiosocketNow},
			{Mixed: true, PCM: mixed2, At: audiosocketNow},
		}
		for i, w := range want {
			g := audiosocketReceive(t, in)
			if g.Mixed != w.Mixed || g.ParticipantID != w.ParticipantID || !slices.Equal(g.PCM, w.PCM) || !g.At.Equal(w.At) {
				t.Errorf("audio %d: got {Mixed:%t ParticipantID:%q PCM:%d samples At:%s}, want {Mixed:%t ParticipantID:%q PCM:%d samples At:%s}",
					i, g.Mixed, g.ParticipantID, len(g.PCM), g.At, w.Mixed, w.ParticipantID, len(w.PCM), w.At)
			}
		}
		select {
		case a := <-in:
			t.Errorf("an extra audioIn came: %d samples", len(a.PCM))
		case <-time.After(100 * time.Millisecond):
		}
	})
}
