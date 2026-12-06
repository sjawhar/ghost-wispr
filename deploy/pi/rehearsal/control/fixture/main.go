// Command fixture serves the dependency fixtures of the Pi update rehearsal (deploy/pi/rehearse.sh,
// check c-update-boundary of dispatch://INFRA-8157). It uses the standard library alone. It
// replaces no program of the deployment: the recorder, update.sh, provision.sh, systemd,
// tailscaled and the tailscale CLI run as they are. It stands in only for what the rehearsal's
// runner cannot reach or must not reach:
//
//	fixture backend -mode MODE -commit COMMIT -state FILE
//	    a deliberately wrong backend on 127.0.0.1:8090, the read-only listener's port, held while
//	    the recorder's own read-only listener could not bind it. MODE is one of:
//	      bad-commit     /api/version answers another commit, with the read-only header; a write
//	                     gets the boundary's exact refusal
//	      no-header      /api/version answers COMMIT without the read-only header; a write gets
//	                     the refusal's status and body without the header
//	      wrong-refusal  /api/version answers COMMIT with the header; a write gets 405 with the
//	                     header and another body than the boundary's
//	      writable       every request goes to the recorder's writable main listener
//	                     (-upstream), and each answer gets the read-only header: only the write
//	                     probe's answer, the writable API's own, tells it apart
//
//	fixture google -tls-cert FILE -tls-key FILE -client-email EMAIL -key-id ID -public-key FILE
//	    -token-url URL -project PROJECT -secret NAME=FILE... -certificate-secret NAME
//	    -certificate-file FILE -state FILE
//	    Google's two endpoints that the release's own pi-secrets reads with the Google SDK: an
//	    OAuth token endpoint (the service-account credential's token_uri) on -oauth-listen, which
//	    checks the SDK's JWT-bearer assertion (its RS256 signature by the credential's key, iss,
//	    scope and aud) and issues a synthetic access token; and Secret Manager's versions:access
//	    call on -secret-manager-listen over TLS, which the binary reaches at its fixed
//	    https://secretmanager.googleapis.com/v1 through a hosts entry and verifies by the system
//	    roots. It answers only a token it issued, and gives each secret's value with its base64
//	    and CRC32C (Castagnoli), as Secret Manager does. The certificate secret is the installed
//	    device certificate itself, read at each request, so pi-secrets keeps it as "not newer".
//
// Each fixture counts what it answered, by kind, in the JSON object of -state, rewritten after each
// request. It never logs or counts a token, an assertion, a key, a secret value or a request body:
// only fixed names of what a request was and how it was answered.
package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The read-only listener's contract (dispatch://INFRA-8157) and the update's write probe
// (deploy/pi/update.sh, read_only_backend).
const (
	listenerHeader = "X-Ghost-Wispr-Listener"
	refusalBody    = `{"error":"the read-only endpoint serves recording reads only"}`
	writeProbePath = "/api/sessions/ghost-wispr-update-write-probe"
	// fixtureHeader names the fixture on each of its answers, so the rehearsal can tell that it,
	// not the recorder, holds the port.
	fixtureHeader = "X-Ghost-Wispr-Rehearsal-Fixture"
	// jwtBearer is the grant type of the SDK's service-account token request.
	jwtBearer = "urn:ietf:params:oauth:grant-type:jwt-bearer"
	// cloudPlatformScope is the scope pi-secrets asks for (internal/googleauth).
	cloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"
	// tokenLifetime is how long an issued token is accepted.
	tokenLifetime = time.Hour
)

var commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

