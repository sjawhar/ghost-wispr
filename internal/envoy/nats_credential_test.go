package envoy

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// natsConnect is one CONNECT a client sent, with the nonce its connection was
// sent: the credential fields a hub's auth service reads.
type natsConnect struct {
	Nonce string `json:"-"`
	Token string `json:"auth_token"`
	Sig   string `json:"sig"`
	JWT   string `json:"jwt"`
	Name  string `json:"name"`
}

// fakeAuthNATS is a NATS server that decides each CONNECT as a hub behind an
// auth service does: it sends each connection a nonce of its own (none when
// noNonce is set, as a hub with no auth service), records each CONNECT's
// credential fields, and answers one admit refuses with -ERR and a close, as
// nats-server answers a refused authorization. It answers every PING with
// PONG and records the subjects subscribed.
type fakeAuthNATS struct {
	listener net.Listener
	noNonce  bool

	mu    sync.Mutex
	admit func(natsConnect) bool
	// refusal is the -ERR text a refused CONNECT is answered with; nil is
	// nats-server's own, Authorization Violation.
	refusal  func(natsConnect) string
	connects []natsConnect
	admitted []natsConnect
	conns    []net.Conn
	subs     []string
	n        int
}

func newFakeAuthNATS(t *testing.T, noNonce bool) *fakeAuthNATS {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &fakeAuthNATS{listener: listener, noNonce: noNonce}
	t.Cleanup(func() {
		_ = listener.Close()
		server.dropConnections()
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go server.serve(conn)
		}
	}()
	return server
}

func (f *fakeAuthNATS) url() string { return "nats://" + f.listener.Addr().String() }

func (f *fakeAuthNATS) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	f.mu.Lock()
	f.n++
	nonce := ""
	if !f.noNonce {
		nonce = fmt.Sprintf("nonce-%d", f.n)
	}
	f.conns = append(f.conns, conn)
	f.mu.Unlock()
	info := map[string]any{"server_id": "fake-auth", "version": "2.10.0", "proto": 1, "max_payload": 1048576, "headers": true, "auth_required": true}
	if nonce != "" {
		info["nonce"] = nonce
	}
	encoded, _ := json.Marshal(info)
	if _, err := conn.Write([]byte("INFO " + string(encoded) + "\r\n")); err != nil {
		return
	}
	lines := bufio.NewScanner(conn)
	lines.Buffer(make([]byte, 64*1024), 1<<20)
	for lines.Scan() {
		line := lines.Text()
		switch {
		case strings.HasPrefix(line, "CONNECT "):
			var connect natsConnect
			_ = json.Unmarshal([]byte(strings.TrimPrefix(line, "CONNECT ")), &connect)
			connect.Nonce = nonce
			f.mu.Lock()
			f.connects = append(f.connects, connect)
			admit, refusal := f.admit, f.refusal
			f.mu.Unlock()
			if admit != nil && !admit(connect) {
				text := "Authorization Violation"
				if refusal != nil {
					text = refusal(connect)
				}
				_, _ = conn.Write([]byte("-ERR '" + text + "'\r\n"))
				return
			}
			f.mu.Lock()
			f.admitted = append(f.admitted, connect)
			f.mu.Unlock()
		case strings.HasPrefix(line, "PING"):
			if _, err := conn.Write([]byte("PONG\r\n")); err != nil {
				return
			}
		case strings.HasPrefix(line, "SUB "):
			f.mu.Lock()
			f.subs = append(f.subs, strings.Fields(line)[1])
			f.mu.Unlock()
		}
	}
}

// deciding has the server decide each later CONNECT with admit.
func (f *fakeAuthNATS) deciding(admit func(natsConnect) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.admit = admit
}

// refusing has the server answer each CONNECT it refuses with refusal's text.
func (f *fakeAuthNATS) refusing(refusal func(natsConnect) string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refusal = refusal
}

// dropConnections closes every connection the server has, as a server that
// ends a user whose authorization expired does.
func (f *fakeAuthNATS) dropConnections() {
	f.mu.Lock()
	conns := f.conns
	f.conns = nil
	f.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
}

// send writes line to every connection the server has.
func (f *fakeAuthNATS) send(line string) {
	f.mu.Lock()
	conns := append([]net.Conn(nil), f.conns...)
	f.mu.Unlock()
	for _, conn := range conns {
		_, _ = conn.Write([]byte(line))
	}
}

func (f *fakeAuthNATS) seen() (connects, admitted []natsConnect) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]natsConnect(nil), f.connects...), append([]natsConnect(nil), f.admitted...)
}

