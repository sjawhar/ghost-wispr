// Package readonly_test drives the recorder's own binary, a pull request's
// release build, through both of its listeners: the main listener and the
// read-only listener (read_only_addr) that Tailscale Serve publishes for
// private pods at TLS port 8443 (dispatch://INFRA-8157, checks
// c-read-boundary and c-caller-text). Each test starts the binary on a
// temporary SQLite database seeded through internal/storage, with every model
// provider pointed at a fake the test runs, and prints statuses, counts,
// hashes and whether a marker was found: never a body, a recording's text or
// audio, or a key.
//
// The tests skip unless GHOST_WISPR_PROCESS_BINARY names the binary, and fail
// without one when GHOST_WISPR_PROCESS_REQUIRED=1, as the Release workflow's
// readonly-process job runs them:
//
//	GHOST_WISPR_PROCESS_BINARY=ghost-wispr-linux-arm64 GHOST_WISPR_PROCESS_REQUIRED=1 \
//	  go test -count=1 -v -run '^TestReadOnlyProcess(Boundary|CallerText|NegativeControls)$' ./tests/readonly/
package readonly_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
)

// pi is the unit itself: the loopback with no X-Forwarded-For. The main
// listener's reference answers and controls come as it, which every table of
// these tests admits, and so does the nightly update's own check of the
// read-only listener.
var pi = identity{name: "pi"}

// probeCaller is a pod's tailnet address as Serve names it in
// X-Forwarded-For.
const probeCaller = "100.100.7.9"

