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
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/compute/metadata"
	"golang.org/x/oauth2"
	"google.golang.org/api/option"

	"github.com/sjawhar/ghost-wispr/internal/memnet"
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
		r.meetBase = meet.url
	}
	if redis != nil {
		r.redis, r.redisDial = "redis:6379", dialOnly(redis.ln, "redis:6379")
	}
	return r
}

// ownSpaceRequest is one request that the fake Meet API got, and the
// bridge's clock when it came (zero before the test gives the fake a clock).
type ownSpaceRequest struct {
	Method, Path, Body, Auth string
	At                       time.Time
}

// ownSpaceMeet stands in for the Meet REST API v2 at meet.googleapis.com:
// spaces.create, spaces.get, spaces.endActiveConference and
// spaces.members.create, list and delete, in the shapes of Google's
// reference (developers.google.com/workspace/meet/api/reference/rest/v2).
// The space's call is active until endActiveConference, and then for
// clearAfter more reads of spaces.get (-1: always). After the end, each read
// of the space takes getDelay of the bridge's clock, and the hangRead-th
// gets no answer until its request ends.
type ownSpaceMeet struct {
	url string

	mu         sync.Mutex
	clock      *fakeClock
	requests   []ownSpaceRequest
	members    []ownSpaceMember
	nextMember int
	ended      bool
	readsAfter int
	clearAfter int
	getDelay   time.Duration
	hangRead   int
}

type ownSpaceMember struct{ Name, Email string }

func newOwnSpaceMeet(t *testing.T, clearAfter int) *ownSpaceMeet {
	t.Helper()
	m := &ownSpaceMeet{clearAfter: clearAfter}
	m.url = memHTTP(t, m.serve)
	return m
}

// setClock gives the fake the bridge's clock, which times each request and
// each read's delay.
func (m *ownSpaceMeet) setClock(c *fakeClock) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clock = c
}

func (m *ownSpaceMeet) space() string {
	active := ""
	if !m.ended || m.clearAfter < 0 || m.readsAfter <= m.clearAfter {
		active = `"activeConference": {"conferenceRecord": "conferenceRecords/rec-1"},`
	}
	return `{"name": "` + ownSpaceName + `", "meetingUri": "` + ownSpaceURI + `", "meetingCode": "abc-mnop-xyz",
		"config": ` + ownSpaceConfig + `, ` + active + ` "phoneAccess": [], "gatewaySipAccess": []}`
}

// record keeps a request; the caller holds mu.
func (m *ownSpaceMeet) record(r *http.Request, body []byte) {
	req := ownSpaceRequest{Method: r.Method, Path: r.URL.Path, Body: string(body), Auth: r.Header.Get("Authorization")}
	if m.clock != nil {
		req.At = m.clock.Now()
	}
	m.requests = append(m.requests, req)
}

// hangs records the request when it is the hangRead-th read of the space
// after the end, which gets no answer.
func (m *ownSpaceMeet) hangs(r *http.Request, body []byte) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.hangRead == 0 || !m.ended || r.Method != http.MethodGet || r.URL.Path != "/v2/"+ownSpaceName || m.readsAfter+1 != m.hangRead {
		return false
	}
	m.readsAfter++
	m.record(r, body)
	return true
}

func (m *ownSpaceMeet) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if m.hangs(r, body) {
		select {
		case <-r.Context().Done():
		case <-time.After(30 * time.Second):
		}
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.record(r, body)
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
			if m.getDelay > 0 {
				m.clock.Advance(m.getDelay)
			}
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

// readTimes gives, for each read of the space at or after from, its time
// less from.
func (m *ownSpaceMeet) readTimes(from time.Time) []time.Duration {
	var out []time.Duration
	for _, r := range m.got() {
		if r.Method == http.MethodGet && r.Path == "/v2/"+ownSpaceName && !r.At.Before(from) {
			out = append(out, r.At.Sub(from))
		}
	}
	return out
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
// With failSet, it refuses each SET as a read-only replica does.
type ownSpaceRedis struct {
	ln *memnet.Listener

	mu      sync.Mutex
	data    map[string]string
	cmds    []string
	failSet bool
}

func newOwnSpaceRedis(t *testing.T) *ownSpaceRedis {
	t.Helper()
	r := &ownSpaceRedis{ln: memnet.Listen(), data: map[string]string{}}
	r.serveOn(t, r.ln)
	return r
}

// serveOn answers on ln until the test ends.
func (r *ownSpaceRedis) serveOn(t *testing.T, ln net.Listener) {
	t.Helper()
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
}

// TestAReadOfTheTestBridgesMetadataEndsAfter10s holds that metadataAt's client
// gives each request that the server never answers 10 s, no more and no less.
// The library then tries again, so the test times the first request.
func TestAReadOfTheTestBridgesMetadataEndsAfter10s(t *testing.T) {
	var took []time.Duration
	useDefaultTransport(t, watchRoundTrip(func(r *http.Request) (*http.Response, error) {
		began := time.Now()
		resp, err := noAnswer(r)
		took = append(took, time.Since(began))
		return resp, err
	}))
	bubble(t, func(t *testing.T) {
		took = nil // the bubble can run again (keepsLimits)
		// The test's own end, for a client with no limit.
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		if email, err := metadataAt("http://metadata.invalid").EmailWithContext(ctx, "default"); err == nil {
			t.Fatalf("a server that never answers gave the account %q", email)
		}
		if len(took) == 0 || took[0] != 10*time.Second {
			t.Fatalf("the requests ended after %v, want 10s for the first", took)
		}
	})
}

// TestARequestToMeetEndsAfter15s holds that the test bridge gives a request
// that Meet never answers 15 s, no more and no less.
func TestARequestToMeetEndsAfter15s(t *testing.T) {
	bubble(t, func(t *testing.T) {
		c := newMeetClient("http://meet.invalid", oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "token"}))
		c.http.Transport.(*oauth2.Transport).Base = watchRoundTrip(noAnswer)
		clockLimit(t, 15*time.Second, func(ctx context.Context) error {
			_, err := c.space(ctx, ownSpaceName)
			return err
		})
	})
}

