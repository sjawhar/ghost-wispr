package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// TestAHubThatRefusesACredentialFreeReadMakesTheRunUnknown fails if the
// replay's registry reads carry a credential, or if a read the hub refuses
// for its credential (401 or 403) passes as an ordinary failed read: the
// replay reads Envoy's registry as the hub's credential-free user, where the
// unit reads with its broker token, and once the hub refuses that, the run's
// agent functions read nothing the unit's would, so the run must be UNKNOWN
// and the replay exit 1, saying why, and its JSON report must give no bars
// (null), never bars met beside the UNKNOWN. Its controls: a hub that
// answers, and one that fails for another reason (503), leave the run as it
// was, its bars read.
func TestAHubThatRefusesACredentialFreeReadMakesTheRunUnknown(t *testing.T) {
	runParallel(t)
	for _, c := range []struct {
		name    string
		status  int
		unknown bool
	}{
		{"401", http.StatusUnauthorized, true},
		{"403", http.StatusForbidden, true},
		{"control: the hub answers", http.StatusOK, false},
		{"control: the hub fails for another reason", http.StatusServiceUnavailable, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var mu sync.Mutex
			var credentials []string
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				credentials = append(credentials, r.Header.Get("Authorization")+r.Header.Get("DPoP"))
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(c.status)
				if c.status == http.StatusOK {
					_, _ = w.Write([]byte(`{"session_id":"agent-7","state":"live","title":"tap worker"}`))
					return
				}
				_, _ = w.Write([]byte(`{"error":"refused"}`))
			}))
			t.Cleanup(hub.Close)
			log := &replayLog{}
			agents, err := newDryAgents(hub.URL, log)
			if err != nil {
				t.Fatal(err)
			}
			_, err = agents.Lookup(t.Context(), "agent-7")
			if (err == nil) != (c.status == http.StatusOK) {
				t.Fatalf("the read returned %v for a hub answering %d", err, c.status)
			}
			mu.Lock()
			sent := strings.Join(credentials, "")
			mu.Unlock()
			if sent != "" {
				t.Errorf("the registry read carried a credential %q; the replay reads as the hub's credential-free user", sent)
			}
			run := &replayRun{}
			run.fill(t.Context(), nil, nil, nil, log.snapshot(), &replayRecord{}, nil)
			var text strings.Builder
			run.print(&text)
			raw, err := json.Marshal(run)
			if err != nil {
				t.Fatal(err)
			}
			var document struct {
				Unknown string `json:"unknown"`
				Bars    *struct {
					Met bool `json:"met"`
				} `json:"bars"`
			}
			if err := json.Unmarshal(raw, &document); err != nil {
				t.Fatal(err)
			}
			switch {
			case c.unknown && (!strings.Contains(run.Unknown, "credential-free") || !strings.Contains(run.Unknown, "broker token")):
				t.Errorf("the run's UNKNOWN is %q; want it to say the hub refused the replay's credential-free read", run.Unknown)
			case c.unknown && (&replayDocument{Runs: []*replayRun{run}}).exitCode(-1) != 1:
				t.Error("a run whose credential-free read the hub refused does not make the replay exit 1")
			case c.unknown && !strings.Contains(text.String(), "UNKNOWN: Envoy's hub refused"):
				t.Errorf("the text report does not say why the run is UNKNOWN:\n%s", text.String())
			case c.unknown && (document.Bars != nil || document.Unknown == ""):
				t.Errorf("the JSON report of an UNKNOWN run gives bars %s and unknown %q; want bars null, with the reason in unknown", raw, document.Unknown)
			case !c.unknown && run.Unknown != "":
				t.Errorf("the run is UNKNOWN (%q) for a hub that answered %d", run.Unknown, c.status)
			case !c.unknown && (document.Bars == nil || !document.Bars.Met):
				t.Errorf("the control's JSON report gives bars %s; want them read, and met with no request", raw)
			}
		})
	}
}
