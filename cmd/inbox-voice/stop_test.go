//go:build linux

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
	"github.com/sjawhar/ghost-wispr/internal/voice/phone"
)

// auditEvents is the audit file at path, one event a line; none when there
// is no file yet.
func auditEvents(t *testing.T, path string) []phone.AuditEvent {
	t.Helper()
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var events []phone.AuditEvent
	lines := bufio.NewScanner(f)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var e phone.AuditEvent
		if err := json.Unmarshal(lines.Bytes(), &e); err != nil {
			t.Fatalf("audit line %q: %v", lines.Text(), err)
		}
		events = append(events, e)
	}
	if err := lines.Err(); err != nil {
		t.Fatal(err)
	}
	return events
}

// audited is the last event of the kind of call in events ("" for the
// program's own), or nil.
func audited(events []phone.AuditEvent, call, kind string) *phone.AuditEvent {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Call == call && events[i].Event == kind {
			return &events[i]
		}
	}
	return nil
}

// kinds names each event, after its call's id when it has one.
func kinds(events []phone.AuditEvent) []string {
	names := make([]string, 0, len(events))
	for _, e := range events {
		names = append(names, strings.TrimPrefix(e.Call+" "+e.Event, " "))
	}
	return names
}

// stallingPage is a call's phone page over the voice's Unix socket. It takes
// every message. Of the voice's speech it reports played the first frames
// that report names as they come, then one frame more at each report: a
// player that all but stalled and is still there, so that the speaker holds
// what it sent unplayed and does not count the page gone.
type stallingPage struct {
	conn *websocket.Conn
	gone chan struct{} // closed once the voice closed the socket

	mu       sync.Mutex
	gen      int64     // the speaker's generation, from its last flush
	received int64     // frames of speech received in gen
	played   int64     // frames last reported played in gen
	audioAt  time.Time // when speech last came
}

func (p *stallingPage) read() {
	defer close(p.gone)
	for {
		kind, data, err := p.conn.ReadMessage()
		if err != nil {
			return
		}
		p.mu.Lock()
		if kind == websocket.BinaryMessage {
			p.received += int64(len(data) / 2)
			p.audioAt = time.Now()
		} else {
			var m struct {
				Type string `json:"type"`
				Gen  int64  `json:"gen"`
			}
			if json.Unmarshal(data, &m) == nil && m.Type == "flush" {
				p.gen, p.received, p.played = m.Gen, 0, 0
			}
		}
		p.mu.Unlock()
	}
}

// report reports every 50 ms what the page played, until the socket closes.
func (p *stallingPage) report(playedInTime int64) {
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for crawl := int64(1); ; crawl++ {
		select {
		case <-p.gone:
			return
		case <-tick.C:
		}
		p.mu.Lock()
		p.played = min(p.received, playedInTime+crawl)
		msg, _ := json.Marshal(map[string]any{"type": "played", "gen": p.gen, "frames": p.played})
		p.mu.Unlock()
		_ = p.conn.WriteMessage(websocket.TextMessage, msg)
	}
}

