package envoy

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// closingHub answers the first request on each connection and keeps the
// connection open, then closes a connection that brings it a second request,
// unanswered: as the hub does when its 60 s idle limit races a request the
// office Pi sent on a pooled connection (dispatch://INFRA-6965).
func closingHub(t *testing.T) string {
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
				r := bufio.NewReader(conn)
				req, err := http.ReadRequest(r)
				if err != nil {
					return
				}
				_, _ = io.Copy(io.Discard, req.Body)
				if _, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}"); err != nil {
					return
				}
				_, _ = http.ReadRequest(r) // the reused connection's request: closed, unanswered
			}()
		}
	}()
	return "http://" + ln.Addr().String()
}

// subscribe posts a registration to hub as the session's heartbeat does.
func subscribe(client *http.Client, hub string) error {
	resp, err := client.Post(hub+"/v1/interests/subscribe", "application/json", strings.NewReader(`{"session_id":"s1"}`))
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Body.Close()
}

// TestAHubConnectionIsNotReusedPastItsIdleLimit fails if the hub's HTTP
// transport sends a call on a pooled connection that has been idle longer
// than its limit: the hub closes a connection after 60 s idle, the session
// registers every 60 s, and 16 of about 600 registrations failed with EOF on
// 2026-11-30 (dispatch://INFRA-6965). The control is Go's default transport,
// which keeps the connection and fails the second call against the same hub.
// It also fails if the hub transport's limit is not under the heartbeat, or
// the listener's default client does not use it.
func TestAHubConnectionIsNotReusedPastItsIdleLimit(t *testing.T) {
	hub := closingHub(t)
	t.Run("control: Go's default transport", func(t *testing.T) {
		client := &http.Client{Timeout: 5 * time.Second, Transport: http.DefaultTransport.(*http.Transport).Clone()}
		if err := subscribe(client, hub); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		if err := subscribe(client, hub); err == nil {
			t.Fatal("control: the second call on the pooled connection the hub closed succeeded")
		}
	})
	t.Run("the hub transport", func(t *testing.T) {
		client := &http.Client{Timeout: 5 * time.Second, Transport: hubTransport(50 * time.Millisecond)}
		if err := subscribe(client, hub); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		if err := subscribe(client, hub); err != nil {
			t.Fatalf("the second call failed: %v", err)
		}
	})
	if HubIdleConnTimeout >= HeartbeatEvery {
		t.Errorf("HubIdleConnTimeout is %v, not under the %v heartbeat, which is the hub's idle limit too", HubIdleConnTimeout, HeartbeatEvery)
	}
	if got := NewHubTransport().IdleConnTimeout; got != HubIdleConnTimeout {
		t.Errorf("NewHubTransport keeps an idle connection %v, want %v", got, HubIdleConnTimeout)
	}
	l, err := NewListener(hub, nil)
	if err != nil {
		t.Fatal(err)
	}
	if tr, ok := l.http.Transport.(*http.Transport); !ok || tr.IdleConnTimeout != HubIdleConnTimeout {
		t.Errorf("the listener's default client's transport is %T, want the hub transport", l.http.Transport)
	}
}
