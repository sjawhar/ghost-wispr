package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// readOnlyServed is the ruling of a route the read-only listener serves as
// the whole handler serves it.
const readOnlyServed = 0

// readOnlyRuling is one row of the plan's "The read-only route list": a
// pattern the whole handler registers, and what the read-only handler
// answers to a request of the pattern's own method: readOnlyServed, the
// semantic search's no-provider 501, or the boundary's refusal with that
// status.
type readOnlyRuling struct {
	pattern string
	answer  int
}

// readOnlyRulings rules on every route the whole handler registers. A route
// a later change adds fails TestEveryRouteHasAReadOnlyRuling until it gets a
// row here: served only for a recording read, refused otherwise.
var readOnlyRulings = []readOnlyRuling{
	// R1's version and health.
	{"GET /api/version", readOnlyServed},
	{"GET /healthz/live", readOnlyServed},
	{"GET /healthz/ready", readOnlyServed},
	// Recording search: the store keeps no history of a search.
	{"GET /api/search", readOnlyServed},
	// The architect's decision: the caller's query would go to Vertex AI.
	{"GET /api/search/semantic", http.StatusNotImplemented},
	// Session lists and details, transcript and segment reads, context,
	// audio and dates.
	{"GET /api/sessions", readOnlyServed},
	{"GET /api/sessions/aggregate", readOnlyServed},
	{"GET /api/sessions/current/transcript", readOnlyServed},
	{"GET /api/sessions/{id}", readOnlyServed},
	{"GET /api/sessions/{id}/segments", readOnlyServed},
	{"GET /api/sessions/{id}/context", readOnlyServed},
	{"GET /api/sessions/{id}/audio", readOnlyServed},
	{"GET /api/dates", readOnlyServed},
	// Recording events: the stored types carry no voice event.
	{"GET /api/events", readOnlyServed},
	// It writes completed batch results.
	{"GET /api/batches/{name...}", http.StatusNotFound},
	// Every app log line.
	{"GET /api/logs", http.StatusNotFound},
	// State and settings, outbound checks, the write routes' and
	// answer_written's schema.
	{"GET /api/status", http.StatusNotFound},
	{"GET /api/presets", http.StatusNotFound},
	{"GET /api/config", http.StatusNotFound},
	{"GET /api/providers", http.StatusNotFound},
	{"GET /api/openapi.json", http.StatusNotFound},
	// Speech.
	{"GET /api/tts/status/{id}", http.StatusNotFound},
	// Agent answers and agent routes.
	{"GET /api/sessions/{id}/voice-tasks", http.StatusNotFound},
	{"GET /api/sessions/{id}/voice-record", http.StatusNotFound},
	{"GET /api/sessions/{id}/joined-agents", http.StatusNotFound},
	{"GET /api/voice/join-message", http.StatusNotFound},
	// Upgrades.
	{"GET /ws", http.StatusNotFound},
	{"GET /call", http.StatusNotFound},
	// The web app: not a recording read.
	{"/", http.StatusNotFound},
	// Writes: every method but GET and HEAD.
	{"DELETE /api/sessions/{id}", http.StatusMethodNotAllowed},
	{"DELETE /api/sessions/{id}/segments/{segmentID}", http.StatusMethodNotAllowed},
	{"PATCH /api/config", http.StatusMethodNotAllowed},
	{"PATCH /api/sessions/{id}", http.StatusMethodNotAllowed},
	{"POST /api/close", http.StatusMethodNotAllowed},
	{"POST /api/config/presets/generate", http.StatusMethodNotAllowed},
	{"POST /api/config/presets/refine", http.StatusMethodNotAllowed},
	{"POST /api/config/presets/{name}/test", http.StatusMethodNotAllowed},
	{"POST /api/diagnostic/mic", http.StatusMethodNotAllowed},
	{"POST /api/pause", http.StatusMethodNotAllowed},
	{"POST /api/restore/gdrive", http.StatusMethodNotAllowed},
	{"POST /api/resume", http.StatusMethodNotAllowed},
	{"POST /api/session/end", http.StatusMethodNotAllowed},
	{"POST /api/sessions/auto-merge", http.StatusMethodNotAllowed},
	{"POST /api/sessions/backfill", http.StatusMethodNotAllowed},
	{"POST /api/sessions/batch-backfill", http.StatusMethodNotAllowed},
	{"POST /api/sessions/current/stop", http.StatusMethodNotAllowed},
	{"POST /api/sessions/merge", http.StatusMethodNotAllowed},
	{"POST /api/sessions/repair-summaries", http.StatusMethodNotAllowed},
	{"POST /api/sessions/start", http.StatusMethodNotAllowed},
	{"POST /api/sessions/{id}/resummarize", http.StatusMethodNotAllowed},
	{"POST /api/sessions/{id}/retry-refinement", http.StatusMethodNotAllowed},
	{"POST /api/sessions/{id}/retry-summary", http.StatusMethodNotAllowed},
	{"POST /api/sessions/{id}/retry-sync", http.StatusMethodNotAllowed},
	{"POST /api/sessions/{id}/stop", http.StatusMethodNotAllowed},
	{"POST /api/test/fault/deepgram-disconnect", http.StatusMethodNotAllowed},
	{"POST /api/tts/speak", http.StatusMethodNotAllowed},
}