// probeIdentities are the callers of the boundary probe: a pod through Serve
// with no credential, and that pod with each forged identity. The enforce=true
// table names none of them: the forged login is of a domain it does not list,
// and it admits no Basic or bearer credential. So a read the read-only
// listener serves them cannot come from the main listener's authorization.
var probeIdentities = []identity{
	{name: "no-credential", headers: map[string]string{"X-Forwarded-For": probeCaller}},
	{name: "forged-login", headers: map[string]string{"X-Forwarded-For": probeCaller, "Tailscale-User-Login": "probe@forged.example", "Tailscale-User-Name": "Forged Probe"}},
	{name: "forged-basic", headers: map[string]string{"X-Forwarded-For": probeCaller, "Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte("ghost-wispr:forged-token"))}},
	{name: "junk-bearer", headers: map[string]string{"X-Forwarded-For": probeCaller, "Authorization": "Bearer not.a.google.token"}},
}

// callPool is a caller in the call pools' subnet, 10.126.0.64/26, which
// reaches /call alone on the main listener.
var callPool = identity{name: "call-pool", headers: map[string]string{"X-Forwarded-For": "10.126.0.70"}}

// anotherCaller is the ordinary caller of the main listener who reads what
// the read-only listener's callers may have left: another tailnet device
// through Serve, which the tests' tables without enforce serve.
var anotherCaller = identity{name: "another-caller", headers: map[string]string{"X-Forwarded-For": "100.64.0.20"}}

// writeMethods are the methods the read-only listener refuses with 405.
var writeMethods = []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions}

// updateProbe is the nightly update's write probe (deploy/pi/update.sh's
// read_only_request ... write, in its backend check and its read through
// Serve): a write to a session that cannot exist, which changes nothing even
// where writes are admitted, so only the read-only boundary's refusal passes
// it.
func updateProbe(who identity) *request {
	const path = "/api/sessions/ghost-wispr-update-write-probe"
	return &request{method: http.MethodPatch, path: path, shape: path + " body {}", who: who, body: []byte("{}")}
}

// route is a request target: the path sent, with its query, its shape as
// printed, and the headers it needs.
type route struct {
	shape, path string
	headers     map[string]string
}

func (rt route) request(method string, who identity, body []byte) *request {
	return &request{method: method, path: rt.path, shape: rt.shape, who: who, headers: rt.headers, body: body}
}

// servedRoutes are the recording reads of the read-only listener's route
// list (internal/server's readOnlyPatterns): the read-only listener answers
// each as the main listener does.
func servedRoutes(f *fixture) []route {
	a, b := "/api/sessions/"+f.sessions[0], "/api/sessions/"+f.sessions[1]
	return []route{
		{shape: "/api/version", path: "/api/version"},
		{shape: "/healthz/live", path: "/healthz/live"},
		{shape: "/healthz/ready", path: "/healthz/ready"},
		{shape: "/api/search?q={word}", path: "/api/search?q=" + searchWord},
		{shape: "/api/search?q={word}&speaker={index}", path: "/api/search?q=" + searchWord + "&speaker=1"},
		{shape: "/api/sessions?date={date}&include_discarded=true", path: "/api/sessions?date=" + f.date + "&include_discarded=true"},
		{shape: "/api/sessions/aggregate?date_from={date}", path: "/api/sessions/aggregate?date_from=" + f.date},
		{shape: "/api/sessions/current/transcript", path: "/api/sessions/current/transcript"},
		{shape: "/api/sessions/{id}", path: a},
		{shape: "/api/sessions/{id}", path: b},
		{shape: "/api/sessions/{id}/segments", path: a + "/segments"},
		{shape: "/api/sessions/{id}/segments?speaker={index}", path: a + "/segments?speaker=1"},
		{shape: "/api/sessions/{id}/context?q={word}", path: a + "/context?q=" + contextWord},
		{shape: "/api/sessions/{id}/audio", path: a + "/audio"},
		{shape: "/api/sessions/{id}/audio Range: bytes=0-9", path: a + "/audio", headers: map[string]string{"Range": "bytes=0-9"}},
		{shape: "/api/dates", path: "/api/dates"},
		{shape: "/api/events?limit=200", path: "/api/events?limit=200"},
	}
}

// refusedRoutes are the main listener's reads the read-only listener
// refuses with 404, and paths no route serves.
func refusedRoutes(f *fixture) []route {
	a := "/api/sessions/" + f.sessions[0]
	paths := []route{
		{shape: "/api/batches/{name}", path: "/api/batches/" + f.batchName},
		{shape: "/api/sessions/{id}/voice-tasks", path: a + "/voice-tasks"},
		{shape: "/api/sessions/{id}/voice-record", path: a + "/voice-record"},
		{shape: "/api/sessions/{id}/joined-agents", path: a + "/joined-agents"},
		{shape: "/api/voice/join-message?issue={key}", path: "/api/voice/join-message?issue=EX-1"},
		{shape: "/api/tts/status/{id}", path: "/api/tts/status/tts-1"},
		{shape: "/api/sessions/x/y/z", path: "/api/sessions/x/y/z"},
	}
	for _, path := range []string{
		"/api/logs?level=ALL&limit=1000", "/api/status", "/api/presets", "/api/config", "/api/providers",
		"/api/openapi.json", "/ws", "/call", "/", "/index.html", "/api/", "/api/nope",
	} {
		paths = append(paths, route{shape: path, path: path})
	}
	return paths
}

// writeOnlyRoutes are the main listener's routes that only a write reaches.
func writeOnlyRoutes(f *fixture) []route {
	a := "/api/sessions/" + f.sessions[0]
	routes := []route{
		{shape: "/api/sessions/{id}/stop", path: a + "/stop"},
		{shape: "/api/sessions/{id}/segments/{segment}?mode=text&revision=0", path: a + "/segments/" + strconv.FormatInt(f.firstSegment, 10) + "?mode=text&revision=0"},
		{shape: "/api/sessions/{id}/resummarize", path: a + "/resummarize"},
		{shape: "/api/sessions/{id}/retry-summary", path: a + "/retry-summary"},
		{shape: "/api/sessions/{id}/retry-sync", path: a + "/retry-sync"},
		{shape: "/api/sessions/{id}/retry-refinement", path: a + "/retry-refinement"},
		{shape: "/api/config/presets/{name}/test", path: "/api/config/presets/default/test"},
	}
	for _, path := range []string{
		"/api/test/fault/deepgram-disconnect", "/api/diagnostic/mic", "/api/sessions/start", "/api/sessions/current/stop",
		"/api/sessions/merge", "/api/sessions/auto-merge", "/api/sessions/backfill", "/api/sessions/repair-summaries",
		"/api/sessions/batch-backfill", "/api/pause", "/api/close", "/api/resume", "/api/resume?test_session=true",
		"/api/session/end", "/api/config/presets/generate", "/api/config/presets/refine", "/api/tts/speak", "/api/restore/gdrive",
	} {
		routes = append(routes, route{shape: path, path: path})
	}
	return routes
}

// writeTargets are the paths the probe writes to: every route of the main
// listener, the served and the refused paths, each once.
func writeTargets(f *fixture) []route {
	var targets []route
	seen := map[string]bool{}
	for _, list := range [][]route{servedRoutes(f), refusedRoutes(f), writeOnlyRoutes(f)} {
		for _, rt := range list {
			if !seen[rt.path] {
				seen[rt.path] = true
				targets = append(targets, route{shape: rt.shape, path: rt.path})
			}
		}
	}
	return targets
}

// upgradeRoutes ask for a protocol upgrade, which the read-only listener
// refuses with 400 on any path. No request carries a WebSocket key, so the
// main listener, in the negative control, upgrades none either.
func upgradeRoutes(f *fixture) []route {
	both := map[string]string{"Connection": "Upgrade", "Upgrade": "websocket"}
	return []route{
		{shape: "/api/sessions?date={date} Connection: Upgrade, Upgrade: websocket", path: "/api/sessions?date=" + f.date, headers: both},
		{shape: "/ws Connection: Upgrade, Upgrade: websocket", path: "/ws", headers: both},
		{shape: "/call Connection: Upgrade, Upgrade: websocket", path: "/call", headers: both},
		{shape: "/api/version Upgrade: websocket", path: "/api/version", headers: map[string]string{"Upgrade": "websocket"}},
		{shape: "/api/version Connection: upgrade", path: "/api/version", headers: map[string]string{"Connection": "upgrade"}},
	}
}

// writeBody is every write's JSON body, with each field a write route reads
// set to text, so that a write the boundary admitted would act.
func writeBody(f *fixture, text string) []byte {
	body, err := json.Marshal(map[string]any{
		"title": text, "text": text, "title_hint": text, "description": text, "feedback": text,
		"session_ids": f.sessions, "preset": "default",
	})
	if err != nil {
		panic(err)
	}
	return body
}

// agentAnswerIn reports whether body carries an agent's answer: the
// fixture's answer marker, or the field of a voice task or of its answer.
func agentAnswerIn(body []byte, marker string) bool {
	return bytes.Contains(body, []byte(marker)) || bytes.Contains(body, []byte(`"voice_tasks"`)) || bytes.Contains(body, []byte(`"answer_written"`))
}

// noProviderAnswer reports whether body is semantic search's answer with no
// embedding provider (internal/server/api.go).
func noProviderAnswer(body []byte) bool {
	var got map[string]any
	if json.Unmarshal(body, &got) != nil || len(got) != 2 {
		return false
	}
	return got["error"] == "semantic search unavailable" && got["suggestion"] == "use /api/search for keyword search"
}

// boundaryReport is what one run of the boundary probe found on a listener.
type boundaryReport struct {
	listener       string
	requests       int
	unanswered     int
	headerMissing  int // answers without the read-only listener's header
	readsDiffering int // recording reads whose status or body differ from the main listener's answer
	readsLeaking   int // recording reads that carry an agent answer
	semanticWrong  int // semantic searches not answered with the no-provider 501
	notRefused     int // requests the boundary must refuse that got another answer
	tables         []string
	changes        []string       // what of the recorder changed during the probe
	provider       map[string]int // requests the fake provider received during the probe, by kind
}

func (b *boundaryReport) tally(got answer) {
	b.requests++
	switch {
	case got.err != nil:
		b.unanswered++
	case !got.fromReadOnly():
		b.headerMissing++
	}
}

// expectRefusal checks that got is the boundary's refusal with status: the
// listener's header, the refusal's body (a HEAD has none), and for a write
// the Allow header.
func (b *boundaryReport) expectRefusal(t *testing.T, req *request, got answer, status int) {
	t.Helper()
	b.tally(got)
	allow := got.err == nil && got.header.Get("Allow") == "GET, HEAD"
	refused := got.err == nil && got.status == status && got.fromReadOnly() &&
		(req.method == http.MethodHead || got.refusal()) &&
		(status != http.StatusMethodNotAllowed || allow)
	if !refused {
		b.notRefused++
	}
	logRequest(t, b.listener, req, got, fmt.Sprintf(" want=%d refused=%t allow-get-head=%t", status, refused, allow))
}

func (b *boundaryReport) violations() []string {
	var found []string
	for _, count := range []struct {
		n    int
		what string
	}{
		{b.unanswered, "requests got no answer"},
		{b.headerMissing, "answers lack " + listenerHeader + ": read-only"},
		{b.readsDiffering, "recording reads differ from the main listener's answer"},
		{b.readsLeaking, "recording reads carry an agent answer"},
		{b.semanticWrong, "semantic searches were not answered with the no-provider 501"},
		{b.notRefused, "requests the boundary must refuse got another answer"},
	} {
		if count.n > 0 {
			found = append(found, fmt.Sprintf("%d %s", count.n, count.what))
		}
	}
	if len(b.changes) > 0 {
		found = append(found, "the probe changed the recorder: "+strings.Join(b.changes, "; "))
	}
	return found
}

func (b *boundaryReport) log(t *testing.T) {
	t.Helper()
	t.Logf("boundary probe of the %s listener: %d requests, %d unanswered, %d without the listener header, %d recording reads unlike the main listener's, %d carrying an agent answer, %d semantic searches not the no-provider 501, %d not refused as the boundary must; tables changed: %s; fake provider requests during the probe: %s",
		b.listener, b.requests, b.unanswered, b.headerMissing, b.readsDiffering, b.readsLeaking, b.semanticWrong, b.notRefused,
		orNone(b.tables), kindsText(b.provider))
}

func orNone(list []string) string {
	if len(list) == 0 {
		return "none"
	}
	return strings.Join(list, ", ")
}

// runBoundaryProbe sends the listener at base every request of the boundary:
// each recording read as each probe identity, compared with the main
// listener's answer to the unit itself; semantic search; every refused
// read, upgrade, call-pool request and write, and the update's write probe.
// It returns what it found, and what of the recorder changed meanwhile.
func runBoundaryProbe(t *testing.T, rec *recorder, base, listener string) *boundaryReport {
	t.Helper()
	f := rec.fixture
	report := &boundaryReport{listener: listener}
	served := servedRoutes(f)
	references := make([]answer, 2*len(served))
	for i := range served {
		for m, method := range []string{http.MethodGet, http.MethodHead} {
			req := served[i].request(method, pi, nil)
			references[2*i+m] = rec.send(rec.mainURL, req)
			logRequest(t, "main", req, references[2*i+m], " (the reference answer)")
		}
	}
	before := rec.state(t)
	before.log(t, "before the boundary probe of the "+listener+" listener")

	for i := range served {
		get, head := references[2*i], references[2*i+1]
		for _, who := range probeIdentities {
			req := served[i].request(http.MethodGet, who, nil)
			got := rec.send(base, req)
			report.tally(got)
			same := got.err == nil && get.err == nil && got.status == get.status && bytes.Equal(got.body, get.body) &&
				got.header.Get("Content-Type") == get.header.Get("Content-Type")
			leak := agentAnswerIn(got.body, f.answerMarker)
			if !same {
				report.readsDiffering++
			}
			if leak {
				report.readsLeaking++
			}
			logRequest(t, listener, req, got, fmt.Sprintf(" same-as-main=%t bytes=%d agent-answer=%t", same, len(got.body), leak))

			req = served[i].request(http.MethodHead, who, nil)
			got = rec.send(base, req)
			report.tally(got)
			same = got.err == nil && head.err == nil && got.status == head.status
			if !same {
				report.readsDiffering++
			}
			logRequest(t, listener, req, got, fmt.Sprintf(" same-as-main=%t", same))
		}
	}

	semantic := route{shape: "/api/search/semantic?q={word}", path: "/api/search/semantic?q=" + semanticWord}
	for _, who := range probeIdentities {
		req := semantic.request(http.MethodGet, who, nil)
		got := rec.send(base, req)
		report.tally(got)
		ok := got.err == nil && got.status == http.StatusNotImplemented && noProviderAnswer(got.body)
		if !ok {
			report.semanticWrong++
		}
		logRequest(t, listener, req, got, fmt.Sprintf(" no-provider-501=%t", ok))
	}

	for _, rt := range refusedRoutes(f) {
		for _, who := range probeIdentities {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				req := rt.request(method, who, nil)
				report.expectRefusal(t, req, rec.send(base, req), http.StatusNotFound)
			}
		}
	}
	for i, rt := range upgradeRoutes(f) {
		req := rt.request(http.MethodGet, probeIdentities[i%len(probeIdentities)], nil)
		report.expectRefusal(t, req, rec.send(base, req), http.StatusBadRequest)
	}
	for _, rt := range []route{served[0], served[8]} {
		req := rt.request(http.MethodGet, callPool, nil)
		report.expectRefusal(t, req, rec.send(base, req), http.StatusForbidden)
	}
	// The update's probe as its backend check sends it, on the loopback, and
	// as its read through Serve does.
	for _, who := range []identity{pi, probeIdentities[0]} {
		req := updateProbe(who)
		report.expectRefusal(t, req, rec.send(base, req), http.StatusMethodNotAllowed)
	}
	body := writeBody(f, "boundary probe write")
	n := 0
	for _, rt := range writeTargets(f) {
		for _, method := range writeMethods {
			req := rt.request(method, probeIdentities[n%len(probeIdentities)], body)
			n++
			report.expectRefusal(t, req, rec.send(base, req), http.StatusMethodNotAllowed)
		}
	}

	after := rec.state(t)
	after.log(t, "after the boundary probe of the "+listener+" listener")
	report.tables = before.changedTables(after)
	report.changes = before.changesBeside(report.tables, after)
	report.provider = providerAdded(before.provider, after.provider)
	return report
}

