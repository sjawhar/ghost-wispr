package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/config"
)

// TestTheStatusServesTheReadOnlyEndpointRecord fails unless GET /api/status
// serves the nightly update's record of its read of the read-only endpoint,
// read-only-endpoint.json in the config file's directory, as
// read_only_endpoint: absent with no file, the record's known keys alone in
// each state (endpoint null when the update could not read the tailnet name),
// {"state": "unreadable"} alone for a file of another shape, and read again at
// each request. The OpenAPI schema names exactly the keys served.
func TestTheStatusServesTheReadOnlyEndpointRecord(t *testing.T) {
	const (
		release = "0123456789abcdef0123456789abcdef01234567"
		other   = "89abcdef0123456789abcdef0123456789abcdef"
	)
	live := `{"endpoint":"https://ghost-wispr.example.ts.net:8443","release":"` + release + `","commit":"` + release + `","checked_at":"2026-12-06T04:15:02Z","state":"live","sessions_counted":7,"write_refused":true}`
	unreadable := `{"state":"unreadable"}`
	for name, tc := range map[string]struct {
		file string // "" for none
		want string // "" for no read_only_endpoint
	}{
		"no file": {},
		"live":    {file: live, want: live},
		"occupied": {
			file: `{"endpoint":"https://ghost-wispr.example.ts.net:8443","release":"` + release + `","commit":null,"checked_at":"2026-12-06T04:15:02Z","state":"occupied","sessions_counted":null,"write_refused":null}`,
			want: `{"endpoint":"https://ghost-wispr.example.ts.net:8443","release":"` + release + `","commit":null,"checked_at":"2026-12-06T04:15:02Z","state":"occupied","sessions_counted":null,"write_refused":null}`,
		},
		"serve-unreadable, with no tailnet name": {
			file: `{"endpoint":null,"release":"` + release + `","commit":null,"checked_at":"2026-12-06T04:15:02Z","state":"serve-unreadable","sessions_counted":null,"write_refused":null}`,
			want: `{"endpoint":null,"release":"` + release + `","commit":null,"checked_at":"2026-12-06T04:15:02Z","state":"serve-unreadable","sessions_counted":null,"write_refused":null}`,
		},
		"backend-down": {
			file: `{"endpoint":"https://ghost-wispr.example.ts.net:8443","release":"` + release + `","commit":null,"checked_at":"2026-12-06T04:15:02Z","state":"backend-down","sessions_counted":null,"write_refused":false}`,
			want: `{"endpoint":"https://ghost-wispr.example.ts.net:8443","release":"` + release + `","commit":null,"checked_at":"2026-12-06T04:15:02Z","state":"backend-down","sessions_counted":null,"write_refused":false}`,
		},
		"failed": {
			file: `{"endpoint":"https://ghost-wispr.example.ts.net:8443","release":"` + release + `","commit":"` + other + `","checked_at":"2026-12-06T04:15:02+00:00","state":"failed","sessions_counted":0,"write_refused":false}`,
			want: `{"endpoint":"https://ghost-wispr.example.ts.net:8443","release":"` + release + `","commit":"` + other + `","checked_at":"2026-12-06T04:15:02+00:00","state":"failed","sessions_counted":0,"write_refused":false}`,
		},
		"provisioning, which made no read": {
			file: `{"endpoint":"https://ghost-wispr.example.ts.net:8443","release":"` + release + `","commit":null,"checked_at":"2026-12-06T04:15:02Z","state":"provisioning","sessions_counted":null,"write_refused":null}`,
			want: `{"endpoint":"https://ghost-wispr.example.ts.net:8443","release":"` + release + `","commit":null,"checked_at":"2026-12-06T04:15:02Z","state":"provisioning","sessions_counted":null,"write_refused":null}`,
		},
		"provisioning, with no tailnet name": {
			file: `{"endpoint":null,"release":"` + release + `","commit":null,"checked_at":"2026-12-06T04:15:02Z","state":"provisioning","sessions_counted":null,"write_refused":null}`,
			want: `{"endpoint":null,"release":"` + release + `","commit":null,"checked_at":"2026-12-06T04:15:02Z","state":"provisioning","sessions_counted":null,"write_refused":null}`,
		},
		"extra keys": {
			file: strings.TrimSuffix(live, "}") + `,"error":"curl: (60) the read's own text","handler":"http://127.0.0.1:9999"}`,
			want: live,
		},
		"not JSON":                   {file: "live\n", want: unreadable},
		"empty":                      {file: " ", want: unreadable},
		"null":                       {file: "null", want: unreadable},
		"an array":                   {file: "[" + live + "]", want: unreadable},
		"a key missing":              {file: strings.Replace(live, `,"write_refused":true`, "", 1), want: unreadable},
		"a key in another case":      {file: strings.Replace(live, `"state"`, `"State"`, 1), want: unreadable},
		"an unknown state":           {file: strings.Replace(live, `"live"`, `"unreadable"`, 1), want: unreadable},
		"a count as text":            {file: strings.Replace(live, `:7,`, `:"7",`, 1), want: unreadable},
		"a negative count":           {file: strings.Replace(live, `:7,`, `:-1,`, 1), want: unreadable},
		"a fractional count":         {file: strings.Replace(live, `:7,`, `:7.5,`, 1), want: unreadable},
		"write_refused as text":      {file: strings.Replace(live, `:true}`, `:"true"}`, 1), want: unreadable},
		"a short release":            {file: strings.Replace(live, `"release":"`+release, `"release":"0123456`, 1), want: unreadable},
		"a null release":             {file: strings.Replace(live, `"release":"`+release+`"`, `"release":null`, 1), want: unreadable},
		"a commit that is no commit": {file: strings.Replace(live, `"commit":"`+release, `"commit":"HEAD`, 1), want: unreadable},
		"a time that is no time":     {file: strings.Replace(live, "2026-12-06T04:15:02Z", "this morning", 1), want: unreadable},
		"an http endpoint":           {file: strings.Replace(live, "https://", "http://", 1), want: unreadable},
		"a number for the endpoint":  {file: strings.Replace(live, `"https://ghost-wispr.example.ts.net:8443"`, "8443", 1), want: unreadable},
	} {
		t.Run(name, func(t *testing.T) {
			cfgStore, path := newReadOnlyRecordStore(t)
			if tc.file != "" {
				if err := os.WriteFile(filepath.Join(filepath.Dir(path), "read-only-endpoint.json"), []byte(tc.file), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			got, ok := statusReadOnlyEndpoint(t, newVoiceConfigHandler(t, cfgStore))
			switch {
			case tc.want == "" && ok:
				t.Errorf("read_only_endpoint = %s, want none", got)
			case tc.want != "" && !ok:
				t.Errorf("GET /api/status has no read_only_endpoint, want %s", tc.want)
			case tc.want != "" && canonicalJSON(t, got) != canonicalJSON(t, json.RawMessage(tc.want)):
				t.Errorf("read_only_endpoint = %s, want %s", got, tc.want)
			}
		})
	}

	t.Run("a file the recorder cannot read", func(t *testing.T) {
		cfgStore, path := newReadOnlyRecordStore(t)
		if err := os.Mkdir(filepath.Join(filepath.Dir(path), "read-only-endpoint.json"), 0o755); err != nil {
			t.Fatal(err)
		}
		if got, _ := statusReadOnlyEndpoint(t, newVoiceConfigHandler(t, cfgStore)); string(got) != unreadable {
			t.Errorf("read_only_endpoint = %s, want %s", got, unreadable)
		}
	})

	t.Run("read at each request", func(t *testing.T) {
		cfgStore, path := newReadOnlyRecordStore(t)
		h := newVoiceConfigHandler(t, cfgStore)
		if got, ok := statusReadOnlyEndpoint(t, h); ok {
			t.Fatalf("control: read_only_endpoint = %s before the update wrote one", got)
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(path), "read-only-endpoint.json"), []byte(live), 0o644); err != nil {
			t.Fatal(err)
		}
		if got, _ := statusReadOnlyEndpoint(t, h); canonicalJSON(t, got) != canonicalJSON(t, json.RawMessage(live)) {
			t.Errorf("after the update wrote its record, read_only_endpoint = %s, want %s", got, live)
		}
	})

	t.Run("no config file", func(t *testing.T) {
		if got, ok := statusReadOnlyEndpoint(t, newVoiceConfigHandler(t, newTestConfigStore(t))); ok {
			t.Errorf("a store that loaded no config file served read_only_endpoint %s", got)
		}
	})

	t.Run("the OpenAPI schema", func(t *testing.T) {
		var served map[string]any
		if err := json.Unmarshal([]byte(live), &served); err != nil {
			t.Fatal(err)
		}
		schema, _ := dig(t, decodedSpec(t), "paths", "/api/status", "get", "responses", "200", "content", "application/json", "schema", "properties", "read_only_endpoint").(map[string]any)
		if schema == nil {
			t.Fatal("GET /api/status's 200 answer has no schema for read_only_endpoint")
		}
		compareFields(t, "read_only_endpoint", served, schema)
	})
}

// newReadOnlyRecordStore is a config store loaded from a config file in a
// directory of its own, where the update's record goes, and that file's path.
func newReadOnlyRecordStore(t *testing.T) (*config.Store, string) {
	t.Helper()
	newTestConfigStore(t) // clears the environment
	path := filepath.Join(t.TempDir(), "ghost-wispr.yaml")
	if err := os.WriteFile(path, []byte("silence_timeout: 30s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgStore, _, err := config.NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfgStore, path
}

// statusReadOnlyEndpoint is read_only_endpoint of h's GET /api/status, and
// whether the answer has it.
func statusReadOnlyEndpoint(t *testing.T, h http.Handler) (json.RawMessage, bool) {
	t.Helper()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/status = %d %s", rr.Code, rr.Body.String())
	}
	var status map[string]json.RawMessage
	if err := json.Unmarshal(rr.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	got, ok := status["read_only_endpoint"]
	return got, ok
}

// canonicalJSON is raw decoded and encoded again, with its keys in order.
func canonicalJSON(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}
