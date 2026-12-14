package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// syntheticCredential is the Dispatch token of the backend probes. No
// function argument holds it, so a reason that holds it came from the backend.
const syntheticCredential = "synthetic-review269-credential-never-in-arguments"

// echoingDispatch answers each request with status and an error whose code
// is code, or, for an empty code, text that echoes the request's
// Authorization header, as a backend that quotes its request can.
func echoingDispatch(t *testing.T, status int, code string) *dispatch.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := code
		if answer == "" {
			answer = "backend detail: " + r.Header.Get("Authorization")
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": answer, "error": "private marker " + r.Header.Get("Authorization")})
	}))
	t.Cleanup(server.Close)
	client, err := dispatch.NewClient(server.URL, syntheticCredential, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	client.SetActorSource(func() string { return "pi-session" })
	return client
}

func checkReason(t *testing.T, got, want string) {
	t.Helper()
	if strings.Contains(got, syntheticCredential) || strings.Contains(got, "private marker") {
		t.Fatalf("the reason %q holds text from the backend", got)
	}
	if got != want {
		t.Fatalf("reason %q, want %q", got, want)
	}
}

// TestARejectedAskKeepsNoBackendTextInItsReason: Dispatch's people lookup
// answers 400 with a code. The ask is rejected before it is held, and its row
// keeps a fixed description with the HTTP status, and the code only when it is
// a machine code. A code that echoes the request's credential is not kept.
func TestARejectedAskKeepsNoBackendTextInItsReason(t *testing.T) {
	for _, tc := range []struct{ name, code, want string }{
		{"code echoes the credential", "", "the Dispatch people request failed (HTTP 400)"},
		{"lower-case code", "bad_query", "the Dispatch people request failed (HTTP 400)"},
		{"machine code", "BAD_QUERY", "the Dispatch people request failed (HTTP 400, BAD_QUERY)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := echoingDispatch(t, http.StatusBadRequest, tc.code)
			store := &actStore{}
			set := New(&Config{Records: client, Writer: client, Store: store})
			got := set.Run(context.Background(), Call{ID: "ask", Name: "ask_person", Args: json.RawMessage(`{"issue":"SMOKE-1","person":"Sami","question":"Is it ready?"}`), SessionID: "meeting-1", Exchange: 1})
			if got.Status != StatusError || len(store.rows) != 1 || store.rows[0].Status != string(StatusError) {
				t.Fatalf("result %+v, rows %+v", got, store.rows)
			}
			checkReason(t, store.rows[0].Reason, tc.want)
		})
	}
}

// TestARefusedWriteKeepsNoBackendTextInItsReason: Dispatch refuses a held
// comment after its window with 403 and a code. The row keeps a fixed
// description with the HTTP status, and the code only when it is a machine
// code. The voice is still told the code.
func TestARefusedWriteKeepsNoBackendTextInItsReason(t *testing.T) {
	for _, tc := range []struct{ name, code, want string }{
		{"code echoes the credential", "", "Dispatch refused the write (HTTP 403)"},
		{"machine code", "DENIED", "Dispatch refused the write (HTTP 403, DENIED)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRunnerRig(t)
			r.set.actConfig.Writer = echoingDispatch(t, http.StatusForbidden, tc.code)
			r.enqueue(t, "one")
			end, window := r.readback(t)
			window <- end.Add(10 * time.Second)
			r.finishSentence(t, "I could not write that")
			receive(t, r.sounds)
			if got := receive(t, r.told); !strings.HasPrefix(got, "Dispatch refused the write: ") || (tc.code != "" && !strings.Contains(got, tc.code)) {
				t.Fatalf("told %q", got)
			}
			rows, _ := r.store.VoiceItems("meeting")
			if len(rows) != 1 || rows[0].Status != string(StatusError) {
				t.Fatalf("rows %+v", rows)
			}
			checkReason(t, rows[0].Reason, tc.want)
		})
	}
}

// redirectingEnvoy is an Envoy listener whose every answer is a 307 with
// location as its Location header, or, for an empty location, a 403 refusal
// with code NOT_ALLOWED and error private-backend-detail.
func redirectingEnvoy(t *testing.T, location string) *envoy.Session {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if location != "" {
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "private-backend-detail", "reason": "NOT_ALLOWED"})
	}))
	t.Cleanup(server.Close)
	listener, err := envoy.NewListener(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return &envoy.Session{Listener: listener}
}

