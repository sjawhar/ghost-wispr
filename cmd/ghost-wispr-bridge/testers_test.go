package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testerBrokerName is the name the fake broker's certificate carries: the
// host of BRIDGE_BROKER_URL in the tests.
const testerBrokerName = "broker.example.com"

// testerTestSettings are the tester check's settings with neutral values, for
// a broker at addr.
func testerTestSettings(addr string) testerSettings {
	return testerSettings{
		Group:          "access-testers@example.com",
		BrokerURL:      "https://" + testerBrokerName,
		BrokerAddress:  addr,
		BrokerAudience: "broker-audience",
	}
}

// testerRequest is what one request to the fake broker carried.
type testerRequest struct {
	method, path, host, authorization, contentType string
	body                                           map[string]string
	group, member                                  string
}

// testerBroker is the secrets broker's membership route on TLS: it keeps
// each request, and answers each with answer, which by default gives
// {"member": true} for each address of members and {"member": false} for any
// other.
type testerBroker struct {
	srv      *httptest.Server
	mu       sync.Mutex
	requests []testerRequest
	answer   func(w http.ResponseWriter, member string)
}

// startTesterBroker starts the fake broker with a certificate for
// testerBrokerName alone.
func startTesterBroker(t *testing.T, ca *linkCA, members map[string]bool) *testerBroker {
	t.Helper()
	return startTesterBrokerAs(t, ca, testerBrokerName, members)
}

func startTesterBrokerAs(t *testing.T, ca *linkCA, certName string, members map[string]bool) *testerBroker {
	t.Helper()
	b := &testerBroker{answer: testerMembers(members)}
	b.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
		b.mu.Lock()
		b.requests = append(b.requests, testerRequest{
			method: r.Method, path: r.URL.Path, host: r.Host,
			authorization: r.Header.Get("Authorization"), contentType: r.Header.Get("Content-Type"),
			body: body, group: body["group"], member: body["member"],
		})
		answer := b.answer
		b.mu.Unlock()
		answer(w, body["member"])
	}))
	b.srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{ca.leaf(t, certName)}}
	b.srv.StartTLS()
	t.Cleanup(b.srv.Close)
	return b
}

// testerMembers answers as the broker does: {"member": true} for each
// address of members, {"member": false} for any other.
func testerMembers(members map[string]bool) func(http.ResponseWriter, string) {
	return func(w http.ResponseWriter, member string) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"member": members[member]})
	}
}

func (b *testerBroker) addr() string { return b.srv.Listener.Addr().String() }

func (b *testerBroker) setAnswer(answer func(http.ResponseWriter, string)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.answer = answer
}

func (b *testerBroker) requestList() []testerRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.requests)
}

// newTestTesters is the bridge's tester check against s's broker, trusting
// roots, with ID tokens from md and the time of clk.
func newTestTesters(s testerSettings, roots *x509.CertPool, md *linkMetadata, clk *fakeClock) *brokerTesters {
	return newBrokerTesters(s, roots, func(ctx context.Context, audience string) (string, error) {
		return metadataIDToken(ctx, md.srv.URL, audience)
	}, clk.Now)
}

