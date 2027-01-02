package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	stdlog "log"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/calendar"
	"github.com/sjawhar/ghost-wispr/internal/call"
)

// The Pi's name, BRIDGE_PI_NAME, and the audience of the bridge's ID token,
// BRIDGE_PI_AUDIENCE, in the link's tests, as mainTestEnv gives them.
const (
	linkPiName   = "pi.example.com"
	linkAudience = "https://pi.example.com"
)

// linkCA is a test certificate authority, and the roots that trust it.
type linkCA struct {
	key   *ecdsa.PrivateKey
	cert  *x509.Certificate
	roots *x509.CertPool
}

func newLinkCA(t *testing.T) *linkCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "link test CA"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageCertSign,
		IsCA:         true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	return &linkCA{key: key, cert: cert, roots: roots}
}

// leaf is a server certificate for name alone, signed by the CA.
func (ca *linkCA) leaf(t *testing.T, name string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: name},
		DNSNames:     []string{name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// linkPi is a fake Pi's Serve on TLS, with /call. Each TLS handshake gets
// the certificate it serves now, and each request to /call is kept. With
// auto nil, it upgrades each request, unless it refuses them with a status,
// and gives the test each connection. With auto set, each connection gets
// auto as its hello at once and a ping every 100 ms, and every message the
// bridge sends on it is kept.
type linkPi struct {
	ca    *linkCA
	srv   *httptest.Server
	auto  *call.Hello
	conns chan *linkConn

	mu         sync.Mutex
	cert       tls.Certificate
	handshakes int
	refuse     int
	requests   []http.Header
	got        []linkGot
	open       []*linkConn
}

// linkGot is one message the bridge sent to an auto Pi.
type linkGot struct {
	kind int
	data []byte
}

// startLinkPi starts the fake Pi on a loopback socket.
func startLinkPi(t *testing.T, ca *linkCA, certName string, auto *call.Hello) *linkPi {
	t.Helper()
	return startLinkPiOn(t, httptest.NewUnstartedServer, ca, certName, auto)
}

// startLinkPiOn starts the fake Pi on the server newServer makes.
func startLinkPiOn(t *testing.T, newServer func(http.Handler) *httptest.Server, ca *linkCA, certName string, auto *call.Hello) *linkPi {
	t.Helper()
	p := &linkPi{ca: ca, auto: auto, conns: make(chan *linkConn, 16), cert: ca.leaf(t, certName)}
	p.srv = newServer(http.HandlerFunc(p.serveCall))
	p.srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.handshakes++
			c := p.cert
			return &c, nil
		},
	}
	// A refused handshake is a test's case, not a failure to report.
	p.srv.Config.ErrorLog = stdlog.New(io.Discard, "", 0)
	p.srv.StartTLS()
	t.Cleanup(func() {
		p.mu.Lock()
		open := p.open
		p.mu.Unlock()
		for _, c := range open {
			_ = c.ws.Close()
		}
		p.srv.Close()
	})
	return p
}

func (p *linkPi) serveCall(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.requests = append(p.requests, r.Header.Clone())
	refuse := p.refuse
	p.mu.Unlock()
	if r.URL.Path != "/call" {
		http.NotFound(w, r)
		return
	}
	if refuse != 0 {
		w.WriteHeader(refuse)
		return
	}
	// The Pi would take compression if the bridge asked for it.
	up := websocket.Upgrader{EnableCompression: true}
	ws, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	c := &linkConn{ws: ws}
	p.mu.Lock()
	p.open = append(p.open, c)
	p.mu.Unlock()
	if p.auto == nil {
		p.conns <- c
		return
	}
	if err := c.sendControl(call.Control{Type: call.TypeHello, Hello: p.auto}); err != nil {
		return
	}
	stop := c.keepAlive()
	defer stop()
	for {
		kind, data, err := ws.ReadMessage()
		if err != nil {
			return
		}
		p.mu.Lock()
		p.got = append(p.got, linkGot{kind: kind, data: data})
		p.mu.Unlock()
	}
}

// addr is the Pi's address with its port, as BRIDGE_PI_ADDRESS names it.
func (p *linkPi) addr() string {
	u, err := url.Parse(p.srv.URL)
	if err != nil {
		panic(err)
	}
	return u.Host
}

// serveCert makes the server serve a certificate for name from the next
// handshake on.
func (p *linkPi) serveCert(t *testing.T, name string) {
	t.Helper()
	cert := p.ca.leaf(t, name)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cert = cert
}

// setRefuse makes /call answer status to each request; 0 upgrades again.
func (p *linkPi) setRefuse(status int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refuse = status
}

// upgrades gives the headers of each request to /call so far.
func (p *linkPi) upgrades() []http.Header {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.requests)
}

func (p *linkPi) handshakeCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.handshakes
}

// next waits for the bridge's next connection.
func (p *linkPi) next(t *testing.T) *linkConn {
	t.Helper()
	return clockRecv(t, p.conns, clockWaitLimit, "a connection of the bridge at the Pi")
}

// controlsOf gives each control message of typ that the bridge sent to an
// auto Pi, in order.
func (p *linkPi) controlsOf(t *testing.T, typ string) []call.Control {
	t.Helper()
	p.mu.Lock()
	got := slices.Clone(p.got)
	p.mu.Unlock()
	var out []call.Control
	for _, g := range got {
		if g.kind != websocket.TextMessage {
			continue
		}
		c, err := call.ParseControl(g.data)
		if err != nil {
			t.Fatalf("the bridge sent a control message the Pi cannot read: %v: %s", err, g.data)
		}
		if c.Type == typ {
			out = append(out, c)
		}
	}
	return out
}

// frames gives each audio frame the bridge sent to an auto Pi, in order.
func (p *linkPi) frames(t *testing.T) []call.Frame {
	t.Helper()
	p.mu.Lock()
	got := slices.Clone(p.got)
	p.mu.Unlock()
	var out []call.Frame
	for _, g := range got {
		if g.kind != websocket.BinaryMessage {
			continue
		}
		var f call.Frame
		if err := call.ParseFrame(g.data, &f); err != nil {
			t.Fatalf("the bridge sent a frame the Pi cannot read: %v", err)
		}
		out = append(out, f)
	}
	return out
}

// linkConn is the Pi's side of one connection.
type linkConn struct {
	ws  *websocket.Conn
	wmu sync.Mutex
}

func (c *linkConn) write(kind int, b []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(clockWaitLimit))
	return c.ws.WriteMessage(kind, b)
}

//nolint:gocritic // hugeParam: as call.PiLink, the test passes controls by value
func (c *linkConn) sendControl(ctrl call.Control) error {
	b, err := ctrl.MarshalJSON()
	if err != nil {
		return err
	}
	return c.write(websocket.TextMessage, b)
}

// send sends ctrl, and fails the test when it cannot.
//
//nolint:gocritic // hugeParam: as call.PiLink, the test passes controls by value
func (c *linkConn) send(t *testing.T, ctrl call.Control) {
	t.Helper()
	if err := c.sendControl(ctrl); err != nil {
		t.Fatalf("the Pi's send of %s: %v", ctrl.Type, err)
	}
}

// ping sends the Pi's ping seq, timed at piClockUS.
func (c *linkConn) ping(t *testing.T, seq uint64, piClockUS int64) {
	t.Helper()
	c.send(t, call.Control{Type: call.TypePing, Ping: &call.Ping{Seq: seq, PiClockUS: piClockUS}})
}

// keepAlive pings every 100 ms until stop, or until a ping fails.
func (c *linkConn) keepAlive() (stop func()) {
	done := make(chan struct{})
	var once sync.Once
	go c.pingEvery(100*time.Millisecond, done)
	return func() { once.Do(func() { close(done) }) }
}