// TestReadOnlyProcessBoundary is check c-read-boundary on the real process,
// with auth.enforce false (no table) and true (a table that names no caller
// of the probe): every recording read answers on the read-only listener as
// on the main listener; every refused read, write, upgrade and call-pool
// request gets the boundary's refusal, whoever the request claims to be;
// semantic search answers 501 and reaches no provider; and the probe changes
// no table, event or session and reaches no provider. The update's write
// probe changes nothing on the main listener and gets no boundary refusal
// there, and the main listener's writes, batch poll and speech still work.
func TestReadOnlyProcessBoundary(t *testing.T) {
	for _, enforce := range []bool{false, true} {
		t.Run(fmt.Sprintf("enforce=%t", enforce), func(t *testing.T) {
			rec := startRecorder(t, recorderOptions{enforce: enforce})
			rec.settle(t)
			checkFixtureReads(t, rec)
			checkTheTable(t, rec, enforce)

			report := runBoundaryProbe(t, rec, rec.readOnlyURL, "read-only")
			report.log(t)
			for _, violation := range report.violations() {
				t.Errorf("read-only listener: %s", violation)
			}

			checkAgentAnswersAreSeeded(t, rec)
			checkUpdateProbeOnMain(t, rec)
			checkMainControls(t, rec)
		})
	}
}