func main() {
	log.SetPrefix("rehearsal fixture: ")
	log.SetFlags(0)
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "backend":
		err = runBackend(os.Args[2:])
	case "google":
		err = runGoogle(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		log.Printf("%v", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: fixture backend|google FLAGS (see the package comment)")
	os.Exit(2)
}

// counts is a fixture's record of what it answered, by kind.
type counts struct {
	mu     sync.Mutex
	path   string
	counts map[string]int
}

func newCounts(path string) (*counts, error) {
	c := &counts{path: path, counts: map[string]int{}}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c, c.writeLocked()
}

func (c *counts) add(kind string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.counts[kind]++
	if err := c.writeLocked(); err != nil {
		log.Printf("could not write the state file: %v", err)
	}
}

// writeLocked writes the counts beside the state file and renames them over it, so a reader
// never reads half of them. encoding/json sorts a map's keys.
func (c *counts) writeLocked() error {
	data, err := json.Marshal(c.counts)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(c.path), "."+filepath.Base(c.path)+".*")
	if err != nil {
		return err
	}
	_, writeErr := tmp.Write(append(data, '\n'))
	chmodErr := tmp.Chmod(0o644)
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, chmodErr, closeErr); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), c.path)
}

// fixedErrorLog is the servers' ErrorLog: net/http's own messages can quote what a client sent,
// so each becomes one fixed line.
func fixedErrorLog(name string) *log.Logger {
	return log.New(fixedWriter{line: "rehearsal fixture: " + name + ": net/http reported an error\n"}, "", 0)
}

type fixedWriter struct{ line string }

func (w fixedWriter) Write(p []byte) (int, error) {
	_, _ = io.WriteString(os.Stderr, w.line)
	return len(p), nil
}

// serveUntilStopped serves each server on its listener until SIGTERM or SIGINT, or until one
// fails.
func serveUntilStopped(servers []*http.Server, serve []func() error) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	failed := make(chan error, len(serve))
	for _, run := range serve {
		go func() { failed <- run() }()
	}
	var err error
	select {
	case <-ctx.Done():
		log.Printf("stopped")
	case err = <-failed:
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, server := range servers {
		_ = server.Shutdown(shutdown)
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// --- The backend fixture.

func runBackend(args []string) error {
	flags := flag.NewFlagSet("backend", flag.ContinueOnError)
	listen := flags.String("listen", "127.0.0.1:8090", "the address to hold: the release's read-only listener's")
	mode := flags.String("mode", "", "bad-commit, no-header, wrong-refusal or writable")
	commit := flags.String("commit", "", "the release's commit")
	upstream := flags.String("upstream", "http://127.0.0.1:8080", "the recorder's writable main listener, for -mode writable")
	statePath := flags.String("state", "", "the JSON file of the answer counts")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return errors.New("usage: fixture backend -mode MODE -commit COMMIT -state FILE [-listen ADDR] [-upstream URL]")
	}
	if !commitPattern.MatchString(*commit) || *statePath == "" {
		return errors.New("-commit must be 40 lowercase hex digits, and -state must name a file")
	}
	state, err := newCounts(*statePath)
	if err != nil {
		return fmt.Errorf("state file: %w", err)
	}
	var handler http.Handler
	switch *mode {
	case "bad-commit", "no-header", "wrong-refusal":
		handler = scriptedBackend(*mode, *commit, state)
	case "writable":
		target, err := url.Parse(*upstream)
		if err != nil || target.Scheme != "http" || target.Host == "" {
			return fmt.Errorf("-upstream %q is no http URL", *upstream)
		}
		handler = writableBackend(target, state)
	default:
		return fmt.Errorf("-mode %q is not bad-commit, no-header, wrong-refusal or writable", *mode)
	}
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", *listen, err)
	}
	server := &http.Server{Handler: withReadiness(*mode, handler), ReadHeaderTimeout: 10 * time.Second, ErrorLog: fixedErrorLog("backend")}
	log.Printf("backend fixture, mode %s, on %s", *mode, listener.Addr())
	return serveUntilStopped([]*http.Server{server}, []func() error{func() error { return server.Serve(listener) }})
}

// readyPath answers 204 with the fixture's header in every mode, without the upstream: the
// rehearsal starts the fixture while the recorder, the writable mode's upstream, is stopped.
const readyPath = "/rehearsal-fixture/ready"

