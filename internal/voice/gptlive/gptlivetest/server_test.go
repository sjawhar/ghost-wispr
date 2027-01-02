package gptlivetest

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
)

// TestStreamSendsADeltaEvery100msWithZerosBetweenQueuedAudio fails if the
// stream mode does not send what GPT-Live's primary connection sends: one
// delta of 2400 samples (100 ms) every 100 ms, the audio a test queued, padded
// with zeros, and exact zeros between, with a transcript event the test sends
// meanwhile in its place among them.
func TestStreamSendsADeltaEvery100msWithZerosBetweenQueuedAudio(t *testing.T) {
	server := NewServer(t)
	client, response, err := websocket.DefaultDialer.Dial(server.URL(), http.Header{"Authorization": {"Bearer access-token"}})
	if err != nil {
		t.Fatal(err)
	}
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	defer func() { _ = client.Close() }()
	conn := server.Connection(t)
	conn.QueueAudio([]int16{1000, -1000, 7})
	conn.Stream(t)
	type event struct {
		Type    string `json:"type"`
		Delta   string `json:"delta"`
		StartMS int64  `json:"start_ms"`
		EndMS   int64  `json:"end_ms"`
		EventID string `json:"event_id"`
	}
	read := func() (event, time.Time) {
		t.Helper()
		var e event
		if err := client.ReadJSON(&e); err != nil {
			t.Fatal(err)
		}
		return e, time.Now()
	}
	samples := func(e event) []int16 {
		t.Helper()
		raw, err := base64.StdEncoding.DecodeString(e.Delta)
		if err != nil || e.Type != "session.output_audio.delta" {
			t.Fatalf("stream sent %+v (%v), want an output audio delta", e, err)
		}
		out := make([]int16, len(raw)/2)
		for i := range out {
			out[i] = int16(binary.LittleEndian.Uint16(raw[2*i:]))
		}
		return out
	}
	first, firstAt := read()
	got := samples(first)
	if len(got) != 2400 || got[0] != 1000 || got[1] != -1000 || got[2] != 7 || got[3] != 0 || got[2399] != 0 {
		t.Fatalf("first delta holds %d samples starting %v, want the queued audio padded with zeros to 2400", len(got), got[:4])
	}
	conn.OutputTranscriptAt(" Paris", 200, 400, "event_1")
	text, _ := read()
	if text.Type != "session.output_transcript.delta" || text.Delta != " Paris" || text.StartMS != 200 || text.EndMS != 400 || text.EventID != "event_1" {
		t.Fatalf("timed transcript = %+v", text)
	}
	var lastAt time.Time
	for i := range 5 {
		e, at := read()
		for _, s := range samples(e) {
			if s != 0 {
				t.Fatalf("delta %d after the queued audio holds %d, want exact zeros", i+2, s)
			}
		}
		lastAt = at
	}
	if gap := lastAt.Sub(firstAt); gap < 450*time.Millisecond || gap > 1500*time.Millisecond {
		t.Fatalf("six deltas took %v, want one every 100 ms", gap)
	}
	conn.StopStream()
}

func TestPrimarySamplesCountsOnlySentAudio(t *testing.T) {
	server := NewServer(t)
	client, response, err := websocket.DefaultDialer.Dial(server.URL(), http.Header{"Authorization": {"Bearer access-token"}})
	if err != nil {
		t.Fatal(err)
	}
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	defer func() { _ = client.Close() }()
	conn := server.Connection(t)
	clock, ok := any(conn).(interface{ PrimarySamples() int64 })
	if !ok {
		t.Fatal("fake connection does not expose its primary sample clock")
	}
	if n := clock.PrimarySamples(); n != 0 {
		t.Fatalf("empty stream = %d samples", n)
	}
	conn.OutputAudio([]int16{1, 2, 3})
	conn.OutputTranscriptAt("words", 0, 100, "one")
	if n := clock.PrimarySamples(); n != 3 {
		t.Fatalf("audio and transcript = %d samples, want 3", n)
	}
	conn.Stream(t)
	conn.QueueAudio([]int16{4})
	conn.WaitSent(t)
	conn.StopStream()
	if n := clock.PrimarySamples(); n < 2403 || (n-3)%2400 != 0 {
		t.Fatalf("stream clock = %d samples, want 3 plus full 2400-sample deltas", n)
	}
}