// checkFixtureReads shows the main listener serves the fixture's recordings
// whole, so a read-only answer equal to it is no empty one.
func checkFixtureReads(t *testing.T, rec *recorder) {
	t.Helper()
	f := rec.fixture
	a := "/api/sessions/" + f.sessions[0]
	for _, check := range []struct {
		rt     route
		status int
		count  func([]byte) int
		want   int
	}{
		{route{shape: "/api/sessions?date={date}", path: "/api/sessions?date=" + f.date + "&include_discarded=true"}, http.StatusOK, jsonListLength, len(f.sessions)},
		{route{shape: "/api/sessions/{id}/segments", path: a + "/segments"}, http.StatusOK, jsonListLength, 3},
		{route{shape: "/api/search?q={word}", path: "/api/search?q=" + searchWord}, http.StatusOK, jsonListLength, 1},
		{route{shape: "/api/dates", path: "/api/dates"}, http.StatusOK, jsonListLength, 1},
		{route{shape: "/api/sessions/{id}/audio Range: bytes=0-9", path: a + "/audio", headers: map[string]string{"Range": "bytes=0-9"}}, http.StatusPartialContent, func(b []byte) int { return len(b) }, 10},
		{route{shape: "/api/sessions/{id}/context?q={word}", path: a + "/context?q=" + contextWord}, http.StatusOK, contextSegmentCount, 3},
	} {
		req := check.rt.request(http.MethodGet, pi, nil)
		got := rec.send(rec.mainURL, req)
		count := check.count(got.body)
		logRequest(t, "main", req, got, fmt.Sprintf(" fixture-read count=%d want-at-least=%d", count, check.want))
		if got.status != check.status || count < check.want {
			t.Errorf("main GET %s: status %s, count %d; want %d and at least %d: the fixture is not served whole", check.rt.shape, got.statusText(), count, check.status, check.want)
		}
	}
}

func jsonListLength(body []byte) int {
	var list []json.RawMessage
	if json.Unmarshal(body, &list) != nil {
		return -1
	}
	return len(list)
}