// The bridge asks the broker's membership route whether the organizer is a
// member of BRIDGE_TESTER_GROUP, with the instance's ID token for
// BRIDGE_BROKER_AUDIENCE, at BRIDGE_BROKER_ADDRESS under the name of
// BRIDGE_BROKER_URL, and takes the broker's answer.
func TestTheBridgeAsksTheBrokerWhetherAnOrganizerIsATester(t *testing.T) {
	ca := newLinkCA(t)
	broker := startTesterBroker(t, ca, map[string]bool{"alice@example.com": true})
	md := startLinkMetadata(t)
	testers := newTestTesters(testerTestSettings(broker.addr()), ca.roots, md, newFakeClock(botT0))

	organizers := []string{"alice@example.com", "carol@example.com"}
	for i, want := range []bool{true, false} {
		got, err := testers.IsTester(t.Context(), organizers[i])
		if err != nil || got != want {
			t.Fatalf("IsTester(%s) = %t, %v; want %t", organizers[i], got, err, want)
		}
	}
	reqs := broker.requestList()
	if len(reqs) != 2 {
		t.Fatalf("%d requests to the broker, want one for each organizer: %+v", len(reqs), reqs)
	}
	for i, got := range reqs {
		want := testerRequest{
			method: http.MethodPost, path: "/v1/entitlement/membership", host: testerBrokerName,
			authorization: fmt.Sprintf("Bearer id-token-%d", i+1), contentType: "application/json",
			body:  map[string]string{"group": "access-testers@example.com", "member": organizers[i]},
			group: "access-testers@example.com", member: organizers[i],
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("request %d to the broker:\n got %+v\nwant %+v", i, got, want)
		}
	}
	mdReqs := md.requests()
	if len(mdReqs) != 2 {
		t.Fatalf("%d ID token requests, want one for each request to the broker", len(mdReqs))
	}
	for _, r := range mdReqs {
		q := r.URL.Query()
		if r.URL.Path != "/computeMetadata/v1/instance/service-accounts/default/identity" || q.Get("audience") != "broker-audience" || q.Get("format") != "full" {
			t.Errorf("ID token request %s, want the instance's identity for BRIDGE_BROKER_AUDIENCE with format=full", r.URL)
		}
	}
}

// The broker reads the group at most 10 minutes back, and the bridge keeps an
// answer, a member's or not, for less than 10 minutes more: a person who
// leaves the group stops counting within 20 minutes.
func TestATesterAnswerIsKeptLessThanTenMinutes(t *testing.T) {
	ca := newLinkCA(t)
	broker := startTesterBroker(t, ca, map[string]bool{"alice@example.com": true})
	md := startLinkMetadata(t)
	clk := newFakeClock(botT0)
	testers := newTestTesters(testerTestSettings(broker.addr()), ca.roots, md, clk)
	ask := func(organizer string, want bool, wantRequests int) {
		t.Helper()
		got, err := testers.IsTester(t.Context(), organizer)
		if err != nil || got != want {
			t.Fatalf("at %s: IsTester(%s) = %t, %v; want %t", clk.Now().Sub(botT0), organizer, got, err, want)
		}
		if n := len(broker.requestList()); n != wantRequests {
			t.Fatalf("at %s, after IsTester(%s): %d requests to the broker, want %d", clk.Now().Sub(botT0), organizer, n, wantRequests)
		}
	}

	ask("alice@example.com", true, 1)
	clk.Advance(10*time.Minute - time.Second)
	ask("Alice@Example.COM", true, 1) // the same address, kept
	ask("carol@example.com", false, 2)
	broker.setAnswer(testerMembers(nil)) // alice leaves the group
	clk.Advance(time.Second)
	ask("alice@example.com", false, 3)
	ask("carol@example.com", false, 3) // carol's answer is a second old
}