func withReadiness(mode string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == readyPath {
			w.Header().Set(fixtureHeader, "backend "+mode)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requestKind names what an update's backend check asked for.
func requestKind(r *http.Request) string {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/version":
		return "version"
	case r.Method == http.MethodPatch && r.URL.Path == writeProbePath:
		return "write_probe"
	default:
		return "other"
	}
}

// otherCommit is a commit that is not the release's, for -mode bad-commit.
func otherCommit(commit string) string {
	sum := sha1.Sum([]byte("ghost-wispr rehearsal: a commit other than " + commit))
	return hex.EncodeToString(sum[:])
}

func scriptedBackend(mode, commit string, state *counts) http.Handler {
	version := commit
	if mode == "bad-commit" {
		version = otherCommit(commit)
	}
	withHeader := mode != "no-header"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := requestKind(r)
		state.add(mode + ":" + kind)
		w.Header().Set(fixtureHeader, "backend "+mode)
		if withHeader {
			w.Header().Set(listenerHeader, "read-only")
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/version":
			writeJSON(w, http.StatusOK, fmt.Sprintf(`{"commit":%q,"version":"rehearsal-fixture"}`, version))
		case r.Method != http.MethodGet && r.Method != http.MethodHead:
			w.Header().Set("Allow", "GET, HEAD")
			if mode == "wrong-refusal" {
				writeJSON(w, http.StatusMethodNotAllowed, `{"error":"method not allowed"}`)
				return
			}
			writeJSON(w, http.StatusMethodNotAllowed, refusalBody)
		default:
			writeJSON(w, http.StatusNotFound, `{"error":"not found"}`)
		}
	})
}

// writableBackend forwards every request to the writable main listener. Rewrite adds no
// X-Forwarded-For, so the main listener sees a plain local caller. Only an upstream response
// increments a kind's exact-status counter; a proxy error cannot count as the API's 404.
func writableBackend(target *url.URL, state *counts) http.Handler {
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) },
		ModifyResponse: func(response *http.Response) error {
			response.Header.Set(listenerHeader, "read-only")
			response.Header.Set(fixtureHeader, "backend writable")
			state.add("writable:" + requestKind(response.Request) + ":upstream_" + strconv.Itoa(response.StatusCode))
			return nil
		},
		ErrorLog: fixedErrorLog("backend writable proxy"),
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		state.add("writable:" + requestKind(r))
		proxy.ServeHTTP(w, r)
	})
}

// --- The Google fixture.

type secretFlags map[string]string

func (s secretFlags) String() string { return strconv.Itoa(len(s)) }

func (s secretFlags) Set(value string) error {
	name, file, ok := strings.Cut(value, "=")
	if !ok || name == "" || file == "" {
		return errors.New("want NAME=FILE")
	}
	s[name] = file
	return nil
}

type google struct {
	clientEmail       string
	keyID             string
	publicKey         *rsa.PublicKey
	tokenURL          string
	project           string
	secrets           secretFlags
	certificateSecret string
	certificateFile   string
	state             *counts

	mu     sync.Mutex
	tokens map[string]time.Time
}