// readOnlyRegistered are the patterns the read-only handler registers: the
// served rows and semantic search, which answers its no-provider 501.
func readOnlyRegistered() []string {
	var patterns []string
	for _, r := range readOnlyRulings {
		if r.answer == readOnlyServed || r.answer == http.StatusNotImplemented {
			patterns = append(patterns, r.pattern)
		}
	}
	return slices.Sorted(slices.Values(patterns))
}

// hookCalls are the names of the control hooks called, in order.
type hookCalls struct {
	mu    sync.Mutex
	names []string
}

func (c *hookCalls) add(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.names = append(c.names, name)
}

func (c *hookCalls) list() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.names)
}

// recordingHooks are control hooks with every hook set, so each route a hook
// enables registers, and each hook records its call in calls and returns its
// zero values. AdmitRequest records its call and serves the request; no
// RouteHandler is set.
func recordingHooks(calls *hookCalls) *ControlHooks {
	hooks := &ControlHooks{}
	v := reflect.ValueOf(hooks).Elem()
	for i := range v.NumField() {
		field := v.Field(i)
		if field.Kind() != reflect.Func {
			continue
		}
		name, fn := v.Type().Field(i).Name, field.Type()
		field.Set(reflect.MakeFunc(fn, func([]reflect.Value) []reflect.Value {
			calls.add(name)
			out := make([]reflect.Value, fn.NumOut())
			for j := range out {
				out[j] = reflect.Zero(fn.Out(j))
			}
			return out
		}))
	}
	hooks.RouteHandler = nil
	hooks.AdmitRequest = func(ctx context.Context, serve func(context.Context)) error {
		calls.add("AdmitRequest")
		serve(ctx)
		return nil
	}
	return hooks
}

// readOnlyFixture is the recording the read-only tests read, synthetic
// throughout: a real SQLite store, as testSessionStore makes one
// (test_session_api_test.go), holding two ended sessions of one day, each
// with segments, a completed summary and an audio file in the config's audio
// directory; stored events; and the agent-answer rows that no read-only
// answer may carry, a voice task whose written answer is marker and a voice
// record reply that says marker.
type readOnlyFixture struct {
	store    *storage.SQLiteStore
	cfgStore *config.Store
	cfgPath  string
	ids      []string
	date     string
	audio    []byte
	marker   string
}