// pingEvery pings every d, as the Pi does, until quit is closed or a ping
// fails.
func (c *linkConn) pingEvery(d time.Duration, quit <-chan struct{}) {
	tick := time.NewTicker(d)
	defer tick.Stop()
	for seq := uint64(1); ; seq++ {
		select {
		case <-quit:
			return
		case <-tick.C:
		}
		if c.sendControl(call.Control{Type: call.TypePing, Ping: &call.Ping{Seq: seq, PiClockUS: time.Now().UnixMicro()}}) != nil {
			return
		}
	}
}

// next reads the bridge's next message.
func (c *linkConn) next(t *testing.T) (int, []byte) {
	t.Helper()
	began := momentNow()
	_ = c.ws.SetReadDeadline(time.Now().Add(clockWaitLimit))
	kind, data, err := c.ws.ReadMessage()
	if err != nil {
		t.Fatalf("the Pi's read of the bridge's next message: %v", err)
	}
	if took, over := tookOver(t, began, clockWaitLimit); over {
		t.Fatalf("the bridge's next message came after %v, want it within %v", took, clockWaitLimit)
	}
	return kind, data
}

// nextControl reads the bridge's next control message.
func (c *linkConn) nextControl(t *testing.T) call.Control {
	t.Helper()
	kind, data := c.next(t)
	if kind != websocket.TextMessage {
		t.Fatalf("the bridge's next message is a binary message of %d bytes, want a control message", len(data))
	}
	ctrl, err := call.ParseControl(data)
	if err != nil {
		t.Fatalf("the bridge sent a control message the Pi cannot read: %v: %s", err, data)
	}
	return ctrl
}

// close ends the connection with code and reason, as the Pi does.
func (c *linkConn) close(code int, reason string) {
	c.wmu.Lock()
	_ = c.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(time.Second))
	c.wmu.Unlock()
	_ = c.ws.Close()
}

// linkMetadata is Cloud Run's metadata server for ID tokens: it keeps each
// request, answers 403 to one without Metadata-Flavor: Google, as the real
// one does, and gives a new token for each request: id-token-1, id-token-2.
// While held, it answers nothing until release, as a slow metadata server at
// a cold start.
type linkMetadata struct {
	srv  *httptest.Server
	mu   sync.Mutex
	reqs []*http.Request
	held chan struct{} // closed by release; nil: not held
}

// startLinkMetadata starts the metadata server on a loopback socket.
func startLinkMetadata(t *testing.T) *linkMetadata {
	t.Helper()
	return startLinkMetadataOn(t, httptest.NewUnstartedServer)
}

// startLinkMetadataOn starts the metadata server on the server newServer
// makes.
func startLinkMetadataOn(t *testing.T, newServer func(http.Handler) *httptest.Server) *linkMetadata {
	t.Helper()
	m := &linkMetadata{}
	m.srv = newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.reqs = append(m.reqs, r.Clone(context.Background()))
		n, held := len(m.reqs), m.held
		m.mu.Unlock()
		if held != nil {
			select {
			case <-held:
			case <-r.Context().Done():
				return
			}
		}
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "missing Metadata-Flavor", http.StatusForbidden)
			return
		}
		w.Header().Set("Metadata-Flavor", "Google")
		_, _ = fmt.Fprintf(w, "id-token-%d\n", n)
	}))
	m.srv.Start()
	t.Cleanup(m.srv.Close)
	return m
}

func (m *linkMetadata) requests() []*http.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.reqs)
}

// hold makes the metadata server answer nothing until the release it gives,
// which the test's end calls too.
func (m *linkMetadata) hold(t *testing.T) (release func()) {
	t.Helper()
	held := make(chan struct{})
	m.mu.Lock()
	m.held = held
	m.mu.Unlock()
	var once sync.Once
	release = func() { once.Do(func() { close(held) }) }
	t.Cleanup(release)
	return release
}

// linkPiHello is the Pi's hello of build naming versions, with the texts.
func linkPiHello(build string, versions ...int) *call.Hello {
	return &call.Hello{Build: build, LinkVersions: versions, Texts: botTexts(), JitterTargetMS: 80,
		State: &call.State{State: "recording", PauseSource: "none", HearsRoom: true}}
}

// linkBridgeHello is the bridge's hello, as runBridge's sendHello sends it
// with no bot.
func linkBridgeHello() call.Control {
	return call.Control{Type: call.TypeHello, Hello: &call.Hello{Build: bridgeBuild, LinkVersions: call.Accepted}}
}

// linkSettings are the settings of a link to pi, with md as the metadata
// server.
func linkSettings(pi *linkPi, md *linkMetadata) settings {
	return settings{PiAddress: pi.addr(), PiName: linkPiName, PiAudience: linkAudience, MetadataURL: md.srv.URL}
}

// runLink runs l's dial loop until stop, which waits for the loop's end and
// which the test's end calls too.
func runLink(t *testing.T, l *linkClient) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.run(ctx)
	}()
	stop = func() {
		cancel()
		clockRecv(t, done, clockWaitLimit, "the link's dial loop to end with its context")
	}
	t.Cleanup(stop)
	return stop
}

// startTestLink makes the link to m's Pi, with the CA's roots, and runs it:
// call it inside a testing/synctest bubble, where a host that stops the
// process cannot end the link (linkSilence).
func startTestLink(t *testing.T, m *memLink, clk *fakeClock) (*linkClient, *botLogs) {
	t.Helper()
	l, logs := newTestLink(m.pi, m.md, clk)
	m.join(l)
	runLink(t, l)
	return l, logs
}

// newTestLink makes the link to pi, with the CA's roots.
func newTestLink(pi *linkPi, md *linkMetadata, clk *fakeClock) (*linkClient, *botLogs) {
	s := linkSettings(pi, md)
	logs := &botLogs{}
	return newLinkClient(&s, pi.ca.roots, clk, newLogger(logs, "bridge", slog.LevelDebug)), logs
}

// linkRecv waits for the link's next message.
func linkRecv(t *testing.T, l *linkClient) call.Message {
	t.Helper()
	return clockRecv(t, l.Recv(), clockWaitLimit, "a message of the link")
}

// linkRecvHello waits for the link's next message, which must be the Pi's
// hello.
func linkRecvHello(t *testing.T, l *linkClient) *call.Hello {
	t.Helper()
	m := linkRecv(t, l)
	if m.Control == nil || m.Control.Type != call.TypeHello || m.Control.Hello == nil {
		t.Fatalf("the link's message = %+v, want the Pi's hello", m)
	}
	return m.Control.Hello
}

// linkNoMessage fails the test when the link holds a message.
func linkNoMessage(t *testing.T, l *linkClient) {
	t.Helper()
	select {
	case m := <-l.Recv():
		t.Fatalf("the link gave %+v, want nothing", m)
	default:
	}
}

// linkUpgradesAfter waits for the Pi to have n requests to /call.
func linkUpgradesAfter(t *testing.T, pi *linkPi, n int) {
	t.Helper()
	clockWaitFor(t, func() bool { return len(pi.upgrades()) >= n }, "%d requests to /call", n)
}

