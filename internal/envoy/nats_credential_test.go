package envoy

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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
// credential fields, and answers one admit refuses with -ERR 'Authorization
// Violation' and a close, as nats-server answers a refused authorization. It
// answers every PING with PONG and records the subjects subscribed.
type fakeAuthNATS struct {
	listener net.Listener
	noNonce  bool

	mu    sync.Mutex
	admit func(natsConnect) bool
	// refusal is the -ERR text a refused CONNECT is answered with; empty is
	// nats-server's own, Authorization Violation.
	refusal  string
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
				if refusal == "" {
					refusal = "Authorization Violation"
				}
				_, _ = conn.Write([]byte("-ERR '" + refusal + "'\r\n"))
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

func (f *fakeAuthNATS) seen() (connects, admitted []natsConnect) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]natsConnect(nil), f.connects...), append([]natsConnect(nil), f.admitted...)
}

// fakeCredential is a session's broker credential (NATSCredential) whose
// answers a test sets: Fresh answers token until renewal, and then next; a
// proof is "proof:<token>:<nonce>", so a test reads which token and which
// connection it was signed for; Drop of the token held moves to replacement.
type fakeCredential struct {
	mu          sync.Mutex
	token       string
	expiry      time.Time
	renewal     time.Time
	next        string
	replacement string
	err         error
	fresh       int
	dropped     []string
}

func (c *fakeCredential) Fresh(context.Context) (string, time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fresh++
	if c.err != nil {
		return "", time.Time{}, c.err
	}
	if c.next != "" && !c.renewal.IsZero() && !time.Now().Before(c.renewal) {
		c.token, c.next, c.renewal = c.next, "", time.Time{}
	}
	return c.token, c.expiry, nil
}

func (c *fakeCredential) RenewalAt() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.renewal
}

func (c *fakeCredential) ConnectionProof(token, nonce string) (string, error) {
	if nonce == "" {
		return "", errors.New("fake credential: no nonce")
	}
	return "proof:" + token + ":" + nonce, nil
}

func (c *fakeCredential) Drop(token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dropped = append(c.dropped, token)
	if token == c.token && c.replacement != "" {
		c.token, c.replacement = c.replacement, ""
	}
}

func (c *fakeCredential) state() (fresh int, dropped []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fresh, append([]string(nil), c.dropped...)
}