// dials is how many connections the server accepted.
func (f *fakeAuthNATS) dials() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n
}

// fakeCredential is a session's broker credential (NATSCredential) whose
// answers a test sets: Fresh answers token, and next once renewal has passed;
// Held answers the token held the same way, and nothing with no token, and
// counts its reads, one at each of a keeper's wakes; a proof is
// "proof:<token>:<nonce>", so a test reads which token and which connection
// it was signed for; Drop of the token held moves to replacement, or to no
// token.
type fakeCredential struct {
	mu          sync.Mutex
	token       string
	expiry      time.Time
	renewal     time.Time
	next        string
	replacement string
	err         error
	fresh       int
	held        int
	dropped     []string
}

// renewed moves to next when renewal has passed. The caller holds c.mu.
func (c *fakeCredential) renewed() {
	if c.next != "" && !c.renewal.IsZero() && !time.Now().Before(c.renewal) {
		c.token, c.next, c.renewal = c.next, "", time.Time{}
	}
}

func (c *fakeCredential) Fresh(context.Context) (string, time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fresh++
	if c.err != nil {
		return "", time.Time{}, c.err
	}
	c.renewed()
	return c.token, c.expiry, nil
}

func (c *fakeCredential) RenewalAt() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.renewal
}

func (c *fakeCredential) Held(context.Context) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.held++
	if c.token == "" {
		return "", false
	}
	c.renewed()
	return c.token, true
}

func (c *fakeCredential) ConnectionProof(token, nonce string) (string, error) {
	if nonce == "" {
		return "", errors.New("fake credential: no nonce")
	}
	return "proof:" + token + ":" + nonce, nil
}

func (c *fakeCredential) Drop(token string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if token == "" || token != c.token {
		return false
	}
	c.dropped = append(c.dropped, token)
	c.token, c.replacement = c.replacement, ""
	return true
}

func (c *fakeCredential) state() (fresh int, dropped []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fresh, append([]string(nil), c.dropped...)
}

// heldReads is how many times Held was read.
func (c *fakeCredential) heldReads() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.held
}

// set changes the credential under its lock.
func (c *fakeCredential) set(change func(c *fakeCredential)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	change(c)
}

// lockedLog is a log destination the test reads while the session writes it.
type lockedLog struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// testCredentialRetry is the window after a failed token read the tests give
// a session, so a redial asks again within a test's patience.
const testCredentialRetry = 100 * time.Millisecond

// openCredentialSession opens a session named pi-session-1 on server and a
// fake listener, presenting credential when it is not nil, logging to log
// when it is not nil, and closes it when the test ends.
func openCredentialSession(t *testing.T, server *fakeAuthNATS, credential NATSCredential, log *lockedLog) (*Session, *fakeListener, error) {
	t.Helper()
	fake, httpServer := newFakeListener(t)
	listener, err := NewListener(httpServer.URL, httpServer.Client())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &SessionConfig{
		SessionID: "pi-session-1", NATSURL: server.url(), Plugin: "ghost-wispr", Credential: credential,
		credentialRetry: testCredentialRetry,
	}
	if log != nil {
		cfg.Logger = slog.New(slog.NewTextHandler(log, nil))
	}
	session, err := OpenSession(context.Background(), listener, cfg)
	if session != nil {
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = session.Close(ctx)
		})
	}
	return session, fake, err
}

// waitUntil waits up to 15 s for done.
func waitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func proofSig(token, nonce string) string {
	return base64.RawURLEncoding.EncodeToString([]byte("proof:" + token + ":" + nonce))
}

// TestTheSessionPresentsItsBrokerTokenWithAProofOverTheServersNonce fails if
// the session's NATS CONNECT, with a credential, does not carry the token as
// its token and, as its signature, the proof of that token over the nonce the
// server sent that connection, beside the placeholder user JWT that has
// nats.go sign the nonce at all (legion's natscred.Session): the hub's auth
// service admits nothing else as the session, and a client presenting no
// credential becomes the hub's shared credential-free user.
func TestTheSessionPresentsItsBrokerTokenWithAProofOverTheServersNonce(t *testing.T) {
	server := newFakeAuthNATS(t, false)
	credential := &fakeCredential{token: "tok-1", expiry: time.Now().Add(time.Hour)}
	if _, _, err := openCredentialSession(t, server, credential, nil); err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	connects, _ := server.seen()
	if len(connects) != 1 {
		t.Fatalf("the server got %d CONNECTs, want 1", len(connects))
	}
	got := connects[0]
	if got.Nonce == "" || got.Token != "tok-1" || got.JWT != "-" || got.Sig != proofSig("tok-1", got.Nonce) {
		t.Fatalf("CONNECT token %q jwt %q sig %q for nonce %q; want tok-1, -, and the proof of tok-1 over that nonce", got.Token, got.JWT, got.Sig, got.Nonce)
	}
	server.mu.Lock()
	subs := append([]string(nil), server.subs...)
	server.mu.Unlock()
	if len(subs) != 1 || subs[0] != DeliverSubjectPrefix+"pi-session-1" {
		t.Fatalf("subscribed to %q, want the session's own relay subject alone", subs)
	}
}

