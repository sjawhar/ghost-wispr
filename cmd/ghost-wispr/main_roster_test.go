package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// TestMainGivesItsRosterToTheVoiceAndItsLink fails if main does not give the
// roster of joined agents it builds (startJoinedAgents) to the exchange loop
// (voiceDeps.joined) or to the voice's link (voiceHooks.setRoster). Every
// other test of the roster's wiring builds the unit itself in main's order
// (startJoinedUnit, TestTheUnitWiresItsRosterEndToEnd), so a line that main
// itself dropped passes them all. This test runs main, in a process of its
// own, and reaches it only as an agent and a person do: through the unit's
// Envoy session and through its API.
//
// Without the loop's roster, the unit answers an agent's JOIN nak
// (voice.LoopConfig.Joined), so Envoy delivers it again and the agent never
// joins. Without the link's roster, the end of the meeting does not reach
// the roster, no other event ends the join, and the agent never gets its
// last pointer. A JOIN into a meeting with no line sends nothing, so the one
// pointer is the end's.
func TestMainGivesItsRosterToTheVoiceAndItsLink(t *testing.T) {
	if os.Getenv(ownProcessEnv) == t.Name() {
		// The child: main as the unit runs it, with no argument, which is
		// the recorder and not one of its commands. A build without the
		// web app embeds no index.html, which main's server reads as it
		// starts; this test reads no page, so main serves a stand-in, as
		// the tests that build the server do.
		staticFiles = fstest.MapFS{"static/index.html": {Data: []byte("ok")}}
		// A test binary refuses every real audio device (TestMain), and a
		// capture device main finds starts PortAudio's scan; a machine with
		// no /proc/asound counts as one. Main here finds none, so it records
		// nothing and opens no device.
		captureDeviceExists = func(string) bool { return false }
		os.Args = os.Args[:1]
		main()
		return
	}
	runParallel(t)

	nats, host := listenRelayNATS(t)
	hub := listenJoinedHub(t, host)
	dir := t.TempDir()
	configPath := filepath.Join(dir, "ghost-wispr.yaml")
	unitConfig := strings.Join([]string{
		"db_path: " + filepath.Join(dir, "ghost-wispr.db"),
		"audio_dir: " + filepath.Join(dir, "audio"),
		"public_url: https://unit.example.test",
		"speaker_enabled: true",
		"gc_enabled: false",
		"silence_timeout: 1h",
		"voice:",
		"  enabled: true",
		"  envoy_url: " + hub.server.URL,
		"",
	}, "\n")
	if err := os.WriteFile(configPath, []byte(unitConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	unit := startMainChild(t, configPath, freeAddress(t, host))

	subject := nats.waitSubscription(t, unit, envoy.DeliverSubjectPrefix)
	t.Logf("main's Envoy session subscribed to %s", subject)
	unit.waitAPI(t)
	id := unit.startMeeting(t)
	t.Logf("main's API started the meeting %s", id)

	answers := nats.deliver(t, subject, "agent-1", "JOIN")
	unit.waitFor(t, "the unit's answer to agent-1's JOIN", func() bool { return answered(nats.answersTo(answers)) })
	got := nats.answersTo(answers)
	t.Logf("main answered agent-1's JOIN %q", got)
	if !slices.Contains(got, "done") {
		t.Fatalf("main answered agent-1's JOIN %q, not done: the exchange loop has no roster (voiceDeps.joined)", got)
	}
	if sends := hub.to("agent-1"); len(sends) != 0 {
		t.Fatalf("control: a JOIN into a meeting with no line sent agent-1 %d pointers before the meeting ended: %+v", len(sends), sends)
	}

	unit.stopMeeting(t)
	unit.waitFor(t, "agent-1's last pointer of "+id+" after the meeting ended (voiceHooks.setRoster)", func() bool {
		for _, s := range hub.to("agent-1") {
			if s.accepted && s.field("session") == id && s.field("ended") == "true" {
				return true
			}
		}
		return false
	})
	for _, s := range hub.to("agent-1") {
		t.Logf("agent-1's pointer: %q", s.text)
		if s.field("ended") != "true" {
			t.Errorf("agent-1 got a live pointer from a meeting that stored no line: %q", s.text)
		}
	}
}

// answered reports whether a relay frame's answers hold the final one: done,
// or nak, which has Envoy deliver the frame again.
func answered(answers []string) bool {
	return slices.Contains(answers, "done") || slices.Contains(answers, "nak")
}

// mainChild is main running in a child process of the test binary.
type mainChild struct {
	cmd  *exec.Cmd
	addr string
	out  *childOutput
	done chan struct{} // closed once the process has exited
	err  error         // the process's exit, once done is closed
}

// childOutput is what the child wrote, kept for a failure's message.
type childOutput struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (o *childOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Write(p)
}

func (o *childOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

// startMainChild runs the test binary again with only the calling test, which
// in the child calls main over the config at configPath, serving its API at
// addr. Every variable of the parent that would set Ghost Wispr's config is
// left out of the child's environment. The cleanup stops main as systemd
// does, with SIGTERM, and kills it only if it does not exit. A main that
// exits other than 0 fails the test (the race detector's exit is 66), and a
// failed test prints what main wrote.
func startMainChild(t *testing.T, configPath, addr string) *mainChild {
	t.Helper()
	env := []string{}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, config.EnvPrefix) {
			env = append(env, kv)
		}
	}
	env = append(env, ownProcessEnv+"="+t.Name(), config.EnvPrefix+"CONFIG="+configPath, config.EnvPrefix+"ADDR="+addr)
	args := []string{"-test.run=^" + t.Name() + "$", "-test.count=1", "-test.v"}
	if deadline, ok := t.Deadline(); ok {
		args = append(args, "-test.timeout="+childTimeout(time.Until(deadline)).String())
	}
	u := &mainChild{cmd: exec.Command(os.Args[0], args...), addr: addr, out: &childOutput{}, done: make(chan struct{})}
	u.cmd.Env = env
	u.cmd.Stdout, u.cmd.Stderr = u.out, u.out
	if err := u.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		u.err = u.cmd.Wait()
		close(u.done)
	}()
	t.Cleanup(func() {
		_ = u.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-u.done:
			if u.err != nil {
				t.Errorf("main exited %v after SIGTERM, not 0", u.err)
			}
		case <-time.After(rigStepBound):
			_ = u.cmd.Process.Kill()
			<-u.done
			t.Errorf("main did not exit within %s of SIGTERM", rigStepBound)
		}
		if t.Failed() {
			t.Logf("main's output (exit: %v):\n%s", u.err, u.out)
		}
	})
	return u
}