// TestAStopAuditsTheCallsEndAndItsPendingWriteBeforeExit fails if the
// command, stopped by SIGTERM during a call with a write under way, returns
// before its audit file holds the call's call_ended and the write's result:
// an audit event written after the deferred audit.Close reaches memory only.
// It runs the command's own run against a stand-in Dispatch, which holds the
// write until the stop has closed the page's socket, and a stand-in Deepgram,
// which starts the call, asks for the write and speaks. The page plays the
// speech and then all but stalls, so the audio Output's write waits on the
// page and the call's end waits about 5 s for the Output to close: a run that
// went on to its deferred cleanup without waiting for the call to end would
// return before call_ended every time. The control: before the stop, the
// audit shows the call and the write and no result, and the Output's writes
// wait on the page.
func TestAStopAuditsTheCallsEndAndItsPendingWriteBeforeExit(t *testing.T) {
	const owner, pathToken, callID = "owner@example.com", "stop-test-path-token", "call-1"
	var took sync.Once
	held, release := make(chan struct{}), make(chan struct{})
	dispatch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/me" && r.Header.Get("Authorization") == "Bearer token":
			_, _ = io.WriteString(w, `{"kind":"agent","person":"`+owner+`","session":"s-1"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/issues/ISSUE-1/comments":
			var body struct {
				Body string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			took.Do(func() { close(held) })
			<-release
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "comment-1", "body": body.Body})
		default:
			http.NotFound(w, r)
		}
	}))
	defer dispatch.Close()
	var released sync.Once
	releaseWrite := func() { released.Do(func() { close(release) }) }
	defer releaseWrite()

	deepgram := dgagenttest.NewServer(t)
	socket := configureTestVoice(t, dispatch.URL, pathToken)
	setUp, err := os.ReadFile(os.Getenv("GHOST_WISPR_CONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	standIn := "http" + strings.TrimPrefix(strings.TrimSuffix(deepgram.URL(), "/v1/agent/converse"), "ws")
	const provider = "  deepgram:\n    api: deepgram\n"
	if !strings.Contains(string(setUp), provider) {
		t.Fatalf("control: the set-up has no %q to point at the stand-in", provider)
	}
	setUpPath := filepath.Join(t.TempDir(), "inbox.yaml")
	if err := os.WriteFile(setUpPath, []byte(strings.Replace(string(setUp), provider, provider+"    url: "+standIn+"\n", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GHOST_WISPR_CONFIG", setUpPath)
	auditPath := filepath.Join(os.Getenv("STATE_DIR"), "inbox-voice-audit.jsonl")

	// SIGTERM ends ctx, as main's does; the signal stays caught until run
	// has returned, so it cannot end the test.
	ctx, stop := signal.NotifyContext(t.Context(), syscall.SIGTERM)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- run(ctx, uint32(os.Geteuid())) }()

	dialer := websocket.Dialer{NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}}
	header := http.Header{phone.LoginHeader: {owner}, "Origin": {"http://localhost"}}
	deadline := time.Now().Add(30 * time.Second)
	var conn *websocket.Conn
	for {
		c, resp, err := dialer.Dial("ws://localhost/"+pathToken+"/ws", header)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err == nil {
			conn = c
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the voice did not take a call within 30s: %v", err)
		}
		select {
		case err := <-done:
			t.Fatalf("the voice stopped before it took a call: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
	}
	defer func() { _ = conn.Close() }()
	page := &stallingPage{conn: conn, gone: make(chan struct{})}
	go page.read()

	voice := deepgram.Connection(t)
	voice.Start(t)
	voice.FunctionCallRequest(dgagenttest.Call{ID: callID, Name: "comment", Arguments: `{"issue":"ISSUE-1","body":"Hi."}`, ClientSide: true})
	select {
	case <-held:
	case err := <-done:
		t.Fatalf("the voice stopped before it made the write: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the write did not reach Dispatch within 30s")
	}
	for events := auditEvents(t, auditPath); audited(events, "", "call_started") == nil || audited(events, callID, "call") == nil; events = auditEvents(t, auditPath) {
		if time.Now().After(deadline) {
			t.Fatalf("the audit did not show the call and the write within 30s: %v", kinds(events))
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 100 ms of speech, which the page plays with the 100 ms after it before
	// it stalls: at the stop, the speaker holds silence the page did not play,
	// and no speech of the call's to take back.
	const speech = dgagent.OutputRate / 10
	samples := make([]int16, speech)
	for i := range samples {
		samples[i] = int16(4000 * (i / 24 % 2))
	}
	voice.Samples(samples)
	go page.report(2 * speech)
	for {
		page.mu.Lock()
		unplayed, quiet := page.received-page.played, !page.audioAt.IsZero() && time.Since(page.audioAt) > 300*time.Millisecond
		page.mu.Unlock()
		if quiet && unplayed > speech {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("control: the Output's writes did not wait on the page within 30s (%d frames unplayed)", unplayed)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if r := audited(auditEvents(t, auditPath), callID, "result"); r != nil {
		t.Fatalf("control: the write ended before the stop: %v", r.Fields)
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-page.gone:
	case <-time.After(30 * time.Second):
		t.Fatal("the stop did not close the page's socket within 30s")
	}
	releaseWrite()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the voice stopped with %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the voice did not stop within 60s of SIGTERM")
	}
	events := auditEvents(t, auditPath)
	if audited(events, "", "call_ended") == nil {
		t.Errorf("the voice exited before the audit file had the call's call_ended: %v", kinds(events))
	}
	if r := audited(events, callID, "result"); r == nil || r.Fields["function"] != "comment" || r.Fields["status"] != "ok" {
		t.Errorf("the voice exited before the audit file had the write's result, comment ok: %v", kinds(events))
	}
}