// TestASessionWithNoCredentialPresentsNone is the control of the test above:
// with no credential, as a unit that names no broker, the CONNECT carries no
// token, signature or user JWT, as before.
func TestASessionWithNoCredentialPresentsNone(t *testing.T) {
	server := newFakeAuthNATS(t, false)
	if _, _, err := openCredentialSession(t, server, nil, nil); err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	connects, _ := server.seen()
	if len(connects) != 1 || connects[0].Token != "" || connects[0].Sig != "" || connects[0].JWT != "" {
		t.Fatalf("CONNECTs %+v, want one with no credential", connects)
	}
}

// TestASessionWhoseTokenCannotBeHadDialsNothing fails if a session whose
// credential has no token, as one whose broker refuses the unit or cannot be
// reached, dials the hub anyway, where it would connect as the shared
// credential-free user, or opens at all.
func TestASessionWhoseTokenCannotBeHadDialsNothing(t *testing.T) {
	server := newFakeAuthNATS(t, false)
	credential := &fakeCredential{err: errors.New("the broker refused the trade")}
	session, _, err := openCredentialSession(t, server, credential, nil)
	if err == nil || session != nil || !strings.Contains(err.Error(), "the broker refused the trade") {
		t.Fatalf("OpenSession = %v, %v; want the credential's error", session, err)
	}
	if n := server.dials(); n != 0 {
		t.Fatalf("the session dialled the hub %d times with no token, want none", n)
	}
}

// TestAHubWithNoAuthServiceGetsNoToken fails if a session with a credential
// connects to a hub that sends no nonce, as one with no auth service, whose
// CONNECT would be admitted on no credential while the session believed it
// presented its own; or if an open that failed for that drops its token.
func TestAHubWithNoAuthServiceGetsNoToken(t *testing.T) {
	server := newFakeAuthNATS(t, true)
	credential := &fakeCredential{token: "tok-1", expiry: time.Now().Add(time.Hour)}
	session, _, err := openCredentialSession(t, server, credential, nil)
	if err == nil || session != nil || !strings.Contains(err.Error(), "nonce") {
		t.Fatalf("OpenSession = %v, %v; want a refusal that names the missing nonce", session, err)
	}
	if connects, _ := server.seen(); len(connects) != 0 {
		t.Fatalf("the server got CONNECTs %+v, want none", connects)
	}
	if _, dropped := credential.state(); len(dropped) != 0 {
		t.Fatalf("an open that failed for no refusal dropped %q", dropped)
	}
}

// TestAnOpenTheHubRefusesDropsItsToken fails if an open whose CONNECT the hub
// refused keeps the token it presented, so each retry of the voice's open
// presents a token the broker ended until it lapses; or if the next open does
// not present the credential's next token. The test above is its control: an
// open that fails for another reason drops nothing.
func TestAnOpenTheHubRefusesDropsItsToken(t *testing.T) {
	server := newFakeAuthNATS(t, false)
	server.deciding(func(connect natsConnect) bool { return connect.Token != "tok-1" })
	credential := &fakeCredential{token: "tok-1", expiry: time.Now().Add(time.Hour), replacement: "tok-2"}
	session, _, err := openCredentialSession(t, server, credential, nil)
	if err == nil || session != nil || !errors.Is(err, nats.ErrAuthorization) {
		t.Fatalf("OpenSession = %v, %v; want the hub's refusal, as nats.ErrAuthorization", session, err)
	}
	if _, dropped := credential.state(); len(dropped) != 1 || dropped[0] != "tok-1" {
		t.Fatalf("dropped %q, want tok-1", dropped)
	}
	if _, _, err := openCredentialSession(t, server, credential, nil); err != nil {
		t.Fatalf("the next OpenSession: %v", err)
	}
	if _, admitted := server.seen(); len(admitted) != 1 || admitted[0].Token != "tok-2" || admitted[0].Sig != proofSig("tok-2", admitted[0].Nonce) {
		t.Fatalf("admitted %+v, want tok-2 with its proof", admitted)
	}
}