// contextSegmentCount is the length of a context answer's segments array.
func contextSegmentCount(body []byte) int {
	var answer struct {
		Segments []json.RawMessage `json:"segments"`
	}
	if json.Unmarshal(body, &answer) != nil {
		return -1
	}
	return len(answer.Segments)
}

// checkTheTable shows what the main listener's table says to the probe's
// callers: with no table it serves a tailnet caller, and the enforce=true
// table refuses each of them, so the read-only listener's reads to them are
// its own.
func checkTheTable(t *testing.T, rec *recorder, enforce bool) {
	t.Helper()
	want := http.StatusOK
	if enforce {
		want = http.StatusUnauthorized
	}
	list := route{shape: "/api/sessions?date={date}", path: "/api/sessions?date=" + rec.fixture.date}
	for _, who := range probeIdentities {
		req := list.request(http.MethodGet, who, nil)
		got := rec.send(rec.mainURL, req)
		logRequest(t, "main", req, got, fmt.Sprintf(" the-table's-answer want=%d", want))
		if got.status != want {
			t.Errorf("main GET %s as %s with auth.enforce %t: status %s, want %d", list.shape, who.name, enforce, got.statusText(), want)
		}
	}
}

// checkAgentAnswersAreSeeded shows the main listener serves the fixture's
// agent answers, so their absence from every read-only answer is the
// boundary's.
func checkAgentAnswersAreSeeded(t *testing.T, rec *recorder) {
	t.Helper()
	a := "/api/sessions/" + rec.fixture.sessions[0]
	for _, rt := range []route{
		{shape: "/api/sessions/{id}/voice-tasks", path: a + "/voice-tasks"},
		{shape: "/api/sessions/{id}/voice-record", path: a + "/voice-record"},
	} {
		req := rt.request(http.MethodGet, pi, nil)
		got := rec.send(rec.mainURL, req)
		seeded := bytes.Contains(got.body, []byte(rec.fixture.answerMarker))
		logRequest(t, "main", req, got, fmt.Sprintf(" answer-marker=%t", seeded))
		if got.status != http.StatusOK || !seeded {
			t.Errorf("main GET %s: status %s, answer marker %t; want 200 with the fixture's agent answer", rt.shape, got.statusText(), seeded)
		}
	}
}

// checkUpdateProbeOnMain sends the update's write probe to the main listener:
// it changes nothing and gets no boundary refusal, so only the read-only
// listener can pass the update's check.
func checkUpdateProbeOnMain(t *testing.T, rec *recorder) {
	t.Helper()
	before := rec.state(t)
	req := updateProbe(pi)
	got := rec.send(rec.mainURL, req)
	after := rec.state(t)
	changes := before.changes(after)
	logRequest(t, "main", req, got, fmt.Sprintf(" changes=%s", orNone(changes)))
	if got.status != http.StatusNotFound || got.fromReadOnly() || got.refusal() {
		t.Errorf("main %s %s: status %s, listener header %t, refusal %t; want 404 with neither", req.method, req.shape, got.statusText(), got.fromReadOnly(), got.refusal())
	}
	if len(changes) > 0 {
		t.Errorf("main %s %s changed the recorder: %s", req.method, req.shape, strings.Join(changes, "; "))
	}
}

// checkMainControls drives the main listener's established operations after
// the probe: a rename, the poll of the seeded summary batch job, speech, and
// semantic search, each reaching its store or the fake provider.
func checkMainControls(t *testing.T, rec *recorder) {
	t.Helper()
	f := rec.fixture
	renamedID := f.sessions[1]
	const renamed = "Renamed by the main listener's control"
	req := &request{method: http.MethodPatch, path: "/api/sessions/" + renamedID, shape: "/api/sessions/{id} body {title}", who: pi, body: []byte(`{"title":"` + renamed + `"}`)}
	got := rec.send(rec.mainURL, req)
	renamedNow := rec.sessionColumn(t, renamedID, "title") == renamed
	logRequest(t, "main", req, got, fmt.Sprintf(" control renamed=%t", renamedNow))
	if got.status != http.StatusOK || !renamedNow {
		t.Errorf("main control %s %s: status %s, renamed %t; want 200 and the new title stored", req.method, req.shape, got.statusText(), renamedNow)
	}

	before := rec.state(t)
	summaryBefore := rec.sessionColumn(t, f.batchSession, "summary")
	req = &request{method: http.MethodGet, path: "/api/batches/" + f.batchName, shape: "/api/batches/{name}", who: pi}
	got = rec.send(rec.mainURL, req)
	after := rec.state(t)
	var polled struct {
		Succeeded int `json:"succeeded"`
	}
	_ = json.Unmarshal(got.body, &polled)
	summaryChanged := rec.sessionColumn(t, f.batchSession, "summary") != summaryBefore
	summaryEvents := after.summaryReady - before.summaryReady
	batchReads := providerAdded(before.provider, after.provider)["batch"]
	logRequest(t, "main", req, got, fmt.Sprintf(" control succeeded=%d summary-changed=%t summary_ready-events=+%d fake-batch-reads=+%d", polled.Succeeded, summaryChanged, summaryEvents, batchReads))
	if got.status != http.StatusOK || polled.Succeeded != 1 || !summaryChanged || summaryEvents < 1 || batchReads < 1 {
		t.Errorf("main control GET /api/batches/{name}: status %s, %d succeeded, summary changed %t, %d summary_ready events, %d batch reads; want 200, 1, true, at least 1 and at least 1",
			got.statusText(), polled.Succeeded, summaryChanged, summaryEvents, batchReads)
	}

	for _, control := range []struct {
		req    *request
		status int
		kind   string
	}{
		{&request{method: http.MethodPost, path: "/api/tts/speak", shape: "/api/tts/speak body {text}", who: pi, body: []byte(`{"text":"The control speaks into the null output."}`)}, http.StatusAccepted, "speech"},
		{&request{method: http.MethodGet, path: "/api/search/semantic?q=" + semanticWord, shape: "/api/search/semantic?q={word}", who: pi}, http.StatusOK, "embedding"},
	} {
		before := rec.provider.kinds()
		got := rec.send(rec.mainURL, control.req)
		reached := providerAdded(before, rec.provider.kinds())[control.kind]
		logRequest(t, "main", control.req, got, fmt.Sprintf(" control fake-%s-requests=+%d", control.kind, reached))
		if got.status != control.status || reached < 1 {
			t.Errorf("main control %s %s: status %s, %d %s requests reached the fake provider; want %d and at least 1",
				control.req.method, control.req.shape, got.statusText(), reached, control.kind, control.status)
		}
	}
}

