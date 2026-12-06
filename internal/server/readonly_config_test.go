package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/config"
)

// TestTheReadOnlyAddressIsNoPageSetting fails if a settings save (PATCH
// /api/config) or the local settings file, ghost-wispr.local.yaml, can set or
// change read_only_addr, or GET /api/config echoes it: the read-only
// listener's address is the release config's alone, so nothing a client of
// the API sends opens it elsewhere, and Serve's 8443 line names the port the
// release set. A local settings file that sets it gets a warning, and its
// other settings still apply. Its controls: the save's other field alone is
// taken, and the local file's other setting applies.
func TestTheReadOnlyAddressIsNoPageSetting(t *testing.T) {
	const release, releaseAddr = "read_only_addr: 127.0.0.1:8090\nsilence_timeout: 30s\n", "127.0.0.1:8090"
	newStore := func(t *testing.T, local string) (*config.Store, []string, string) {
		t.Helper()
		newTestConfigStore(t) // clears the environment
		path := filepath.Join(t.TempDir(), "ghost-wispr.yaml")
		if err := os.WriteFile(path, []byte(release), 0o644); err != nil {
			t.Fatal(err)
		}
		if local != "" {
			if err := os.WriteFile(config.LocalSettingsPath(path), []byte(local), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		cfgStore, warnings, err := config.NewStore(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfgStore, warnings, path
	}
	getConfig := func(t *testing.T, h http.Handler) string {
		t.Helper()
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/config", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET /api/config = %d %s", rr.Code, rr.Body.String())
		}
		return rr.Body.String()
	}

	t.Run("a settings save", func(t *testing.T) {
		cfgStore, _, path := newStore(t, "")
		h := newConfigHandler(t, cfgStore, &ControlHooks{})
		for _, body := range []string{
			`{"silence_timeout":"19s","read_only_addr":"0.0.0.0:8090"}`,
			`{"silence_timeout":"19s","read_only_addr":""}`,
		} {
			if rr := patchConfig(h, body); rr.Code != http.StatusBadRequest {
				t.Errorf("PATCH %s = %d %s, want 400", body, rr.Code, rr.Body.String())
			}
			if got := cfgStore.Get(); got.ReadOnlyAddr != releaseAddr || got.SilenceTimeout != "30s" {
				t.Errorf("a refused PATCH %s saved: read_only_addr %q, silence_timeout %q", body, got.ReadOnlyAddr, got.SilenceTimeout)
			}
		}
		if rr := patchConfig(h, `{"silence_timeout":"19s"}`); rr.Code != http.StatusOK || cfgStore.Get().SilenceTimeout != "19s" {
			t.Fatalf("control: PATCH of silence_timeout alone = %d %s, want 200 and 19s", rr.Code, rr.Body.String())
		}
		if got := cfgStore.Get().ReadOnlyAddr; got != releaseAddr {
			t.Errorf("after a save, read_only_addr = %q, want the release's %q", got, releaseAddr)
		}
		saved, err := os.ReadFile(config.LocalSettingsPath(path))
		if err != nil {
			t.Fatalf("control: the save wrote no local settings file: %v", err)
		}
		if strings.Contains(string(saved), "read_only_addr") {
			t.Errorf("a save wrote read_only_addr into the local settings file:\n%s", saved)
		}
		if body := getConfig(t, h); strings.Contains(body, "read_only_addr") || strings.Contains(body, releaseAddr) {
			t.Errorf("GET /api/config echoes the read-only address: %s", body)
		}
	})

	t.Run("the local settings file", func(t *testing.T) {
		cfgStore, warnings, _ := newStore(t, "read_only_addr: 127.0.0.1:9999\nsilence_timeout: 45s\n")
		got := cfgStore.Get()
		if got.SilenceTimeout != "45s" {
			t.Fatalf("control: the local settings file's silence_timeout did not apply: %q", got.SilenceTimeout)
		}
		if got.ReadOnlyAddr != releaseAddr {
			t.Errorf("the local settings file set read_only_addr to %q, want the release's %q", got.ReadOnlyAddr, releaseAddr)
		}
		if !slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, "read_only_addr") }) {
			t.Errorf("a local settings file that sets read_only_addr gave no warning that names it: %q", warnings)
		}
		body := getConfig(t, newConfigHandler(t, cfgStore, &ControlHooks{}))
		var resp struct {
			LocalSettings json.RawMessage `json:"local_settings"`
		}
		if err := json.Unmarshal([]byte(body), &resp); err != nil {
			t.Fatal(err)
		}
		if string(resp.LocalSettings) != `{"silence_timeout":"45s"}` {
			t.Errorf(`local_settings = %s, want {"silence_timeout":"45s"}: the read-only address is no setting the file applied`, resp.LocalSettings)
		}
		if strings.Contains(body, "read_only_addr") || strings.Contains(body, releaseAddr) || strings.Contains(body, "127.0.0.1:9999") {
			t.Errorf("GET /api/config echoes a read-only address: %s", body)
		}
	})
}