// TestAWaitOnTheStreamEndsAtTheDeltaThatSendsIt fails if WaitSentBefore or WaitPrimaryBefore
// returns at any instant but that of the delta that sends what it waits for, or if
// WaitPrimaryBefore waits on once the stream has ended. It runs in a testing/synctest bubble,
// on NewMemServer, so each delta comes at an exact instant of the bubble's clock: a wait that
// polls returns up to a poll's period after the delta, at an instant another part of a test can
// act at too. The wait starts half a millisecond off the stream's instants, so a poll every
// millisecond cannot land on the delta's.
func TestAWaitOnTheStreamEndsAtTheDeltaThatSendsIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := NewMemServer(t)
		dialer := websocket.Dialer{NetDialContext: server.Dial()}
		client, response, err := dialer.Dial(server.URL(), http.Header{"Authorization": {"Bearer access-token"}})
		if err != nil {
			t.Fatal(err)
		}
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		read := make(chan struct{})
		go func() {
			defer close(read)
			for {
				if _, _, err := client.ReadMessage(); err != nil {
					return
				}
			}
		}()
		conn := server.Connection(t)
		began := time.Now()
		conn.Stream(t)
		time.Sleep(StreamDelta/2 + 500*time.Microsecond)
		conn.QueueAudio([]int16{1})
		conn.WaitSent(t)
		if at := time.Since(began); at != StreamDelta {
			t.Errorf("WaitSent returned %v into the stream, want %v: the second delta's instant, which sends the sample", at, StreamDelta)
		}
		if !conn.WaitPrimaryBefore(3*streamDeltaSamples, nil) {
			t.Fatal("WaitPrimaryBefore returned false with the stream on")
		}
		if at := time.Since(began); at != 2*StreamDelta {
			t.Errorf("WaitPrimaryBefore returned %v into the stream, want %v: the third delta's instant", at, 2*StreamDelta)
		}
		_ = client.Close()
		<-read
		if conn.WaitPrimaryBefore(math.MaxInt64, nil) {
			t.Error("WaitPrimaryBefore returned true for a count the stream never sent")
		}
	})
}

// TestAReplyAfterTheTestClosedItsConnectionIsNoError fails if a send on a
// connection the test's own cleanup already closed reports an error: a fake
// answering the client's session.close (as a rig's reader does) races the
// cleanup that closes the server's socket when the test ends, and that race
// is the fake's, not a fault of the client. The control: a send while the
// connection is open reaches the client.
func TestAReplyAfterTheTestClosedItsConnectionIsNoError(t *testing.T) {
	server := NewServer(t)
	client, response, err := websocket.DefaultDialer.Dial(server.URL(), http.Header{"Authorization": {"Bearer access-token"}})
	if err != nil {
		t.Fatal(err)
	}
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	defer func() { _ = client.Close() }()
	var conn *Conn
	t.Run("the session", func(t *testing.T) {
		conn = server.Connection(t)
		conn.SessionClosed()
		var e struct {
			Type string `json:"type"`
		}
		if err := client.ReadJSON(&e); err != nil || e.Type != "session.closed" {
			t.Fatalf("control: the client read %+v (%v), want session.closed", e, err)
		}
	})
	// The subtest's cleanup closed the server's side; a late reply goes nowhere.
	conn.SessionClosed()
	conn.OutputAudio([]int16{1000})
}

func TestFunctionCallSendsArgumentJSONAsAString(t *testing.T) {
	server := NewServer(t)
	client, response, err := websocket.DefaultDialer.Dial(server.URL(), http.Header{"Authorization": {"Bearer access-token"}})
	if err != nil {
		t.Fatal(err)
	}
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	defer func() { _ = client.Close() }()
	conn := server.Connection(t)
	const args = `{"query":"a \"quoted\" question\nwith Unicode 界"}`
	conn.FunctionCall("delegation-1", "call-1", "dispatch_search", json.RawMessage(args))
	var envelope struct {
		Type         string `json:"type"`
		DelegationID string `json:"delegation_id"`
		Event        struct {
			Type string `json:"type"`
			Item struct {
				Type      string `json:"type"`
				Arguments string `json:"arguments"`
			} `json:"item"`
		} `json:"event"`
	}
	if err := client.ReadJSON(&envelope); err != nil {
		t.Fatalf("function arguments must be a JSON string, not an object: %v", err)
	}
	if envelope.Type != "response.event" || envelope.DelegationID != "delegation-1" || envelope.Event.Type != "response.output_item.done" || envelope.Event.Item.Type != "function_call" || envelope.Event.Item.Arguments != args {
		t.Fatalf("function call wire envelope = %+v", envelope)
	}
}

func TestDecoderRejectsInvalidOutputsAndMissingNullDelegation(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		valid     bool
	}{
		{"output control", `{"type":"response.item.create","item":{"type":"function_call_output","call_id":"call","output":"result"}}`, true},
		{"wrong output discriminator", `{"type":"response.item.create","item":{"type":"function_call","call_id":"call","output":"result"}}`, false},
		{"missing output", `{"type":"response.item.create","item":{"type":"function_call_output","call_id":"call"}}`, false},
		{"extra output field", `{"type":"response.item.create","item":{"type":"function_call_output","call_id":"call","output":"result","name":"tool"}}`, false},
		{"null control", `{"type":"session.thinking.append","delegation_id":null,"content":"context"}`, true},
		{"omitted delegation", `{"type":"session.thinking.append","content":"context"}`, false},
		{"non-null delegation", `{"type":"session.thinking.append","delegation_id":"delegation","content":"context"}`, false},
		{"instructions null control", `{"type":"session.instructions.append","delegation_id":null,"content":"say it"}`, true},
		{"instructions omitted delegation", `{"type":"session.instructions.append","content":"say it"}`, false},
		{"instructions non-null delegation", `{"type":"session.instructions.append","delegation_id":"delegation","content":"say it"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeClientEvent([]byte(tc.raw))
			if (err == nil) != tc.valid {
				t.Fatalf("decode valid=%t error=%v, want valid=%t", err == nil, err, tc.valid)
			}
		})
	}
}
