package main

import (
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/call"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/server"
)

// faultTestTable is a release table in neutral names, in the shape of the
// release's ghost-wispr.yaml: enforced, a member domain, the Pi, the members
// and a box identity on the API, and the two call pools' accounts on /call,
// the call pool's with the call preference.
func faultTestTable() config.Auth {
	return config.Auth{Enforce: true, MemberDomains: []string{"example.com"}, Rows: []config.AuthRow{
		{Kind: config.PrincipalPi, Routes: config.RoutesAPI},
		{Kind: config.PrincipalMember, Routes: config.RoutesAPI},
		{Kind: config.PrincipalAccount, Email: "dev-box@example-project.iam.gserviceaccount.com", Routes: config.RoutesAPI},
		{Kind: config.PrincipalAccount, Email: linkCallAccount, Routes: config.RoutesCall, CallPreference: true},
		{Kind: config.PrincipalAccount, Email: linkTestAccount, Routes: config.RoutesCall},
	}}
}

// TestAFaultBuildAdmitsTheTestPoolAlone fails if callfaultAuth's table, the
// one the Pi's callfault build serves, admits the call pool's bridge on
// /call or refuses the test pool's, or serves the call pool's account on an
// API route, which the release refuses from the start (R17), or drops or
// changes anything else of the release's table, or changes the table it is
// given. The control, the release's table itself, admits the call pool's
// bridge: so the refusal is the fault table's, not the test token's.
func TestAFaultBuildAdmitsTheTestPoolAlone(t *testing.T) {
	release := faultTestTable()
	release.Enforce = false // observe mode, as the release ships
	fault := callfaultAuth(release)
	want := faultTestTable()
	want.Enforce = false
	want.Rows = append(want.Rows[:3], want.Rows[4])
	want.Barred = map[string]bool{linkCallAccount: true}
	if !reflect.DeepEqual(fault, want) {
		t.Errorf("callfaultAuth gave\n%+v\nwant every api row, the test pool's call row alone, and the call pool's account barred:\n%+v", fault, want)
	}
	given := faultTestTable()
	given.Enforce = false
	if !reflect.DeepEqual(release, given) {
		t.Errorf("callfaultAuth changed the table it was given: %+v", release)
	}
	r := newLinkRigWith(t, linkRigOptions{hooks: func(h *server.ControlHooks) {
		h.Authorizer = server.NewAuthorizer(fault, linkAudience, linkTokens{}, discardLogger, time.Now)
	}})
	if status := r.apiStatusAs(linkCallAccount, "100.64.1.2"); status != http.StatusUnauthorized {
		t.Errorf("the fault table answered the call pool's token on GET /api/status from a tailnet address with %d, want 401", status)
	}

	for _, tc := range []struct {
		name     string
		table    config.Auth
		account  string
		admitted bool
	}{
		{"the fault table refuses the call pool's bridge", fault, linkCallAccount, false},
		{"the fault table admits the test pool's bridge", fault, linkTestAccount, true},
		{"control: the release table admits the call pool's bridge", release, linkCallAccount, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLinkRigWith(t, linkRigOptions{hooks: func(h *server.ControlHooks) {
				h.Authorizer = server.NewAuthorizer(tc.table, linkAudience, linkTokens{}, discardLogger, time.Now)
			}})
			if tc.admitted {
				if _, hello := r.dial(tc.account); hello.Build != call.BuildRelease {
					t.Errorf("the Pi's hello to %s names build %q", tc.account, hello.Build)
				}
				return
			}
			conn, resp, err := r.dialRaw(tc.account)
			if err == nil {
				_ = conn.Close()
				t.Fatalf("/call admitted %s's bridge", tc.account)
			}
			status := 0
			if resp != nil {
				status = resp.StatusCode
			}
			if status != http.StatusUnauthorized {
				t.Fatalf("/call answered %s's bridge with status %d (%v), want 401: the table names no such account on /call", tc.account, status, err)
			}
		})
	}
}

// TestBothBuildsReadTheCallPreferenceOneWay fails if the release's
// authorizer and the callfault build's table (callfaultAuth) disagree on
// which account has the call preference: the release gives it to an account
// whose call row has call_preference, and the callfault build drops every
// call row of that account, so its bridge reaches no test build. A flag on
// an api row gives the preference to nobody in either build: the account
// then takes /call from nobody, and the callfault build keeps its call row,
// as for any account without the preference. A table from config has no
// such flag (TestCallPreferenceBelongsToOneAccountsCallRow); these tables
// are built here, as a caller could.
func TestBothBuildsReadTheCallPreferenceOneWay(t *testing.T) {
	pi := config.AuthRow{Kind: config.PrincipalPi, Routes: config.RoutesAPI}
	callRow := func(email string, preferred bool) config.AuthRow {
		return config.AuthRow{Kind: config.PrincipalAccount, Email: email, Routes: config.RoutesCall, CallPreference: preferred}
	}
	for _, tc := range []struct {
		name      string
		rows      []config.AuthRow
		preferred bool // the release prefers linkCallAccount, and the callfault build refuses it
	}{
		{"a second call row of the preferred account", []config.AuthRow{pi, callRow(linkCallAccount, true), callRow(linkCallAccount, false), callRow(linkTestAccount, false)}, true},
		{"the flag on the account's api row", []config.AuthRow{
			pi, callRow(linkCallAccount, false),
			{Kind: config.PrincipalAccount, Email: linkCallAccount, Routes: config.RoutesAPI, CallPreference: true},
			callRow(linkTestAccount, false),
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := config.Auth{Rows: tc.rows}
			r := newLinkRigWith(t, linkRigOptions{hooks: func(h *server.ControlHooks) {
				h.Authorizer = server.NewAuthorizer(release, linkAudience, linkTokens{}, discardLogger, time.Now)
			}})
			r.dial(linkTestAccount)
			conn, resp, err := r.dialRaw(linkCallAccount)
			took := err == nil
			if took {
				_ = conn.Close()
			} else if resp == nil || resp.StatusCode != http.StatusConflict {
				t.Fatalf("control: the release answered %s's dial with %v, want the socket or 409", linkCallAccount, err)
			}
			if took != tc.preferred {
				t.Errorf("the release's /call: %s took it from the test pool's bridge: %t, want %t", linkCallAccount, took, tc.preferred)
			}

			fault := newLinkRigWith(t, linkRigOptions{hooks: func(h *server.ControlHooks) {
				h.Authorizer = server.NewAuthorizer(callfaultAuth(release), linkAudience, linkTokens{}, discardLogger, time.Now)
			}})
			conn, resp, err = fault.dialRaw(linkCallAccount)
			admitted := err == nil
			if admitted {
				_ = conn.Close()
			} else if resp == nil || resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("control: the callfault build answered %s's dial with %v, want the socket or 401", linkCallAccount, err)
			}
			if admitted == tc.preferred {
				t.Errorf("the callfault build admits %s on /call: %t, want %t", linkCallAccount, admitted, !tc.preferred)
			}
		})
	}
}