func newReadOnlyFixture(t *testing.T) *readOnlyFixture {
	t.Helper()
	newTestConfigStore(t) // clears the environment
	dir := t.TempDir()
	audioDir := filepath.Join(dir, "audio")
	if err := os.MkdirAll(audioDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "ghost-wispr.yaml")
	if err := os.WriteFile(cfgPath, []byte("audio_dir: "+audioDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgStore, _, err := config.NewStore(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewSQLiteStore(filepath.Join(dir, "read-only.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	f := &readOnlyFixture{
		store:    store,
		cfgStore: cfgStore,
		cfgPath:  cfgPath,
		ids:      []string{"20261204090000", "20261204093000"},
		date:     "2026-12-04",
		audio:    []byte("ID3 synthetic recording bytes for the read-only listener's audio reads"),
		marker:   "agent-answer-" + rand.Text(),
	}
	ctx := context.Background()
	started := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	for i, id := range f.ids {
		at := started.Add(time.Duration(i) * 30 * time.Minute)
		if err := store.CreateSession(id, at); err != nil {
			t.Fatal(err)
		}
		for j, text := range []string{"We walked through the warehouse robot plan.", "The yard machine arrives on Friday."} {
			seg := transcribe.Segment{Speaker: j, Text: text, StartTime: float64(10 * j), EndTime: float64(10*j + 8), Timestamp: at.Add(time.Duration(10*j) * time.Second)}
			if err := store.AppendSegment(id, seg); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(audioDir, id+".mp3"), f.audio, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := store.EndSession(id, at.Add(20*time.Minute), id+".mp3", ""); err != nil {
			t.Fatal(err)
		}
		if err := store.UpdateSummaryAtGeneration(id, "Warehouse robot", "The room planned the warehouse robot.", storage.SummaryCompleted, "default", "{}", "", 0); err != nil {
			t.Fatal(err)
		}
		if err := store.StoreEvent(ctx, "session_ended", fmt.Sprintf(`{"session_id":%q}`, id)); err != nil {
			t.Fatal(err)
		}
	}
	task := storage.VoiceTask{ID: "voice-task-1", SessionID: f.ids[0], AskedAt: started.Add(time.Minute), IssueKey: "INFRA-1", Holder: "agent-session", AskedNumber: 1}
	if err := store.CreateVoiceTask(&task); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AnswerVoiceTask(task.ID, f.marker); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.AddVoiceItem(storage.VoiceItem{SessionID: f.ids[0], Exchange: 1, At: started.Add(2 * time.Minute), Kind: "reply", Text: f.marker, EventID: "reply-event-1"}); err != nil {
		t.Fatal(err)
	}
	return f
}

// whole is the whole handler over the fixture, serving each request as the
// Pi's own, with hooks.
func (f *readOnlyFixture) whole(t *testing.T, hooks *ControlHooks) http.Handler {
	t.Helper()
	h, err := piHandler(testStaticFS(t), NewHub(), f.store, hooks, "", &healthCheckerStub{}, f.cfgStore)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// readOnly is the read-only handler over the fixture, with hooks.
func (f *readOnlyFixture) readOnly(hooks *ControlHooks) http.Handler {
	return ReadOnlyHandler(f.store, hooks, &healthCheckerStub{}, discardLogger(), f.cfgStore)
}

// snapshot is every row of every table of the fixture's database, sorted,
// so that two snapshots are equal only when nothing was written.
func (f *readOnlyFixture) snapshot(t *testing.T) string {
	t.Helper()
	db := f.store.DB()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for _, table := range tables {
		rows, err := db.Query(`SELECT * FROM "` + table + `"`)
		if err != nil {
			t.Fatalf("read table %s: %v", table, err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				t.Fatal(err)
			}
			for i, v := range values {
				if b, ok := v.([]byte); ok {
					values[i] = string(b)
				}
			}
			lines = append(lines, fmt.Sprintf("%q", values))
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		sort.Strings(lines)
		fmt.Fprintf(&out, "%s %d\n%s\n", table, len(lines), strings.Join(lines, "\n"))
	}
	return out.String()
}

// readOnlyRead is one request of a served row and a text the whole handler's
// answer to it holds, which shows the fixture gives the route something to
// read.
type readOnlyRead struct {
	pattern string
	target  string
	header  http.Header
	status  int
	holds   string
}

// reads are the recording reads of the fixture, at least one for each served
// row.
func (f *readOnlyFixture) reads() []readOnlyRead {
	id := f.ids[0]
	return []readOnlyRead{
		{pattern: "GET /api/version", target: "/api/version", status: http.StatusOK, holds: `"commit"`},
		{pattern: "GET /healthz/live", target: "/healthz/live", status: http.StatusOK, holds: "alive"},
		{pattern: "GET /healthz/ready", target: "/healthz/ready", status: http.StatusOK, holds: `"db":"ok"`},
		{pattern: "GET /api/search", target: "/api/search?q=warehouse", status: http.StatusOK, holds: id},
		{pattern: "GET /api/sessions", target: "/api/sessions?date=" + f.date, status: http.StatusOK, holds: f.ids[1]},
		{pattern: "GET /api/sessions/aggregate", target: "/api/sessions/aggregate?date_from=2026-12-01&date_to=2026-12-31", status: http.StatusOK, holds: f.date},
		{pattern: "GET /api/sessions/current/transcript", target: "/api/sessions/current/transcript", status: http.StatusOK, holds: "yard machine"},
		{pattern: "GET /api/sessions/{id}", target: "/api/sessions/" + id, status: http.StatusOK, holds: "warehouse robot plan"},
		{pattern: "GET /api/sessions/{id}/segments", target: "/api/sessions/" + id + "/segments", status: http.StatusOK, holds: "yard machine"},
		{pattern: "GET /api/sessions/{id}/context", target: "/api/sessions/" + id + "/context?q=warehouse", status: http.StatusOK, holds: "warehouse robot plan"},
		{pattern: "GET /api/sessions/{id}/audio", target: "/api/sessions/" + id + "/audio", status: http.StatusOK, holds: string(f.audio)},
		{pattern: "GET /api/sessions/{id}/audio", target: "/api/sessions/" + id + "/audio", header: http.Header{"Range": {"bytes=0-9"}}, status: http.StatusPartialContent, holds: string(f.audio[:10])},
		{pattern: "GET /api/dates", target: "/api/dates", status: http.StatusOK, holds: f.date},
		{pattern: "GET /api/events", target: "/api/events?limit=50", status: http.StatusOK, holds: "session_ended"},
	}
}

// hooksReading are recording hooks whose ActiveSession names the fixture's
// first session, so the current transcript has one to read.
func (f *readOnlyFixture) hooksReading(calls *hookCalls) *ControlHooks {
	hooks := recordingHooks(calls)
	hooks.ActiveSession = func() (string, time.Time) {
		calls.add("ActiveSession")
		return f.ids[0], time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	}
	return hooks
}

// throughServe is a request as Serve passes a tailnet client's to the
// read-only listener: on the loopback, with the client in X-Forwarded-For.
func throughServe(method, target string, header http.Header) *http.Request {
	r := viaServe(tailnetAddr).request(method, target, nil)
	for key, values := range header {
		r.Header[key] = values
	}
	return r
}

// wantRefusal fails the test unless rec is the boundary's refusal with
// status: the listener's header, the fixed body, and Allow on a 405.
func wantRefusal(t *testing.T, what string, rec *httptest.ResponseRecorder, status int) {
	t.Helper()
	if rec.Code != status {
		t.Errorf("%s answered %d %s, want the boundary's %d", what, rec.Code, rec.Body.String(), status)
		return
	}
	if got := rec.Header().Get("X-Ghost-Wispr-Listener"); got != "read-only" {
		t.Errorf("%s: X-Ghost-Wispr-Listener = %q, want read-only", what, got)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"error":"the read-only endpoint serves recording reads only"}` {
		t.Errorf("%s: body = %s, want the boundary's fixed refusal", what, got)
	}
	if allow := rec.Header().Get("Allow"); status == http.StatusMethodNotAllowed && allow != "GET, HEAD" {
		t.Errorf("%s: Allow = %q, want GET, HEAD", what, allow)
	}
}

// TestEveryRouteHasAReadOnlyRuling is the inventory: it fails for each route
// the whole handler registers that readOnlyRulings does not rule on, for
// each ruling of a route the handler no longer registers, and unless the
// read-only handler registers exactly the served rows (and semantic search,
// which answers 501). A route that a later change adds fails here until
// someone rules on it.
func TestEveryRouteHasAReadOnlyRuling(t *testing.T) {
	_, routes := everyRouteHandler(t, nil)
	registered := routes.patterns()
	if len(registered) < 40 {
		t.Fatalf("UNKNOWN: the server registered %d routes, want every one (more than 40): %q", len(registered), registered)
	}
	ruled := map[string]bool{}
	for _, r := range readOnlyRulings {
		if ruled[r.pattern] {
			t.Errorf("%q has two rulings", r.pattern)
		}
		ruled[r.pattern] = true
	}
	for _, pattern := range registered {
		if !ruled[pattern] {
			t.Errorf("the server registers %q, which has no read-only ruling: add a row to readOnlyRulings, served only for a recording read", pattern)
		}
	}
	for _, r := range readOnlyRulings {
		if !slices.Contains(registered, r.pattern) {
			t.Errorf("readOnlyRulings rules on %q, which the server no longer registers", r.pattern)
		}
	}

	readOnlyRoutes := &routeLog{reached: map[string]int{}}
	hooks := recordingHooks(&hookCalls{})
	hooks.RouteHandler = readOnlyRoutes.handler
	ReadOnlyHandler(&apiStoreStub{}, hooks, nil, discardLogger(), newTestConfigStore(t))
	if got, want := readOnlyRoutes.patterns(), readOnlyRegistered(); !slices.Equal(got, want) {
		t.Errorf("the read-only handler registers %q, want exactly the served rows %q", got, want)
	}
}

// TestTheReadOnlyHandlerServesEachRecordingRead fails unless each served
// row, by GET and by HEAD through Serve, gets from the read-only handler the
// status, headers and body the whole handler answers the same request, and
// the listener's header: a read-only endpoint that answers 200 with less
// data fails. A ranged audio read answers 206 with the same bytes.
func TestTheReadOnlyHandlerServesEachRecordingRead(t *testing.T) {
	f := newReadOnlyFixture(t)
	calls := &hookCalls{}
	hooks := f.hooksReading(calls)
	whole, readOnly := f.whole(t, hooks), f.readOnly(hooks)
	reads := f.reads()
	for _, served := range readOnlyRulings {
		if served.answer == readOnlyServed && !slices.ContainsFunc(reads, func(r readOnlyRead) bool { return r.pattern == served.pattern }) {
			t.Errorf("UNKNOWN: no read of the served row %q", served.pattern)
		}
	}
	for _, read := range reads {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			what := fmt.Sprintf("%s %s %v", method, read.target, read.header)
			main := httptest.NewRecorder()
			mainRequest := httptest.NewRequest(method, read.target, nil)
			maps.Copy(mainRequest.Header, read.header)
			whole.ServeHTTP(main, mainRequest)
			if main.Code != read.status || (method == http.MethodGet && !strings.Contains(main.Body.String(), read.holds)) {
				t.Fatalf("control: the whole handler answered %s with %d %q, want %d holding %q", what, main.Code, main.Body.String(), read.status, read.holds)
			}
			got := serveRequest(readOnly, throughServe(method, read.target, read.header))
			if got.Header().Get("X-Ghost-Wispr-Listener") != "read-only" {
				t.Errorf("%s: the read-only answer has X-Ghost-Wispr-Listener %q, want read-only", what, got.Header().Get("X-Ghost-Wispr-Listener"))
			}
			if got.Code != main.Code || got.Body.String() != main.Body.String() {
				t.Errorf("%s: the read-only handler answered %d %q, the whole handler %d %q", what, got.Code, got.Body.String(), main.Code, main.Body.String())
			}
			gotHeader, mainHeader := got.Header().Clone(), main.Header().Clone()
			gotHeader.Del("X-Ghost-Wispr-Listener")
			mainHeader.Del("X-Request-ID")
			if !reflect.DeepEqual(gotHeader, mainHeader) {
				t.Errorf("%s: the read-only answer's headers %v, the whole handler's %v", what, gotHeader, mainHeader)
			}
		}
	}
}

// TestTheReadOnlySemanticSearchAnswers501 fails unless semantic search on
// the read-only handler answers 501 with the body the route gives with no
// embedding provider, and sends nothing to the embedding client the whole
// handler holds: the caller's query would go to an outside model provider.
func TestTheReadOnlySemanticSearchAnswers501(t *testing.T) {
	store := &apiStoreStub{sessions: map[string]storage.Session{}}
	client := &embeddingClientStub{vectors: [][]float32{{1, 0}}}
	cfgStore := newTestConfigStore(t)
	whole, err := fromThePi(HandlerWithLogger(testStaticFS(t), NewHub(), store, &ControlHooks{}, "", nil, discardLogger(), client, cfgStore))
	if err != nil {
		t.Fatal(err)
	}
	readOnly := ReadOnlyHandler(store, &ControlHooks{}, nil, discardLogger(), cfgStore)

	got := serveRequest(readOnly, throughServe(http.MethodGet, "/api/search/semantic?q=x", nil))
	if got.Code != http.StatusNotImplemented || strings.TrimSpace(got.Body.String()) != `{"error":"semantic search unavailable","suggestion":"use /api/search for keyword search"}` {
		t.Errorf("GET /api/search/semantic on the read-only handler = %d %s, want 501 with the no-provider body", got.Code, got.Body.String())
	}
	if got.Header().Get("X-Ghost-Wispr-Listener") != "read-only" {
		t.Errorf("the 501 has X-Ghost-Wispr-Listener %q, want read-only", got.Header().Get("X-Ghost-Wispr-Listener"))
	}
	if len(client.taskTypes) != 0 {
		t.Errorf("the read-only handler's semantic search reached the embedding client %d times, want never", len(client.taskTypes))
	}
	serveRequest(whole, httptest.NewRequest(http.MethodGet, "/api/search/semantic?q=x", nil))
	if len(client.taskTypes) != 1 {
		t.Fatalf("control: the whole handler's semantic search reached the embedding client %d times, want once", len(client.taskTypes))
	}
}

// TestTheReadOnlyHandlerRefusesEveryOtherRequest fails unless each refused
// row by GET and HEAD, each write row by its own method, every pattern's path
// by POST, PUT, PATCH, DELETE and OPTIONS, unknown paths, and an upgrade get
// the boundary's refusal; or if a refused request calls any control hook
// (BatchPoll, TTSSpeak, StartSession, StopSession, Pause, Resume, ...),
// writes the config, or changes a row or a stored event of the store.
func TestTheReadOnlyHandlerRefusesEveryOtherRequest(t *testing.T) {
	f := newReadOnlyFixture(t)
	calls := &hookCalls{}
	readOnly := f.readOnly(f.hooksReading(calls))
	_, revisionBefore := f.cfgStore.GetRevision()
	before := f.snapshot(t)

	for _, r := range readOnlyRulings {
		if r.answer == readOnlyServed || r.answer == http.StatusNotImplemented {
			continue
		}
		method, target := patternRequest(r.pattern)
		methods := []string{method}
		if method == http.MethodGet {
			methods = append(methods, http.MethodHead)
		}
		for _, m := range methods {
			wantRefusal(t, m+" "+target, serveRequest(readOnly, throughServe(m, target, nil)), r.answer)
		}
	}
	for _, r := range readOnlyRulings {
		_, target := patternRequest(r.pattern)
		for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions} {
			wantRefusal(t, m+" "+target, serveRequest(readOnly, throughServe(m, target, nil)), http.StatusMethodNotAllowed)
		}
	}
	for _, target := range []string{"/", "/index.html", "/api/", "/api/nope", "/api/sessions/x/y/z", "/api/sessions/", "/api/./dates", "/api//dates"} {
		for _, m := range []string{http.MethodGet, http.MethodHead} {
			wantRefusal(t, m+" "+target, serveRequest(readOnly, throughServe(m, target, nil)), http.StatusNotFound)
		}
	}
	for name, header := range map[string]http.Header{
		"Connection: Upgrade and Upgrade: websocket": {"Connection": {"Upgrade"}, "Upgrade": {"websocket"}},
		"Connection: Upgrade and Upgrade: h2c":       {"Connection": {"Upgrade"}, "Upgrade": {"h2c"}},
		"Upgrade alone":                              {"Upgrade": {"websocket"}},
		"Connection: keep-alive, upgrade":            {"Connection": {"keep-alive, upgrade"}},
	} {
		wantRefusal(t, "GET /api/sessions with "+name, serveRequest(readOnly, throughServe(http.MethodGet, "/api/sessions?date="+f.date, header)), http.StatusBadRequest)
	}

	if got := calls.list(); len(got) != 0 {
		t.Errorf("refused requests called the control hooks %q, want none", got)
	}
	if _, revision := f.cfgStore.GetRevision(); revision != revisionBefore {
		t.Errorf("refused requests changed the config: revision %+v, was %+v", revision, revisionBefore)
	}
	if _, err := os.Stat(config.LocalSettingsPath(f.cfgPath)); !os.IsNotExist(err) {
		t.Errorf("refused requests wrote the local settings file (%v)", err)
	}
	if after := f.snapshot(t); after != before {
		t.Errorf("refused requests changed the store:\nbefore:\n%s\nafter:\n%s", before, after)
	}

	// The control: a served read reaches the hooks it reads, so the hooks
	// would have recorded a refused request that reached a route.
	if rec := serveRequest(readOnly, throughServe(http.MethodGet, "/api/sessions/current/transcript", nil)); rec.Code != http.StatusOK || !slices.Contains(calls.list(), "ActiveSession") {
		t.Fatalf("control: the current transcript answered %d and the hooks saw %q, want 200 and ActiveSession", rec.Code, calls.list())
	}
}

// TestTheReadOnlyBoundaryIgnoresIdentityAndEnforce fails if auth.enforce, a
// caller's identity, a missing credential or a forged identity header changes
// what the read-only handler answers: with enforce false and true, and an
// Authorizer whose table names no pod caller, each read answers 200 to a pod
// with no credential, and every write answers the boundary's refusal to a
// forged member login, a tailnet address, Basic auth and a junk bearer
// token. Its controls: the whole handler refuses that pod while the table is
// enforced, and serves a write to the forged member.
func TestTheReadOnlyBoundaryIgnoresIdentityAndEnforce(t *testing.T) {
	for _, enforce := range []bool{false, true} {
		t.Run(fmt.Sprintf("enforce=%t", enforce), func(t *testing.T) {
			f := newReadOnlyFixture(t)
			keys := newKeyServer(t)
			calls := &hookCalls{}
			hooks := f.hooksReading(calls)
			hooks.Authorizer = NewAuthorizer(testTable(enforce), testAudience, keys.validator(t), discardLogger(), time.Now)
			readOnly := f.readOnly(hooks)
			whole, err := HandlerWithLogger(testStaticFS(t), NewHub(), f.store, hooks, "", &healthCheckerStub{}, discardLogger(), nil, f.cfgStore)
			if err != nil {
				t.Fatal(err)
			}

			for _, read := range f.reads() {
				r := viaServe(podAddr).request(http.MethodGet, read.target, nil)
				maps.Copy(r.Header, read.header)
				if rec := serveRequest(readOnly, r); rec.Code != read.status {
					t.Errorf("GET %s from a pod with no credential answered %d %s, want %d", read.target, rec.Code, rec.Body.String(), read.status)
				}
			}
			if rec := serveRequest(whole, viaServe(podAddr).request(http.MethodGet, "/api/dates", nil)); enforce && rec.Code != http.StatusUnauthorized {
				t.Fatalf("control: the whole handler with the table enforced answered a pod with no credential %d, want 401", rec.Code)
			}

			basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("ghost-wispr:example-token"))
			callers := map[string]func(method, target string) *http.Request{
				"a forged member login": func(method, target string) *http.Request {
					return viaServe(tailnetAddr).withLogin(memberLogin).request(method, target, nil)
				},
				"a tailnet address": func(method, target string) *http.Request {
					return viaServe(tailnetAddr).request(method, target, nil)
				},
				"Basic auth": func(method, target string) *http.Request {
					r := viaServe(podAddr).request(method, target, nil)
					r.Header.Set("Authorization", basic)
					return r
				},
				"a junk bearer token": func(method, target string) *http.Request {
					return viaServe(podAddr).withToken("junk-token").request(method, target, nil)
				},
			}
			for name, request := range callers {
				for _, r := range readOnlyRulings {
					if r.answer != http.StatusMethodNotAllowed {
						continue
					}
					method, target := patternRequest(r.pattern)
					wantRefusal(t, fmt.Sprintf("%s %s from %s", method, target, name), serveRequest(readOnly, request(method, target)), http.StatusMethodNotAllowed)
				}
			}
			if got := slices.DeleteFunc(calls.list(), func(name string) bool { return name == "ActiveSession" || name == "AdmitRequest" }); len(got) != 0 {
				t.Errorf("the read-only handler called the control hooks %q, want only the reads' ActiveSession", got)
			}
			if rec := serveRequest(whole, callers["a forged member login"](http.MethodPost, "/api/pause")); rec.Code != http.StatusNoContent || !slices.Contains(calls.list(), "Pause") {
				t.Fatalf("control: the whole handler answered POST /api/pause from the forged member %d, and the hooks saw %q; want 204 and Pause", rec.Code, calls.list())
			}
		})
	}
}

// TestTheReadOnlyHandlerRefusesTheCallPoolsSubnet fails unless a read from
// the call pools' subnet, 10.126.0.64/26, which reaches /call alone on the
// main listener, gets the boundary's 403, also as one address of a list.
func TestTheReadOnlyHandlerRefusesTheCallPoolsSubnet(t *testing.T) {
	f := newReadOnlyFixture(t)
	readOnly := f.readOnly(f.hooksReading(&hookCalls{}))
	target := "/api/sessions?date=" + f.date
	wantRefusal(t, "a read from "+callAddr, serveRequest(readOnly, viaServe(callAddr).request(http.MethodGet, target, nil)), http.StatusForbidden)
	listed := caller{remote: loopbackConn, forwardedFor: []string{tailnetAddr + ", " + callAddr}}
	wantRefusal(t, "a read with "+callAddr+" in a list", serveRequest(readOnly, listed.request(http.MethodGet, target, nil)), http.StatusForbidden)
	wantRefusal(t, "a write from "+callAddr, serveRequest(readOnly, viaServe(callAddr).request(http.MethodPost, "/api/pause", nil)), http.StatusForbidden)
	if rec := serveRequest(readOnly, viaServe(podAddr).request(http.MethodGet, target, nil)); rec.Code != http.StatusOK {
		t.Fatalf("control: the read from a pod answered %d %s, want 200", rec.Code, rec.Body.String())
	}
}

// TestNoReadOnlyResponseCarriesAnAgentAnswer fails if any served row's
// answer on the read-only handler holds an agent's stored answer (a voice
// task's written answer, a voice record reply), a voice_tasks key or an
// answer_written key. Its control: the whole handler's agent routes give the
// marker back, so the fixture holds it.
func TestNoReadOnlyResponseCarriesAnAgentAnswer(t *testing.T) {
	f := newReadOnlyFixture(t)
	hooks := f.hooksReading(&hookCalls{})
	whole, readOnly := f.whole(t, hooks), f.readOnly(hooks)
	for _, target := range []string{"/api/sessions/" + f.ids[0] + "/voice-tasks", "/api/sessions/" + f.ids[0] + "/voice-record"} {
		if rec := serveRequest(whole, httptest.NewRequest(http.MethodGet, target, nil)); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), f.marker) {
			t.Fatalf("control: the whole handler's GET %s answered %d without the agent's answer", target, rec.Code)
		}
		rec := serveRequest(readOnly, throughServe(http.MethodGet, target, nil))
		wantRefusal(t, "GET "+target, rec, http.StatusNotFound)
	}
	for _, read := range f.reads() {
		rec := serveRequest(readOnly, throughServe(http.MethodGet, read.target, read.header))
		if rec.Code != read.status {
			t.Errorf("GET %s answered %d, want %d", read.target, rec.Code, read.status)
		}
		body := rec.Body.String()
		for _, forbidden := range []string{f.marker, `"voice_tasks"`, `"answer_written"`} {
			if strings.Contains(body, forbidden) {
				t.Errorf("GET %s on the read-only handler holds %q", read.target, strings.Trim(forbidden, `"`))
			}
		}
	}
}