// openCredentialSession opens a session named pi-session-1 on server and a
// fake listener, presenting credential when it is not nil, and closes it when
// the test ends.
func openCredentialSession(t *testing.T, server *fakeAuthNATS, credential NATSCredential) (*Session, *fakeListener, error) {
	t.Helper()
	fake, httpServer := newFakeListener(t)
	listener, err := NewListener(httpServer.URL, httpServer.Client())
	if err != nil {
		t.Fatal(err)
	}
	session, err := OpenSession(context.Background(), listener, &SessionConfig{
		SessionID: "pi-session-1", NATSURL: server.url(), Plugin: "ghost-wispr", Credential: credential,
	})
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
	if _, _, err := openCredentialSession(t, server, credential); err != nil {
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
	if _, _, err := openCredentialSession(t, server, nil); err != nil {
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
	session, _, err := openCredentialSession(t, server, credential)
	if err == nil || session != nil || !strings.Contains(err.Error(), "the broker refused the trade") {
		t.Fatalf("OpenSession = %v, %v; want the credential's error", session, err)
	}
	server.mu.Lock()
	dialled := server.n
	server.mu.Unlock()
	if dialled != 0 {
		t.Fatalf("the session dialled the hub %d times with no token, want none", dialled)
	}
}

// TestAHubWithNoAuthServiceGetsNoToken fails if a session with a credential
// connects to a hub that sends no nonce, as one with no auth service, whose
// CONNECT would be admitted on no credential while the session believed it
// presented its own.
func TestAHubWithNoAuthServiceGetsNoToken(t *testing.T) {
	server := newFakeAuthNATS(t, true)
	credential := &fakeCredential{token: "tok-1", expiry: time.Now().Add(time.Hour)}
	session, _, err := openCredentialSession(t, server, credential)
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
	session, _, err := openCredentialSession(t, server, credential)
	if err == nil || session != nil {
		t.Fatalf("OpenSession = %v, %v; want the hub's refusal", session, err)
	}
	if _, dropped := credential.state(); len(dropped) != 1 || dropped[0] != "tok-1" {
		t.Fatalf("dropped %q, want tok-1", dropped)
	}
	if _, _, err := openCredentialSession(t, server, credential); err != nil {
		t.Fatalf("the next OpenSession: %v", err)
	}
	if _, admitted := server.seen(); len(admitted) != 1 || admitted[0].Token != "tok-2" || admitted[0].Sig != proofSig("tok-2", admitted[0].Nonce) {
		t.Fatalf("admitted %+v, want tok-2 with its proof", admitted)
	}
}

// TestAHubErrorThatRepeatsTheTokenReachesNoError fails if a server's -ERR
// line that repeats the token its CONNECT presented reaches the error the open
// returns, which the voice logs at each retry. The rest of the server's words
// are the control: the error still names the refusal.
func TestAHubErrorThatRepeatsTheTokenReachesNoError(t *testing.T) {
	server := newFakeAuthNATS(t, false)
	server.deciding(func(natsConnect) bool { return false })
	server.mu.Lock()
	server.refusal = "Authorization Violation for tok-opaque-1"
	server.mu.Unlock()
	credential := &fakeCredential{token: "tok-opaque-1", expiry: time.Now().Add(time.Hour)}
	_, _, err := openCredentialSession(t, server, credential)
	if err == nil {
		t.Fatal("OpenSession succeeded with the CONNECT refused")
	}
	if strings.Contains(err.Error(), "tok-opaque-1") || !strings.Contains(err.Error(), "Authorization Violation for (withheld)") {
		t.Fatalf("OpenSession's error = %q, want the server's words with the token withheld", err)
	}
}

// TestTheSessionMovesToARenewedTokenBeforeTheOldLapses fails if the session's
// connection, once the credential's renewal moment passes and a renewed token
// lands, does not reconnect presenting that token with a proof over its new
// connection's nonce, before the hub ends the user it admitted for the old
// one; or if the session does not register again on the new connection.
func TestTheSessionMovesToARenewedTokenBeforeTheOldLapses(t *testing.T) {
	server := newFakeAuthNATS(t, false)
	credential := &fakeCredential{token: "tok-1", expiry: time.Now().Add(time.Hour), renewal: time.Now().Add(300 * time.Millisecond), next: "tok-2"}
	_, fake, err := openCredentialSession(t, server, credential)
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	waitUntil(t, "a connection presenting the renewed token", func() bool {
		_, admitted := server.seen()
		return len(admitted) == 2
	})
	_, admitted := server.seen()
	if admitted[0].Token != "tok-1" || admitted[1].Token != "tok-2" || admitted[1].Sig != proofSig("tok-2", admitted[1].Nonce) || admitted[1].Nonce == admitted[0].Nonce {
		t.Fatalf("admitted %+v, want tok-1 then tok-2 with its proof over the new connection's nonce", admitted)
	}
	waitUntil(t, "a registration on the new connection", func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return len(fake.bodies["/v1/interests/subscribe"]) >= 2
	})
}

// TestATokenTheHubRefusesTwiceIsDropped fails if a token the hub refused on
// two connections in a row, as one the broker ended, is presented again until
// it lapses, or if a token refused once is dropped. Once dropped, the next
// connection presents the credential's next token and is admitted.
func TestATokenTheHubRefusesTwiceIsDropped(t *testing.T) {
	server := newFakeAuthNATS(t, false)
	credential := &fakeCredential{token: "tok-1", expiry: time.Now().Add(time.Hour), replacement: "tok-2"}
	_, _, err := openCredentialSession(t, server, credential)
	if err != nil {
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

// TestRefusalsCountPerTokenAndAnAdmissionStartsThemOver holds the count the
// drop above rests on: one refusal of a token drops nothing; a second in a row
// of the same token drops it; a refusal of another token, or an admission,
// starts the count over; an error that is no refusal of the credential counts
// nothing.
func TestRefusalsCountPerTokenAndAnAdmissionStartsThemOver(t *testing.T) {
	source := &fakeCredential{token: "tok-1", expiry: time.Now().Add(time.Hour)}
	credential := newNATSCredential(source, nil)
	present := func(token string) {
		source.mu.Lock()
		source.token = token
		source.mu.Unlock()
		if _, err := credential.sign([]byte("nonce")); err != nil {
			t.Fatal(err)
		}
	}
	dropped := func() []string {
		_, d := source.state()
		return d
	}
	present("tok-1")
	credential.asyncError(nil, nil, nats.ErrAuthorization)
	if d := dropped(); len(d) != 0 {
		t.Fatalf("one refusal dropped %q", d)
	}
	credential.admitted()
	credential.asyncError(nil, nil, nats.ErrAuthorization)
	if d := dropped(); len(d) != 0 {
		t.Fatalf("a refusal after an admission dropped %q", d)
	}
	present("tok-2")
	credential.asyncError(nil, nil, nats.ErrAuthorization)
	if d := dropped(); len(d) != 0 {
		t.Fatalf("one refusal of another token dropped %q", d)
	}
	credential.asyncError(nil, nil, nats.ErrSlowConsumer)
	credential.asyncError(nil, nil, nats.ErrAuthorization)
	if d := dropped(); len(d) != 1 || d[0] != "tok-2" {
		t.Fatalf("two refusals in a row of tok-2 dropped %q, want tok-2", d)
	}
}

// TestAFailedTokenReadIsNotAskedAgainAtEachRedial fails if each redial nats.go
// makes, every two seconds while the broker cannot give a token, asks the
// broker again: inside the retry window a CONNECT fails at once with the last
// failure, and after it the credential is asked again.
func TestAFailedTokenReadIsNotAskedAgainAtEachRedial(t *testing.T) {
	source := &fakeCredential{err: errors.New("the broker is down")}
	now := time.Now()
	credential := newNATSCredential(source, nil)
	credential.now = func() time.Time { return now }
	for range 3 {
		if _, err := credential.sign([]byte("nonce")); err == nil || !strings.Contains(err.Error(), "the broker is down") {
			t.Fatalf("sign = %v, want the credential's failure", err)
		}
	}
	if fresh, _ := source.state(); fresh != 1 {
		t.Fatalf("three CONNECTs inside the retry window asked the credential %d times, want once", fresh)
	}
	now = now.Add(natsCredentialRetry)
	if _, err := credential.sign([]byte("nonce")); err == nil {
		t.Fatal("control: the credential still fails, so sign must too")
	}
	if fresh, _ := source.state(); fresh != 2 {
		t.Fatalf("a CONNECT after the retry window asked the credential %d times in all, want twice", fresh)
	}
	source.mu.Lock()
	source.err, source.token = nil, "tok-1"
	source.mu.Unlock()
	now = now.Add(natsCredentialRetry)
	if proof, err := credential.sign([]byte("nonce")); err != nil || string(proof) != "proof:tok-1:nonce" || credential.token() != "tok-1" {
		t.Fatalf("sign once the token can be had = %q, %v, token %q; want tok-1's proof", proof, err, credential.token())
	}
}

// TestABrokerDownAtARedialNeverFallsBackToNoCredential fails if, once the
// session's connection drops while its credential can give no token (the
// broker down, or refusing the unit), the session sends the hub any CONNECT,
// with no credential or another, which would make it the hub's shared
// credential-free user; or if, once a token can be had again, it does not
// connect presenting it.
func TestABrokerDownAtARedialNeverFallsBackToNoCredential(t *testing.T) {
	retry := natsCredentialRetry
	natsCredentialRetry = 500 * time.Millisecond
	t.Cleanup(func() { natsCredentialRetry = retry })
	server := newFakeAuthNATS(t, false)
	credential := &fakeCredential{token: "tok-1", expiry: time.Now().Add(time.Hour)}
	if _, _, err := openCredentialSession(t, server, credential); err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	credential.mu.Lock()
	credential.err = errors.New("the broker is down")
	credential.mu.Unlock()
	server.dropConnections()
	// The open asked twice: before it dialled, and for the CONNECT.
	waitUntil(t, "two redials the credential failed", func() bool {
		fresh, _ := credential.state()
		return fresh >= 4
	})
	time.Sleep(time.Second)
	if connects, _ := server.seen(); len(connects) != 1 {
		t.Fatalf("the server got CONNECTs %+v with the broker down, want the first alone", connects)
	}
	credential.mu.Lock()
	credential.err, credential.token = nil, "tok-2"
	credential.mu.Unlock()
	waitUntil(t, "a connection once a token can be had", func() bool {
		_, admitted := server.seen()
		return len(admitted) == 2
	})
	if _, admitted := server.seen(); admitted[1].Token != "tok-2" || admitted[1].Sig != proofSig("tok-2", admitted[1].Nonce) {
		t.Fatalf("admitted %+v, want tok-2 with its proof", admitted)
	}
}