// TestARefusalThatRepeatsTheCredentialReachesNoError fails if a server's -ERR
// line that repeats the token and the proof its CONNECT presented reaches the
// error the open returns, which the voice logs at each retry; or if the error
// loses the refusal's class, which drops the token. nats.go returns that line
// whole, and a server is free to put a CONNECT's fields in it.
func TestARefusalThatRepeatsTheCredentialReachesNoError(t *testing.T) {
	server := newFakeAuthNATS(t, false)
	server.deciding(func(natsConnect) bool { return false })
	server.refusing(func(connect natsConnect) string {
		return "Authorization Violation for " + connect.Token + " signed " + connect.Sig
	})
	credential := &fakeCredential{token: "tok-opaque-1", expiry: time.Now().Add(time.Hour)}
	_, _, err := openCredentialSession(t, server, credential, nil)
	if err == nil {
		t.Fatal("OpenSession succeeded with the CONNECT refused")
	}
	connects, _ := server.seen()
	if len(connects) != 1 || connects[0].Sig == "" {
		t.Fatalf("control: CONNECTs %+v, want one that presented a proof", connects)
	}
	for _, secret := range []string{"tok-opaque-1", connects[0].Sig} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("OpenSession's error %q holds %q", err, secret)
		}
	}
	if !errors.Is(err, nats.ErrAuthorization) || !strings.Contains(err.Error(), "authorization violation") {
		t.Errorf("OpenSession's error = %q, want the refusal's class in nats.go's own words", err)
	}
	if _, dropped := credential.state(); len(dropped) != 1 || dropped[0] != "tok-opaque-1" {
		t.Errorf("dropped %q, want the refused token", dropped)
	}
}

// TestServerTextOnALiveConnectionReachesNoLog fails if bytes a server sends on
// the session's live connection, which nats.go's parser quotes in the error
// its disconnect reports, reach the session's log while they repeat the
// token and the proof its CONNECT presented. The log line itself is the
// control: the disconnect is still logged.
func TestServerTextOnALiveConnectionReachesNoLog(t *testing.T) {
	server := newFakeAuthNATS(t, false)
	credential := &fakeCredential{token: "tok-opaque-1", expiry: time.Now().Add(time.Hour)}
	var log lockedLog
	if _, _, err := openCredentialSession(t, server, credential, &log); err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	connects, _ := server.seen()
	if len(connects) != 1 || connects[0].Sig == "" {
		t.Fatalf("control: CONNECTs %+v, want one that presented a proof", connects)
	}
	server.send("XYZZY " + connects[0].Token + " " + connects[0].Sig + "\r\n")
	waitUntil(t, "the disconnect's log line", func() bool { return strings.Contains(log.String(), "lost its NATS connection") })
	text := log.String()
	for _, secret := range []string{"tok-opaque-1", connects[0].Sig} {
		if strings.Contains(text, secret) {
			t.Errorf("the session's log holds %q: %s", secret, text)
		}
	}
	if !strings.Contains(text, "withheld") {
		t.Errorf("the disconnect's log line does not say its text was withheld: %s", text)
	}
}

// TestTheSessionMovesToARenewedTokenBeforeTheOldLapses fails if the session's
// connection, once the credential's renewal comes due after it was admitted
// and a renewed token lands, does not reconnect presenting that token with a
// proof over its new connection's nonce, before the hub ends the user it
// admitted for the old one; or if the session does not register again on the
// new connection.
func TestTheSessionMovesToARenewedTokenBeforeTheOldLapses(t *testing.T) {
	server := newFakeAuthNATS(t, false)
	credential := &fakeCredential{token: "tok-1", expiry: time.Now().Add(time.Hour)}
	_, fake, err := openCredentialSession(t, server, credential, nil)
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	if _, admitted := server.seen(); len(admitted) != 1 || admitted[0].Token != "tok-1" {
		t.Fatalf("control: admitted %+v before the renewal, want tok-1 alone", admitted)
	}
	credential.set(func(c *fakeCredential) { c.renewal, c.next = time.Now(), "tok-2" })
	waitUntil(t, "a connection presenting the renewed token", func() bool {
		_, admitted := server.seen()
		return len(admitted) == 2
	})
	_, admitted := server.seen()
	if admitted[1].Token != "tok-2" || admitted[1].Sig != proofSig("tok-2", admitted[1].Nonce) || admitted[1].Nonce == admitted[0].Nonce {
		t.Fatalf("admitted %+v, want tok-1 then tok-2 with its proof over the new connection's nonce", admitted)
	}
	waitUntil(t, "a registration on the new connection", func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return len(fake.bodies["/v1/interests/subscribe"]) >= 2
	})
}