// C2 and the spec, "The bridge's identity": before each dial the bridge asks
// the metadata server for an ID token with BRIDGE_PI_AUDIENCE as its
// audience and format=full, and sends it as a bearer token. Each dial mints
// its own: a token is checked once, when the link opens.
func TestTheBridgeDialsWithATokenForThePublicURL(t *testing.T) {
	bubble(t, func(t *testing.T) {
		m := startMemLink(t)
		env := mainTestEnv()
		const address = "memnet:8443" // not the port that the bridge takes when it is given none
		env["BRIDGE_PI_ADDRESS"] = address
		s, err := settingsFromEnv(mainGetenv(env))
		if err != nil {
			t.Fatalf("settingsFromEnv: %v", err)
		}
		s.MetadataURL = m.md.srv.URL
		clk := newFakeClock(botT0)
		l := newLinkClient(&s, m.pi.ca.roots, clk, newLogger(io.Discard, "bridge", slog.LevelDebug))
		m.join(l)
		l.pi.netDial = dialOnly(m.relay.ln, address)
		runLink(t, l)

		first := m.pi.next(t)
		first.send(t, call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 1)})
		linkRecvHello(t, l)
		first.close(websocket.CloseNormalClosure, "")
		clk.BlockUntil(t, 1)
		clk.Advance(time.Second)
		m.pi.next(t)

		reqs := m.md.requests()
		if len(reqs) != 2 {
			t.Fatalf("metadata requests = %d, want one for each of the 2 dials", len(reqs))
		}
		for i, r := range reqs {
			q := r.URL.Query()
			if r.URL.Path != "/computeMetadata/v1/instance/service-accounts/default/identity" ||
				r.Header.Get("Metadata-Flavor") != "Google" || q.Get("audience") != "https://pi.example.com" || q.Get("format") != "full" {
				t.Errorf("metadata request %d = %s %v, Metadata-Flavor %q; want the identity path with audience https://pi.example.com, format=full and Metadata-Flavor: Google",
					i+1, r.URL.Path, q, r.Header.Get("Metadata-Flavor"))
			}
		}
		var got []string
		for _, h := range m.pi.upgrades() {
			got = append(got, h.Get("Authorization"))
		}
		if want := []string{"Bearer id-token-1", "Bearer id-token-2"}; !slices.Equal(got, want) {
			t.Fatalf("the dials' Authorization = %q, want %q: each dial with the token minted for it", got, want)
		}
	})
}

// The release's own wiring, on a loopback socket: with no dial and no HTTP
// client of its own (piTarget), as both builds leave them, the link reaches
// the Pi through the network and mints its token through metadataClient.
// Every other test of the link sets both. A stop of the host cannot fail
// this one: it measures no time, it dials again until the link comes up, and
// it reads only what a link that dropped again leaves behind.
func TestTheLinkDialsThePiOnASocketWithTheNetworksDialAndTheSharedClient(t *testing.T) {
	pi := startLinkPi(t, newLinkCA(t), linkPiName, linkPiHello(call.BuildRelease, 1))
	clk := newFakeClock(botT0)
	l, _ := newTestLink(pi, startLinkMetadata(t), clk)
	var tokens atomic.Int32 // the requests on metadataClient
	shared := metadataClient.Transport
	metadataClient.Transport = watchRoundTrip(func(r *http.Request) (*http.Response, error) {
		tokens.Add(1)
		return shared.RoundTrip(r)
	})
	t.Cleanup(func() { metadataClient.Transport = shared }) // after runLink's own, which ends the link
	runLink(t, l)

	clockWaitFor(t, func() bool {
		if l.Generation() > 0 {
			return true
		}
		if _, waiting := clk.Next(); waiting {
			clk.Advance(time.Second) // the dial before it failed, perhaps in a stop of the host
		}
		return false
	}, "a link-up on a socket")

	if h := l.Hello(); h.Build != call.BuildRelease {
		t.Fatalf("the Pi's hello on the link = %+v, want its release build", h)
	}
	ups := pi.upgrades()
	if len(ups) == 0 || !strings.HasPrefix(ups[len(ups)-1].Get("Authorization"), "Bearer id-token-") || tokens.Load() == 0 {
		t.Fatalf("the dials' Authorization = %v, with %d requests on metadataClient; want the metadata server's token through it", ups, tokens.Load())
	}
}

// The spec, "The link": the bridge checks the Pi's certificate for
// BRIDGE_PI_NAME. A server whose certificate names another host, signed by a
// CA the bridge trusts, gets no request and no link; the control, the same
// server with a certificate for BRIDGE_PI_NAME, links.
func TestTheBridgeRefusesACertificateForAnotherName(t *testing.T) {
	bubble(t, func(t *testing.T) {
		m := startMemLinkAs(t, "other.example.com", nil)
		clk := newFakeClock(botT0)
		l, _ := startTestLink(t, m, clk)

		clockWaitFor(t, func() bool { return m.pi.handshakeCount() >= 1 }, "the first TLS handshake")
		for n := 2; n <= 3; n++ {
			clk.BlockUntil(t, 1)
			clk.Advance(time.Second)
			clockWaitFor(t, func() bool { return m.pi.handshakeCount() >= n }, "TLS handshake %d", n)
		}
		clk.BlockUntil(t, 1) // the third dial failed, and the next waits
		if ups := m.pi.upgrades(); len(ups) != 0 {
			t.Fatalf("%d requests reached /call through a certificate for another name", len(ups))
		}
		if l.Up() || l.Generation() != 0 {
			t.Fatalf("up %v, generation %d through a certificate for another name; want down, 0", l.Up(), l.Generation())
		}
		linkNoMessage(t, l)

		m.pi.serveCert(t, linkPiName)
		clk.Advance(time.Second)
		c := m.pi.next(t)
		c.send(t, call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 1)})
		linkRecvHello(t, l)
		if !l.Up() || l.Generation() != 1 {
			t.Fatalf("with a certificate for BRIDGE_PI_NAME: up %v, generation %d; want up, 1", l.Up(), l.Generation())
		}
	})
}

// C2: the bridge dials at once when the link drops, and then every 1 s while
// it is down, on its own clock.
func TestTheLinkDialsAtOnceThenEvery1sWhileDown(t *testing.T) {
	bubble(t, func(t *testing.T) {
		m := startMemLink(t)
		clk := newFakeClock(botT0)
		l, _ := startTestLink(t, m, clk)

		c := m.pi.next(t) // the first dial, at once
		c.send(t, call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 1)})
		linkRecvHello(t, l)
		stop := c.keepAlive()
		clk.Advance(5 * time.Second) // the link stays up 5 s
		stop()
		m.pi.setRefuse(http.StatusServiceUnavailable)
		c.close(websocket.CloseNormalClosure, "")

		linkUpgradesAfter(t, m.pi, 2) // at once: the clock has not moved
		clk.BlockUntil(t, 1)
		if next, _ := clk.Next(); !next.Equal(botT0.Add(6 * time.Second)) {
			t.Fatalf("the next dial waits until %v, want 1 s after the refused one, %v", next, botT0.Add(6*time.Second))
		}
		if l.Up() {
			t.Fatal("the link is up after its connection closed")
		}
		clk.Advance(999 * time.Millisecond)
		time.Sleep(50 * time.Millisecond)
		if n := len(m.pi.upgrades()); n != 2 {
			t.Fatalf("requests to /call 999 ms after the refused dial = %d, want 2", n)
		}
		clk.Advance(time.Millisecond)
		linkUpgradesAfter(t, m.pi, 3)
		clk.BlockUntil(t, 1)
		clk.Advance(time.Second)
		linkUpgradesAfter(t, m.pi, 4)

		m.pi.setRefuse(0)
		clk.BlockUntil(t, 1)
		clk.Advance(time.Second)
		c = m.pi.next(t)
		c.send(t, call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 1)})
		linkRecvHello(t, l)
		if !l.Up() || l.Generation() != 2 {
			t.Fatalf("after the Pi takes the dial again: up %v, generation %d; want up, 2", l.Up(), l.Generation())
		}
	})
}

// C2: the dial after a refused one comes 1 s after the refused dial began,
// a time, not a span from a reading of the clock: with a clock that moves
// 250 ms right after each reading (steppingClock), as a loaded machine can
// between the reading and the wait, the next dial still waits until +1 s,
// not +1.25 s (GPT-6.1 Sol's reading of #229 at d287614f). Control: the
// retry made as a span from the reading again fails it.
func TestTheLinkRetryHoldsItsTimeWhenTheClockMoves(t *testing.T) {
	bubble(t, func(t *testing.T) {
		m := startMemLink(t)
		m.pi.setRefuse(http.StatusServiceUnavailable)
		clk := newFakeClock(botT0)
		s := linkSettings(m.pi, m.md)
		l := newLinkClient(&s, m.pi.ca.roots, &steppingClock{fakeClock: clk, step: 250 * time.Millisecond}, newLogger(&botLogs{}, "bridge", slog.LevelDebug))
		m.join(l)
		runLink(t, l)

		linkUpgradesAfter(t, m.pi, 1) // the first dial, at once, refused
		clk.BlockUntil(t, 1)
		if next, _ := clk.Next(); !next.Equal(botT0.Add(time.Second)) {
			t.Fatalf("after the refused dial the next waits until +%v, want +1s: 1 s after the refused dial began", next.Sub(botT0))
		}
	})
}