func runGoogle(args []string) error {
	flags := flag.NewFlagSet("google", flag.ContinueOnError)
	oauthListen := flags.String("oauth-listen", "127.0.0.1:18091", "the OAuth token endpoint's address")
	secretListen := flags.String("secret-manager-listen", "127.0.0.1:443", "Secret Manager's address, which a hosts entry names")
	tlsCert := flags.String("tls-cert", "", "the PEM certificate of secretmanager.googleapis.com, by the rehearsal's test CA")
	tlsKey := flags.String("tls-key", "", "its PEM key")
	g := &google{secrets: secretFlags{}, tokens: map[string]time.Time{}}
	flags.StringVar(&g.clientEmail, "client-email", "", "the service-account credential's client_email")
	flags.StringVar(&g.keyID, "key-id", "", "its private_key_id")
	publicKeyFile := flags.String("public-key", "", "the PEM public key of its private_key")
	flags.StringVar(&g.tokenURL, "token-url", "", "its token_uri, the audience of the SDK's assertion")
	flags.StringVar(&g.project, "project", "", "the Google project that pi.env names")
	flags.Var(g.secrets, "secret", "NAME=FILE: a secret and the file of its value (repeat)")
	flags.StringVar(&g.certificateSecret, "certificate-secret", "", "the certificate secret's name")
	flags.StringVar(&g.certificateFile, "certificate-file", "", "the installed device certificate, the certificate secret's value")
	statePath := flags.String("state", "", "the JSON file of the answer counts")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return errors.New("usage: fixture google FLAGS (see the package comment)")
	}
	if *tlsCert == "" || *tlsKey == "" || g.clientEmail == "" || g.keyID == "" || *publicKeyFile == "" ||
		g.tokenURL == "" || g.project == "" || len(g.secrets) == 0 || g.certificateSecret == "" ||
		g.certificateFile == "" || *statePath == "" {
		return errors.New("every flag of fixture google is required")
	}
	key, err := readPublicKey(*publicKeyFile)
	if err != nil {
		return fmt.Errorf("-public-key: %w", err)
	}
	g.publicKey = key
	pair, err := tls.LoadX509KeyPair(*tlsCert, *tlsKey)
	if err != nil {
		return fmt.Errorf("-tls-cert and -tls-key: %w", err)
	}
	if g.state, err = newCounts(*statePath); err != nil {
		return fmt.Errorf("state file: %w", err)
	}

	oauthMux := http.NewServeMux()
	oauthMux.HandleFunc("POST /token", g.token)
	oauthMux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	oauthListener, err := net.Listen("tcp", *oauthListen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", *oauthListen, err)
	}
	secretListener, err := net.Listen("tcp", *secretListen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", *secretListen, err)
	}
	oauthServer := &http.Server{Handler: oauthMux, ReadHeaderTimeout: 10 * time.Second, ErrorLog: fixedErrorLog("oauth")}
	secretServer := &http.Server{
		Handler:           http.HandlerFunc(g.access),
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          fixedErrorLog("secret manager"),
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12},
	}
	log.Printf("OAuth token endpoint on %s, Secret Manager on %s (TLS)", oauthListener.Addr(), secretListener.Addr())
	return serveUntilStopped([]*http.Server{oauthServer, secretServer}, []func() error{
		func() error { return oauthServer.Serve(oauthListener) },
		func() error { return secretServer.ServeTLS(secretListener, "", "") },
	})
}

func readPublicKey(path string) (*rsa.PublicKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("no PEM block")
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("not an RSA public key")
	}
	return key, nil
}

// token answers the SDK's service-account token request (cloud.google.com/go/auth's 2LO flow):
// a form with the JWT-bearer grant and an RS256 assertion that the credential's key signed, with
// its key ID, issued by its client_email, for the cloud-platform scope and the token URL as its
// audience, and not expired.
func (g *google) token(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		g.refuse(w, "form")
		return
	}
	if r.PostForm.Get("grant_type") != jwtBearer {
		g.refuse(w, "grant_type")
		return
	}
	if reason := g.assertionProblem(r.PostForm.Get("assertion")); reason != "" {
		g.refuse(w, reason)
		return
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		g.refuse(w, "random")
		return
	}
	token := "rehearsal-access-" + hex.EncodeToString(raw)
	g.mu.Lock()
	g.tokens[token] = time.Now().Add(tokenLifetime)
	g.mu.Unlock()
	g.state.add("oauth:token_issued")
	body, _ := json.Marshal(map[string]any{"access_token": token, "token_type": "Bearer", "expires_in": int(tokenLifetime.Seconds())})
	writeJSON(w, http.StatusOK, string(body))
}

func (g *google) refuse(w http.ResponseWriter, reason string) {
	g.state.add("oauth:refused_" + reason)
	writeJSON(w, http.StatusBadRequest, `{"error":"invalid_grant"}`)
}

