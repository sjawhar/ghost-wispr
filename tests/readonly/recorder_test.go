package readonly_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// The read-only listener's contract (dispatch://INFRA-8157): the header on
// each of its answers, served or refused, and the one error of the
// boundary's refusals.
const (
	listenerHeader = "X-Ghost-Wispr-Listener"
	refusalText    = "the read-only endpoint serves recording reads only"
)

// The fake model providers, by their names in the config. The recorder's
// providers sign in with a key from the environment; the fake checks none,
// so the key is no secret.
const (
	geminiProvider = "fakegemini"
	openAIProvider = "fakeopenai"
	providerKeyEnv = "GHOST_WISPR_FAKE_PROVIDER_KEY"
	providerKey    = "fake-provider-key-of-the-process-test"
)

// noSuchMicrophone is every run's mic_device: no runner has a sound card of
// that name, so the run shows the recorder starts and serves with no
// microphone.
const noSuchMicrophone = "ghost-wispr-test-no-such-card"

// The recorder's bounds here: its start, and its stop after SIGTERM, whose
// own steps take 30 s at most (cmd/ghost-wispr's shutdownWait).
const (
	startWait = 90 * time.Second
	stopWait  = 45 * time.Second
)

// maxAnswer bounds what the tests read of one answer: the fixture's largest,
// a session's recording, is a few kilobytes.
const maxAnswer = 4 << 20

// processBinary is the recorder binary GHOST_WISPR_PROCESS_BINARY names. The
// test skips without one, and fails without one when
// GHOST_WISPR_PROCESS_REQUIRED=1, as the Release workflow's readonly-process
// job sets it: there a missing build must not read as a pass.
func processBinary(t *testing.T) string {
	t.Helper()
	path := os.Getenv("GHOST_WISPR_PROCESS_BINARY")
	why := ""
	if path == "" {
		why = "GHOST_WISPR_PROCESS_BINARY is not set"
	} else if info, err := os.Stat(path); err != nil {
		why = fmt.Sprintf("GHOST_WISPR_PROCESS_BINARY names no file (%v)", err)
	} else if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		why = fmt.Sprintf("GHOST_WISPR_PROCESS_BINARY names %s, not an executable file", info.Mode())
	}
	if why == "" {
		abs, err := filepath.Abs(path)
		if err != nil {
			t.Fatalf("resolve GHOST_WISPR_PROCESS_BINARY: %v", err)
		}
		return abs
	}
	if os.Getenv("GHOST_WISPR_PROCESS_REQUIRED") == "1" {
		t.Fatalf("GHOST_WISPR_PROCESS_REQUIRED=1, but %s: these tests need the recorder binary, the pull request's ghost-wispr-linux-arm64", why)
	}
	t.Skipf("%s: these tests run the recorder binary it names (the Release workflow's readonly-process job runs them against the pull request's build)", why)
	return ""
}

// recorderOptions are what a run of the recorder varies.
type recorderOptions struct {
	// enforce gives the config an auth table with enforce: true that names
	// no caller of the boundary probe, only the unit itself and members of
	// another domain. Without it the config has no auth table.
	enforce bool
	// allowUncleanStop admits a stop after SIGTERM that is not exit status
	// 0: the negative controls drive the main listener's writes, which may
	// leave a session to save.
	allowUncleanStop bool
}

// recorder is one run of the recorder binary: its temporary directory, its
// two listeners and the fake provider its model providers call.
type recorder struct {
	opts        recorderOptions
	dir         string
	dbPath      string
	outputPath  string // the recorder's stdout and stderr, what systemd's journal gets on the Pi
	mainURL     string
	readOnlyURL string
	fixture     *fixture
	provider    *fakeProvider
	client      *http.Client

	cmd     *exec.Cmd
	exited  chan struct{}
	exitErr error // set before exited closes
}