// C2: with no link version in common, the Pi sends its hello, reads the
// bridge's, and closes with 4001 and the reason link_version; the bridge
// then dials again after 60 s, not 1 s.
func TestTheLinkRedialsEvery60sAfterALinkVersionClose(t *testing.T) {
	bubble(t, func(t *testing.T) {
		m := startMemLink(t)
		clk := newFakeClock(botT0)
		l, logs := startTestLink(t, m, clk)

		c := m.pi.next(t)
		c.send(t, call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 2)})
		if h := linkRecvHello(t, l); !slices.Equal(h.LinkVersions, []int{2}) {
			t.Fatalf("the Pi's hello on the link names %v, want [2]", h.LinkVersions)
		}
		if err := l.Send(linkBridgeHello()); err != nil {
			t.Fatalf("Send(the bridge's hello): %v", err)
		}
		if got := c.nextControl(t); got.Type != call.TypeHello || !slices.Equal(got.Hello.LinkVersions, []int{1}) {
			t.Fatalf("the bridge's first message = %+v, want its hello naming [1]", got)
		}
		c.close(4001, "link_version")

		clk.BlockUntil(t, 1)
		if next, _ := clk.Next(); !next.Equal(botT0.Add(60 * time.Second)) {
			t.Fatalf("the next dial waits until %v, want 60 s after the close, %v", next, botT0.Add(60*time.Second))
		}
		clk.Advance(59 * time.Second)
		time.Sleep(50 * time.Millisecond)
		if n := len(m.pi.upgrades()); n != 1 {
			t.Fatalf("requests to /call 59 s after the link_version close = %d, want 1", n)
		}
		clk.Advance(time.Second)
		linkUpgradesAfter(t, m.pi, 2)
		if !slices.Contains(logs.messages(t), "LINK version_mismatch pi_versions=2 bridge_versions=1") {
			t.Fatalf("no LINK version_mismatch line naming both lists in %q", logs.messages(t))
		}
	})
}

// C2: the bridge reads a message of up to 64 KiB, and a longer one ends the
// link with 1009, the close for a message too big.
func TestTheLinkReadsAtMost64KiB(t *testing.T) {
	bubble(t, func(t *testing.T) {
		m := startMemLink(t)
		clk := newFakeClock(botT0)
		l, _ := newTestLink(m.pi, m.md, clk)
		// The relay drops what it holds when the link ends with the Pi's write
		// unread, and the close with it.
		m.joinDirect(l)
		runLink(t, l)

		c := m.pi.next(t)
		c.send(t, call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 1)})
		linkRecvHello(t, l)
		if err := l.Send(linkBridgeHello()); err != nil {
			t.Fatalf("Send(the bridge's hello): %v", err)
		}
		c.nextControl(t)

		if err := c.write(websocket.TextMessage, bytes.Repeat([]byte{' '}, 64<<10)); err != nil {
			t.Fatalf("the Pi's write of 64 KiB: %v", err)
		}
		c.ping(t, 1, 1000)
		if got := c.nextControl(t); got.Type != call.TypePong || got.Pong.Seq != 1 {
			t.Fatalf("after a message of 64 KiB the bridge sent %+v, want the pong of ping 1: the link is up", got)
		}

		// The bridge reads the frame's length first, and closes with the rest of
		// the message unread: the Pi writes it from a goroutine, whose error is
		// the case, not a failure. The link ends sooner than the Pi's silence would
		// end it, so the message did.
		began := momentNow()
		go func() { _ = c.write(websocket.TextMessage, bytes.Repeat([]byte{' '}, 64<<10+1)) }()
		_ = c.ws.SetReadDeadline(time.Now().Add(clockWaitLimit))
		if _, data, err := c.ws.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseMessageTooBig) {
			t.Fatalf("after a message of 64 KiB and 1 byte the Pi read %q, %v; want the close 1009", data, err)
		}
		clockWaitFor(t, func() bool { return !l.Up() }, "the link down after a message over 64 KiB")
		if took := momentNow().after(t, began, 700*time.Millisecond); took >= 700*time.Millisecond {
			t.Fatalf("the link was down %v after a message over 64 KiB; want it at once, before the 750 ms of the Pi's silence", took)
		}
	})
}

// C2: the bridge asks for no compression, also from a Pi that would take it.
func TestTheLinkAsksForNoCompression(t *testing.T) {
	bubble(t, func(t *testing.T) {
		m := startMemLink(t)
		l, _ := startTestLink(t, m, newFakeClock(botT0))

		c := m.pi.next(t)
		c.send(t, call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 1)})
		linkRecvHello(t, l)
		ups := m.pi.upgrades()
		if len(ups) != 1 || ups[0].Get("Upgrade") != "websocket" {
			t.Fatalf("requests to /call = %v, want the one upgrade", ups)
		}
		if ext := ups[0].Values("Sec-WebSocket-Extensions"); len(ext) != 0 {
			t.Fatalf("the bridge asked for extensions %q, want none", ext)
		}
	})
}

// The spec, "Keepalive and a lost link": outside a call's 250 ms on the Pi,
// a side counts the link down after 750 ms with no message. The bridge's 2 s
// confirmation of an owed control rests on it (pending.go, confirmAfter): a
// link that took the control and died is down long before the 2 s, so the
// control is sent again on the next link. Two ways the Pi stops: it goes
// silent and still reads, or its connection dies, with no close and no
// message, while each write of the bridge's call mix still succeeds, as a
// socket's buffer takes it for a while (lagRelay.freeze).
func TestADeadLinkCountsDownWithin750ms(t *testing.T) {
	runInBubble(t, "a silent Pi", func(t *testing.T) {
		m := startMemLink(t)
		l, logs := startTestLink(t, m, newFakeClock(botT0))
		c := m.pi.next(t)
		c.send(t, call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 1)})
		linkRecvHello(t, l)
		for i := range 15 {
			time.Sleep(100 * time.Millisecond)
			c.ping(t, uint64(i+1), time.Now().UnixMicro())
		}
		if !l.Up() {
			t.Fatal("the link went down while the Pi pinged every 100 ms")
		}
		last := momentNow()
		clockWaitFor(t, func() bool { return !l.Up() }, "the link down after the Pi's silence")
		silence := momentNow().after(t, last, 1500*time.Millisecond)
		if silence < 700*time.Millisecond || silence > 1500*time.Millisecond {
			t.Fatalf("the link went down %v after the Pi's last message, want 750 ms", silence)
		}
		linkWaitDownLine(t, logs)
	})

	runInBubble(t, "a dead Pi, while the bridge sends the call mix", func(t *testing.T) {
		m := startMemLink(t)
		l, logs := startTestLink(t, m, newFakeClock(botT0))
		c := m.pi.next(t)
		c.send(t, call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 1)})
		linkRecvHello(t, l)
		stop := c.keepAlive()
		defer stop()
		if err := l.Send(linkBridgeHello()); err != nil {
			t.Fatalf("Send(the bridge's hello): %v", err)
		}
		// The call mix: one frame every 20 ms until the test ends.
		quit := make(chan struct{})
		mixed := make(chan struct{})
		go func() {
			defer close(mixed)
			f := call.Frame{Stream: call.StreamCallMix, PCM: make([]int16, callMixSamples)}
			for {
				select {
				case <-quit:
					return
				case <-time.After(20 * time.Millisecond):
				}
				_ = l.SendAudio(1, f)
				f.Seq++
			}
		}()
		defer func() {
			close(quit)
			<-mixed
		}()
		time.Sleep(500 * time.Millisecond)
		if !l.Up() {
			t.Fatal("the link went down while the Pi pinged every 100 ms and the bridge sent the call mix")
		}

		m.relay.freeze()
		frozen := momentNow()
		clockWaitFor(t, func() bool { return !l.Up() }, "the link down after the Pi's connection died")
		// The Pi's last message reached the bridge at most one ping, 100 ms,
		// before the freeze.
		if gone := momentNow().after(t, frozen, 1500*time.Millisecond); gone < 600*time.Millisecond || gone > 1500*time.Millisecond {
			t.Fatalf("the link went down %v after the Pi's connection died, want within 750 ms of its last message", gone)
		}
		linkWaitDownLine(t, logs)
	})
}

