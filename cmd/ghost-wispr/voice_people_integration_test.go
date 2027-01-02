package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The scripted conversation presents the two matches to the room, then calls
// ask_person only after the room selects one. The real function set and
// Dispatch client carry that selection through to the HTTP boundary.
func TestVoicePeopleSelectionBeforeAnAsk(t *testing.T) {
	runParallel(t)
	var mu sync.Mutex
	var writes []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v2/users":
			// Dispatch lists people sorted by email; name is null until a sign-in supplies one.
			_, _ = w.Write([]byte(`{"items":[{"login":"finch@example.test","name":"Avery Finch"},{"login":"morgan@example.test","name":null},{"login":"stone@example.test","name":"Avery Stone"}],"total":3,"limit":200,"offset":0}`))
		case "POST /api/v2/issues/ABC-1/asks":
			var body struct {
				AskedOf string `json:"asked_of"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			mu.Lock()
			writes = append(writes, body.AskedOf)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"ask-1","waiting_on_person":"stone@example.test"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client, err := dispatch.NewClient(server.URL, "token", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	store := voiceStore(t)
	if err := store.CreateSession("meeting", time.Now()); err != nil {
		t.Fatal(err)
	}
	session := &adapterSession{id: "pi"}
	agents := &unitAgents{lifetime: &envoyLifetime{run: &envoyRun{session: session}}}
	set := voiceFunctions(client, store, nil, nil, agents)
	matches := set.Run(context.Background(), tools.Call{ID: "find", Name: "people", Args: json.RawMessage(`{"query":"Avery"}`), SessionID: "meeting"})
	var people []dispatch.Person
	if matches.Status != tools.StatusOK || json.Unmarshal([]byte(matches.Output), &people) != nil || len(people) != 2 || people[0].Email != "finch@example.test" || people[1].Email != "stone@example.test" {
		t.Fatalf("ambiguous people: %+v, %+v", matches, people)
	}
	ambiguous := set.Run(context.Background(), tools.Call{ID: "ambiguous", Name: "ask_person", Args: json.RawMessage(`{"issue":"ABC-1","person":"Avery","question":"Can you check?"}`), SessionID: "meeting", Exchange: 1})
	if ambiguous.Status != tools.StatusRefused {
		t.Fatalf("ambiguous name accepted: %+v", ambiguous)
	}
	mu.Lock()
	if len(writes) != 0 {
		t.Fatalf("wrote before room selected: %v", writes)
	}
	mu.Unlock()
	// The room chooses Avery Stone; only now does the scripted voice ask.
	result := set.Run(context.Background(), tools.Call{ID: "ask", Name: "ask_person", Args: json.RawMessage(`{"issue":"ABC-1","person":"stone@example.test","question":"Can you check?"}`), SessionID: "meeting", Exchange: 1})
	if result.Status != tools.StatusOK || !strings.Contains(result.Output, "stone@example.test") {
		t.Fatalf("ask: %+v", result)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(writes) != 1 || writes[0] != "stone@example.test" {
		t.Fatalf("writes = %v", writes)
	}
}

func TestVoiceDoesNotReportSuccessForAnUnconfirmedRecipient(t *testing.T) {
	runParallel(t)
	for _, response := range []string{`{"id":"a1"}`, `{"id":"a1","waiting_on_person":"other@example.test"}`} {
		t.Run(response, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/v2/users" {
					_, _ = w.Write([]byte(`{"items":[{"login":"shah@example.test","name":null}],"total":1,"limit":200,"offset":0}`))
					return
				}
				if r.Method != http.MethodPost || r.URL.Path != "/api/v2/issues/ABC-1/asks" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(response))
			}))
			defer server.Close()
			client, err := dispatch.NewClient(server.URL, "token", server.Client())
			if err != nil {
				t.Fatal(err)
			}
			store := voiceStore(t)
			if err := store.CreateSession("meeting", time.Now()); err != nil {
				t.Fatal(err)
			}
			agents := &unitAgents{lifetime: &envoyLifetime{run: &envoyRun{session: &adapterSession{id: "pi"}}}}
			set := voiceFunctions(client, store, nil, nil, agents)
			got := set.Run(context.Background(), tools.Call{ID: "ask", Name: "ask_person", Args: json.RawMessage(`{"issue":"ABC-1","person":"shah@example.test","question":"Check?"}`), SessionID: "meeting", Exchange: 1})
			if got.Status != tools.StatusError || !strings.Contains(got.Output, "was not confirmed") {
				t.Fatalf("ask: %+v", got)
			}
			rows, err := store.VoiceItems("meeting")
			if err != nil || len(rows) != 1 || rows[0].Status != "error" || rows[0].Link != "dispatch://ABC-1/ask/a1" {
				t.Fatalf("rows = %+v, %v", rows, err)
			}
		})
	}
}
