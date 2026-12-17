package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// testerAnswerTTL bounds how long the bridge keeps the broker's answer
	// about one organizer. The broker answers from a view of the group at most
	// 10 minutes old, so a person who leaves the group stops counting within
	// 20 minutes.
	testerAnswerTTL = 10 * time.Minute
	// membershipPath is the broker's route that answers whether an address is
	// a member of a group, nested groups included, for a group the caller's
	// entry at the broker names.
	membershipPath = "/v1/entitlement/membership"
	// membershipResponseLimit bounds the broker's answer, {"member":true}.
	membershipResponseLimit = 4 << 10
)

// testerSettings are the tester check's settings, which both modes read:
// BRIDGE_TESTER_GROUP, the group whose members' events the bridge takes;
// BRIDGE_BROKER_URL, the origin of the secrets broker, which answers for the
// group; BRIDGE_BROKER_ADDRESS, the address the bridge dials for it, on port
// 443 unless it names one, so the broker's name needs no DNS record where the
// bridge runs; and BRIDGE_BROKER_AUDIENCE, the audience of the bridge's ID
// token at the broker.
type testerSettings struct {
	Group, BrokerURL, BrokerAddress, BrokerAudience string
}

// testerSettingsFromEnv reads the tester check's settings, each required, and
// gives each one it refused as KEY=unset or KEY=malformed. BRIDGE_TESTER_GROUP
// is one address; BRIDGE_BROKER_URL is an https origin, kept as
// https://<host>.
func testerSettingsFromEnv(getenv func(string) string) (testerSettings, []string) {
	var refused []string
	read := func(key string, ok func(string) bool) string {
		v := strings.TrimSpace(getenv(key))
		switch {
		case v == "":
			refused = append(refused, key+"=unset")
		case !ok(v):
			refused = append(refused, key+"=malformed")
		}
		return v
	}
	set := func(string) bool { return true }
	s := testerSettings{
		Group:          read("BRIDGE_TESTER_GROUP", isAddress),
		BrokerURL:      read("BRIDGE_BROKER_URL", isHTTPSOrigin),
		BrokerAddress:  read("BRIDGE_BROKER_ADDRESS", set),
		BrokerAudience: read("BRIDGE_BROKER_AUDIENCE", set),
	}
	if isHTTPSOrigin(s.BrokerURL) {
		s.BrokerURL = strings.TrimSuffix(s.BrokerURL, "/")
	}
	return s, refused
}

// isAddress reports whether v is one mail address: a local part, one "@" and
// a domain, with no space or comma.
func isAddress(v string) bool {
	local, domain, ok := strings.Cut(v, "@")
	return ok && local != "" && domain != "" && !strings.ContainsAny(v, " \t,") && !strings.Contains(domain, "@")
}

// isHTTPSOrigin reports whether v is https://<host>, with a port or a
// trailing "/" at most.
func isHTTPSOrigin(v string) bool {
	u, err := url.Parse(v)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil &&
		(u.Path == "" || u.Path == "/") && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}

// brokerTesters is the calendar's tester check (calendar.Testers): it asks
// the secrets broker whether an organizer is a member of the tester group,
// and keeps each answer, a member's or not, for less than testerAnswerTTL.
// It keeps no error: the next check asks again.
type brokerTesters struct {
	url, group, audience string
	// token mints the instance's ID token for an audience.
	token  func(ctx context.Context, audience string) (string, error)
	client *http.Client
	now    func() time.Time

	mu      sync.Mutex
	answers map[string]testerAnswer // by the organizer's address in lower case
}

type testerAnswer struct {
	tester bool
	asked  time.Time
}

// brokerStatusError is the broker's answer other than 200.
type brokerStatusError struct{ Status int }

func (e *brokerStatusError) Error() string {
	return "the broker answered " + strconv.Itoa(e.Status)
}

// newBrokerTesters is the tester check s names, with the ID tokens token
// mints. roots checks the broker's certificate; nil, as the release gives,
// takes the system's. The client dials s.BrokerAddress alone, never through a
// proxy, checks the certificate for the host of s.BrokerURL, and follows no
// redirect.
func newBrokerTesters(s testerSettings, roots *x509.CertPool, token func(context.Context, string) (string, error), now func() time.Time) *brokerTesters {
	addr := withPort(s.BrokerAddress, "443")
	dialer := &net.Dialer{}
	return &brokerTesters{
		url: s.BrokerURL, group: s.Group, audience: s.BrokerAudience, token: token, now: now,
		client: &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return dialer.DialContext(ctx, network, addr)
				},
				TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		answers: map[string]testerAnswer{},
	}
}

// IsTester reports whether email is a member of the tester group, by the
// broker's answer.
func (b *brokerTesters) IsTester(ctx context.Context, email string) (bool, error) {
	key := strings.ToLower(email)
	asked := b.now()
	b.mu.Lock()
	a, ok := b.answers[key]
	b.mu.Unlock()
	if ok && asked.Sub(a.asked) < testerAnswerTTL {
		return a.tester, nil
	}
	tester, err := b.ask(ctx, email)
	if err != nil {
		return false, err
	}
	b.mu.Lock()
	b.answers[key] = testerAnswer{tester: tester, asked: asked}
	b.mu.Unlock()
	return tester, nil
}

// ask posts {"group": <the group>, "member": email} to the broker's
// membership route with the instance's ID token, and takes a 200 whose
// member is a boolean alone.
func (b *brokerTesters) ask(ctx context.Context, email string) (bool, error) {
	token, err := b.token(ctx, b.audience)
	if err != nil {
		return false, fmt.Errorf("mint the ID token for the broker: %w", err)
	}
	body, err := json.Marshal(map[string]string{"group": b.group, "member": email})
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url+membershipPath, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false, &brokerStatusError{Status: resp.StatusCode}
	}
	var answer struct {
		Member *bool `json:"member"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, membershipResponseLimit)).Decode(&answer); err != nil {
		return false, fmt.Errorf("read the broker's answer: %w", err)
	}
	if answer.Member == nil {
		return false, errors.New("the broker's answer has no member")
	}
	return *answer.Member, nil
}