// TestAFailedWithdrawalKeepsNoTransportTextInItsReason is Sol's second-round
// probe on the runner's path: undo a2 of message a1 sends its withdrawal, and
// Envoy answers a redirect whose Location header does not parse, so the HTTP
// client's error quotes that header. The row keeps only that the Envoy send
// failed; the control, a 403 with code NOT_ALLOWED, keeps its status and
// code. The voice is still told the error as it came.
func TestAFailedWithdrawalKeepsNoTransportTextInItsReason(t *testing.T) {
	for _, tc := range []struct{ name, location, want string }{
		{"malformed redirect", "http://[private-backend-detail", "the Envoy send failed"},
		{"refusal", "", "the Envoy request failed (HTTP 403, NOT_ALLOWED)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRunnerRig(t)
			r.set.actConfig.Agents = redirectingEnvoy(t, tc.location)
			r.store.rows = append(r.store.rows, storage.VoiceItem{ID: 1, SessionID: "meeting", Exchange: 1, Kind: "message", Name: "tell_agent", Act: "a1", Status: "ok", Target: "worker", EventID: "event-1", Text: "check the build"})
			r.set.actNumbers["meeting"] = 1
			if got := r.undo("undo"); got.Status != StatusHeld {
				t.Fatalf("undo a1: %+v", got)
			}
			end, window := r.readback(t)
			window <- end.Add(10 * time.Second)
			r.finishSentence(t, "I could not write that")
			receive(t, r.sounds)
			if got := receive(t, r.told); !strings.Contains(got, "private-backend-detail") {
				t.Fatalf("control: the voice was not told the error as it came: %q", got)
			}
			row := r.row(t, "a2")
			if row.Status != string(StatusError) || strings.Contains(row.Reason, "private-backend-detail") || row.Reason != tc.want {
				t.Fatalf("undo a2's row: status %s, reason %q; want error, %q", row.Status, row.Reason, tc.want)
			}
		})
	}
}

// TestARejectedMessageKeepsItsReason: an agent message refused or failed
// before it was sent keeps the reason the voice was given, and of an Envoy
// answer only a fixed description, its HTTP status and a machine code.
func TestARejectedMessageKeepsItsReason(t *testing.T) {
	for _, tc := range []struct {
		name    string
		agents  *agentFixture
		target  string
		status  Status
		want    string
		message string // text of the result the voice reads, when it holds more than the reason
	}{
		{"no text", &agentFixture{}, "worker", StatusRefused, "A target and request text are required.", ""},
		{"no live holder", &agentFixture{role: envoy.RoleHolder{Role: "builder", Holder: "old-holder", HolderState: envoy.StateUnresponsive}}, "role:builder", StatusRefused, "Role builder has no live holder.", "old-holder"},
		{"Envoy refuses", &agentFixture{err: &envoy.ListenerError{Path: "/send", Status: 403, Message: "private marker", Reason: "NOT_ALLOWED"}}, "worker", StatusRefused, "the Envoy request failed (HTTP 403, NOT_ALLOWED)", "private marker"},
		{"Envoy fails", &agentFixture{err: &envoy.ListenerError{Path: "/send", Status: 503, Message: "private marker", Reason: "an echo of " + syntheticCredential}}, "worker", StatusUnreachable, "the Envoy request failed (HTTP 503)", "private marker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &actStore{}
			set := New(&Config{Agents: tc.agents, Store: store})
			text := "check the build"
			if tc.name == "no text" {
				text = ""
			}
			got := set.Run(context.Background(), agentCall("tell_agent", tc.target, text, 1))
			if got.Status != tc.status || len(store.rows) != 1 || store.rows[0].Status != string(tc.status) {
				t.Fatalf("result %+v, rows %+v", got, store.rows)
			}
			if tc.message != "" && !strings.Contains(got.Output, tc.message) {
				t.Fatalf("control: the voice was not told %q: %s", tc.message, got.Output)
			}
			checkReason(t, store.rows[0].Reason, tc.want)
		})
	}
}
