//go:build callfault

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
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/compute/metadata"
	"google.golang.org/api/option"
)

// The test bridge's delegated scope, as A3n's pools.go sets
// BRIDGE_DELEGATION_SCOPE (the sign-in contract, section 1), and the
// calendar scopes that its start probes.
const (
	ownSpaceScope         = "https://www.googleapis.com/auth/meetings.space.created"
	ownSpaceEventsScope   = "https://www.googleapis.com/auth/calendar.events"
	ownSpaceReadonlyScope = "https://www.googleapis.com/auth/calendar.readonly"
)

// The run's own space as the fake Meet API makes it.
const (
	ownSpaceName = "spaces/jQCFfuBOdN5z"
	ownSpaceURI  = "https://meet.google.com/abc-mnop-xyz"
	ownSpaceRun  = "46571262035"
)

// ownSpaceConfig is the config that the fake's spaces.create returns, as
// Google's reference writes a SpaceConfig (spaces#SpaceConfig), spread over
// lines so that the log line shows it compact.
const ownSpaceConfig = `{
  "accessType": "RESTRICTED",
  "entryPointAccess": "ALL",
  "moderation": "OFF",
  "attendanceReportGenerationType": "DO_NOT_GENERATE",
  "artifactConfig": {
    "recordingConfig": {"autoRecordingGeneration": "OFF"},
    "transcriptionConfig": {"autoTranscriptionGeneration": "OFF"},
    "smartNotesConfig": {"autoSmartNotesGeneration": "OFF"}
  }
}`

// ownSpaceConfigLine is ownSpaceConfig compact, as the OWN-SPACE line holds it.
const ownSpaceConfigLine = `{"accessType":"RESTRICTED","entryPointAccess":"ALL","moderation":"OFF","attendanceReportGenerationType":"DO_NOT_GENERATE","artifactConfig":{"recordingConfig":{"autoRecordingGeneration":"OFF"},"transcriptionConfig":{"autoTranscriptionGeneration":"OFF"},"smartNotesConfig":{"autoSmartNotesGeneration":"OFF"}}}`

// ownSpaceRefusal is how the fake token endpoint answers a scope: zero issues
// its token.
type ownSpaceRefusal struct {
	status int
	body   string
}

// ownSpaceGoogle answers, in process, the delegated sign-in's three
// endpoints (the metadata server, signJwt, the OAuth token endpoint) for
// each scope as the test sets it, and keeps the claims of each signed JWT.
// The token of a scope it issues is "token-for-" and the scope's last part.
type ownSpaceGoogle struct {
	mu      sync.Mutex
	refuse  map[string]ownSpaceRefusal // by scope
	claims  []map[string]any
	scopes  []string // the scope of each token exchange, in order
	tokens  []string // each token issued
	refused []string // each scope refused
}

func (g *ownSpaceGoogle) RoundTrip(r *http.Request) (*http.Response, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	answer := func(code int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	switch {
	case r.URL.Host == "169.254.169.254" && r.URL.Path == "/computeMetadata/v1/instance/service-accounts/default/email":
		return answer(http.StatusOK, dwdAccount)
	case r.URL.Host == "iamcredentials.googleapis.com" && strings.HasSuffix(r.URL.Path, ":signJwt"):
		var req struct{ Payload string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return answer(http.StatusBadRequest, `{"error":{"code":400}}`)
		}
		var claims map[string]any
		if err := json.Unmarshal([]byte(req.Payload), &claims); err != nil {
			return answer(http.StatusBadRequest, `{"error":{"code":400}}`)
		}
		g.claims = append(g.claims, claims)
		scope, _ := claims["scope"].(string)
		return answer(http.StatusOK, fmt.Sprintf(`{"keyId":"key-1","signedJwt":%q}`, "jwt."+scope))
	case r.URL.Host == "oauth2.googleapis.com" && r.URL.Path == "/token":
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		scope := strings.TrimPrefix(form.Get("assertion"), "jwt.")
		g.scopes = append(g.scopes, scope)
		if ref, ok := g.refuse[scope]; ok {
			g.refused = append(g.refused, scope)
			return answer(ref.status, ref.body)
		}
		token := ownSpaceToken(scope)
		g.tokens = append(g.tokens, token)
		return answer(http.StatusOK, fmt.Sprintf(`{"access_token":%q,"token_type":"Bearer","expires_in":3600}`, token))
	default:
		return answer(http.StatusNotFound, `{"error":{"code":404}}`)
	}
}

// ownSpaceToken is the token that ownSpaceGoogle issues for scope.
func ownSpaceToken(scope string) string {
	return "token-for-" + scope[strings.LastIndex(scope, "/")+1:]
}

func (g *ownSpaceGoogle) signedClaims() []map[string]any {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.claims)
}