// Every answer but a 200 whose member is a boolean is no answer, and the
// bridge keeps none: it asks again the next time.
func TestEveryOtherAnswerOfTheBrokerIsNoAnswer(t *testing.T) {
	status := func(code int, body string) func(http.ResponseWriter, string) {
		return func(w http.ResponseWriter, _ string) {
			w.Header().Set("Content-Type", "application/json")
			if code == http.StatusServiceUnavailable {
				w.Header().Set("Retry-After", "30")
			}
			w.WriteHeader(code)
			_, _ = io.WriteString(w, body)
		}
	}
	for _, tc := range []struct {
		name   string
		answer func(http.ResponseWriter, string)
		class  string
	}{
		{"a request the broker refuses", status(http.StatusBadRequest, `{"error":"REQUEST_INVALID"}`), "status=400"},
		{"a token the broker refuses", status(http.StatusUnauthorized, `{"error":"ACCOUNT_TOKEN_INVALID"}`), "status=401"},
		{"a caller the broker does not list", status(http.StatusForbidden, `{"error":"ACCOUNT_NOT_LISTED"}`), "status=403"},
		{"a group the caller may not ask about", status(http.StatusForbidden, `{"error":"GROUP_NOT_ALLOWED"}`), "status=403"},
		{"a broker that cannot read the group", status(http.StatusServiceUnavailable, `{"error":"MEMBERSHIP_UNAVAILABLE"}`), "status=503"},
		{"a redirect", func(w http.ResponseWriter, _ string) {
			w.Header().Set("Location", "/moved")
			w.WriteHeader(http.StatusFound)
		}, "status=302"},
		{"an answer with no member", status(http.StatusOK, `{}`), "status=none reason=other"},
		{"a member that is not a boolean", status(http.StatusOK, `{"member":"yes"}`), "status=none reason=malformed"},
		{"an answer that is not JSON", status(http.StatusOK, `member`), "status=none reason=malformed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ca := newLinkCA(t)
			broker := startTesterBroker(t, ca, nil)
			broker.setAnswer(tc.answer)
			testers := newTestTesters(testerTestSettings(broker.addr()), ca.roots, startLinkMetadata(t), newFakeClock(botT0))
			got, err := testers.IsTester(t.Context(), "alice@example.com")
			if err == nil || got {
				t.Fatalf("IsTester = %t, %v; want false and an error", got, err)
			}
			if class := errorClass(err); class != tc.class {
				t.Errorf("errorClass = %q, want %q", class, tc.class)
			}
			// The control: once the broker answers, the next check asks it again.
			broker.setAnswer(testerMembers(map[string]bool{"alice@example.com": true}))
			if got, err := testers.IsTester(t.Context(), "alice@example.com"); err != nil || !got {
				t.Fatalf("after the broker answers: IsTester = %t, %v; want true", got, err)
			}
			if n := len(broker.requestList()); n != 2 {
				t.Errorf("%d requests to the broker, want 2: the failed answer was kept", n)
			}
		})
	}

	t.Run("no ID token", func(t *testing.T) {
		ca := newLinkCA(t)
		broker := startTesterBroker(t, ca, map[string]bool{"alice@example.com": true})
		md := startLinkMetadata(t)
		var refuse atomic.Bool
		refuse.Store(true)
		testers := newBrokerTesters(testerTestSettings(broker.addr()), ca.roots, func(ctx context.Context, audience string) (string, error) {
			if refuse.Load() {
				return "", &metadataStatusError{Status: http.StatusServiceUnavailable}
			}
			return metadataIDToken(ctx, md.srv.URL, audience)
		}, newFakeClock(botT0).Now)
		if got, err := testers.IsTester(t.Context(), "alice@example.com"); err == nil || got {
			t.Fatalf("IsTester = %t, %v; want false and an error", got, err)
		}
		if n := len(broker.requestList()); n != 0 {
			t.Errorf("%d requests to the broker with no ID token, want none", n)
		}
		refuse.Store(false)
		if got, err := testers.IsTester(t.Context(), "alice@example.com"); err != nil || !got {
			t.Fatalf("with an ID token: IsTester = %t, %v; want true", got, err)
		}
	})
	t.Run("a certificate of another name", func(t *testing.T) {
		ca := newLinkCA(t)
		broker := startTesterBrokerAs(t, ca, "elsewhere.example.com", map[string]bool{"alice@example.com": true})
		testers := newTestTesters(testerTestSettings(broker.addr()), ca.roots, startLinkMetadata(t), newFakeClock(botT0))
		var hostname x509.HostnameError
		if got, err := testers.IsTester(t.Context(), "alice@example.com"); !errors.As(err, &hostname) || got {
			t.Fatalf("IsTester = %t, %v; want false and the certificate's refusal", got, err)
		}
		if n := len(broker.requestList()); n != 0 {
			t.Errorf("%d requests reached a broker whose certificate names another host, want none", n)
		}
	})
	t.Run("nothing at the address", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		_ = ln.Close()
		testers := newTestTesters(testerTestSettings(addr), newLinkCA(t).roots, startLinkMetadata(t), newFakeClock(botT0))
		got, err := testers.IsTester(t.Context(), "alice@example.com")
		if err == nil || got {
			t.Fatalf("IsTester = %t, %v; want false and an error", got, err)
		}
		if class := errorClass(err); class != "status=none reason=network" {
			t.Errorf("errorClass = %q, want status=none reason=network", class)
		}
	})
}