// TestTheKeeperRenewsNothingWithNoTokenDue fails if the session's keeper, once
// the token it would renew is dropped while it sleeps, asks the credential for
// a token, which would trade for one nobody holds, or reconnects the
// connection.
func TestTheKeeperRenewsNothingWithNoTokenDue(t *testing.T) {
	server := newFakeAuthNATS(t, false)
	credential := &fakeCredential{token: "tok-1", expiry: time.Now().Add(time.Hour)}
	if _, _, err := openCredentialSession(t, server, credential, nil); err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	before, _ := credential.state()
	credential.set(func(c *fakeCredential) { c.token, c.renewal, c.next = "", time.Now(), "tok-2" })
	time.Sleep(10 * testCredentialRetry) // ten of the keeper's wakes
	if fresh, _ := credential.state(); fresh != before || server.dials() != 1 {
		t.Fatalf("the keeper asked for %d tokens and the session dialled %d times, want none and one", fresh-before, server.dials())
	}
}

// TestTheSessionMovesToATokenRenewedElsewhere fails if the session's keeper,
// once the credential holds a token the connection has not presented, as one
// the session's HTTP calls renewed before the keeper's own renewal came due,
// leaves the connection on the old token until the hub ends its user, instead
// of reconnecting presenting the token held.
func TestTheSessionMovesToATokenRenewedElsewhere(t *testing.T) {
	server := newFakeAuthNATS(t, false)
	credential := &fakeCredential{token: "tok-1", expiry: time.Now().Add(time.Hour)}
	if _, _, err := openCredentialSession(t, server, credential, nil); err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	credential.set(func(c *fakeCredential) { c.token = "tok-2" })
	waitUntil(t, "a connection presenting the token held", func() bool {
		_, admitted := server.seen()
		return len(admitted) == 2
	})
	if _, admitted := server.seen(); admitted[0].Token != "tok-1" || admitted[1].Token != "tok-2" || admitted[1].Sig != proofSig("tok-2", admitted[1].Nonce) {
		t.Fatalf("admitted %+v, want tok-1 then tok-2 with its proof", admitted)
	}
}

// fakeKeptConn is a session's NATS connection as its keeper holds it
// (keptConn): it reads connected as a test sets it, runs reading, when set,
// as the keeper reads its state, and counts the reconnects forced.
type fakeKeptConn struct {
	mu        sync.Mutex
	connected bool
	reading   func()
	forced    int
}

func (f *fakeKeptConn) IsConnected() bool {
	f.mu.Lock()
	connected, reading := f.connected, f.reading
	f.mu.Unlock()
	if reading != nil {
		reading()
	}
	return connected
}

func (f *fakeKeptConn) ForceReconnect() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forced++
	return nil
}

func (f *fakeKeptConn) reconnectsForced() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.forced
}

// TestTheKeeperLeavesARedialToItsDial fails if the session's keeper, once the
// credential holds a token the connection has not presented, forces a
// reconnect of a connection that is not connected: nats.go is redialling it
// with a dial that takes the token held, and a reconnect forced there ends the
// connection that redial opens as soon as the hub admits it, and dials again.
// It fails too if the keeper reads the token presented before the
// connection's state: nats.go holds the connection through a redial's dial
// and CONNECT, so a redial admitted while the keeper waits to read that state
// would be reconnected again. A connection the hub admitted on the old token
// is the control: the keeper moves it.
func TestTheKeeperLeavesARedialToItsDial(t *testing.T) {
	for _, tc := range []struct {
		name       string
		conn       func(credential *natsCredential) *fakeKeptConn
		wantForced bool
	}{
		{"a connection being redialled", func(*natsCredential) *fakeKeptConn {
			return &fakeKeptConn{}
		}, false},
		{"a redial admitted as the keeper reads the connection", func(credential *natsCredential) *fakeKeptConn {
			return &fakeKeptConn{connected: true, reading: func() {
				// The redial's CONNECT signs for the token its dial took. A
				// sign that failed would leave tok-1 presented, and the
				// keeper would move the connection: the test fails.
				credential.mu.Lock()
				credential.pending = "tok-2"
				credential.mu.Unlock()
				_, _ = credential.sign([]byte("nonce-2"))
			}}
		}, false},
		{"control: a connection admitted on the old token", func(*natsCredential) *fakeKeptConn {
			return &fakeKeptConn{connected: true}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &fakeCredential{token: "tok-2", expiry: time.Now().Add(time.Hour)}
			credential := newNATSCredential(source, nil, testCredentialRetry)
			credential.presented = "tok-1"
			conn := tc.conn(credential)
			stop, kept := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(kept)
				credential.keep(context.Background(), stop, conn)
			}()
			t.Cleanup(func() {
				close(stop)
				<-kept
			})
			if tc.wantForced {
				waitUntil(t, "a reconnect forced", func() bool { return conn.reconnectsForced() > 0 })
				return
			}
			// Each wake reads the token held after the wake before it decided.
			waitUntil(t, "three of the keeper's wakes", func() bool { return source.heldReads() >= 3 })
			if n := conn.reconnectsForced(); n != 0 {
				t.Fatalf("the keeper forced %d reconnects, want none", n)
			}
		})
	}
}

