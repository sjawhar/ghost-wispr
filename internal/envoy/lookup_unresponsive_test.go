package envoy

import (
	"context"
	"net/http"
	"testing"
)

// TestLookupReadsAnUnresponsiveSessionAsOne fails if Lookup reads a session
// past the live window as gone. The listener answers GET
// /v1/registry/<session_id> for such a session 404, unless the caller asks
// for it with include=unresponsive, which answers it 200 with state
// unresponsive; Envoy still stores a message to it.
func TestLookupReadsAnUnresponsiveSessionAsOne(t *testing.T) {
	fake, server := newFakeListener(t)
	fake.mu.Lock()
	fake.answers["/v1/registry/agent-8"] = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("include") != "unresponsive" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"no live session agent-8","state":"unresponsive","last_seen":1795066288022}`))
			return
		}
		_, _ = w.Write([]byte(`{"session_id":"agent-8","state":"unresponsive","title":"Worker","last_seen":1795066288022}`))
	}
	fake.mu.Unlock()
	listener, err := NewListener(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	info, err := listener.Lookup(context.Background(), "agent-8")
	if err != nil || info.State != StateUnresponsive || info.Title != "Worker" {
		t.Fatalf("Lookup of an unresponsive session = %+v, %v; want it unresponsive", info, err)
	}
}
