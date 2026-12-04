package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// The fake NATS server implements the handshake and flush used by OpenSession;
// the listener is HTTP so the test sees the real Publish wire body.
func agentTestNATS(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				if _, err := conn.Write([]byte("INFO {\"server_id\":\"test\",\"version\":\"2.10.0\",\"proto\":1,\"max_payload\":1048576,\"headers\":true}\r\n")); err != nil {
					return
				}
				scanner := bufio.NewScanner(conn)
				for scanner.Scan() {
					if strings.HasPrefix(scanner.Text(), "PING") {
						if _, err := conn.Write([]byte("PONG\r\n")); err != nil {
							return
						}
					}
				}
			}()
		}
	}()
	return "nats://" + ln.Addr().String()
}

func TestRolePublishWireUsesKeepFalse(t *testing.T) {
	published := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/interests/subscribe":
			_, _ = w.Write([]byte(`{"session_id":"pi-session","delivery":{"mode":"consumer","stream_id":"stream","consumer_start":1}}`))
		case "/v1/roles/builder":
			_, _ = w.Write([]byte(`{"holder":"worker","holder_state":"live"}`))
		case "/v1/messages/publish":
			var body map[string]any
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["keep"] != false {
				http.Error(w, "keep must be false", http.StatusBadRequest)
				return
			}
			published <- body
			_, _ = w.Write([]byte(`{"event_id":"event-1","holder":"worker","holder_state":"live"}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(server.Close)
	// A retained publish must fail the same listener check before the probe.
	control, err := server.Client().Post(server.URL+"/v1/messages/publish", "application/json", bytes.NewBufferString(`{"keep":true}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = control.Body.Close()
	if control.StatusCode != http.StatusBadRequest {
		t.Fatalf("control accepted keep=true: %d", control.StatusCode)
	}
	listener, err := envoy.NewListener(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	session, err := envoy.OpenSession(context.Background(), listener, &envoy.SessionConfig{SessionID: "pi-session", NATSURL: agentTestNATS(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = session.Close(ctx)
	})
	store := &agentStore{}
	got := New(&Config{Agents: session, Store: store}).Run(context.Background(), agentCall("tell_agent", "role:builder", "update", 1))
	if got.Status != StatusOK {
		t.Fatalf("publish: %v", got)
	}
	select {
	case body := <-published:
		if body["keep"] != false || body["source_session"] != "pi-session" || body["topic"] != "notifications.role.builder" {
			t.Fatalf("body %v", body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no publish reached listener")
	}
}

func TestAgentReplyPolicyOnSessionAndRoleWire(t *testing.T) {
	type received struct {
		path string
		body map[string]any
	}
	messages := make(chan received, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/interests/subscribe":
			_, _ = w.Write([]byte(`{"session_id":"pi-session","delivery":{"mode":"consumer","stream_id":"stream","consumer_start":1}}`))
		case "/v1/roles/builder":
			_, _ = w.Write([]byte(`{"holder":"worker","holder_state":"live"}`))
		case "/v1/messages/send", "/v1/messages/publish":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			messages <- received{path: r.URL.Path, body: body}
			_, _ = w.Write([]byte(`{"event_id":"event-1","recipient_state":"live","holder":"worker","holder_state":"live"}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(server.Close)
	listener, err := envoy.NewListener(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	session, err := envoy.OpenSession(context.Background(), listener, &envoy.SessionConfig{SessionID: "pi-session", NATSURL: agentTestNATS(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = session.Close(ctx)
	})
	set := New(&Config{Agents: session, Store: &agentStore{}})
	for i, tc := range []struct {
		name, target, path, reply string
	}{
		{"tell_agent", "worker", "/v1/messages/send", "optional"},
		{"ask_agent", "worker", "/v1/messages/send", "required"},
		{"tell_agent", "role:builder", "/v1/messages/publish", "optional"},
		{"ask_agent", "role:builder", "/v1/messages/publish", "required"},
	} {
		t.Run(tc.name+"/"+tc.target, func(t *testing.T) {
			matches := func(got received) bool {
				return got.path == tc.path && got.body["expects_reply"] == tc.reply
			}
			// ReplyNone encodes as false, not "optional" or "required".
			if matches(received{path: tc.path, body: map[string]any{"expects_reply": false}}) {
				t.Fatal("control accepted ReplyNone")
			}
			if result := set.Run(context.Background(), agentCall(tc.name, tc.target, "Check the report", i+1)); result.Status != StatusOK {
				t.Fatalf("%s: %+v", tc.name, result)
			}
			select {
			case got := <-messages:
				if !matches(got) {
					t.Fatalf("wire path and reply = %s, %v; want %s, %q", got.path, got.body["expects_reply"], tc.path, tc.reply)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no message reached listener")
			}
		})
	}
}
