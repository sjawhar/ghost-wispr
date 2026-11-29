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
// /call or refuses the test pool's, or drops or changes anything else of the
// release's table, or changes the table it is given. The control, the
// release's table itself, admits the call pool's bridge: so the refusal is
// the fault table's, not the test token's.
func TestAFaultBuildAdmitsTheTestPoolAlone(t *testing.T) {
	release := faultTestTable()
	fault := callfaultAuth(release)
	want := faultTestTable()
	want.Rows = append(want.Rows[:3], want.Rows[4])
	if !reflect.DeepEqual(fault, want) {
		t.Errorf("callfaultAuth gave\n%+v\nwant every api row and the test pool's call row alone:\n%+v", fault, want)
	}
	if !reflect.DeepEqual(release, faultTestTable()) {
		t.Errorf("callfaultAuth changed the table it was given: %+v", release)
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