// TestATokenTheHubRefusesTwiceIsDropped fails if a token the hub refused on
// two connections in a row, as one the broker ended, is presented again until
// it lapses, or if a token refused once is dropped. Once dropped, the next
// connection presents the credential's next token and is admitted.
func TestATokenTheHubRefusesTwiceIsDropped(t *testing.T) {
	server := newFakeAuthNATS(t, false)
	credential := &fakeCredential{token: "tok-1", expiry: time.Now().Add(time.Hour), replacement: "tok-2"}
	if _, _, err := openCredentialSession(t, server, credential, nil); err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	server.deciding(func(connect natsConnect) bool { return connect.Token != "tok-1" })
	server.dropConnections()
	waitUntil(t, "a connection admitted on the next token", func() bool {
		_, admitted := server.seen()
		return len(admitted) == 2
	})
	connects, admitted := server.seen()
	refused := 0
	for _, connect := range connects[1:] {
		if connect.Token == "tok-1" {
			refused++
		}
	}
	if refused != 2 || admitted[1].Token != "tok-2" {
		t.Fatalf("CONNECTs %+v; want tok-1 refused twice, then tok-2 admitted", connects)
	}
	if _, dropped := credential.state(); len(dropped) != 1 || dropped[0] != "tok-1" {
		t.Fatalf("dropped %q, want tok-1 once", dropped)
	}
}

// handshake has h read the server's INFO, write its CONNECT, and read the
// server's lines in answer, as nats.go does.
func handshake(h *handshakeConn, lines ...string) {
	h.observe([]byte(`INFO {"server_id":"fake","nonce":"n"}` + "\r\n"))
	h.wrote([]byte(`CONNECT {"auth_token":"` + h.token + `"}` + "\r\nPING\r\n"))
	h.observe([]byte(strings.Join(lines, "\r\n") + "\r\n"))
}

// TestBytesBeforeTheCONNECTCountForNothing fails if a server's lines that come
// before the connection wrote its CONNECT, which nats.go rejects or reads as
// the server's INFO, and which no token was presented for, count a refusal of
// the dial's token or reset the count. A refusal read after the CONNECT is the
// control: it counts.
func TestBytesBeforeTheCONNECTCountForNothing(t *testing.T) {
	source := &fakeCredential{token: "tok-1", expiry: time.Now().Add(time.Hour)}
	credential := newNATSCredential(source, slog.New(slog.DiscardHandler), testCredentialRetry)
	refused := []byte("-ERR 'Authorization Violation'\r\n")
	for range 2 {
		(&handshakeConn{credential: credential, token: "tok-1"}).observe(refused)
	}
	if _, dropped := source.state(); len(dropped) != 0 {
		t.Fatalf("two refusals read before any CONNECT dropped %q", dropped)
	}
	handshake(&handshakeConn{credential: credential, token: "tok-1"}, string(refused[:len(refused)-2]))
	(&handshakeConn{credential: credential, token: "tok-1"}).observe([]byte("PONG\r\n")) // before a CONNECT: no admission
	handshake(&handshakeConn{credential: credential, token: "tok-1"}, string(refused[:len(refused)-2]))
	if _, dropped := source.state(); len(dropped) != 1 || dropped[0] != "tok-1" {
		t.Fatalf("two refusals after CONNECTs, a PONG before any between them, dropped %q, want tok-1", dropped)
	}
}