// assertionProblem names what is wrong with the assertion, or returns "" for a valid one.
func (g *google) assertionProblem(assertion string) string {
	parts := strings.Split(assertion, ".")
	if len(parts) != 3 {
		return "assertion_shape"
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if !decodeSegment(parts[0], &header) {
		return "assertion_header"
	}
	if header.Alg != "RS256" || header.Kid != g.keyID {
		return "assertion_alg_or_kid"
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "assertion_signature"
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(g.publicKey, crypto.SHA256, digest[:], signature) != nil {
		return "assertion_signature"
	}
	var claims struct {
		Iss   string `json:"iss"`
		Scope string `json:"scope"`
		Aud   string `json:"aud"`
		Exp   int64  `json:"exp"`
		Iat   int64  `json:"iat"`
	}
	if !decodeSegment(parts[1], &claims) {
		return "assertion_claims"
	}
	if subtle.ConstantTimeCompare([]byte(claims.Iss), []byte(g.clientEmail)) != 1 {
		return "assertion_iss"
	}
	if claims.Aud != g.tokenURL {
		return "assertion_aud"
	}
	scoped := false
	for _, scope := range strings.Fields(claims.Scope) {
		scoped = scoped || scope == cloudPlatformScope
	}
	if !scoped {
		return "assertion_scope"
	}
	now := time.Now().Unix()
	if claims.Exp <= now || claims.Iat > now+300 || claims.Exp-claims.Iat > 3700 {
		return "assertion_time"
	}
	return ""
}

func decodeSegment(segment string, into any) bool {
	data, err := base64.RawURLEncoding.DecodeString(segment)
	return err == nil && json.Unmarshal(data, into) == nil
}

func (g *google) tokenValid(authorization string) bool {
	token, ok := strings.CutPrefix(authorization, "Bearer ")
	if !ok {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	expiry, issued := g.tokens[token]
	return issued && time.Now().Before(expiry)
}

// access answers GET /v1/projects/PROJECT/secrets/SECRET/versions/VERSION:access, Secret
// Manager's access call, as pi-secrets reads it (cmd/ghost-wispr/pi_secrets.go): with a token
// this fixture issued, for the project pi.env names and a known secret, version latest or 1.
func (g *google) access(w http.ResponseWriter, r *http.Request) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/v1/projects/")
	if !ok || r.Method != http.MethodGet {
		g.state.add("secret_manager:not_found_path")
		writeJSON(w, http.StatusNotFound, `{"error":{"code":404,"status":"NOT_FOUND"}}`)
		return
	}
	if !g.tokenValid(r.Header.Get("Authorization")) {
		g.state.add("secret_manager:unauthenticated")
		writeJSON(w, http.StatusUnauthorized, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`)
		return
	}
	project, rest, _ := strings.Cut(rest, "/secrets/")
	secret, rest, _ := strings.Cut(rest, "/versions/")
	version, accessCall := strings.CutSuffix(rest, ":access")
	if project != g.project {
		g.state.add("secret_manager:permission_denied")
		writeJSON(w, http.StatusForbidden, `{"error":{"code":403,"status":"PERMISSION_DENIED"}}`)
		return
	}
	var data []byte
	var err error
	switch file, known := g.secrets[secret]; {
	case !accessCall:
		err = errNotFound
	case known:
		data, err = os.ReadFile(file)
	case secret == g.certificateSecret:
		data, err = os.ReadFile(g.certificateFile)
	default:
		err = errNotFound
	}
	if err == nil && version != "latest" && version != "1" {
		err = errNotFound
	}
	if errors.Is(err, errNotFound) {
		g.state.add("secret_manager:not_found")
		writeJSON(w, http.StatusNotFound, `{"error":{"code":404,"status":"NOT_FOUND"}}`)
		return
	}
	if err != nil {
		g.state.add("secret_manager:value_unreadable")
		writeJSON(w, http.StatusInternalServerError, `{"error":{"code":500,"status":"INTERNAL"}}`)
		return
	}
	g.state.add("secret_manager:access_ok:" + secret)
	body, _ := json.Marshal(map[string]any{
		"name": "projects/" + project + "/secrets/" + secret + "/versions/1",
		"payload": map[string]string{
			"data":       base64.StdEncoding.EncodeToString(data),
			"dataCrc32c": strconv.FormatUint(uint64(crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli))), 10),
		},
	})
	writeJSON(w, http.StatusOK, string(body))
}

var errNotFound = errors.New("not found")