// reach is the test bridge's way to Google, the fake Meet API and the fake
// Redis.
func (g *ownSpaceGoogle) reach(meet *ownSpaceMeet, redis *ownSpaceRedis) googleReach {
	client := &http.Client{Transport: g}
	r := googleReach{md: metadata.NewClient(client), signIn: []option.ClientOption{option.WithHTTPClient(client)}}
	if meet != nil {
		r.meetBase = meet.srv.URL
	}
	if redis != nil {
		r.redis = redis.ln.Addr().String()
	}
	return r
}

// ownSpaceRequest is one request that the fake Meet API got.
type ownSpaceRequest struct {
	Method, Path, Body, Auth string
}

// ownSpaceMeet stands in for the Meet REST API v2 at meet.googleapis.com:
// spaces.create, spaces.get, spaces.endActiveConference and
// spaces.members.create, list and delete, in the shapes of Google's
// reference (developers.google.com/workspace/meet/api/reference/rest/v2).
// The space's call is active until endActiveConference, and then for
// clearAfter more reads of spaces.get (-1: always).
type ownSpaceMeet struct {
	srv *httptest.Server

	mu         sync.Mutex
	requests   []ownSpaceRequest
	members    []ownSpaceMember
	nextMember int
	ended      bool
	readsAfter int
	clearAfter int
}

type ownSpaceMember struct{ Name, Email string }

func newOwnSpaceMeet(t *testing.T, clearAfter int) *ownSpaceMeet {
	t.Helper()
	m := &ownSpaceMeet{clearAfter: clearAfter}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *ownSpaceMeet) space() string {
	active := ""
	if !m.ended || m.clearAfter < 0 || m.readsAfter <= m.clearAfter {
		active = `"activeConference": {"conferenceRecord": "conferenceRecords/rec-1"},`
	}
	return `{"name": "` + ownSpaceName + `", "meetingUri": "` + ownSpaceURI + `", "meetingCode": "abc-mnop-xyz",
		"config": ` + ownSpaceConfig + `, ` + active + ` "phoneAccess": [], "gatewaySipAccess": []}`
}

func (m *ownSpaceMeet) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests = append(m.requests, ownSpaceRequest{Method: r.Method, Path: r.URL.Path, Body: string(body), Auth: r.Header.Get("Authorization")})
	w.Header().Set("Content-Type", "application/json")
	reply := func(code int, s string) {
		w.WriteHeader(code)
		_, _ = io.WriteString(w, s)
	}
	const members = "/v2/" + ownSpaceName + "/members"
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v2/spaces":
		reply(http.StatusOK, m.space())
	case r.Method == http.MethodGet && r.URL.Path == "/v2/"+ownSpaceName:
		if m.ended {
			m.readsAfter++
		}
		reply(http.StatusOK, m.space())
	case r.Method == http.MethodPost && r.URL.Path == "/v2/"+ownSpaceName+":endActiveConference":
		m.ended = true
		reply(http.StatusOK, `{}`)
	case r.Method == http.MethodPost && r.URL.Path == members:
		var in struct{ Email string }
		if err := json.Unmarshal(body, &in); err != nil || in.Email == "" {
			reply(http.StatusBadRequest, `{"error":{"code":400,"status":"INVALID_ARGUMENT"}}`)
			return
		}
		m.nextMember++
		mem := ownSpaceMember{Name: fmt.Sprintf("%s/members/m%d", ownSpaceName, m.nextMember), Email: in.Email}
		m.members = append(m.members, mem)
		reply(http.StatusOK, fmt.Sprintf(`{"name":%q,"email":%q,"role":"ROLE_UNSPECIFIED"}`, mem.Name, mem.Email))
	case r.Method == http.MethodGet && r.URL.Path == members:
		out := `{"members": [`
		for i, mem := range m.members {
			if i > 0 {
				out += ","
			}
			out += fmt.Sprintf(`{"name":%q,"email":%q,"role":"ROLE_UNSPECIFIED"}`, mem.Name, mem.Email)
		}
		reply(http.StatusOK, out+`]}`)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, members+"/"):
		name := strings.TrimPrefix(r.URL.Path, "/v2/")
		i := slices.IndexFunc(m.members, func(mem ownSpaceMember) bool { return mem.Name == name })
		if i < 0 {
			reply(http.StatusNotFound, `{"error":{"code":404,"status":"NOT_FOUND"}}`)
			return
		}
		m.members = slices.Delete(m.members, i, i+1)
		reply(http.StatusOK, `{}`)
	default:
		reply(http.StatusNotFound, `{"error":{"code":404,"status":"NOT_FOUND"}}`)
	}
}