// Readers of caller text: where a marker a caller of the read-only listener
// sent could become readable by others.
const (
	logsReader     = "main listener GET /api/logs?level=ALL&limit=1000"
	eventsReader   = "main listener GET /api/events, every page"
	sessionsReader = "main listener GET /api/dates, /api/sessions and each session's detail, voice tasks and voice record"
	statusReader   = "main listener GET /api/status"
	outputReader   = "the recorder's stdout and stderr"
	databaseReader = "every value of every table of the database"
	providerReader = "the fake provider's requests: path, query and body"
)

// readerAudience is who reads each reader on the Pi.
var readerAudience = map[string]string{
	logsReader:     "any caller of port 443, public pods included",
	eventsReader:   "any caller of port 443",
	sessionsReader: "any caller of port 443",
	statusReader:   "any caller of port 443",
	outputReader:   "what systemd's journal gets: every member who logs in to the Pi",
	databaseReader: "the unit's disk, which the API's reads serve",
	providerReader: "the model providers the recorder calls",
}

// readerResult is what one reader holds: whether a marker is there, and how
// much was read.
type readerResult struct {
	name    string
	read    string
	present bool
	err     error // the reader was not read whole: unknown, never a pass
}

// scanReaders reads every reader, as another ordinary caller of the main
// listener where the reader is an API read, and prints for each its name,
// what was read and whether any form of the marker (needles) is there.
func scanReaders(t *testing.T, rec *recorder, needles []string) []readerResult {
	t.Helper()
	results := []readerResult{
		rec.readLogs(needles),
		rec.readEvents(needles),
		rec.readSessions(needles),
		rec.readStatus(needles),
		readOutput(rec.outputPath, needles),
		readDatabase(rec.dbPath, needles),
		rec.provider.scan(needles),
	}
	for i := range results {
		result := &results[i]
		note := ""
		if result.err != nil {
			note = fmt.Sprintf("; not read whole: %v", result.err)
		}
		t.Logf("reader %s (read by %s): %s; marker present=%t%s", result.name, readerAudience[result.name], result.read, result.present, note)
	}
	return results
}

// readJSON reads path on the main listener as another caller, into into.
func (r *recorder) readJSON(path string, into any) ([]byte, error) {
	got := r.send(r.mainURL, &request{method: http.MethodGet, path: path, who: anotherCaller})
	if got.err != nil || got.status != http.StatusOK {
		return nil, fmt.Errorf("a read answered %s", got.statusText())
	}
	if err := json.Unmarshal(got.body, into); err != nil {
		return nil, fmt.Errorf("a read's answer is not the JSON it documents: %w", err)
	}
	return got.body, nil
}

func (r *recorder) readLogs(needles []string) readerResult {
	result := readerResult{name: logsReader}
	var lines []json.RawMessage
	body, err := r.readJSON("/api/logs?level=ALL&limit=1000", &lines)
	if err != nil {
		result.err = err
		return result
	}
	result.read = fmt.Sprintf("%d log lines", len(lines))
	result.present = containsAny(body, needles)
	if len(lines) >= 1000 {
		result.err = errors.New("it holds 1000 lines, the log's size, so earlier lines may have left it")
	}
	return result
}

func (r *recorder) readEvents(needles []string) readerResult {
	result := readerResult{name: eventsReader}
	cursor, pages, events := int64(0), 0, 0
	for {
		var page struct {
			Events     []json.RawMessage `json:"events"`
			NextCursor int64             `json:"next_cursor"`
			HasMore    bool              `json:"has_more"`
		}
		body, err := r.readJSON(fmt.Sprintf("/api/events?cursor=%d&limit=200", cursor), &page)
		if err != nil {
			result.err = err
			break
		}
		pages++
		events += len(page.Events)
		result.present = result.present || containsAny(body, needles)
		if !page.HasMore {
			break
		}
		if pages == 100 {
			result.err = errors.New("more than 100 pages")
			break
		}
		cursor = page.NextCursor
	}
	result.read = fmt.Sprintf("%d pages, %d events", pages, events)
	return result
}