// startRecorder seeds a temporary database, writes the recorder's config
// and starts the binary on it, with the main listener (GHOST_WISPR_ADDR) and
// the read-only listener (read_only_addr) each on a free loopback port. It
// returns once both answer GET /api/version, and stops the recorder with
// SIGTERM when the test ends.
func startRecorder(t *testing.T, opts recorderOptions) *recorder {
	t.Helper()
	binary := processBinary(t)
	dir := t.TempDir()
	r := &recorder{
		opts:       opts,
		dir:        dir,
		dbPath:     filepath.Join(dir, "ghost-wispr.db"),
		outputPath: filepath.Join(dir, "recorder-output.log"),
		client: &http.Client{
			Timeout: 30 * time.Second,
			// A redirect is an answer of its own: the boundary must never
			// send a caller on to another route.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	audioDir := filepath.Join(dir, "audio")
	r.fixture = seedFixture(t, r.dbPath, audioDir)
	r.provider = newFakeProvider(t, r.fixture.batchName, r.fixture.batchSession)

	mainAddr, readOnlyAddr := freeLoopbackAddress(t), freeLoopbackAddress(t)
	r.mainURL, r.readOnlyURL = "http://"+mainAddr, "http://"+readOnlyAddr
	configPath := filepath.Join(dir, "ghost-wispr.yaml")
	writeConfig(t, configPath, r.recorderConfig(audioDir, readOnlyAddr))
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o750); err != nil {
		t.Fatal(err)
	}
	// ALSA's null output as the default PCM: the speaker (speaker_enabled,
	// no speaker_device) opens and plays into it on a runner with no sound
	// card, so POST /api/tts/speak reaches its provider.
	if err := os.WriteFile(filepath.Join(home, ".asoundrc"), []byte("pcm.!default {\n\ttype null\n}\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(dir, "tmp")
	if err := os.MkdirAll(tmp, 0o750); err != nil {
		t.Fatal(err)
	}

	output, err := os.Create(r.outputPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = output.Close() }()
	r.cmd = exec.Command(binary)
	r.cmd.Dir = dir
	r.cmd.Env = childEnvironment(home, tmp, mainAddr, configPath)
	r.cmd.Stdout, r.cmd.Stderr = output, output
	if err := r.cmd.Start(); err != nil {
		t.Fatalf("start the recorder: %v", err)
	}
	r.exited = make(chan struct{})
	go func() {
		r.exitErr = r.cmd.Wait()
		close(r.exited)
	}()
	t.Cleanup(func() { r.stop(t) })
	r.waitForListeners(t)
	return r
}

// recorderConfig is the run's ghost-wispr.yaml. Every key is one
// internal/config reads (the report of dispatch://INFRA-8157's task 3 names
// the line of each).
func (r *recorder) recorderConfig(audioDir, readOnlyAddr string) map[string]any {
	providerAuth := map[string]any{"kind": "api_key", "env": providerKeyEnv}
	cfg := map[string]any{
		"db_path":        r.dbPath,
		"audio_dir":      audioDir,
		"read_only_addr": readOnlyAddr,
		// Every line the recorder logs reaches its output and /api/logs.
		"log_level":  "debug",
		"mic_device": noSuchMicrophone,
		// The speaker is the null output (startRecorder's .asoundrc).
		"speaker_enabled":     true,
		"envoy_enabled":       false,
		"gdrive_sync_enabled": false,
		"gc_enabled":          false,
		"voice":               map[string]any{"enabled": false},
		// Every provider is the fake: the Gemini API for summaries and their
		// batch jobs, the OpenAI API for embeddings and speech. A file that
		// names providers gets no default one.
		"providers": map[string]any{
			geminiProvider: map[string]any{"api": "gemini", "url": r.provider.server.URL + "/gemini", "auth": providerAuth},
			openAIProvider: map[string]any{"api": "openai", "url": r.provider.server.URL + "/openai", "auth": providerAuth},
		},
		"summarization": map[string]any{"model": geminiProvider + "/fake-summary-model"},
		"embedding":     map[string]any{"model": openAIProvider + "/fake-embedding"},
		"tts":           map[string]any{"model": openAIProvider + "/fake-tts"},
	}
	if r.opts.enforce {
		cfg["auth"] = map[string]any{
			"enforce":        true,
			"member_domains": []string{"members.example"},
			"rows": []map[string]any{
				{"kind": "pi", "routes": "api"},
				{"kind": "member", "routes": "api"},
			},
		}
	}
	return cfg
}

func writeConfig(t *testing.T, path string, cfg map[string]any) {
	t.Helper()
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o640); err != nil {
		t.Fatal(err)
	}
}

// childEnvironment is the recorder's whole environment. It takes nothing
// else of the test's: a GHOST_WISPR_ setting, GHOST_WISPR_AUTH_TOKEN or
// GOOGLE_APPLICATION_CREDENTIALS there would change what the recorder serves.
func childEnvironment(home, tmp, mainAddr, configPath string) []string {
	env := []string{
		"HOME=" + home,
		"TMPDIR=" + tmp,
		"GHOST_WISPR_ADDR=" + mainAddr,
		"GHOST_WISPR_CONFIG=" + configPath,
		providerKeyEnv + "=" + providerKey,
	}
	for _, name := range []string{"PATH", "LD_LIBRARY_PATH", "LANG"} {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	return env
}

func freeLoopbackAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

// waitForListeners waits until the main listener answers GET /api/version,
// and the read-only listener answers it with its header.
func (r *recorder) waitForListeners(t *testing.T) {
	t.Helper()
	began := time.Now()
	version := &request{method: http.MethodGet, path: "/api/version", shape: "/api/version", who: pi}
	var main, readOnly answer
	for {
		select {
		case <-r.exited:
			t.Fatalf("the recorder exited during its start (%s); the last lines of its output, the fixture's texts withheld:\n%s",
				exitText(r.exitErr), strings.Join(r.redactedTail(t, 30), "\n"))
		default:
		}
		if main.status != http.StatusOK {
			main = r.send(r.mainURL, version)
		}
		if readOnly.status != http.StatusOK || !readOnly.fromReadOnly() {
			readOnly = r.send(r.readOnlyURL, version)
		}
		if main.status == http.StatusOK && readOnly.status == http.StatusOK && readOnly.fromReadOnly() {
			break
		}
		if time.Since(began) > startWait {
			t.Fatalf("within %s of its start, the main listener answered GET /api/version %s and the read-only listener %s (listener header %t); the last lines of its output, the fixture's texts withheld:\n%s",
				startWait, main.statusText(), readOnly.statusText(), readOnly.fromReadOnly(), strings.Join(r.redactedTail(t, 30), "\n"))
		}
		time.Sleep(100 * time.Millisecond)
	}
	var built struct {
		Commit string `json:"commit"`
	}
	_ = json.Unmarshal(main.body, &built)
	t.Logf("recorder started: both listeners answered GET /api/version %.1f s after the start, with no microphone; commit %s; the read-only listener's answer has %s: read-only",
		time.Since(began).Seconds(), built.Commit, listenerHeader)
}

// stop sends the recorder SIGTERM, as systemd stops it, and kills it if it
// has not stopped within stopWait.
func (r *recorder) stop(t *testing.T) {
	t.Helper()
	select {
	case <-r.exited:
		t.Errorf("the recorder had exited before the test stopped it: %s", exitText(r.exitErr))
		return
	default:
	}
	began := time.Now()
	if err := r.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Errorf("send the recorder SIGTERM: %v", err)
	}
	select {
	case <-r.exited:
	case <-time.After(stopWait):
		_ = r.cmd.Process.Kill()
		<-r.exited
		t.Errorf("the recorder did not stop within %s of SIGTERM, and was killed", stopWait)
		return
	}
	data, err := os.ReadFile(r.outputPath)
	if err != nil {
		t.Errorf("read the recorder's output: %v", err)
	}
	t.Logf("recorder stopped %.1f s after SIGTERM: %s; its output held %d lines, %d bytes (scanned, never printed)",
		time.Since(began).Seconds(), exitText(r.exitErr), bytes.Count(data, []byte("\n")), len(data))
	if r.exitErr != nil && !r.opts.allowUncleanStop {
		t.Errorf("the recorder's stop after SIGTERM was not clean: %s", exitText(r.exitErr))
	}
}

func exitText(err error) string {
	if err == nil {
		return "exit status 0"
	}
	return err.Error()
}

// redactedTail is the last n lines of the recorder's output with every text
// of the fixture, each marker and the fake key withheld: a failed start must
// say why, and the output holds the fixture's synthetic recording texts.
func (r *recorder) redactedTail(t *testing.T, n int) []string {
	t.Helper()
	data, err := os.ReadFile(r.outputPath)
	if err != nil {
		return []string{fmt.Sprintf("(the output cannot be read: %v)", err)}
	}
	withheld := append(slices.Clone(r.fixture.texts), r.fixture.answerMarker, providerKey)
	var lines []string
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		for _, text := range withheld {
			line = strings.ReplaceAll(line, text, "[withheld]")
		}
		lines = append(lines, line)
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}

// identity is who a request claims to come from, by the headers Tailscale
// Serve sets (X-Forwarded-For, Tailscale-User-Login) and the credentials the
// main listener reads (Basic auth, a Google ID token as a bearer token).
type identity struct {
	name    string
	headers map[string]string
}

// request is one request of a test; shape is its path as printed, with each
// session id, batch name and marker replaced by a placeholder.
type request struct {
	method  string
	path    string
	shape   string
	who     identity
	headers map[string]string // beyond who's
	body    []byte            // sent as JSON when not nil
}

// answer is a listener's answer to a request, or the transport's error.
type answer struct {
	status int
	header http.Header
	body   []byte
	err    error
}

func (r *recorder) send(base string, req *request) answer {
	var body io.Reader
	if req.body != nil {
		body = bytes.NewReader(req.body)
	}
	hr, err := http.NewRequest(req.method, base+req.path, body)
	if err != nil {
		return answer{err: err}
	}
	if req.body != nil {
		hr.Header.Set("Content-Type", "application/json")
	}
	for key, value := range req.who.headers {
		hr.Header.Set(key, value)
	}
	for key, value := range req.headers {
		hr.Header.Set(key, value)
	}
	resp, err := r.client.Do(hr)
	if err != nil {
		return answer{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	return answer{status: resp.StatusCode, header: resp.Header, body: data, err: err}
}

// fromReadOnly reports whether the answer names the read-only listener.
func (a answer) fromReadOnly() bool {
	return a.err == nil && a.header.Get(listenerHeader) == "read-only"
}

// refusal reports whether the body is the boundary's refusal: one JSON
// object whose only key is error, with the refusal's text.
func (a answer) refusal() bool {
	var body map[string]any
	if a.err != nil || json.Unmarshal(a.body, &body) != nil || len(body) != 1 {
		return false
	}
	return body["error"] == refusalText
}

// statusText is the answer's status, or why there is none. A transport
// error's own text is not printed: it quotes the URL, which can hold a
// marker.
func (a answer) statusText() string {
	var timeout net.Error
	switch {
	case a.err == nil:
		return strconv.Itoa(a.status)
	case errors.As(a.err, &timeout) && timeout.Timeout():
		return "none (timeout)"
	default:
		return "none (transport error)"
	}
}

// logRequest prints one request: the listener, the method, the path's
// shape, who it claimed to be, the status and whether the listener's header
// and the boundary's refusal were there. It never prints a body.
func logRequest(t *testing.T, listener string, req *request, got answer, extra string) {
	t.Helper()
	t.Logf("%s %s %s who=%s status=%s listener-header=%t refusal=%t%s",
		listener, req.method, req.shape, req.who.name, got.statusText(), got.fromReadOnly(), got.refusal(), extra)
}

// providerRequest is a request the fake provider received.
type providerRequest struct {
	method, uri, kind string
	body              []byte
}

// fakeProvider stands in for every model provider: the Gemini API's batch
// jobs and the OpenAI API's embeddings and speech. It records each request's
// method, path with its query, and body, and answers an embedding, the
// finished summary batch job of the fixture, and a tenth of a second of
// silent PCM; anything else gets 404.
type fakeProvider struct {
	server       *httptest.Server
	batchName    string
	batchSession string

	mu       sync.Mutex
	requests []providerRequest
}

// batchAnswer is the summary the fake batch job holds for the fixture's
// session: the poll stores its title and summary in place of the seeded
// ones.
const batchAnswer = `{"title":"Harbour crane plan from the batch job","summary":"The fake provider's batch summary of the harbour crane plan."}`

func newFakeProvider(t *testing.T, batchName, batchSession string) *fakeProvider {
	t.Helper()
	p := &fakeProvider{batchName: batchName, batchSession: batchSession}
	p.server = httptest.NewServer(p)
	t.Cleanup(p.server.Close)
	return p
}

// providerKind names what a request to the fake asks for.
func providerKind(method, path string) string {
	switch {
	case method == http.MethodPost && strings.HasSuffix(path, "/openai/embeddings"):
		return "embedding"
	case method == http.MethodGet && strings.Contains(path, "/gemini/v1beta/batches/"):
		return "batch"
	case method == http.MethodPost && strings.HasSuffix(path, "/openai/audio/speech"):
		return "speech"
	default:
		return "other"
	}
}

func (p *fakeProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, maxAnswer))
	kind := providerKind(r.Method, r.URL.Path)
	p.mu.Lock()
	p.requests = append(p.requests, providerRequest{method: r.Method, uri: r.URL.RequestURI(), kind: kind, body: body})
	p.mu.Unlock()
	switch kind {
	case "embedding":
		p.embedding(w, body)
	case "batch":
		p.batchJob(w, r.URL.Path)
	case "speech":
		w.Header().Set("Content-Type", "audio/pcm")
		_, _ = w.Write(make([]byte, 4800)) // 0.1 s of 24 kHz 16-bit mono silence
	default:
		providerJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": 404, "message": "the test's fake provider serves no such route", "status": "NOT_FOUND"}})
	}
}

// embedding answers an OpenAI embeddings request with one vector for each
// input.
func (p *fakeProvider) embedding(w http.ResponseWriter, body []byte) {
	var req struct {
		Input any    `json:"input"`
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &req)
	inputs := 1
	if list, ok := req.Input.([]any); ok {
		inputs = len(list)
	}
	data := make([]map[string]any, inputs)
	for i := range data {
		data[i] = map[string]any{"object": "embedding", "index": i, "embedding": []float64{0.25, 0.5, 0.75, 1}}
	}
	providerJSON(w, http.StatusOK, map[string]any{
		"object": "list", "data": data, "model": req.Model,
		"usage": map[string]int{"prompt_tokens": 1, "total_tokens": 1},
	})
}

// batchJob answers a Gemini API batches.get of the fixture's job: succeeded,
// with one inlined response for the fixture's session.
func (p *fakeProvider) batchJob(w http.ResponseWriter, path string) {
	if !strings.HasSuffix(path, "/"+p.batchName) {
		providerJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": 404, "message": "no such batch job", "status": "NOT_FOUND"}})
		return
	}
	response := map[string]any{
		"metadata": map[string]string{"session_id": p.batchSession, "preset": "default"},
		"response": map[string]any{
			"candidates": []any{map[string]any{
				"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": batchAnswer}}},
			}},
			"modelVersion": "fake-summary-model",
		},
	}
	providerJSON(w, http.StatusOK, map[string]any{
		"name": p.batchName,
		"metadata": map[string]any{
			"model":  "models/fake-summary-model",
			"state":  "BATCH_STATE_SUCCEEDED",
			"output": map[string]any{"inlinedResponses": map[string]any{"inlinedResponses": []any{response}}},
		},
		"done": true,
	})
}

func providerJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// kinds counts the requests received so far, by kind.
func (p *fakeProvider) kinds() map[string]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	counts := map[string]int{}
	for i := range p.requests {
		counts[p.requests[i].kind]++
	}
	return counts
}

// scan is the reader of the fake provider's request log: every method,
// path, query and body it received.
func (p *fakeProvider) scan(needles []string) readerResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	present := false
	for i := range p.requests {
		req := &p.requests[i]
		if containsAny([]byte(req.uri), needles) || containsAny(req.body, needles) {
			present = true
		}
	}
	return readerResult{name: providerReader, read: fmt.Sprintf("%d requests", len(p.requests)), present: present}
}

// sendRaw writes raw to addr as one HTTP/1.1 request and returns the status
// code of the answer's first line: for a request net/http itself refuses,
// before any handler runs.
func sendRaw(addr, raw string) (int, error) {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return 0, err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return 0, err
	}
	if _, err := io.WriteString(conn, raw); err != nil {
		return 0, err
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0, errors.New("the answer's first line is no status line")
	}
	return strconv.Atoi(fields[1])
}
