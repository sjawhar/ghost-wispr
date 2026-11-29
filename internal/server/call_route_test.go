package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// callRouteWait bounds each real-time wait of the /call route's tests.
const callRouteWait = 10 * time.Second

// callStub stands in for the Pi's link behind /call: it records each bridge
// it serves, and serves each until its client closes, or its context ends,
// when it closes the connection as going away, as the link does.
type callStub struct {
	mu     sync.Mutex
	served []CallBridge
}

func (s *callStub) serve(ctx context.Context, conn *websocket.Conn, bridge CallBridge) {
	s.mu.Lock()
	s.served = append(s.served, bridge)
	s.mu.Unlock()
	stop := context.AfterFunc(ctx, func() {
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseGoingAway, ""), time.Now().Add(time.Second))
		_ = conn.Close()
	})
	defer stop()
	defer func() { _ = conn.Close() }()
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}

func (s *callStub) bridges() []CallBridge {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.served)
}

// callRouteRig is the server's whole handler, with the spec's table and
// real ID tokens, and a callStub behind /call, listening on a real socket.
type callRouteRig struct {
	keys   *keyServer
	stub   *callStub
	server *httptest.Server
}

func newCallRouteRig(t *testing.T) *callRouteRig {
	t.Helper()
	keys := newKeyServer(t)
	rig := &callRouteRig{keys: keys, stub: &callStub{}}
	hooks := &ControlHooks{
		Authorizer: NewAuthorizer(testTable(false), testAudience, keys.validator(t), discardLogger(), time.Now),
		ServeCall:  rig.stub.serve,
	}
	h, err := Handler(testStaticFS(t), NewHub(), &apiStoreStub{}, hooks, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	rig.server = httptest.NewServer(h)
	t.Cleanup(rig.server.Close)
	return rig
}

// dial opens /call as account's bridge, from the call pools' subnet through
// Serve, and gives the connection, or the status the route refused it with.
func (rig *callRouteRig) dial(t *testing.T, account string) (*websocket.Conn, int) {
	t.Helper()
	header := http.Header{}
	header.Set("X-Forwarded-For", callAddr)
	header.Set("Authorization", "Bearer "+rig.keys.rs256(t, idClaims(account)))
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(rig.server.URL, "http")+"/call", header)
	if err != nil {
		if resp == nil {
			t.Fatalf("dial /call as %s: %v", account, err)
		}
		return nil, resp.StatusCode
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, http.StatusSwitchingProtocols
}

func (rig *callRouteRig) mustDial(t *testing.T, account string) *websocket.Conn {
	t.Helper()
	conn, status := rig.dial(t, account)
	if conn == nil {
		t.Fatalf("dial /call as %s answered %d, want the socket", account, status)
	}
	return conn
}

// ended fails the test unless conn's link ends, by a close or the
// connection's end, within callRouteWait.
func ended(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(callRouteWait))
	_, _, err := conn.ReadMessage()
	var ne interface{ Timeout() bool }
	if err == nil || (errors.As(err, &ne) && ne.Timeout()) {
		t.Fatalf("the link did not end: %v", err)
	}
}

// TestCallSocketRefusesASecondClient fails if /call serves a second client
// while one holds it, whatever the newcomer's pool when the holder has the
// call preference, or a newcomer with no preference over a holder without
// it; or if the next client is not served once the holder has left.
func TestCallSocketRefusesASecondClient(t *testing.T) {
	for _, holder := range []string{callAccount, testPoolAccount} {
		t.Run(holder, func(t *testing.T) {
			rig := newCallRouteRig(t)
			first := rig.mustDial(t, holder)
			newcomers := []string{testPoolAccount}
			if holder == callAccount {
				newcomers = append(newcomers, callAccount)
			}
			for _, account := range newcomers {
				if _, status := rig.dial(t, account); status != http.StatusConflict {
					t.Errorf("a second client, %s, while %s holds /call: answered %d, want 409", account, holder, status)
				}
			}
			_ = first.Close()
			deadline := time.Now().Add(callRouteWait)
			for {
				conn, status := rig.dial(t, testPoolAccount)
				if conn != nil {
					break
				}
				if status != http.StatusConflict || time.Now().After(deadline) {
					t.Fatalf("control: once the holder left, a new client answered %d, want the socket", status)
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

// TestTheCallPoolTakesCallFromTheTestPool fails if the call pool's bridge,
// the table's call_preference account, does not take /call from the test
// pool's bridge, closing the test bridge's link, or if the test pool's
// bridge takes it the other way.
func TestTheCallPoolTakesCallFromTheTestPool(t *testing.T) {
	rig := newCallRouteRig(t)
	test := rig.mustDial(t, testPoolAccount)
	rig.mustDial(t, callAccount)
	ended(t, test)
	if _, status := rig.dial(t, testPoolAccount); status != http.StatusConflict {
		t.Errorf("the test pool's bridge while the call pool's holds /call: answered %d, want 409", status)
	}
	// The client's dial returns at the upgrade, a moment before the link
	// takes the bridge.
	want := []CallBridge{{Account: testPoolAccount}, {Account: callAccount, Preferred: true}}
	deadline := time.Now().Add(callRouteWait)
	for got := rig.stub.bridges(); !slices.Equal(got, want); got = rig.stub.bridges() {
		if len(got) > len(want) || time.Now().After(deadline) {
			t.Fatalf("the link served %+v, want %+v", got, want)
		}
		time.Sleep(time.Millisecond)
	}
}