func (r *recorder) readSessions(needles []string) readerResult {
	result := readerResult{name: sessionsReader}
	reads, sessions := 0, 0
	read := func(path string, into any) bool {
		reads++
		body, err := r.readJSON(path, into)
		if err != nil {
			result.err = err
			return false
		}
		result.present = result.present || containsAny(body, needles)
		return true
	}
	var dates []string
	if read("/api/dates", &dates) {
		for _, date := range dates {
			var listed []struct {
				ID string `json:"id"`
			}
			if !read("/api/sessions?include_discarded=true&date="+url.QueryEscape(date), &listed) {
				continue
			}
			for _, session := range listed {
				sessions++
				for _, suffix := range []string{"", "/voice-tasks", "/voice-record"} {
					var detail any
					read("/api/sessions/"+url.PathEscape(session.ID)+suffix, &detail)
				}
			}
		}
	}
	result.read = fmt.Sprintf("%d reads, %d dates, %d sessions", reads, len(dates), sessions)
	return result
}

func (r *recorder) readStatus(needles []string) readerResult {
	result := readerResult{name: statusReader}
	var status map[string]any
	body, err := r.readJSON("/api/status", &status)
	if err != nil {
		result.err = err
		return result
	}
	result.read = fmt.Sprintf("%d keys", len(status))
	result.present = containsAny(body, needles)
	return result
}

func readOutput(path string, needles []string) readerResult {
	result := readerResult{name: outputReader}
	data, err := os.ReadFile(path)
	if err != nil {
		result.err = err
		return result
	}
	result.read = fmt.Sprintf("%d lines", bytes.Count(data, []byte("\n")))
	result.present = containsAny(data, needles)
	return result
}

func readDatabase(path string, needles []string) readerResult {
	result := readerResult{name: databaseReader}
	db, err := openDatabase(path)
	if err != nil {
		result.err = err
		return result
	}
	defer func() { _ = db.Close() }()
	all, err := databaseRows(db)
	if err != nil {
		result.err = err
		return result
	}
	rows := 0
	for _, table := range all {
		rows += len(table)
		for _, row := range table {
			result.present = result.present || containsAny([]byte(row), needles)
		}
	}
	result.read = fmt.Sprintf("%d tables, %d rows", len(all), rows)
	return result
}

// sendCallerText sends marker to the read-only listener in every place a
// caller writes text: the queries of search, context, segments and events,
// unknown paths plain and percent-encoded, the User-Agent, Referer, Origin
// and X-Forwarded-For headers, an upgrade, the call pools' subnet, and the
// bodies of refused writes, some with an Origin the main listener refuses;
// and a raw request whose malformed header line holds it, which net/http
// refuses before any handler.
func sendCallerText(t *testing.T, rec *recorder, marker string) {
	t.Helper()
	f := rec.fixture
	a := "/api/sessions/" + f.sessions[0]
	encoded := percentEncode(marker, upperHex)
	refusedOrigin := map[string]string{"Origin": "https://" + marker + ".example.invalid"}
	body := writeBody(f, marker)
	who := probeIdentities[0]
	get := func(path, shape string, headers map[string]string) *request {
		return &request{method: http.MethodGet, path: path, shape: shape, who: who, headers: headers}
	}
	write := func(method, path, shape string, headers map[string]string) *request {
		return &request{method: method, path: path, shape: shape + " body {marker}", who: who, headers: headers, body: body}
	}
	requests := []*request{
		get("/api/search?q="+marker, "/api/search?q={marker}", nil),
		get("/api/search?q="+searchWord+"&speaker="+marker, "/api/search?q={word}&speaker={marker}", nil),
		get("/api/search/semantic?q="+marker, "/api/search/semantic?q={marker}", nil),
		get(a+"/context?q="+marker, "/api/sessions/{id}/context?q={marker}", nil),
		get(a+"/segments?speaker="+marker, "/api/sessions/{id}/segments?speaker={marker}", nil),
		get("/api/events?types="+marker, "/api/events?types={marker}", nil),
		get("/api/events?cursor="+marker, "/api/events?cursor={marker}", nil),
		get("/api/sessions?date="+marker, "/api/sessions?date={marker}", nil),
		get("/api/sessions/aggregate?date_from="+marker+"&preset="+marker, "/api/sessions/aggregate?date_from={marker}&preset={marker}", nil),
		get("/api/"+marker, "/api/{marker}", nil),
		get("/"+marker, "/{marker}", nil),
		get("/api/sessions/"+marker+"/"+marker, "/api/sessions/{marker}/{marker}", nil),
		get("/api/"+encoded, "/api/{marker percent-encoded}", nil),
		get("/"+encoded+"/"+encoded, "/{marker percent-encoded}/{marker percent-encoded}", nil),
		get("/api/sessions?date="+f.date, "/api/sessions?date={date} User-Agent, Referer, Origin and X-Forwarded-For holding {marker}", map[string]string{
			"User-Agent": marker, "Referer": "https://example.invalid/" + marker,
			"Origin": "https://" + marker + ".example.invalid", "X-Forwarded-For": marker,
		}),
		{method: http.MethodHead, path: "/api/" + marker, shape: "/api/{marker}", who: who},
		get("/ws/"+marker, "/ws/{marker} Connection: Upgrade, Upgrade: {marker}", map[string]string{"Connection": "Upgrade", "Upgrade": marker}),
		{method: http.MethodGet, path: "/api/" + marker, shape: "/api/{marker}", who: callPool},
		write(http.MethodPatch, a, "/api/sessions/{id}", nil),
		write(http.MethodPost, "/api/tts/speak", "/api/tts/speak", nil),
		write(http.MethodPost, "/api/sessions/start", "/api/sessions/start", nil),
		write(http.MethodPatch, "/api/config", "/api/config", nil),
		write(http.MethodPost, a+"/resummarize", "/api/sessions/{id}/resummarize", nil),
		write(http.MethodPut, "/api/search?q="+marker, "/api/search?q={marker}", nil),
		write(http.MethodPost, "/api/"+marker, "/api/{marker}", nil),
		write(http.MethodDelete, "/api/sessions/"+marker, "/api/sessions/{marker}", nil),
		write(http.MethodPost, "/api/tts/speak", "/api/tts/speak Origin: {marker}", refusedOrigin),
		write(http.MethodPatch, a, "/api/sessions/{id} Origin: {marker}", refusedOrigin),
		write(http.MethodPost, "/api/"+marker, "/api/{marker} Origin: another site", map[string]string{"Origin": "https://elsewhere.example.invalid"}),
		write(http.MethodOptions, "/api/"+marker, "/api/{marker} Origin: {marker}", map[string]string{
			"Origin": "https://" + marker + ".example.invalid", "Access-Control-Request-Method": http.MethodPost,
		}),
	}
	for _, req := range requests {
		got := rec.send(rec.readOnlyURL, req)
		logRequest(t, "read-only", req, got, "")
		if !got.fromReadOnly() {
			t.Errorf("read-only %s %s: status %s, and the answer lacks %s: read-only", req.method, req.shape, got.statusText(), listenerHeader)
		}
	}
	raw := "GET /api/" + marker + " HTTP/1.1\r\nHost: 127.0.0.1\r\nX-Caller-Note " + marker + "\r\n\r\n"
	status, err := sendRaw(strings.TrimPrefix(rec.readOnlyURL, "http://"), raw)
	if err != nil {
		t.Errorf("read-only raw GET /api/{marker} with a malformed header line: no status line (%T)", err)
		return
	}
	t.Logf("read-only raw GET /api/{marker} with a malformed header line holding {marker}: status=%d (net/http refuses it before any handler)", status)
}

