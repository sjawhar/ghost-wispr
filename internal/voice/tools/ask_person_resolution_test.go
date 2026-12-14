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
)

func TestAskPersonResolvesTheRecipientBeforeTheReadBack(t *testing.T) {
	for _, tc := range []struct {
		name, person, want string
		candidates         []string
	}{
		{name: "unnamed person by spoken name", person: "Sami", want: "sami@example.test"},
		{name: "exact email ignoring case", person: "SAMI@EXAMPLE.TEST", want: "sami@example.test"},
		{name: "unknown", person: "Zoe"},
		{name: "ambiguous local part", person: "sam", candidates: []string{"sami@example.test", "samuel@example.test", "Sam Orbit", "orbit@example.test"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posted []map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /api/v1/people":
					people := `[{"name":null,"email":"sami@example.test"},{"name":null,"email":"samuel@example.test"},{"name":"Sam Orbit","email":"orbit@example.test"}]`
					if tc.name == "exact email ignoring case" {
						people = `[{"name":null,"email":"sami@example.test"},{"name":"Other","email":"sami@example.test.invalid"}]`
					}
					_, _ = w.Write([]byte(people))
				case "POST /api/v1/issues/TEST-1/asks":
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decode ask: %v", err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					posted = append(posted, body)
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"id":"ask-1","waiting_on_person":"sami@example.test"}`))
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			client, err := dispatch.NewClient(srv.URL, "token", srv.Client())
			if err != nil {
				t.Fatal(err)
			}
			client.SetActorSource(func() string { return "actor-1" })
			store := &actStore{}
			set := New(&Config{Records: client, Writer: client, Store: store})
			args, err := json.Marshal(map[string]string{"issue": "TEST-1", "person": tc.person, "question": "Ready?"})
			if err != nil {
				t.Fatal(err)
			}
			result := set.Run(context.Background(), Call{ID: "ask", Name: "ask_person", Args: args, SessionID: "meeting-1"})
			if tc.want == "" {
				if result.Status != StatusRefused {
					t.Fatalf("recipient %q: %+v, want refusal", tc.person, result)
				}
				for _, candidate := range tc.candidates {
					if !strings.Contains(result.Output, candidate) {
						t.Errorf("refusal %q omits candidate %q", result.Output, candidate)
					}
				}
				if len(posted) != 0 || len(set.acts) != 0 {
					t.Fatalf("refused recipient queued or wrote: acts=%+v posts=%+v", set.acts, posted)
				}
				return
			}
			if result.Status != StatusHeld || len(posted) != 0 {
				t.Fatalf("before read-back: result=%+v posts=%+v", result, posted)
			}
			act, ok := set.dequeueAct()
			if !ok || act.For != tc.want || !strings.Contains(ReadBack(&act), tc.want) {
				t.Fatalf("read-back recipient: %+v, queued=%t", act, ok)
			}
			if _, err := set.executeAct(context.Background(), &act); err != nil {
				t.Fatal(err)
			}
			if len(posted) != 1 || posted[0]["asked_of"] != tc.want {
				t.Fatalf("wire recipient: %+v, want %q", posted, tc.want)
			}
		})
	}
}

func TestAskPersonLookupCanBeCancelledWithoutBlockingOtherActs(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/people" {
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		close(entered)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)
	client, err := dispatch.NewClient(srv.URL, "token", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	writer := &actWriter{}
	set := New(&Config{Records: client, Writer: writer, Store: &actStore{}})
	result := make(chan Result, 1)
	go func() {
		result <- set.Run(context.Background(), Call{ID: "ask", Name: "ask_person", SessionID: "meeting-1",
			Args: json.RawMessage(`{"issue":"TEST-1","person":"Sami","question":"Ready?"}`)})
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the person lookup did not start")
	}
	cancelled := make(chan struct{})
	go func() { set.Cancel("ask"); close(cancelled) }()
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("cancelling the lookup blocked on the act lock")
	}
	select {
	case got := <-result:
		if got.Status != StatusCancelled {
			t.Fatalf("cancelled lookup = %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the cancelled lookup did not return")
	}
	if len(writer.asks) != 0 || len(set.acts) != 0 {
		t.Fatalf("cancelled lookup queued or wrote an ask: %+v", writer.asks)
	}
}