func (m *ownSpaceMeet) got() []ownSpaceRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.requests)
}

// calls gives "METHOD path" of each request, in order.
func (m *ownSpaceMeet) calls() []string {
	var out []string
	for _, r := range m.got() {
		out = append(out, r.Method+" "+r.Path)
	}
	return out
}

// ownSpaceRedis is the instance's Redis as the test bridge uses it: GET and
// SET over RESP, the protocol redis-server speaks, with every command kept.
type ownSpaceRedis struct {
	ln net.Listener

	mu   sync.Mutex
	data map[string]string
	cmds []string
}

func newOwnSpaceRedis(t *testing.T) *ownSpaceRedis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &ownSpaceRedis{ln: ln, data: map[string]string{}}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go r.serve(conn)
		}
	}()
	return r
}

func (r *ownSpaceRedis) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	rd := bufio.NewReader(conn)
	for {
		head, err := rd.ReadString('\n')
		if err != nil || !strings.HasPrefix(head, "*") {
			return
		}
		n, _ := strconv.Atoi(strings.TrimSpace(head[1:]))
		args := make([]string, n)
		for i := range args {
			size, err := rd.ReadString('\n')
			if err != nil || !strings.HasPrefix(size, "$") {
				return
			}
			l, _ := strconv.Atoi(strings.TrimSpace(size[1:]))
			buf := make([]byte, l+2)
			if _, err := io.ReadFull(rd, buf); err != nil {
				return
			}
			args[i] = string(buf[:l])
		}
		r.mu.Lock()
		r.cmds = append(r.cmds, strings.Join(args, " "))
		var out string
		switch {
		case len(args) == 2 && strings.EqualFold(args[0], "GET"):
			if v, ok := r.data[args[1]]; ok {
				out = fmt.Sprintf("$%d\r\n%s\r\n", len(v), v)
			} else {
				out = "$-1\r\n"
			}
		case len(args) == 3 && strings.EqualFold(args[0], "SET"):
			r.data[args[1]] = args[2]
			out = "+OK\r\n"
		default:
			out = "-ERR unknown command\r\n"
		}
		r.mu.Unlock()
		if _, err := io.WriteString(conn, out); err != nil {
			return
		}
	}
}

func (r *ownSpaceRedis) commands() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.cmds)
}

// ownSpaceSpec is a run spec of the run's own space, as the live-check
// workflow writes it with no meet_url (the sign-in contract, section 3).
func ownSpaceSpec(end time.Time, members ...string) map[string]any {
	spec := faultSpec(end)
	delete(spec, "meet_url")
	spec["own_space"] = true
	spec["run_id"] = ownSpaceRun
	if members != nil {
		spec["members"] = members
	}
	return spec
}

// ownSpaceStart is one start of the test bridge: applyRunSpec on a spec
// file with a fake clock at start, reaching Google through reach, until its
// stop ends its context (the process's end).
type ownSpaceStart struct {
	deps   bridgeDeps
	clock  *fakeClock
	log    *faultLog
	stop   bool
	err    error
	cancel context.CancelFunc
}

func ownSpaceApply(t *testing.T, start time.Time, specPath string, reach googleReach) *ownSpaceStart {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r := &ownSpaceStart{clock: newFakeClock(start), log: &faultLog{}, cancel: cancel}
	r.deps = bridgeDeps{Clock: r.clock, Log: r.log.logger()}
	s := settings{RunSpecFile: specPath, DelegationScope: ownSpaceScope, CalendarUser: dwdBotUser}
	r.stop, r.err = applyRunSpec(ctx, &s, &r.deps, faultEnv{google: &reach, exit: func(int) { t.Error("the bridge exited") }})
	return r
}

// messages gives each line's message.
func (r *ownSpaceStart) messages(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, l := range r.log.lines(t) {
		out = append(out, l.Message)
	}
	return out
}