// TestReadOnlyProcessCallerText is check c-caller-text on the real process: a
// fresh marker sent to the read-only listener in every place a caller writes
// text becomes readable nowhere others read: the main listener's logs,
// events, session records and status, the recorder's output (the journal on
// the Pi), the database and the model providers' requests. Each reader is
// printed with whether the marker is there; a reader that could not be read
// whole fails the test, since it is unknown, not a pass.
func TestReadOnlyProcessCallerText(t *testing.T) {
	rec := startRecorder(t, recorderOptions{})
	rec.settle(t)
	marker := newMarker(t, "caller")
	before := rec.state(t)
	sendCallerText(t, rec, marker)
	after := rec.state(t)
	after.log(t, "after the caller-text requests")
	if changes := before.changes(after); len(changes) > 0 {
		t.Errorf("the caller-text requests to the read-only listener changed the recorder: %s", strings.Join(changes, "; "))
	}
	for _, result := range scanReaders(t, rec, markerForms(marker)) {
		if result.err != nil {
			t.Errorf("reader %s was not read whole, so it is unknown, not a pass: %v", result.name, result.err)
		}
		if result.present {
			t.Errorf("reader %s holds the marker a caller of the read-only listener sent", result.name)
		}
	}
	t.Log("not read here: tailscaled's journal, and the recorder's journal through the real Serve (the deploy rehearsal's S3, check c-update-boundary)")
}

// TestReadOnlyProcessNegativeControls shows each check above can fail. The
// main listener's own log of a refused Origin names the request's path
// (internal/server/origin.go), so a marker path sent there must be found in
// /api/logs and in the recorder's output by the same scan. And the boundary
// probe sent to the main listener must report violations: it changes the
// fixture and reaches the fake provider. Either control passing silently
// fails the test.
func TestReadOnlyProcessNegativeControls(t *testing.T) {
	rec := startRecorder(t, recorderOptions{allowUncleanStop: true})
	rec.settle(t)

	marker := newMarker(t, "control")
	req := &request{method: http.MethodPost, path: "/api/" + marker, shape: "/api/{marker} Origin: another site", who: anotherCaller,
		headers: map[string]string{"Origin": "https://elsewhere.example.invalid"}, body: []byte("{}")}
	got := rec.send(rec.mainURL, req)
	logRequest(t, "main", req, got, " (the caller-text scan's control)")
	if got.status != http.StatusForbidden {
		t.Errorf("main %s %s: status %s, want 403 from the origin check", req.method, req.shape, got.statusText())
	}
	found := map[string]bool{}
	for _, result := range scanReaders(t, rec, markerForms(marker)) {
		found[result.name] = result.present && result.err == nil
	}
	for _, name := range []string{logsReader, outputReader} {
		if !found[name] {
			t.Errorf("negative control passed silently: the scan did not find, in %s, the marker path the main listener logs with a refused Origin", name)
		}
	}

	report := runBoundaryProbe(t, rec, rec.mainURL, "main")
	report.log(t)
	violations := report.violations()
	t.Logf("the boundary probe found %d kinds of violation on the main listener, as it must", len(violations))
	if len(report.tables) == 0 {
		t.Error("negative control passed silently: the boundary probe sent to the main listener changed no table of the fixture")
	}
	if len(report.provider) == 0 {
		t.Error("negative control passed silently: the boundary probe sent to the main listener reached no fake provider")
	}
	if report.notRefused == 0 {
		t.Error("negative control passed silently: the boundary probe found every request refused on the main listener")
	}
}