// linkWaitDownLine waits for the LINK down line of a link that ended with no
// close: the line follows the link's state, as the writer stops before it.
func linkWaitDownLine(t *testing.T, logs *botLogs) {
	t.Helper()
	clockWaitFor(t, func() bool {
		return slices.ContainsFunc(logs.messages(t), func(m string) bool { return strings.HasPrefix(m, "LINK down close=none") })
	}, "the LINK down line")
}

// The bridge keeps at most 15 frames for a Pi that is slow to read, the newest
// ones: 300 ms of the call mix, which is all that the Pi's jitter buffer holds.
// The write that is under way holds one more.
func TestTheSendQueueKeepsTheNewest15Frames(t *testing.T) {
	bubble(t, func(t *testing.T) {
		m := startMemLink(t)
		l, _ := newTestLink(m.pi, m.md, newFakeClock(botT0))
		m.joinDirect(l)
		runLink(t, l)
		c := m.pi.next(t)
		c.send(t, call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 1)})
		linkRecvHello(t, l)
		if err := l.Send(linkBridgeHello()); err != nil {
			t.Fatalf("Send(the bridge's hello): %v", err)
		}
		c.nextControl(t)

		const last = 39
		for seq := range uint32(last + 1) {
			if err := l.SendAudio(l.Generation(), call.Frame{Stream: call.StreamCallMix, Seq: seq, PCM: make([]int16, callMixSamples)}); err != nil {
				t.Fatalf("SendAudio of frame %d: %v", seq, err)
			}
			synctest.Wait() // the writer has the first by now
		}
		var got []uint32
		for len(got) == 0 || got[len(got)-1] != last {
			_, data := c.next(t)
			var f call.Frame
			if err := call.ParseFrame(data, &f); err != nil {
				t.Fatalf("the bridge's message is no frame: %v", err)
			}
			got = append(got, f.Seq)
		}
		if want := []uint32{0, 25, 26, 27, 28, 29, 30, 31, 32, 33, 34, 35, 36, 37, 38, 39}; !slices.Equal(got, want) {
			t.Fatalf("of frames 0 to %d the Pi, which read late, got %v; want %v", last, got, want)
		}
	})
}

// A write the link cannot finish ends the link, and the bridge logs why, by
// the error's class alone (C9: counts, ids, times and states; never an
// error's text, which names addresses). The Pi pings, so the link reads, but
// reads nothing: on the in-memory network, which buffers nothing, the bridge's
// write waits out linkSilence. On sockets the frames had to fill the buffers
// first, which took more than 10 s on one CPU.
func TestALinkWriteFailureIsLoggedByItsClass(t *testing.T) {
	bubble(t, func(t *testing.T) {
		m := startMemLink(t)
		l, logs := newTestLink(m.pi, m.md, newFakeClock(botT0))
		m.joinDirect(l)
		runLink(t, l)

		c := m.pi.next(t)
		c.send(t, call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 1)})
		linkRecvHello(t, l)
		stop := c.keepAlive()
		defer stop()
		began := time.Now()
		if err := l.Send(linkBridgeHello()); err != nil {
			t.Fatalf("Send(the bridge's hello): %v", err)
		}
		quit := make(chan struct{})
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			f := call.Frame{Stream: call.StreamCallMix, PCM: make([]int16, callMixSamples)}
			for {
				select {
				case <-quit:
					return
				case <-time.After(20 * time.Millisecond):
				}
				_ = l.SendAudio(l.Generation(), f)
				f.Seq++
			}
		}()
		defer func() {
			close(quit)
			<-sent
		}()

		var line string
		clockWaitFor(t, func() bool {
			for _, raw := range strings.Split(logs.String(), "\n") {
				if strings.Contains(raw, `"message":"LINK-WRITE-FAILED"`) {
					line = raw
					return true
				}
			}
			return false
		}, "a LINK-WRITE-FAILED line")
		// The Pi reads nothing, so the write of the hello, the first, blocks. The
		// test looks every millisecond.
		if took := time.Since(began); took < 750*time.Millisecond || took > 760*time.Millisecond {
			t.Fatalf("the bridge gave the write up after %v, want 750 ms", took)
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(line), &got); err != nil {
			t.Fatalf("the LINK-WRITE-FAILED line is not one JSON object: %s", line)
		}
		if got["error"] != "status=none reason=timeout" || got["severity"] != "WARNING" {
			t.Fatalf("the LINK-WRITE-FAILED line = %s, want severity WARNING and error status=none reason=timeout", line)
		}
		for _, w := range append(memNames(), "i/o timeout", "write") {
			if strings.Contains(strings.ReplaceAll(line, "LINK-WRITE-FAILED", ""), w) {
				t.Fatalf("the LINK-WRITE-FAILED line holds the error's text %q: %s", w, line)
			}
		}
		linkWaitDownLine(t, logs)
	})
}

// A dial that gets no answer ends at its limit, so the next can begin: 3 s for
// the ID token, 3 s for the connection with its TLS handshake and its upgrade,
// and 750 ms for the Pi's hello on it. The bubble's clock shows each wait
// exactly.
func TestADialThatGetsNoAnswerEndsAtItsLimit(t *testing.T) {
	// A dial that answers only when its context ends, or when the bubble's
	// test does: a goroutine still blocked at the end of a bubble is a
	// deadlock there.
	newSilent := func(t *testing.T) func(ctx context.Context, _, _ string) (net.Conn, error) {
		over := make(chan struct{})
		t.Cleanup(func() { close(over) })
		return func(ctx context.Context, _, _ string) (net.Conn, error) {
			select {
			case <-ctx.Done():
			case <-over:
			}
			return nil, ctx.Err()
		}
	}
	// A Pi that takes the connection, says what greet says on it, and then
	// reads and answers nothing.
	mute := func(l *linkClient, greet func(net.Conn)) {
		l.pi.netDial = func(context.Context, string, string) (net.Conn, error) {
			bridge, pi := net.Pipe()
			go func() {
				greet(pi)
				_, _ = io.Copy(io.Discard, pi) // until the bridge closes its end
			}()
			return bridge, nil
		}
	}
	// A Pi that takes the connection and the TLS handshake, after before, and
	// then reads and answers nothing.
	muteAfterTLS := func(t *testing.T, l *linkClient, before func()) {
		ca := newLinkCA(t)
		cert := ca.leaf(t, linkPiName)
		l.pi.roots = ca.roots
		mute(l, func(pi net.Conn) {
			before()
			_ = tls.Server(pi, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}).Handshake()
		})
	}
	for _, tc := range []struct {
		name, step string
		limit      time.Duration
		silence    func(t *testing.T, l *linkClient)
	}{
		{"no ID token", "token", 3 * time.Second, func(t *testing.T, l *linkClient) {
			l.pi.metadata = &http.Client{Transport: &http.Transport{DialContext: newSilent(t)}}
		}},
		{"no connection", "dial", 3 * time.Second, func(t *testing.T, l *linkClient) { l.pi.netDial = newSilent(t) }},
		{"no TLS handshake", "dial", 3 * time.Second, func(_ *testing.T, l *linkClient) { mute(l, func(net.Conn) {}) }},
		{"no upgrade", "dial", 3 * time.Second, func(t *testing.T, l *linkClient) { muteAfterTLS(t, l, func() {}) }},
		{"no upgrade, after 1 s for the connection and 1 s for the TLS handshake", "dial", 3 * time.Second, func(t *testing.T, l *linkClient) {
			muteAfterTLS(t, l, func() { time.Sleep(time.Second) })
			connect := l.pi.netDial
			l.pi.netDial = func(ctx context.Context, network, address string) (net.Conn, error) {
				time.Sleep(time.Second)
				return connect(ctx, network, address)
			}
		}},
		{"no hello", "hello", 750 * time.Millisecond, func(*testing.T, *linkClient) {}},
	} {
		runInBubble(t, tc.name, func(t *testing.T) {
			m := startMemLink(t)
			l, _ := newTestLink(m.pi, m.md, newFakeClock(botT0))
			logs := &linkLog{}
			l.log = newLogger(logs, "bridge", slog.LevelDebug)
			m.joinDirect(l)
			tc.silence(t, l)
			began := time.Now()
			runLink(t, l)
			var failed []logLine
			clockWaitFor(t, func() bool {
				failed = slices.DeleteFunc(logs.all(), func(line logLine) bool { return !strings.Contains(line.text, "LINK-DIAL-FAILED step=") })
				return len(failed) > 0
			}, "a LINK-DIAL-FAILED line")
			if took := failed[0].at.Sub(began); took != tc.limit || !strings.Contains(failed[0].text, "step="+tc.step+" ") {
				t.Fatalf("the dial ended after %v, want %v, at the step %s; the log: %s", took, tc.limit, tc.step, logs)
			}
		})
	}
}