// TestACommandToRedisEndsAfter5s holds that Redis gets 5 s for a command, no more
// and no less, when it takes no connection and when it takes one and never
// answers.
func TestACommandToRedisEndsAfter5s(t *testing.T) {
	for _, tc := range []struct {
		name string
		dial func(ctx context.Context, network, addr string) (net.Conn, error)
	}{
		{"no connection", func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}},
		{"no answer", func(context.Context, string, string) (net.Conn, error) {
			bridge, redis := net.Pipe()
			go func() { _, _ = io.Copy(io.Discard, redis) }() // until the bridge closes its end
			return bridge, nil
		}},
	} {
		runInBubble(t, tc.name, func(t *testing.T) {
			clockLimit(t, 5*time.Second, func(ctx context.Context) error {
				_, _, err := redisStore{addr: "redis", dial: tc.dial}.get(ctx, "key")
				return err
			})
		})
	}
}

// TestTheTestBridgeReachesRedisOnASocketWithTheNetworksDial holds the shipped
// wiring (googleReach): with no dial of its own, a command goes to Redis's
// address through the network. A stop of the host cannot fail this test: it
// measures no time, and it sends the command again until an answer comes.
func TestTheTestBridgeReachesRedisOnASocketWithTheNetworksDial(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Redis's listener: %v", err)
	}
	r := &ownSpaceRedis{data: map[string]string{"key": "value"}}
	r.serveOn(t, ln)
	clockWaitFor(t, func() bool {
		v, found, err := redisStore{addr: ln.Addr().String()}.get(t.Context(), "key")
		return err == nil && found && v == "value"
	}, "Redis's answer on a socket")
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
		case len(args) == 3 && strings.EqualFold(args[0], "SET") && r.failSet:
			out = "-READONLY You can't write against a read only replica.\r\n"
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

