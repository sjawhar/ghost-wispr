package main

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/googleauthtest"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// voiceStore is a fresh unit database in the test's directory, closed at its
// end.
func voiceStore(t *testing.T) *storage.SQLiteStore {
	t.Helper()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// fakeURLs are the fakes a unit's providers point at; "" is an address that
// answers nothing.
type fakeURLs struct{ vertex, deepgram string }

// firstAudioUnit writes a unit's ghost-wispr.yaml, its providers pointing at
// nothing, with extra appended; firstAudioUnitAt points them at fakes.
func firstAudioUnit(t *testing.T, extra string) string {
	t.Helper()
	return firstAudioUnitAt(t, fakeURLs{}, extra)
}

// firstAudioUnitAt writes a unit's ghost-wispr.yaml, whose text-to-speech is
// Gemini on Vertex AI's us multi-region with voice Kore, with Vertex AI in
// us and global and Deepgram at the fakes, and extra appended. It sets the
// environment the unit's .env would (unitEnv). It returns the config's path.
func firstAudioUnitAt(t *testing.T, urls fakeURLs, extra string) string {
	t.Helper()
	unitEnv(t)
	return unitConfig(t, urls, extra)
}

// unitEnv sets the environment a test unit's .env would: a Deepgram key,
// Vertex AI credentials that need no network, and a Gemini API key for the
// Concierge's model client; and clears the Dispatch token and the
// Concierge's URLs.
func unitEnv(t *testing.T) {
	t.Helper()
	unitEnvWith(t, t.Setenv)
}

// unitEnvWith is unitEnv, each variable set with setenv.
func unitEnvWith(t *testing.T, setenv func(key, value string)) {
	t.Helper()
	credentials := googleauthtest.X509CredentialFile(t, vertexTestToken)
	setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	setenv("HOME", t.TempDir())
	setenv("CLOUDSDK_CONFIG", t.TempDir())
	setenv("GCE_METADATA_HOST", "127.0.0.1:1")
	setenv("GHOST_WISPR_GOOGLE_CREDENTIALS_FILE", credentials)
	setenv("GHOST_WISPR_DEEPGRAM_API_KEY", strings.Repeat("k", 8))
	setenv(exampleGeminiKeyEnv, strings.Repeat("g", 8))
	setenv("GHOST_WISPR_CONCIERGE_MODEL", "gemini/gemini-test")
	setenv("GHOST_WISPR_DISPATCH_TOKEN", "")
	setenv("GHOST_WISPR_CONCIERGE_DISPATCH_URL", "")
	setenv("GHOST_WISPR_CONCIERGE_ENVOY_URL", "")
}

// sharedEnv returns a setenv for t, a serial top-level test, that sets a
// variable for t and the tests it runs, which may run in parallel, and
// restores it once they have ended. Go refuses t.Parallel below a
// t.Setenv, as a parallel test of another top-level test could read the
// change; but no test runs beside a serial top-level test except its own,
// and those only read what it set.
func sharedEnv(t *testing.T) func(key, value string) {
	t.Helper()
	return func(key, value string) {
		prev, had := os.LookupEnv(key)
		if err := os.Setenv(key, value); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if had {
				_ = os.Setenv(key, prev)
			} else {
				_ = os.Unsetenv(key)
			}
		})
	}
}

// unitConfig writes firstAudioUnitAt's ghost-wispr.yaml, and sets no
// environment: the unit reads unitEnv's. It returns the config's path.
func unitConfig(t *testing.T, urls fakeURLs, extra string) string {
	t.Helper()
	dir := t.TempDir()
	nowhere := "http://127.0.0.1:1"
	vertex, deepgram := cmp.Or(urls.vertex, nowhere), cmp.Or(urls.deepgram, nowhere)
	yaml := fmt.Sprintf(`db_path: %s
providers:
  vertex: {api: vertex, project: example-project, location: global, url: %q, auth: {kind: google}}
  vertex-us: {api: vertex, project: example-project, location: us, url: %q, auth: {kind: google}}
  deepgram: {api: deepgram, url: %q, auth: {kind: api_key, env: GHOST_WISPR_DEEPGRAM_API_KEY}}
  gemini: {api: gemini, auth: {kind: api_key, env: %s}}
tts:
  model: vertex-us/gemini-3.8-flash-tts
  voice: Kore
%s`, filepath.Join(dir, "ghost-wispr.db"), vertex, vertex, deepgram, exampleGeminiKeyEnv, extra)
	path := filepath.Join(dir, "ghost-wispr.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

type cliRun struct {
	stdout, stderr string
	code           int
}

// cliOutput is a command's stdout or stderr. A command can log from
// goroutines that outlive its return, as a process's would write until it
// exits, so a write and the test's read may overlap.
type cliOutput struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (o *cliOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Write(p)
}

func (o *cliOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

// dirState is each file in dir but SQLite's shared-memory index, which a
// reader writes: its size, modification time and SHA-256.
func dirState(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	state := map[string]string{}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), "-shm") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		var sum [sha256.Size]byte
		if !entry.IsDir() {
			data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			sum = sha256.Sum256(data)
		}
		state[entry.Name()] = fmt.Sprintf("%d bytes, modified %s, sha256 %x", info.Size(), info.ModTime().Format(time.RFC3339Nano), sum)
	}
	return state
}