// waitFor waits for done up to the rig's bound, and fails with what if it does
// not happen or main exits first.
func (u *mainChild) waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(rigStepBound)
	for !done() {
		select {
		case <-u.done:
			t.Fatalf("main exited (%v) before %s", u.err, what)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within %s", what, rigStepBound)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// call sends one request to main's API and gives back its status and body.
func (u *mainChild) call(method, path string) (int, []byte, error) {
	req, err := http.NewRequest(method, "http://"+u.addr+path, http.NoBody)
	if err != nil {
		return 0, nil, err
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, body, err
}

// waitAPI waits until main's API answers.
func (u *mainChild) waitAPI(t *testing.T) {
	t.Helper()
	u.waitFor(t, "main's API to answer", func() bool {
		status, _, err := u.call(http.MethodGet, "/api/version")
		return err == nil && status == http.StatusOK
	})
}

// startMeeting starts a meeting through the API, as the page's start button
// does, and gives back its id.
func (u *mainChild) startMeeting(t *testing.T) string {
	t.Helper()
	status, body, err := u.call(http.MethodPost, "/api/sessions/start")
	if err != nil || status != http.StatusOK {
		t.Fatalf("POST /api/sessions/start = %d %s (%v)", status, body, err)
	}
	var started struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(body, &started); err != nil || started.SessionID == "" {
		t.Fatalf("POST /api/sessions/start answered %s (%v), naming no session", body, err)
	}
	return started.SessionID
}

// stopMeeting ends the meeting that records through the API, as the page's
// stop button does.
func (u *mainChild) stopMeeting(t *testing.T) {
	t.Helper()
	if status, body, err := u.call(http.MethodPost, "/api/sessions/current/stop"); err != nil || status != http.StatusOK {
		t.Fatalf("POST /api/sessions/current/stop = %d %s (%v)", status, body, err)
	}
}

// listenRelayNATS starts a relayNATS where the unit's Envoy session looks for
// NATS: the Envoy listener's own host, on port 4222 (envoy.NATSURLFor). main
// names no other address, and port 4222 of the machine's own 127.0.0.1 may be
// another program's, so it takes a loopback address of its own: Linux answers
// every address of 127.0.0.0/8 on the loopback device.
func listenRelayNATS(t *testing.T) (*relayNATS, string) {
	t.Helper()
	var errs []error
	for range 32 {
		host := fmt.Sprintf("127.%d.%d.%d", 1+rand.IntN(254), rand.IntN(256), 1+rand.IntN(254))
		listener, err := net.Listen("tcp", net.JoinHostPort(host, "4222"))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		n := &relayNATS{listener: listener, subs: map[string]natsSubscription{}, answers: map[string][]string{}}
		t.Cleanup(n.close)
		go n.accept()
		return n, host
	}
	t.Fatalf("no loopback address took port 4222 for NATS: %v", errors.Join(errs...))
	return nil, ""
}

// listenJoinedHub starts a joinedHub, the Envoy listener as the unit reaches
// it, on host.
func listenJoinedHub(t *testing.T, host string) *joinedHub {
	t.Helper()
	listener, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatal(err)
	}
	h := &joinedHub{registry: map[string]func(http.ResponseWriter){}}
	h.server = httptest.NewUnstartedServer(http.HandlerFunc(h.serve))
	_ = h.server.Listener.Close()
	h.server.Listener = listener
	h.server.Start()
	t.Cleanup(h.server.Close)
	return h
}

// freeAddress is an address on host with a port no listener holds now.
func freeAddress(t *testing.T, host string) string {
	t.Helper()
	listener, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

// relayNATS is a NATS server enough for the unit's Envoy session: it greets
// each connection, answers each PING, keeps each subscription, relays a frame
// to a subject's subscriber with headers (HMSG), as the Envoy listener relays
// a message to a session, and keeps what the session publishes back on each
// frame's reply subject: received, progress, then done or nak.
type relayNATS struct {
	listener net.Listener
	mu       sync.Mutex
	conns    []net.Conn
	subs     map[string]natsSubscription // by subject, the latest to subscribe
	answers  map[string][]string         // by reply subject
	frames   int
}

// natsSubscription is one client's subscription: its connection, the writes
// to that connection, and the id it gave the subscription.
type natsSubscription struct {
	conn  net.Conn
	write *sync.Mutex
	sid   string
}

func (n *relayNATS) close() {
	_ = n.listener.Close()
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, c := range n.conns {
		_ = c.Close()
	}
}

func (n *relayNATS) accept() {
	for {
		conn, err := n.listener.Accept()
		if err != nil {
			return
		}
		n.mu.Lock()
		n.conns = append(n.conns, conn)
		n.mu.Unlock()
		go n.serve(conn)
	}
}

func (n *relayNATS) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	write := &sync.Mutex{}
	send := func(s string) error {
		write.Lock()
		defer write.Unlock()
		_, err := io.WriteString(conn, s)
		return err
	}
	if send(`INFO {"server_id":"relay","version":"2.10.0","proto":1,"max_payload":1048576,"headers":true}`+"\r\n") != nil {
		return
	}
	r := bufio.NewReader(conn)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch strings.ToUpper(fields[0]) {
		case "PING":
			if send("PONG\r\n") != nil {
				return
			}
		case "SUB": // SUB <subject> [queue] <sid>
			if len(fields) < 3 {
				return
			}
			n.mu.Lock()
			n.subs[fields[1]] = natsSubscription{conn: conn, write: write, sid: fields[len(fields)-1]}
			n.mu.Unlock()
		case "PUB", "HPUB": // PUB <subject> [reply] <size>; HPUB <subject> [reply] <header size> <size>
			size, err := strconv.Atoi(fields[len(fields)-1])
			if err != nil || len(fields) < 3 {
				return
			}
			payload := make([]byte, size+2) // and its CRLF
			if _, err := io.ReadFull(r, payload); err != nil {
				return
			}
			payload = payload[:size]
			if fields[0] == "HPUB" {
				headers, err := strconv.Atoi(fields[len(fields)-2])
				if err != nil || headers > size {
					return
				}
				payload = payload[headers:]
			}
			n.mu.Lock()
			n.answers[fields[1]] = append(n.answers[fields[1]], string(payload))
			n.mu.Unlock()
		}
	}
}

// waitSubscription waits until a client subscribes to a subject that starts
// with prefix, and gives back that subject.
func (n *relayNATS) waitSubscription(t *testing.T, u *mainChild, prefix string) string {
	t.Helper()
	var subject string
	u.waitFor(t, "the unit's Envoy session to subscribe to its relay subject", func() bool {
		n.mu.Lock()
		defer n.mu.Unlock()
		for s := range n.subs {
			if strings.HasPrefix(s, prefix) {
				subject = s
				return true
			}
		}
		return false
	})
	return subject
}

// deliver relays text from agent to the subscriber of subject, as the Envoy
// listener relays a message to the unit's session, and gives back the reply
// subject the session answers the frame on.
func (n *relayNATS) deliver(t *testing.T, subject, agent, text string) string {
	t.Helper()
	n.mu.Lock()
	sub, ok := n.subs[subject]
	n.frames++
	seq := n.frames
	n.mu.Unlock()
	if !ok {
		t.Fatalf("no client subscribes to %s", subject)
	}
	reply := fmt.Sprintf("_INBOX.relay.%d", seq)
	headers := fmt.Sprintf("NATS/1.0\r\nEnvoy-Stream-Id: stream-1\r\nEnvoy-Stream-Seq: %d\r\nEnvoy-Subject: %s\r\n\r\n", seq, subject)
	data, err := json.Marshal(map[string]any{
		"event_id": fmt.Sprintf("evt-%s-%d", agent, seq), "source_session": agent, "payload": text, "issued_at": time.Now().UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	frame := fmt.Sprintf("HMSG %s %s %s %d %d\r\n%s%s\r\n", subject, sub.sid, reply, len(headers), len(headers)+len(data), headers, data)
	sub.write.Lock()
	_, err = io.WriteString(sub.conn, frame)
	sub.write.Unlock()
	if err != nil {
		t.Fatalf("relay %s from %s: %v", text, agent, err)
	}
	return reply
}

// answersTo are the answers a session published on reply, in order.
func (n *relayNATS) answersTo(reply string) []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.answers[reply]...)
}