func (r *ownSpaceRedis) setFailSet(fail bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failSet = fail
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

// endLine gives the end's last line, cleared or UNKNOWN, when the log has it.
func (r *ownSpaceStart) endLine(t *testing.T) (faultLine, bool) {
	t.Helper()
	// driveEnd asks each millisecond, for 5 s of a bubble's clock: to read each
	// line each time is seconds of computing under -race.
	if s := r.log.String(); !strings.Contains(s, "OWN-SPACE-END cleared") && !strings.Contains(s, "OWN-SPACE-END UNKNOWN") {
		return faultLine{}, false
	}
	for _, l := range r.log.lines(t) {
		if l.Message == "OWN-SPACE-END cleared" || strings.HasPrefix(l.Message, "OWN-SPACE-END UNKNOWN") {
			return l, true
		}
	}
	return faultLine{}, false
}

// driveEnd moves the clock to each wait of the run's own space, the end
// time and each wait after it, in turn, until the end's last line, and gives
// that line. A wait past limit fails the test.
func (r *ownSpaceStart) driveEnd(t *testing.T, limit time.Time) faultLine {
	t.Helper()
	for {
		var next time.Time
		var waits bool
		clockWaitFor(t, func() bool {
			if _, ok := r.endLine(t); ok {
				return true
			}
			next, waits = r.clock.Next()
			return waits
		}, "the end's next wait or its last line")
		if l, ok := r.endLine(t); ok {
			return l
		}
		if next.After(limit) {
			t.Fatalf("the end still waits, at %v, past %v", next, limit)
		}
		r.clock.Advance(next.Sub(r.clock.Now()))
	}
}

// TestTheTestBridgeMakesKeepsAndEndsItsOwnSpace holds the callfault build's
// own Meet space (plan T3.34; spec v16, "The test pool"; the sign-in
// contract): its token is the bot user's by domain-wide delegation for the
// scope that BRIDGE_DELEGATION_SCOPE names, and a bridge with no such scope
// does not start; spaces.create sets access RESTRICTED and nothing else; the
// space's name goes into the instance's Redis under the run's id before any
// member is added by email alone, and a run whose name Redis did not take
// stops there, so a second start joins the same space and makes none; at the
// end time the members are listed, deleted and listed again, and the call is
// ended and read at once and 5 s after each read returned until it clears,
// or UNKNOWN at 60 s: a slow read or one with no answer moves neither, as
// each read is bounded by what is left of the 60 s. At each start the bridge
// probes its delegation for its own scope and both calendar scopes, and logs
// each answer by its error code. Controls: a bridge that asks for
// calendar.events as its token, sets another access or artifactConfig,
// leaves the members, skips the end, makes a new space after a restart, adds
// members when Redis refused the name, counts twelve reads in place of the
// 60 s, or does not bound a read fails this test, naming what it did.
func TestTheTestBridgeMakesKeepsAndEndsItsOwnSpace(t *testing.T) {
	t.Setenv("GCE_METADATA_HOST", "")
	members := []string{"member@example.com", "listener@example.com"}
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

	// The bubbles read these two run specs and write none.
	specPath, noMembers := faultWriteSpec(t, ownSpaceSpec(end, members...)), faultWriteSpec(t, ownSpaceSpec(end))
	runInBubble(t, "a start, a restart and the end time", func(t *testing.T) {
		// A bubble runs no subtest: each step names itself, and one that fails
		// ends the test.
		step := func(name string, f func(t *testing.T)) {
			t.Helper()
			t.Log(name)
			f(t)
		}
		google := &ownSpaceGoogle{}
		meet := newOwnSpaceMeet(t, 1)
		redis := newOwnSpaceRedis(t)
		key := "ghost-wispr:test-space:" + ownSpaceRun

		first := ownSpaceApply(t, faultStart, specPath, google.reach(meet, redis))
		step("the first start makes a RESTRICTED space with its members", func(t *testing.T) {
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

		step("a second start finds the same space in Redis", func(t *testing.T) {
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

			step("the end time deletes the members and ends the call", func(t *testing.T) {
				before := len(meet.got())
				clockWaitFor(t, func() bool { next, ok := second.clock.Next(); return ok && next.Equal(end) }, "the wait for the end time")
				second.clock.Advance(end.Sub(second.clock.Now()) - time.Second)
				if got := meet.calls()[before:]; len(got) != 0 {
					t.Fatalf("the Meet API got %q a second before the end time", got)
				}
				second.clock.Advance(time.Second)
				second.log.waitLines(t, "OWN-SPACE-END read=", 1) // the first read follows the end at once
				at := end.Add(5 * time.Second)
				clockWaitFor(t, func() bool { next, ok := second.clock.Next(); return ok && next.Equal(at) }, "the read of the space at %v", at)
				second.clock.Advance(5 * time.Second)
				second.log.waitLines(t, "OWN-SPACE-END read=", 2)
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
	})

	// endsUnknown runs a run's own space on meet, whose call never clears,
	// through its end. It holds that UNKNOWN comes at the end time + 60 s, as
	// the line says, with no wait after it, and gives the run and the reads'
	// lines.
	endsUnknown := func(t *testing.T, meet *ownSpaceMeet) (*ownSpaceStart, []faultLine) {
		t.Helper()
		start := ownSpaceApply(t, faultStart, noMembers, (&ownSpaceGoogle{}).reach(meet, newOwnSpaceRedis(t)))
		if start.stop || start.err != nil {
			t.Fatalf("applyRunSpec = stop %v, err %v; want false, nil; log %q", start.stop, start.err, start.messages(t))
		}
		meet.setClock(start.clock)
		last := start.driveEnd(t, end.Add(5*time.Minute))
		if last.Message != "OWN-SPACE-END UNKNOWN active_conference after 60s" {
			t.Fatalf("the end's last line = %q, want UNKNOWN", last.Message)
		}
		if took := start.clock.Now().Sub(end); took != 60*time.Second {
			t.Fatalf("UNKNOWN active_conference after 60s came %v after the end time", took)
		}
		if next, ok := start.clock.Next(); ok {
			t.Fatalf("a wait at %v after UNKNOWN: the reads stop at 60 s", next)
		}
		return start, start.log.waitLines(t, "OWN-SPACE-END read=", 1)
	}
	secs := func(s ...int) []time.Duration {
		var out []time.Duration
		for _, n := range s {
			out = append(out, time.Duration(n)*time.Second)
		}
		return out
	}

	runInBubble(t, "a call that does not clear is read every 5 s, and UNKNOWN at 60 s", func(t *testing.T) {
		meet := newOwnSpaceMeet(t, -1)
		began := momentNow()
		_, reads := endsUnknown(t, meet)
		if took := momentNow().after(t, began, 5*time.Second); took >= 5*time.Second {
			t.Fatalf("the reads took %v in all; the last one has the 5 s that are left of the 60", took)
		}
		if got, want := meet.readTimes(end), secs(0, 5, 10, 15, 20, 25, 30, 35, 40, 45, 50, 55); !slices.Equal(got, want) {
			t.Fatalf("the space was read at %v after the end time, want %v", got, want)
		}
		if len(reads) != 12 || reads[11].Message != "OWN-SPACE-END read=12 active_conference=present" {
			t.Fatalf("reads = %v, want 12, the last present", reads)
		}
	})

	runInBubble(t, "reads that take 10 s each do not stretch the 60 s", func(t *testing.T) {
		meet := newOwnSpaceMeet(t, -1)
		meet.getDelay = 10 * time.Second
		_, reads := endsUnknown(t, meet)
		if got, want := meet.readTimes(end), secs(0, 15, 30, 45); !slices.Equal(got, want) {
			t.Fatalf("the space was read at %v after the end time, want %v: each read 5 s after the last one returned, none at or after 60 s", got, want)
		}
		if len(reads) != 4 {
			t.Fatalf("reads = %v, want 4", reads)
		}
	})

	runInBubble(t, "a read that gets no answer ends with the 60 s", func(t *testing.T) {
		meet := newOwnSpaceMeet(t, -1)
		meet.hangRead = 12 // the read 55 s after the end time
		began := momentNow()
		_, reads := endsUnknown(t, meet)
		// Only the read that hangs, and the test's looks of a millisecond,
		// move the bubble's clock; the read's client alone would give it 15 s.
		if took := momentNow().after(t, began, 6*time.Second); took < 5*time.Second || took > 6*time.Second {
			t.Fatalf("the read with no answer took %v, want the 5 s that were left of the 60", took)
		}
		if len(reads) != 12 || reads[11].Message != "OWN-SPACE-END read=12 active_conference=unread" || reads[11].Severity != "WARNING" {
			t.Fatalf("reads = %v, want 12, the last a WARNING that it went unread", reads)
		}
	})

	runInBubble(t, "a name that Redis refuses stops the run before any member, and a restart makes the space again", func(t *testing.T) {
		meet := newOwnSpaceMeet(t, 1)
		redis := newOwnSpaceRedis(t)
		redis.setFailSet(true)
		g := &ownSpaceGoogle{}
		refused := ownSpaceApply(t, faultStart, specPath, g.reach(meet, redis))
		if !refused.stop || refused.err != nil {
			t.Fatalf("applyRunSpec = stop %v, err %v; want true, nil: a space whose name a restart cannot find gets no member and no bot", refused.stop, refused.err)
		}
		if got, want := meet.calls(), []string{"POST /v2/spaces"}; !slices.Equal(got, want) {
			t.Fatalf("the Meet API got %q, want %q: no member before Redis holds the name", got, want)
		}
		lines := refused.log.lines(t)
		if n := len(lines); n == 0 || lines[n-1].Message != "OWN-SPACE-FAILED step=redis_write" || lines[n-1].Severity != "ERROR" {
			t.Fatalf("log = %v, want it to end with the ERROR line OWN-SPACE-FAILED step=redis_write", lines)
		}
		if next, ok := refused.clock.Next(); ok {
			t.Fatalf("a wait at %v: a run that stopped has no end to keep", next)
		}
		refused.cancel() // the process restarts

		redis.setFailSet(false)
		again := ownSpaceApply(t, faultStart.Add(time.Minute), specPath, g.reach(meet, redis))
		if again.stop || again.err != nil {
			t.Fatalf("applyRunSpec = stop %v, err %v; want false, nil; log %q", again.stop, again.err, again.messages(t))
		}
		want := []string{"POST /v2/spaces", "POST /v2/spaces", "POST /v2/" + ownSpaceName + "/members", "POST /v2/" + ownSpaceName + "/members"}
		if got := meet.calls(); !slices.Equal(got, want) {
			t.Fatalf("the Meet API got %q, want %q: the restart makes the space again and adds its members once", got, want)
		}
		key := "ghost-wispr:test-space:" + ownSpaceRun
		if got, want := redis.commands(), []string{"GET " + key, "SET " + key + " " + ownSpaceName, "GET " + key, "SET " + key + " " + ownSpaceName}; !slices.Equal(got, want) {
			t.Fatalf("Redis got %q, want %q", got, want)
		}
	})
}
