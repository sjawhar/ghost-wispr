package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// watchHub stands in for the Envoy hub's listener on the routes envoy-watch
// calls: it answers each registration with status and answer, and keeps each
// call.
type watchHub struct {
	*httptest.Server
	mu     sync.Mutex
	status int
	answer string
	calls  []watchCall
}

type watchCall struct {
	method, path, authorization string
	body                        map[string]any
}

func newWatchHub(t *testing.T, status int, answer string) *watchHub {
	t.Helper()
	h := &watchHub{status: status, answer: answer}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := watchCall{method: r.Method, path: r.URL.Path, authorization: r.Header.Get("Authorization")}
		if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
			_ = json.Unmarshal(raw, &call.body)
		}
		h.mu.Lock()
		h.calls = append(h.calls, call)
		h.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/interests/subscribe":
			w.WriteHeader(h.status)
			_, _ = io.WriteString(w, h.answer)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/interests/"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/sessions/"):
			_, _ = io.WriteString(w, `{"deleted":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *watchHub) received() []watchCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]watchCall(nil), h.calls...)
}

// registeredAnswer is the listener's answer to a registration that stored
// topics and gave the session delivery.
func registeredAnswer(topics, delivery string) string {
	return `{"session_id":"watch","topics":` + topics + `,"delivery":` + delivery + `}`
}

const consumerDelivery = `{"mode":"consumer","subject":"notifications.envoy.deliver.watch","stream_id":"stream-A","consumer_start":41}`

// relayNATS is the hub's NATS as a session sees it behind the auth service:
// each connection is sent a nonce, a CONNECT is admitted unless refuse is set,
// each subscription is kept, and a relay frame can be delivered to one; the
// session's answers on the frame's reply subject are kept.
type relayNATS struct {
	listener net.Listener
	refuse   bool
	mu       sync.Mutex
	conn     net.Conn
	write    sync.Mutex
	subs     map[string]string
	answers  []string
}

func newRelayNATS(t *testing.T, refuse bool) *relayNATS {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &relayNATS{listener: listener, refuse: refuse, subs: map[string]string{}}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

func (s *relayNATS) url() string { return "nats://" + s.listener.Addr().String() }

func (s *relayNATS) send(conn net.Conn, text string) error {
	s.write.Lock()
	defer s.write.Unlock()
	_, err := io.WriteString(conn, text)
	return err
}

func (s *relayNATS) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	if s.send(conn, `INFO {"server_id":"watch-hub","version":"2.10.0","proto":1,"max_payload":1048576,"headers":true,"auth_required":true,"nonce":"watch-nonce"}`+"\r\n") != nil {
		return
	}
	lines := bufio.NewScanner(conn)
	for lines.Scan() {
		fields := strings.Fields(lines.Text())
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "CONNECT":
			if s.refuse {
				_ = s.send(conn, "-ERR 'Authorization Violation'\r\n")
				return
			}
			s.mu.Lock()
			s.conn = conn
			s.mu.Unlock()
		case "PING":
			if s.send(conn, "PONG\r\n") != nil {
				return
			}
		case "SUB":
			s.mu.Lock()
			s.subs[fields[1]] = fields[len(fields)-1]
			s.mu.Unlock()
		case "PUB":
			if !lines.Scan() {
				return
			}
			s.mu.Lock()
			s.answers = append(s.answers, lines.Text())
			s.mu.Unlock()
		}
	}
}

func (s *relayNATS) subscribed(subject string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.subs[subject]
	return ok
}

// deliver sends envelope to the subscription of subject as relay frame seq,
// with the headers the listener's relay sets.
func (s *relayNATS) deliver(t *testing.T, subject, envelope string, seq int) {
	t.Helper()
	s.mu.Lock()
	conn, sid := s.conn, s.subs[subject]
	s.mu.Unlock()
	headers := "NATS/1.0\r\nEnvoy-Stream-Id: stream-A\r\nEnvoy-Stream-Seq: " + strconv.Itoa(seq) +
		"\r\nEnvoy-Subject: notifications.ghostwispr.20261222150005.summary.ready\r\n\r\n"
	frame := fmt.Sprintf("HMSG %s %s _INBOX.relay.%d %d %d\r\n%s%s\r\n", subject, sid, seq, len(headers), len(headers)+len(envelope), headers, envelope)
	if err := s.send(conn, frame); err != nil {
		t.Fatal(err)
	}
}

func (s *relayNATS) answered() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.answers...)
}

// syncBuffer is a writer a test reads while the command writes it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// watchRun is one run of envoy-watch, in the background, until its standard
// input closes.
type watchRun struct {
	stdin          *io.PipeWriter
	stdout, stderr *syncBuffer
	exit           chan int
}

func startWatch(t *testing.T, cfg *config.Config, nats *relayNATS) *watchRun {
	t.Helper()
	stdin, input := io.Pipe()
	run := &watchRun{stdin: input, stdout: &syncBuffer{}, stderr: &syncBuffer{}, exit: make(chan int, 1)}
	go func() {
		run.exit <- watchEnvoy(context.Background(), cfg, nats.url(), stdin, run.stdout, run.stderr, discardLogger)
	}()
	t.Cleanup(func() { _ = input.Close() })
	return run
}

// exited is the run's exit status once its standard input closed.
func (r *watchRun) exited(t *testing.T) int {
	t.Helper()
	_ = r.stdin.Close()
	select {
	case status := <-r.exit:
		return status
	case <-time.After(testWait):
		t.Fatalf("envoy-watch did not exit; stderr: %s", r.stderr.String())
		return 0
	}
}

func watchConfig(broker, hub string, google *unitGoogleIdentity) *config.Config {
	cfg := &config.Config{EnvoyBrokerURL: broker, GoogleCredentialsFile: google.path}
	cfg.Concierge.EnvoyURL = hub
	return cfg
}

// TestEnvoyWatchPrintsEachEnvelopeTheHubDelivers fails if envoy-watch does not
// open a session of its own, under its own broker token, that registers
// notifications.ghostwispr.> alone, says it watches only once the listener
// stored that topic and gave it a consumer, prints each envelope the hub
// delivers as one JSON line and nothing else, answers each frame, and at the
// end of its standard input removes its topic and then its registration.
func TestEnvoyWatchPrintsEachEnvelopeTheHubDelivers(t *testing.T) {
	runParallel(t)
	google := newUnitGoogleIdentity(t)
	broker := newUnitBroker(t)
	hub := newWatchHub(t, http.StatusOK, registeredAnswer(`["notifications.ghostwispr.>"]`, consumerDelivery))
	nats := newRelayNATS(t, false)
	run := startWatch(t, watchConfig(broker.URL, hub.URL, google), nats)

	waitUntil(t, "envoy-watch says it watches", func() bool { return strings.Contains(run.stderr.String(), "envoy-watch: watching ") })
	trades := broker.traded()
	if len(trades) != 1 || trades[0].Get("session") == "" {
		t.Fatalf("trades %v, want one under the watch's own session", trades)
	}
	session := trades[0].Get("session")
	relay := envoy.DeliverSubjectPrefix + session
	if !nats.subscribed(relay) {
		t.Fatalf("no subscription to %s", relay)
	}
	var registration watchCall
	for _, call := range hub.received() {
		if call.path == "/v1/interests/subscribe" {
			registration = call
		}
	}
	if registration.body["session_id"] != session || registration.body["title"] != "ghost-wispr envoy-watch" || registration.authorization != "DPoP "+unitBrokerToken {
		t.Fatalf("registration %+v, want session %s titled ghost-wispr envoy-watch under the broker token", registration, session)
	}
	if topics, _ := registration.body["topics"].([]any); len(topics) != 1 || topics[0] != "notifications.ghostwispr.>" {
		t.Fatalf("registered topics %v, want notifications.ghostwispr.> alone", registration.body["topics"])
	}

	envelope := "{\"event_id\": \"evt-1\",\n \"topic\": \"notifications.ghostwispr.20261222150005.summary.ready\", \"payload\": \"{\\\"version\\\":\\\"1\\\"}\"}"
	nats.deliver(t, relay, envelope, 41)
	want := `{"event_id":"evt-1","topic":"notifications.ghostwispr.20261222150005.summary.ready","payload":"{\"version\":\"1\"}"}` + "\n"
	waitUntil(t, "the envelope is printed and answered done", func() bool {
		return run.stdout.String() == want && strings.Join(nats.answered(), ",") == "received,done"
	})

	if status := run.exited(t); status != 0 {
		t.Fatalf("exit %d at the end of its input, want 0; stderr: %s", status, run.stderr.String())
	}
	var deletes []string
	for _, call := range hub.received() {
		if call.method == http.MethodDelete {
			deletes = append(deletes, call.path)
		}
	}
	if strings.Join(deletes, " ") != "/v1/interests/"+session+" /v1/sessions/"+session {
		t.Fatalf("deletes %v, want its interests, then its registration", deletes)
	}
	if got := run.stdout.String(); got != want {
		t.Fatalf("stdout %q, want the one envelope %q alone", got, want)
	}
}

// TestEnvoyWatchIsUnknownWhenTheHubDoesNotServeIt fails if envoy-watch, when
// the hub does not admit its session, the listener does not register its topic
// or gives it no consumer, says anything but UNKNOWN, exits 0, or prints a
// line on its output, which a reader would take for an empty list of
// notifications; a session it registered it removes again.
func TestEnvoyWatchIsUnknownWhenTheHubDoesNotServeIt(t *testing.T) {
	runParallel(t)
	google := newUnitGoogleIdentity(t)
	broker := newUnitBroker(t)
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/settings" {
			_, _ = io.WriteString(w, `{"google_exchange_audience":"`+unitBrokerAudience+`"}`)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"the account is not listed"}`)
	}))
	t.Cleanup(refusing.Close)
	for _, row := range []struct {
		name, broker, says   string
		status               int
		answer               string
		natsRefuses, removes bool
	}{
		{name: "no broker named", says: "ENVOY_BROKER_URL", status: http.StatusOK, answer: registeredAnswer(`["notifications.ghostwispr.>"]`, consumerDelivery)},
		{name: "the broker refuses the trade", broker: refusing.URL, says: "not admitted", status: http.StatusOK, answer: registeredAnswer(`["notifications.ghostwispr.>"]`, consumerDelivery)},
		{name: "the hub's NATS refuses the token", broker: broker.URL, says: "not admitted", natsRefuses: true, status: http.StatusOK, answer: registeredAnswer(`["notifications.ghostwispr.>"]`, consumerDelivery)},
		{name: "the listener refuses the registration", broker: broker.URL, says: "not registered", status: http.StatusForbidden, answer: `{"error":"topic_not_in_project"}`},
		{name: "the listener stores no topic", broker: broker.URL, says: "not registered", status: http.StatusOK, answer: registeredAnswer(`[]`, consumerDelivery), removes: true},
		{name: "the listener gives no consumer", broker: broker.URL, says: "no delivery stream", status: http.StatusOK, answer: registeredAnswer(`["notifications.ghostwispr.>"]`, `{"mode":"core","reason":"no_grant"}`), removes: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			hub := newWatchHub(t, row.status, row.answer)
			run := startWatch(t, watchConfig(row.broker, hub.URL, google), newRelayNATS(t, row.natsRefuses))
			var status int
			select {
			case status = <-run.exit:
			case <-time.After(testWait):
				t.Fatalf("envoy-watch did not stop; stderr: %s", run.stderr.String())
			}
			stderr := run.stderr.String()
			if status == 0 || !strings.Contains(stderr, "envoy-watch: UNKNOWN: ") || !strings.Contains(stderr, row.says) || strings.Contains(stderr, "envoy-watch: watching ") {
				t.Fatalf("exit %d, stderr %q; want UNKNOWN naming %q, non-zero, and no watching line", status, stderr, row.says)
			}
			if out := run.stdout.String(); out != "" {
				t.Fatalf("stdout %q, want nothing", out)
			}
			var deletes int
			for _, call := range hub.received() {
				if call.method == http.MethodDelete {
					deletes++
				}
			}
			if row.removes && deletes != 2 {
				t.Fatalf("%d deletes, want the registration it made removed again: %+v", deletes, hub.received())
			}
		})
	}
}
