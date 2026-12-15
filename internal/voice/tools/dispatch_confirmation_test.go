package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

func TestCreatedButUnconfirmedWritesKeepTheirLinksAndSoundAnError(t *testing.T) {
	for _, tc := range []struct {
		name, path, args, response, link, reason string
	}{
		{"file_issue", "/api/v1/issues", `{"project":"ABC","title":"work","body":"details"}`, `{"key":"ABC-9","assignee":"owner@example.test","route":"session:worker"}`, "dispatch://ABC-9", "dispatch_assigned"},
		{"file_issue", "/api/v1/issues", `{"project":"ABC","title":"work","body":"details"}`, `{"key":"ABC-9"}`, "dispatch://ABC-9", "dispatch_assigned"},
		{"ask_person", "/api/v1/issues/ABC-1/asks", `{"issue":"ABC-1","person":"ada@example.test","question":"Check?"}`, `{"id":"a1","waiting_on_person":"owner@example.test"}`, "dispatch://ABC-1/ask/a1", "dispatch: ask created but its recipient was not confirmed"},
		{"ask_person", "/api/v1/issues/ABC-1/asks", `{"issue":"ABC-1","person":"ada@example.test","question":"Check?"}`, `{"id":"a1"}`, "dispatch://ABC-1/ask/a1", "dispatch: ask created but its recipient was not confirmed"},
	} {
		t.Run(tc.name+"/"+tc.response, func(t *testing.T) {
			var mu sync.Mutex
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				mu.Lock()
				requests = append(requests, req.Method+" "+req.URL.Path)
				mu.Unlock()
				if req.Method != http.MethodPost || req.URL.Path != tc.path {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				var body map[string]any
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if tc.name == "file_issue" && body["unassigned"] != true {
					t.Errorf("unassigned request: %#v", body)
				}
				if tc.name == "ask_person" && body["asked_of"] != "ada@example.test" {
					t.Errorf("asked_of request: %#v", body)
				}
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(tc.response))
			}))
			defer server.Close()
			client, err := dispatch.NewClient(server.URL, "token", "", server.Client())
			if err != nil {
				t.Fatal(err)
			}
			client.SetActorSource(func() string { return "pi" })
			r := newRunnerRig(t)
			r.set.actConfig.Writer = client
			r.set.actConfig.Records = actRecords{}
			result := r.set.Run(context.Background(), Call{ID: "one", Name: tc.name, Args: json.RawMessage(tc.args), SessionID: "meeting", Exchange: 1})
			if result.Status != StatusHeld {
				t.Fatal(result)
			}
			end, window := r.readback(t)
			window <- end.Add(10 * time.Second)
			receive(t, r.sounds)
			r.finishSentence(t, "I could not confirm that write")
			deadline := time.After(3 * time.Second)
			for r.set.Busy() {
				select {
				case <-deadline:
					t.Fatal("runner stayed busy")
				default:
					time.Sleep(time.Millisecond)
				}
			}
			rows, err := r.store.VoiceItems("meeting")
			if err != nil || len(rows) != 1 || rows[0].Status != "error" || rows[0].Link != tc.link || rows[0].Reason != tc.reason {
				t.Fatalf("rows = %+v, %v", rows, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(requests) != 1 || requests[0] != "POST "+tc.path {
				t.Fatalf("unexpected automatic action: %v", requests)
			}
		})
	}
}