// TestRefusalsCountPerTokenAndOneDropPerOutage holds the count the drops above
// rest on, as legion's envoy-client counts (brokerTokenRefusals), with each
// refusal counted against the token of the dial that made it: one refusal of
// a token drops nothing; a second of the same token drops it; a refusal of
// another token starts the count over; after a drop no token is dropped again
// until a connection is admitted, so an auth service that refuses every token
// costs one trade for its outage; an admission starts the count over. An -ERR
// other than a refusal of the credential, such as an admitted user's expiry,
// counts nothing, and neither does an error nats.go reports to the error
// handler, which comes after a later dial may have taken another token.
func TestRefusalsCountPerTokenAndOneDropPerOutage(t *testing.T) {
	source := &fakeCredential{expiry: time.Now().Add(time.Hour)}
	credential := newNATSCredential(source, slog.New(slog.DiscardHandler), testCredentialRetry)
	dial := func(token string) *handshakeConn {
		source.set(func(c *fakeCredential) { c.token = token })
		return &handshakeConn{credential: credential, token: token}
	}
	dropped := func() []string {
		_, d := source.state()
		return d
	}
	refused := "-ERR 'Authorization Violation'"

	early := dial("tok-1")
	later := dial("tok-2") // a later dial took tok-2 before the first's refusal was read
	handshake(early, refused)
	handshake(later, refused)
	if d := dropped(); len(d) != 0 {
		t.Fatalf("one refusal each of tok-1 and tok-2 dropped %q", d)
	}
	credential.asyncError(nil, nil, nats.ErrAuthorization) // reported late: counts nothing
	handshake(dial("tok-2"), "-ERR 'Authentication Expired'")
	if d := dropped(); len(d) != 0 {
		t.Fatalf("an expiry and a late report counted as refusals of tok-2: dropped %q", d)
	}
	handshake(dial("tok-2"), refused)
	if d := dropped(); len(d) != 1 || d[0] != "tok-2" {
		t.Fatalf("two refusals of tok-2 dropped %q, want tok-2", d)
	}
	handshake(dial("tok-3"), refused)
	handshake(dial("tok-3"), refused)
	if d := dropped(); len(d) != 1 {
		t.Fatalf("a second drop in one outage: dropped %q, want tok-2 alone", d)
	}
	admittedConn := dial("tok-3")
	handshake(admittedConn, "+OK", "PONG", refused) // bytes after the answer pass unread
	handshake(dial("tok-3"), refused)
	if d := dropped(); len(d) != 1 {
		t.Fatalf("one refusal after an admission dropped %q", d)
	}
	handshake(dial("tok-3"), refused)
	if d := dropped(); len(d) != 2 || d[1] != "tok-3" {
		t.Fatalf("two refusals of tok-3 after an admission dropped %q, want tok-2 then tok-3", d)
	}
}

// TestAFailedTokenReadIsNotAskedAgainAtEachRedial fails if each dial nats.go
// makes, every two seconds while the broker cannot give a token, asks the
// broker again: inside the retry window a dial fails at once with the last
// failure, and after it the credential is asked again.
func TestAFailedTokenReadIsNotAskedAgainAtEachRedial(t *testing.T) {
	source := &fakeCredential{err: errors.New("the broker is down")}
	now := time.Now()
	credential := newNATSCredential(source, nil, defaultCredentialRetry)
	credential.now = func() time.Time { return now }
	for range 3 {
		if _, err := credential.take(); err == nil || !strings.Contains(err.Error(), "the broker is down") {
			t.Fatalf("take = %v, want the credential's failure", err)
		}
	}
	if fresh, _ := source.state(); fresh != 1 {
		t.Fatalf("three takes inside the retry window asked the credential %d times, want once", fresh)
	}
	now = now.Add(defaultCredentialRetry)
	if _, err := credential.take(); err == nil {
		t.Fatal("control: the credential still fails, so take must too")
	}
	if fresh, _ := source.state(); fresh != 2 {
		t.Fatalf("a take after the retry window asked the credential %d times in all, want twice", fresh)
	}
	source.set(func(c *fakeCredential) { c.err, c.token = nil, "tok-1" })
	now = now.Add(defaultCredentialRetry)
	if token, err := credential.take(); err != nil || token != "tok-1" {
		t.Fatalf("take once the token can be had = %q, %v; want tok-1", token, err)
	}
}