// The spec, "Keepalive and a lost link": the bridge dials again at once when
// the link drops, also when it drops on a write that the Pi never takes. The
// TLS close would first send a goodbye that finds no more room than the write
// did, and would give it 5 s: for those the link still counted as up, and no
// dial began. The bubble's clock shows the wait exactly.
func TestTheBridgeDialsAtOnceAfterAWriteThePiNeverTakes(t *testing.T) {
	bubble(t, func(t *testing.T) {
		m := startMemLink(t)
		clk := newFakeClock(botT0)
		l, logs := newTestLink(m.pi, m.md, clk)
		m.joinDirect(l)
		runLink(t, l)

		c := m.pi.next(t)
		c.send(t, call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 1)})
		linkRecvHello(t, l)
		stop := c.keepAlive() // the Pi still pings, and reads nothing
		defer stop()
		clk.Advance(time.Second) // the next dial is due as soon as this link ends
		if err := l.Send(linkBridgeHello()); err != nil {
			t.Fatalf("Send(the bridge's hello): %v", err)
		}
		clockWaitFor(t, func() bool { return strings.Contains(logs.String(), `"message":"LINK-WRITE-FAILED"`) }, "a LINK-WRITE-FAILED line")
		failed := time.Now()
		clockWaitFor(t, func() bool { return !l.Up() }, "the link down after the failed write")
		down := time.Since(failed)
		m.pi.next(t)
		// The test looks for each every few milliseconds.
		if again := time.Since(failed); down > 10*time.Millisecond || again > 10*time.Millisecond {
			t.Fatalf("after the write the Pi never took, the link was down after %v and the bridge dialed again after %v; want both at once", down, again)
		}
	})
}

// TestAHelloThatTheLinkRefusesIsLogged holds that the bridge says so when the
// link drops before the bridge's loop answers its link-up, and that the next
// link-up gets its hello.
func TestAHelloThatTheLinkRefusesIsLogged(t *testing.T) {
	h, _ := joinOneBot(t)
	h.inCall()
	up := h.link.set(true, botPiHello(botTexts()))
	h.linkDown()
	sent := len(h.link.sentOf(call.TypeHello))
	h.turn(func() { h.b.onLink(h.ctx, *up) })
	if n := botFailureLines(t, h, "LINK-SEND-FAILED type=hello"); n != 1 {
		t.Fatalf("LINK-SEND-FAILED lines = %d, want 1; log %q", n, h.logs.messages(t))
	}
	h.linkUp(botPiHello(botTexts()))
	if n := len(h.link.sentOf(call.TypeHello)) - sent; n != 1 {
		t.Fatalf("hellos after the link came back = %d, want 1", n)
	}
}

// TestALinksOwnAnswerIsToOneLinkUp holds that the hello with which the link
// answered a link-up itself is given for that link-up alone: the bridge's loop
// answers each other one.
func TestALinksOwnAnswerIsToOneLinkUp(t *testing.T) {
	l := &linkClient{selfGen: 2, selfHello: call.Hello{BotState: botInCall}, selfAt: botT0}
	for gen := range uint64(4) {
		h, at, ok := l.answeredWith(gen)
		if want := gen == 2; ok != want || (h.BotState == botInCall) != want || at.Equal(botT0) != want {
			t.Errorf("the link's own answer to link-up %d: %q at %v, %v; want one to link-up 2 alone", gen, h.BotState, at, ok)
		}
	}
	if _, _, ok := (&linkClient{}).answeredWith(0); ok {
		t.Error("a link that never came up gave an answer of its own")
	}
}

// A bridge that stops tells the Pi so: the Pi reads the close 1001, going away,
// and not a link that dropped. The bridge writes that close before it closes
// the socket.
func TestTheBridgeThatStopsClosesItsLinkAsGoingAway(t *testing.T) {
	bubble(t, func(t *testing.T) {
		m := startMemLink(t)
		l, _ := newTestLink(m.pi, m.md, newFakeClock(botT0))
		m.join(l)
		stop := runLink(t, l)

		c := m.pi.next(t)
		c.send(t, call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 1)})
		linkRecvHello(t, l)
		stop()
		_ = c.ws.SetReadDeadline(time.Now().Add(clockWaitLimit))
		if _, data, err := c.ws.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseGoingAway) {
			t.Fatalf("after the bridge stopped the Pi read %q, %v; want the close 1001", data, err)
		}
	})
}

// TestAPiThatTakesNothingHoldsTheBridgesStopFor1s holds that the bridge that
// stops gives its close message 1 s, no more and no less, when the Pi reads
// nothing. The Pi then reads a connection that broke off.
func TestAPiThatTakesNothingHoldsTheBridgesStopFor1s(t *testing.T) {
	bubble(t, func(t *testing.T) {
		m := startMemLink(t)
		l, _ := newTestLink(m.pi, m.md, newFakeClock(botT0))
		m.joinDirect(l)
		stop := runLink(t, l)

		c := m.pi.next(t)
		c.send(t, call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 1)})
		linkRecvHello(t, l)
		clockLimit(t, time.Second, func(ctx context.Context) error {
			defer context.AfterFunc(ctx, func() { closeSocket(c.ws) })() // the end of a close message with no limit
			stop()
			_, _, err := c.ws.ReadMessage()
			return err
		})
	})
}