// TestTheTestBridgeMakesKeepsAndEndsItsOwnSpace holds the callfault build's
// own Meet space (plan T3.34; spec v16, "The test pool"; the sign-in
// contract): its token is the bot user's by domain-wide delegation for the
// scope that BRIDGE_DELEGATION_SCOPE names, and a bridge with no such scope
// does not start; spaces.create sets access RESTRICTED and nothing else; each
// member is added by email alone; the space's name goes into the instance's
// Redis under the run's id, so a second start joins the same space and makes
// none; at the end time the members are listed, deleted and listed again,
// and the call is ended and read every 5 s until it clears, or UNKNOWN after
// 60 s. At each start the bridge probes its delegation for its own scope and
// both calendar scopes, and logs each answer by its error code. Controls: a
// bridge that asks for calendar.events as its token, sets another access or
// artifactConfig, leaves the members, skips the end, or makes a new space
// after a restart fails this test, naming what it did.
func TestTheTestBridgeMakesKeepsAndEndsItsOwnSpace(t *testing.T) {
	t.Setenv("GCE_METADATA_HOST", "")
	members := []string{"sami@theorem.dev", "listener@theorem.dev"}
	end := faultStart.Add(90 * time.Minute)

	t.Run("a bridge with no delegated scope does not start", func(t *testing.T) {
		for _, value := range []string{"", "  "} {
			env := mainTestEnv()
			env["BRIDGE_DELEGATION_SCOPE"] = value
			var stdout, stderr bytes.Buffer
			if code := run(t.Context(), []string{"bridge"}, mainGetenv(env), &stdout, &stderr); code != 2 {
				t.Fatalf("BRIDGE_DELEGATION_SCOPE=%q: exit %d, want 2", value, code)
			}
			var line struct{ Message string }
			if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &line); err != nil || line.Message != "SETTINGS-REFUSED BRIDGE_DELEGATION_SCOPE=unset" {
				t.Fatalf("BRIDGE_DELEGATION_SCOPE=%q: stdout %q, want the one line SETTINGS-REFUSED BRIDGE_DELEGATION_SCOPE=unset", value, stdout.String())
			}
		}
		env := mainTestEnv()
		got, err := settingsFromEnv(mainGetenv(env))
		if err != nil || got.DelegationScope != ownSpaceScope {
			t.Fatalf("settingsFromEnv = %q, %v; want the scope %q", got.DelegationScope, err, ownSpaceScope)
		}
	})

	t.Run("the start's probe logs each scope's answer by its code", func(t *testing.T) {
		unauthorized := ownSpaceRefusal{http.StatusUnauthorized, `{"error":"unauthorized_client","error_description":"Client is unauthorized to retrieve access tokens using this method, or client not authorized for any of the scopes requested."}`}
		unavailable := ownSpaceRefusal{http.StatusServiceUnavailable, `<html>Service Unavailable</html>`}
		for _, tc := range []struct {
			name   string
			refuse map[string]ownSpaceRefusal
			want   string
		}{
			{"both calendar scopes refused as the entry holds", map[string]ownSpaceRefusal{ownSpaceEventsScope: unauthorized, ownSpaceReadonlyScope: unauthorized},
				"DELEGATION-SCOPE meetings.space.created=issued calendar.events=refused:unauthorized_client calendar.readonly=refused:unauthorized_client"},
			{"calendar.events issued (control)", map[string]ownSpaceRefusal{ownSpaceReadonlyScope: unauthorized},
				"DELEGATION-SCOPE meetings.space.created=issued calendar.events=issued calendar.readonly=refused:unauthorized_client"},
			{"calendar.events answered with 503 (control)", map[string]ownSpaceRefusal{ownSpaceEventsScope: unavailable, ownSpaceReadonlyScope: unauthorized},
				"DELEGATION-SCOPE meetings.space.created=issued calendar.events=refused:503 calendar.readonly=refused:unauthorized_client"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				g := &ownSpaceGoogle{refuse: tc.refuse}
				log := &faultLog{}
				probeDelegation(t.Context(), g.reach(nil, nil), ownSpaceScope, dwdBotUser, log.logger())
				lines := log.lines(t)
				if len(lines) != 1 || lines[0].Message != tc.want || lines[0].Severity != "INFO" {
					t.Fatalf("log = %v, want the one INFO line %q", lines, tc.want)
				}
				for _, c := range g.signedClaims() {
					if c["sub"] != dwdBotUser || c["iss"] != dwdAccount {
						t.Fatalf("a probe's token was asked as sub %v by %v, want the bot user %s by %s", c["sub"], c["iss"], dwdBotUser, dwdAccount)
					}
				}
			})
		}
	})

	google := &ownSpaceGoogle{}
	meet := newOwnSpaceMeet(t, 1)
	redis := newOwnSpaceRedis(t)
	specPath := faultWriteSpec(t, ownSpaceSpec(end, members...))
	key := "ghost-wispr:test-space:" + ownSpaceRun

	first := ownSpaceApply(t, faultStart, specPath, google.reach(meet, redis))
	t.Run("the first start makes a RESTRICTED space with its members", func(t *testing.T) {
		if first.stop || first.err != nil {
			t.Fatalf("applyRunSpec = stop %v, err %v; want false, nil; log %q", first.stop, first.err, first.messages(t))
		}
		claims := google.signedClaims()
		if len(claims) == 0 {
			t.Fatal("no token was asked for: the check below would read nothing")
		}
		for _, c := range claims {
			if c["scope"] != ownSpaceScope || c["sub"] != dwdBotUser || c["iss"] != dwdAccount {
				t.Fatalf("the space's token was asked for scope %v as %v by %v, want %s as the bot user %s by %s",
					c["scope"], c["sub"], c["iss"], ownSpaceScope, dwdBotUser, dwdAccount)
			}
		}
		reqs := meet.got()
		want := []string{"POST /v2/spaces", "POST /v2/" + ownSpaceName + "/members", "POST /v2/" + ownSpaceName + "/members"}
		if got := meet.calls(); !slices.Equal(got, want) {
			t.Fatalf("the Meet API got %q, want %q", got, want)
		}
		for _, r := range reqs {
			if r.Auth != "Bearer "+ownSpaceToken(ownSpaceScope) {
				t.Fatalf("%s %s carried Authorization %q, want the meetings.space.created token", r.Method, r.Path, r.Auth)
			}
		}
		attendeeTestJSONEqual(t, []byte(reqs[0].Body), `{"config": {"accessType": "RESTRICTED"}}`)
		for i, m := range members {
			attendeeTestJSONEqual(t, []byte(reqs[1+i].Body), `{"email": "`+m+`"}`)
		}
		if got, want := redis.commands(), []string{"GET " + key, "SET " + key + " " + ownSpaceName}; !slices.Equal(got, want) {
			t.Fatalf("Redis got %q, want %q", got, want)
		}
		evs, err := first.deps.Calendar.Events(t.Context(), faultStart, end)
		if err != nil || len(evs) != 1 || evs[0].MeetURL != ownSpaceURI {
			t.Fatalf("the run's event = %+v, %v; want one event of the space's meeting URI", evs, err)
		}
		wantLine := "OWN-SPACE name=" + ownSpaceName + " meeting_uri=" + ownSpaceURI + " source=created config=" + ownSpaceConfigLine
		if msgs := first.messages(t); !slices.Contains(msgs, wantLine) {
			t.Fatalf("log = %q, want %q", msgs, wantLine)
		}
		for _, line := range first.log.lines(t) {
			for _, m := range members {
				if strings.Contains(line.Raw, m) {
					t.Fatalf("a line holds a member's address: %s", line.Raw)
				}
			}
		}
	})

	t.Run("a second start finds the same space in Redis", func(t *testing.T) {
		first.cancel() // the first process is gone
		before := len(meet.got())
		restarted := faultStart.Add(20 * time.Minute)
		second := ownSpaceApply(t, restarted, specPath, google.reach(meet, redis))
		if second.stop || second.err != nil {
			t.Fatalf("applyRunSpec = stop %v, err %v; want false, nil; log %q", second.stop, second.err, second.messages(t))
		}
		if got, want := meet.calls()[before:], []string{"GET /v2/" + ownSpaceName}; !slices.Equal(got, want) {
			t.Fatalf("the second start asked the Meet API %q, want %q: the same space, no new one and no member again", got, want)
		}
		evs, err := second.deps.Calendar.Events(t.Context(), restarted, end)
		if err != nil || len(evs) != 1 || evs[0].MeetURL != ownSpaceURI {
			t.Fatalf("the restarted run's event = %+v, %v; want the same space's meeting URI", evs, err)
		}
		wantLine := "OWN-SPACE name=" + ownSpaceName + " meeting_uri=" + ownSpaceURI + " source=redis config=" + ownSpaceConfigLine
		if msgs := second.messages(t); !slices.Contains(msgs, wantLine) {
			t.Fatalf("log = %q, want %q", msgs, wantLine)
		}

		t.Run("the end time deletes the members and ends the call", func(t *testing.T) {
			before := len(meet.got())
			clockWaitFor(t, func() bool { next, ok := second.clock.Next(); return ok && next.Equal(end) }, "the wait for the end time")
			second.clock.Advance(end.Sub(second.clock.Now()) - time.Second)
			if got := meet.calls()[before:]; len(got) != 0 {
				t.Fatalf("the Meet API got %q a second before the end time", got)
			}
			second.clock.Advance(time.Second)
			for read := 1; read <= 2; read++ {
				at := end.Add(time.Duration(read) * 5 * time.Second)
				clockWaitFor(t, func() bool { next, ok := second.clock.Next(); return ok && next.Equal(at) }, "the read of the space at %v", at)
				second.clock.Advance(5 * time.Second)
				second.log.waitLines(t, "OWN-SPACE-END read=", read)
			}
			second.log.waitLines(t, "OWN-SPACE-END cleared", 1)
			want := []string{
				"GET /v2/" + ownSpaceName + "/members",
				"DELETE /v2/" + ownSpaceName + "/members/m1",
				"DELETE /v2/" + ownSpaceName + "/members/m2",
				"GET /v2/" + ownSpaceName + "/members",
				"POST /v2/" + ownSpaceName + ":endActiveConference",
				"GET /v2/" + ownSpaceName,
				"GET /v2/" + ownSpaceName,
			}
			if got := meet.calls()[before:]; !slices.Equal(got, want) {
				t.Fatalf("at the end time the Meet API got\n %q\nwant\n %q", got, want)
			}
			var ends []string
			for _, m := range second.messages(t) {
				if strings.HasPrefix(m, "OWN-SPACE-") {
					ends = append(ends, m)
				}
			}
			wantLines := []string{
				"OWN-SPACE-MEMBERS when=before count=2 names=" + ownSpaceName + "/members/m1," + ownSpaceName + "/members/m2",
				"OWN-SPACE-MEMBERS when=after count=0 names=",
				"OWN-SPACE-END read=1 active_conference=present",
				"OWN-SPACE-END read=2 active_conference=none",
				"OWN-SPACE-END cleared",
			}
			if !reflect.DeepEqual(ends, wantLines) {
				t.Fatalf("the end's lines\n %q\nwant\n %q", ends, wantLines)
			}
		})
	})

	t.Run("a call that does not clear in 60 s is UNKNOWN", func(t *testing.T) {
		meet := newOwnSpaceMeet(t, -1)
		start := ownSpaceApply(t, faultStart, faultWriteSpec(t, ownSpaceSpec(end)), (&ownSpaceGoogle{}).reach(meet, newOwnSpaceRedis(t)))
		if start.stop || start.err != nil {
			t.Fatalf("applyRunSpec = stop %v, err %v; want false, nil; log %q", start.stop, start.err, start.messages(t))
		}
		clockWaitFor(t, func() bool { next, ok := start.clock.Next(); return ok && next.Equal(end) }, "the wait for the end time")
		start.clock.Advance(end.Sub(start.clock.Now()))
		for read := 1; read <= 12; read++ {
			at := end.Add(time.Duration(read) * 5 * time.Second)
			clockWaitFor(t, func() bool { next, ok := start.clock.Next(); return ok && next.Equal(at) }, "the read of the space at %v", at)
			start.clock.Advance(5 * time.Second)
			start.log.waitLines(t, "OWN-SPACE-END read=", read)
		}
		lines := start.log.waitLines(t, "OWN-SPACE-END UNKNOWN", 1)
		if lines[0].Message != "OWN-SPACE-END UNKNOWN active_conference after 60s" {
			t.Fatalf("the last line = %q", lines[0].Message)
		}
		reads := start.log.waitLines(t, "OWN-SPACE-END read=", 12)
		if len(reads) != 12 || reads[11].Message != "OWN-SPACE-END read=12 active_conference=present" {
			t.Fatalf("reads = %v, want 12, the last present", reads)
		}
		if next, ok := start.clock.Next(); ok {
			t.Fatalf("a wait at %v after UNKNOWN: the reads stop at 60 s", next)
		}
	})
}