// TestADialOpensNoSocketWithNoTokenAndClosesTheOneItDialledLast fails if a
// dial with no token opens a socket, where a CONNECT could only be unsigned,
// or if a dial leaves the connection it dialled before open: nats.go dials
// only to replace that one, and leaves the socket of a redial whose CONNECT
// failed open behind it. The connection a dial returns is the control: it
// stays open.
func TestADialOpensNoSocketWithNoTokenAndClosesTheOneItDialledLast(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var accepted []net.Conn
	t.Cleanup(func() {
		_ = listener.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range accepted {
			_ = conn.Close()
		}
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			accepted = append(accepted, conn)
			mu.Unlock()
		}
	}()
	accepts := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(accepted)
	}
	source := &fakeCredential{token: "tok-1", expiry: time.Now().Add(time.Hour)}
	credential := newNATSCredential(source, nil, testCredentialRetry)
	addr := listener.Addr().String()
	first, err := credential.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	second, err := credential.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "both dials accepted", func() bool { return accepts() == 2 })
	if _, err := first.Write([]byte("x")); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("writing on the connection dialled before = %v, want net.ErrClosed", err)
	}
	if _, err := second.Write([]byte("x")); err != nil {
		t.Fatalf("control: writing on the connection dialled last = %v", err)
	}
	source.set(func(c *fakeCredential) { c.err = errors.New("the broker is down") })
	if conn, err := credential.Dial("tcp", addr); err == nil || conn != nil {
		t.Fatalf("a dial with no token = %v, %v; want the credential's failure", conn, err)
	}
	time.Sleep(100 * time.Millisecond)
	if n := accepts(); n != 2 {
		t.Fatalf("the server accepted %d connections, want the two dialled with a token", n)
	}
}

// TestABrokerDownAtARedialNeverFallsBackToNoCredential fails if, once the
// session's connection drops while its credential can give no token (the
// broker down, or refusing the unit), the session opens a connection to the
// hub at all, where its CONNECT could carry no credential or another, which
// would make it the hub's shared credential-free user; or if, once a token can
// be had again, it does not connect presenting it.
func TestABrokerDownAtARedialNeverFallsBackToNoCredential(t *testing.T) {
	server := newFakeAuthNATS(t, false)
	credential := &fakeCredential{token: "tok-1", expiry: time.Now().Add(time.Hour)}
	if _, _, err := openCredentialSession(t, server, credential, nil); err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	credential.set(func(c *fakeCredential) { c.err = errors.New("the broker is down") })
	server.dropConnections()
	// The open asked twice, before it dialled and at its dial; two redials
	// asked again, each past the retry window.
	waitUntil(t, "two redials the credential failed", func() bool {
		fresh, _ := credential.state()
		return fresh >= 4
	})
	if n := server.dials(); n != 1 {
		t.Fatalf("the session opened %d connections with the broker down, want the first alone", n)
	}
	if connects, _ := server.seen(); len(connects) != 1 {
		t.Fatalf("the server got CONNECTs %+v with the broker down, want the first alone", connects)
	}
	credential.set(func(c *fakeCredential) { c.err, c.token = nil, "tok-2" })
	waitUntil(t, "a connection once a token can be had", func() bool {
		_, admitted := server.seen()
		return len(admitted) == 2
	})
	if _, admitted := server.seen(); admitted[1].Token != "tok-2" || admitted[1].Sig != proofSig("tok-2", admitted[1].Nonce) {
		t.Fatalf("admitted %+v, want tok-2 with its proof", admitted)
	}
}

// TestNATSErrorsAreDescribedWithoutServerText holds describeNATSError: a
// refusal's line keeps its class in nats.go's words whatever follows it; this
// package's credential failures, the network's and the end of a stream print
// whole; any other text is withheld and names its type.
func TestNATSErrorsAreDescribedWithoutServerText(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{errors.New("nats: authorization violation for tok-opaque-1"), nats.ErrAuthorization.Error()},
		{fmt.Errorf("%w: subject tok-opaque-1", nats.ErrPermissionViolation), nats.ErrPermissionViolation.Error()},
		{&credentialError{errors.New("envoy: no broker token for the NATS connection: down")}, "envoy: no broker token for the NATS connection: down"},
		{&net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}, "read tcp: connection reset by peer"},
		{errors.New("nats: Parse Error [0]: 'XYZZY tok-opaque-1'"), errNATSServerText.Error() + " (*errors.errorString)"},
	} {
		if got := describeNATSError(tc.err); got == nil || got.Error() != tc.want {
			t.Errorf("describeNATSError(%q) = %v, want %q", tc.err, got, tc.want)
		}
	}
}