// TestTheEndOfASocketIsAPlainClose holds what the bridge's end of a connection
// (closeSocket) does to a socket, on loopback TCP: the in-memory network has
// neither half of a connection nor a reset. The connection is closed both ways,
// and a peer that has read everything reads its end, not a reset.
func TestTheEndOfASocketIsAPlainClose(t *testing.T) {
	cert, pool := audiosocketCert(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{*cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	peers := make(chan net.Conn, 1)
	go func() {
		defer close(peers)
		peer, err := ln.Accept()
		if err != nil {
			return
		}
		_, _ = io.WriteString(peer, "x") // it does the handshake
		peers <- peer
	}()
	conn, err := tls.Dial("tcp", ln.Addr().String(), &tls.Config{RootCAs: pool, ServerName: "localhost", MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	peer := clockRecv(t, peers, clockWaitLimit, "the peer's end of the connection")
	if peer == nil {
		t.Fatal("the peer took no connection")
	}
	defer func() { _ = peer.Close() }()
	// Data that the bridge had not read would make the system reset the
	// connection, whatever the bridge does.
	if _, err := io.ReadFull(conn, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}

	closeSocket(conn)

	if err := conn.NetConn().SetDeadline(time.Time{}); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("the bridge's end of the socket is open after its close (%v): a peer that sends on keeps it", err)
	}
	var end error
	clockDo(t, clockWaitLimit, func() { _, end = peer.Read(make([]byte, 1)) }, "the end of the connection at the peer")
	if !errors.Is(end, io.EOF) && !errors.Is(end, io.ErrUnexpectedEOF) {
		t.Fatalf("the peer, which had read everything, read %v; want the connection's end", end)
	}
}

// C2: the bridge answers each ping with a pong that echoes its seq and
// pi_clock_us and gives the bridge's clock and its pause state, from the
// one hook of the chat's pause work. A pong waits for the bridge's hello,
// the link's first message. Pings are the link's own: none is on Recv; the
// Pi's other messages are.
func TestEachPingGetsAPongWithThePauseState(t *testing.T) {
	bubble(t, func(t *testing.T) {
		m := startMemLink(t)
		clk := newFakeClock(botT0)
		l, _ := startTestLink(t, m, clk)

		c := m.pi.next(t)
		c.send(t, call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 1)})
		linkRecvHello(t, l)
		c.ping(t, 7, 1234567)
		time.Sleep(50 * time.Millisecond) // the pong is made, and waits for the hello
		if err := l.Send(linkBridgeHello()); err != nil {
			t.Fatalf("Send(the bridge's hello): %v", err)
		}
		if got := c.nextControl(t); got.Type != call.TypeHello {
			t.Fatalf("the bridge's first message = %+v, want its hello", got)
		}
		got := c.nextControl(t)
		want := call.Pong{Seq: 7, PiClockUS: 1234567, BridgeClockUS: botT0.UnixMicro()}
		if got.Type != call.TypePong || *got.Pong != want {
			t.Fatalf("the answer to ping 7 = %+v, want the pong %+v", got.Pong, want)
		}

		l.mu.Lock()
		l.pause = func() (bool, string) { return true, "2026-12-01T16:00:05Z" }
		l.mu.Unlock()
		clk.Advance(3 * time.Second)
		c.ping(t, 8, 2234567)
		got = c.nextControl(t)
		want = call.Pong{Seq: 8, PiClockUS: 2234567, BridgeClockUS: botT0.Add(3 * time.Second).UnixMicro(), Paused: true, PauseChatTime: "2026-12-01T16:00:05Z"}
		if got.Type != call.TypePong || *got.Pong != want {
			t.Fatalf("the answer to ping 8 = %+v, want the pong %+v", got.Pong, want)
		}

		c.send(t, call.Control{Type: call.TypeState, State: &call.State{State: "listening", PauseSource: "office_control"}})
		msg := linkRecv(t, l)
		if msg.Control == nil || msg.Control.Type != call.TypeState || msg.Control.State.State != "listening" {
			t.Fatalf("the link's next message = %+v, want the Pi's state, after no ping", msg)
		}
	})
}

// The link's reader answers the Pi's pings itself, so it must never wait on
// what runBridge's loop has not taken: in a call the Pi counts the link down
// after 250 ms with no message, and the loop waits up to 5 s on Attendee.
// Here nothing takes the link's messages. The Pi sends 100 frames of the
// office stream, more than any queue of the link holds, then a state, then
// pings: each ping still gets its pong, and the state waits on Recv.
func TestAControlAfterAFullFrameQueueStopsNoPong(t *testing.T) {
	bubble(t, func(t *testing.T) {
		m := startMemLink(t)
		l, _ := startTestLink(t, m, newFakeClock(botT0))

		c := m.pi.next(t)
		c.send(t, call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 1)})
		linkRecvHello(t, l)
		if err := l.Send(linkBridgeHello()); err != nil {
			t.Fatalf("Send(the bridge's hello): %v", err)
		}
		if got := c.nextControl(t); got.Type != call.TypeHello {
			t.Fatalf("the bridge's first message = %+v, want its hello", got)
		}
		for seq := range uint32(100) {
			f := call.Frame{Stream: call.StreamOffice, Seq: seq, ClockUS: botT0.UnixMicro(), PCM: make([]int16, call.FrameSamples(call.StreamOffice))}
			if err := c.write(websocket.BinaryMessage, call.AppendFrame(nil, f)); err != nil {
				t.Fatalf("the Pi's write of frame %d: %v", seq, err)
			}
		}
		c.send(t, call.Control{Type: call.TypeState, State: &call.State{State: "listening", PauseSource: "office_control"}})
		for seq := uint64(1); seq <= 5; seq++ {
			c.ping(t, seq, int64(seq))
			if got := c.nextControl(t); got.Type != call.TypePong || got.Pong.Seq != seq {
				t.Fatalf("the answer to ping %d = %+v, want its pong", seq, got)
			}
		}
		if msg := linkRecv(t, l); msg.Control == nil || msg.Control.Type != call.TypeState || msg.Control.State.State != "listening" {
			t.Fatalf("the link's next message = %+v, want the Pi's state", msg)
		}
		linkNoMessage(t, l)
		// The frames wait on their own channel, the oldest first; those past its
		// room, 1.28 s of a stream, were dropped.
		if n := len(l.Frames()); n != 64 {
			t.Fatalf("frames waiting = %d, want the 64 the channel holds", n)
		}
		if f := <-l.Frames(); f.Stream != call.StreamOffice || f.Seq != 0 {
			t.Fatalf("the first frame waiting = stream %d seq %d, want the office stream's frame 0", f.Stream, f.Seq)
		}
	})
}

