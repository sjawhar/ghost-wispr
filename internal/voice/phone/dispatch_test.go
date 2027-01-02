package phone

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestMeIsTheTokensPerson fails if Me asks anything but GET /api/v2/me with
// the client's token, gives another person than the answer's, or changes how
// it is written (the page compares logins byte for byte), or gives a person
// when Dispatch names none, refuses, puts the token where the person goes,
// or names a person with surrounding space (no login header has it), or if
// its error shows the token. The control is an agent session's token, which
// names its person.
func TestMeIsTheTokensPerson(t *testing.T) {
	const token = "the-voice-token"
	for _, tc := range []struct {
		name, body string
		status     int
		want       string // "" when Me must fail
	}{
		{"control: an agent session's token", `{"kind":"agent","person":"sami@theorem.dev","session":"s-1"}`, http.StatusOK, "sami@theorem.dev"},
		{"a person as written, not folded", `{"kind":"agent","person":"Sami@Theorem.dev"}`, http.StatusOK, "Sami@Theorem.dev"},
		{"a token that names no person", `{"kind":"agent","person":null,"service":"svc"}`, http.StatusOK, ""},
		{"a blank person", `{"kind":"agent","person":"  "}`, http.StatusOK, ""},
		{"a person with surrounding space", `{"kind":"agent","person":" \tsami@theorem.dev "}`, http.StatusOK, ""},
		{"no person at all", `{"kind":"agent"}`, http.StatusOK, ""},
		{"a refusal", `{"code":"UNAUTHENTICATED","error":"no"}`, http.StatusUnauthorized, ""},
		{"a refusal that names a person", `{"person":"sami@theorem.dev","error":"no"}`, http.StatusUnauthorized, ""},
		{"an error with an escaped credential", `{"error":"invalid token: \u0074he-voice-token"}`, http.StatusUnauthorized, ""},
		{"a reply that mistakes the credential for the person", `{"person":"\u0074he-voice-token"}`, http.StatusOK, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v2/me" || r.Header.Get("Authorization") != "Bearer "+token {
					http.Error(w, "another request: "+r.Method+" "+r.URL.Path, http.StatusTeapot)
					return
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			got, err := NewDispatch(srv.URL, token, srv.Client()).Me(t.Context())
			if tc.want == "" {
				if err == nil {
					t.Fatalf("Me gave %q, want an error", got)
				}
				if strings.Contains(err.Error(), token) {
					t.Fatal("the identity error exposed the credential")
				}
				if tc.status != http.StatusOK && StatusOf(err) != tc.status {
					t.Errorf("error status = %d, want %d", StatusOf(err), tc.status)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("Me = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// TestMeRefusesAShortTokenAsThePerson fails if Me gives a person that holds
// a token shorter than minRedact, which redact leaves in the answer, or if
// its error shows that token. The control is the same token with an answer
// that names another person.
func TestMeRefusesAShortTokenAsThePerson(t *testing.T) {
	const token = "tok7"
	for _, tc := range []struct{ name, person, want string }{
		{"control: another person", "sami@theorem.dev", "sami@theorem.dev"},
		{"the token as the person", token, ""},
		{"the token inside the person", token + "@theorem.dev", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"kind":"agent","person":"`+tc.person+`"}`)
			}))
			defer srv.Close()
			got, err := NewDispatch(srv.URL, token, srv.Client()).Me(t.Context())
			if tc.want == "" {
				if err == nil {
					t.Fatalf("Me gave %q, want an error", got)
				}
				if strings.Contains(err.Error(), token) {
					t.Fatal("the identity error exposed the credential")
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("Me = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