// call.PiLink: Generation is one more at each link-up before its hello is on
// Recv; Send and SendAudio fail while the link is down; and a link-up takes
// one hello of the bridge, a second on it dropped with no error. The bridge
// counts a control received only on the link-up that took it (pending.go,
// confirmSent), and it tells the link-ups apart by Generation.
func TestEachLinkUpRaisesGenerationBeforeItsHello(t *testing.T) {
	runInBubble(t, "the generation and the hello of each link-up", func(t *testing.T) {
		m := startMemLink(t)
		clk := newFakeClock(botT0)
		l, logs := startTestLink(t, m, clk)

		if l.Generation() != 0 || l.Up() {
			t.Fatalf("before the first link-up: generation %d, up %v; want 0, down", l.Generation(), l.Up())
		}
		for gen := uint64(1); gen <= 2; gen++ {
			c := m.pi.next(t)
			hello := linkPiHello(call.BuildRelease, 1)
			hello.JitterTargetMS = 40 + int(gen)
			c.send(t, call.Control{Type: call.TypeHello, Hello: hello})
			h := linkRecvHello(t, l)
			if g := l.Generation(); g != gen || !l.Up() || h.JitterTargetMS != hello.JitterTargetMS || l.Hello().JitterTargetMS != hello.JitterTargetMS {
				t.Fatalf("at link-up %d's hello: generation %d, up %v, hello %+v, Hello() %+v; want %d, up, the hello sent",
					gen, g, l.Up(), h, l.Hello(), gen)
			}
			for range 2 {
				if err := l.Send(linkBridgeHello()); err != nil {
					t.Fatalf("Send(the bridge's hello) on link-up %d: %v", gen, err)
				}
			}
			if err := l.Send(call.Control{Type: call.TypeRateFault, RateFault: &call.RateFault{SamplesPerSecond: 22050}}); err != nil {
				t.Fatalf("Send(rate_fault): %v", err)
			}
			if got := c.nextControl(t); got.Type != call.TypeHello {
				t.Fatalf("link-up %d's first message = %+v, want the bridge's hello", gen, got)
			}
			if got := c.nextControl(t); got.Type != call.TypeRateFault {
				t.Fatalf("link-up %d's second message = %+v, want the rate_fault: one hello only", gen, got)
			}
			c.close(websocket.CloseNormalClosure, "")
			clockWaitFor(t, func() bool { return !l.Up() }, "link-up %d down", gen)
			if err := l.Send(call.Control{Type: call.TypeRateFault, RateFault: &call.RateFault{SamplesPerSecond: 22050}}); err == nil {
				t.Fatal("Send while the link is down: no error")
			}
			if err := l.SendAudio(gen, call.Frame{Stream: call.StreamCallMix, PCM: make([]int16, 480)}); err == nil {
				t.Fatal("SendAudio while the link is down: no error")
			}
			clk.BlockUntil(t, 1)
			clk.Advance(time.Second)
		}
		var ups int
		for _, msg := range logs.messages(t) {
			if msg == "LINK up version=1" {
				ups++
			}
		}
		if ups != 2 {
			t.Fatalf("LINK up version=1 lines = %d, want one for each link-up, in %q", ups, logs.messages(t))
		}
	})

	// An owed busy that link-up 1 took, and that drops 1 s later, before the
	// 2 s that count it received, is sent again on link-up 2 and counted
	// received only 2 s after that send. The tick at 2 s after the first send
	// comes while link-up 2 is up and its hello still waits on Recv: only the
	// generation tells the bridge that this is not the link-up that took it.
	runInBubble(t, "an owed control counts as received only on the link-up that took it", func(t *testing.T) {
		ev := botCalEvent("ev1", botT0.Add(-10*time.Minute), botT0.Add(20*time.Minute))
		ev.Done, ev.Pending = true, calendar.Pending{Busy: true}
		h := newBotHarness(t, ev)
		m := startMemLink(t)
		l, _ := startTestLink(t, m, h.clk)
		d := h.deps()
		d.Link = l
		h.b = newBridge(&h.s, &d)
		h.turn(func() { h.b.start(h.ctx) })
		owes := func() bool { return h.cal.event("ev1").Pending.Busy }

		c1 := m.pi.next(t)
		c1.send(t, call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 1)})
		stop1 := c1.keepAlive()
		defer stop1()
		up := linkRecv(t, l)
		h.turn(func() { h.b.onLink(h.ctx, up) })
		if got := linkNextNotPong(t, c1); got.Type != call.TypeHello {
			t.Fatalf("link-up 1's first message = %+v, want the bridge's hello", got)
		}
		if got := linkNextNotPong(t, c1); got.Type != call.TypeBusy || got.Busy.Event.ID != "ev1" {
			t.Fatalf("link-up 1's next message = %+v, want the owed busy of ev1", got)
		}
		sentAt := h.clk.Now()
		h.advance(time.Second)

		stop1()
		c1.close(websocket.CloseNormalClosure, "")
		clockWaitFor(t, func() bool { return !l.Up() }, "link-up 1 down")
		// Link-up 1 lasted 1 s on the bridge's clock: the next dial is at once.
		c2 := m.pi.next(t)
		c2.send(t, call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 1)})
		stop2 := c2.keepAlive()
		defer stop2()
		clockWaitFor(t, func() bool { return l.Up() && l.Generation() == 2 }, "link-up 2, its hello not yet taken")

		h.advance(time.Second)
		if n := len(h.cal.callsOf("SetPending")); n != 0 || !owes() {
			t.Fatalf("2 s after link-up 1 took the busy, with link-up 2 up: %d record writes, busy owed %v; want none, still owed: link-up 1 dropped before 2 s",
				n, owes())
		}

		up = linkRecv(t, l)
		h.turn(func() { h.b.onLink(h.ctx, up) })
		if got := linkNextNotPong(t, c2); got.Type != call.TypeHello {
			t.Fatalf("link-up 2's first message = %+v, want the bridge's hello", got)
		}
		if got := linkNextNotPong(t, c2); got.Type != call.TypeBusy || got.Busy.Event.ID != "ev1" {
			t.Fatalf("link-up 2's next message = %+v, want the busy of ev1 again", got)
		}
		h.advance(time.Second)
		if n := len(h.cal.callsOf("SetPending")); n != 0 || !owes() {
			t.Fatalf("1 s after link-up 2 took the busy: %d record writes, busy owed %v; want none, still owed", n, owes())
		}
		h.advance(time.Second)
		writes := h.cal.callsOf("SetPending")
		if len(writes) != 1 || owes() || !writes[0].At.Equal(sentAt.Add(4*time.Second)) {
			t.Fatalf("record writes %+v, busy owed %v; want one write at %v, 2 s after link-up 2 took the busy, that owes it no more",
				writes, owes(), sentAt.Add(4*time.Second))
		}
	})
}

// linkNextNotPong reads the bridge's next control message but its pongs.
func linkNextNotPong(t *testing.T, c *linkConn) call.Control {
	t.Helper()
	for {
		if got := c.nextControl(t); got.Type != call.TypePong {
			return got
		}
	}
}

// linkBridge is runBridge with the release link client to a fake Pi, a fake
// metadata server, a fake Attendee and calendar, and the channels of
// Attendee's webhooks and audio.
type linkBridge struct {
	pi       *linkPi
	md       *linkMetadata
	told     *toldLink // link, as the bridge has it
	relay    *lagRelay // to the Pi; nil on the kernel's sockets
	link     *linkClient
	api      *fakeAttendee
	cal      *fakeCalendar
	clk      *fakeClock
	webhooks chan webhookEvent
	audio    chan audioIn
	logs     *botLogs
	s        settings
}

// startLinkBridge runs runBridge until the test ends, linked to a Pi whose
// hello is hello (nil: the test gives each connection's hello itself), with
// evs in the calendar.
func startLinkBridge(t *testing.T, hello *call.Hello, evs ...calendar.Event) *linkBridge {
	t.Helper()
	r := newLinkBridge(t, hello, evs...)
	r.run(t)
	return r
}

// newLinkBridge makes the fakes of a linkBridge on the in-memory network
// (startMemLinkAs), which run starts: a test may set them up first, as
// Attendee's bots that a restarted bridge finds. Call it inside a
// testing/synctest bubble.
func newLinkBridge(t *testing.T, hello *call.Hello, evs ...calendar.Event) *linkBridge {
	t.Helper()
	m := startMemLinkAs(t, linkPiName, hello)
	r := newLinkBridgeTo(m.pi, m.md, evs...)
	r.relay = m.relay
	m.join(r.link)
	return r
}

// newLinkBridgeTo is newLinkBridge to the fake Pi pi, with md as the
// metadata server.
func newLinkBridgeTo(pi *linkPi, md *linkMetadata, evs ...calendar.Event) *linkBridge {
	clk := newFakeClock(botT0)
	r := &linkBridge{
		pi: pi, md: md, api: newFakeAttendee(clk), cal: newFakeCalendar(clk, evs...), clk: clk,
		webhooks: make(chan webhookEvent), audio: make(chan audioIn, audioQueue), logs: &botLogs{},
	}
	r.s = linkSettings(r.pi, r.md)
	r.s.AudioPort, r.s.WebhookPort, r.s.BridgeKey = 9443, 9081, []byte("bridge-key")
	r.link = newLinkClient(&r.s, pi.ca.roots, clk, newLogger(r.logs, "bridge", slog.LevelDebug))
	r.told = &toldLink{linkClient: r.link}
	return r
}

// run runs runBridge until the test ends.
func (r *linkBridge) run(t *testing.T) {
	t.Helper()
	log := newLogger(r.logs, "bridge", slog.LevelDebug)
	deps := bridgeDeps{API: r.api, Link: r.told, Calendar: r.cal, Clock: r.clk, Log: log,
		Webhooks: r.webhooks, Audio: r.audio, Sockets: &botSockets{}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runBridge(ctx, r.s, deps) }()
	t.Cleanup(func() {
		cancel()
		if err := clockRecv(t, done, clockWaitLimit, "runBridge to return after its context ended"); err != nil {
			t.Errorf("runBridge: %v", err)
		}
	})
}
