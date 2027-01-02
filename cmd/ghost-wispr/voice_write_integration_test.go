package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

func TestAMessageIsUndoneOnAUnitWithNoToken(t *testing.T) {
	runParallel(t)
	store := voiceStore(t)
	if err := store.CreateSession("meeting", time.Now()); err != nil {
		t.Fatal(err)
	}
	session := &adapterSession{id: "pi-1"}
	agents := &unitAgents{lifetime: &envoyLifetime{run: &envoyRun{session: session}}}
	set := voiceFunctions(nil, store, nil, nil, agents)
	message := set.Run(context.Background(), tools.Call{ID: "send", Name: "tell_agent", Args: json.RawMessage(`{"target":"worker1","text":"The meeting starts now"}`), SessionID: "meeting", Exchange: 1})
	if message.Status != tools.StatusOK {
		t.Fatalf("send: %+v", message)
	}
	row, matched, err := store.VoiceItemByEvent("event-pi-1")
	if err != nil || !matched || row.Target != "worker1" || row.EventID != "event-pi-1" {
		t.Fatalf("reply lookup lost exact identity: %+v, %v, %v", row, matched, err)
	}
	if _, found, err := store.VoiceItemByEvent("event-pi-2"); err != nil || found {
		t.Fatalf("reply lookup false-positive control: %v, %v", found, err)
	}
	var sent struct {
		Act string `json:"act"`
	}
	if err := json.Unmarshal([]byte(message.Output), &sent); err != nil || sent.Act == "" {
		t.Fatalf("send result %q: %v", message.Output, err)
	}
	args, err := json.Marshal(map[string]string{"act": sent.Act})
	if err != nil {
		t.Fatal(err)
	}
	undo := set.Run(context.Background(), tools.Call{ID: "undo", Name: "undo", Args: args, SessionID: "meeting", Exchange: 1})
	if undo.Status != tools.StatusOK {
		t.Fatalf("undo: %+v", undo)
	}
	sends := session.sends()
	if len(sends) != 2 || sends[1].Target != "worker1" || sends[1].Message != "Withdrawn: ignore my message event-pi-1" || sends[1].Reply != envoy.ReplyNone {
		t.Fatalf("sent messages = %+v", sends)
	}
	rows, err := store.VoiceItems("meeting")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range rows {
		if row.Name == "undo" && row.Status == string(tools.StatusOK) {
			found = true
		}
	}
	if !found {
		t.Fatalf("undo did not complete in record: %+v", rows)
	}
}

func TestVoiceDispatchWritesFollowCurrentEnvoySession(t *testing.T) {
	runParallel(t)
	actors := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/issues/ABC-1/comments" {
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		var body struct {
			Actor struct{ Kind, ID string }
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Actor.Kind != "session" {
			http.Error(w, "invalid actor", http.StatusBadRequest)
			return
		}
		actors <- body.Actor.ID
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"comment-1"}`))
	}))
	defer server.Close()
	client, err := dispatch.NewClient(server.URL, "token", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	lifetime := &envoyLifetime{}
	voiceFunctions(client, voiceStore(t), nil, nil, &unitAgents{lifetime: lifetime})
	if _, err := client.Comment(context.Background(), "ABC-1", "before session"); !errors.Is(err, dispatch.ErrNoActor) {
		t.Fatalf("write without a session: %v", err)
	}
	for _, id := range []string{"first", "second"} {
		lifetime.mu.Lock()
		lifetime.run = &envoyRun{session: &adapterSession{id: id}}
		lifetime.mu.Unlock()
		if _, err := client.Comment(context.Background(), "ABC-1", "hello"); err != nil {
			t.Fatal(err)
		}
		if got := <-actors; got != id {
			t.Fatalf("actor = %q, want %q", got, id)
		}
	}
}

// roomNamedIt is the review of a filing whose project the room named.
func roomNamedIt(context.Context, *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
	return tools.ProjectNamed, nil
}

func TestVoiceWriteKeepsSuppliedProjectWhenTargetIsCanonicalized(t *testing.T) {
	runParallel(t)
	store := voiceStore(t)
	if err := store.CreateSession("meeting", time.Now()); err != nil {
		t.Fatal(err)
	}
	client, err := dispatch.NewClient("http://localhost", "dispatch-token", http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	set := voiceFunctions(client, store, nil, nil, &unitAgents{lifetime: &envoyLifetime{}},
		voiceFunctionOptions{projectKeys: func() []string { return []string{"SMOKE"} }, namesProject: roomNamedIt})
	result := set.Run(context.Background(), tools.Call{ID: "file", Name: "file_issue",
		Args:      json.RawMessage(`{"project":"Smoke","title":"check","body":"details"}`),
		SessionID: "meeting", Exchange: 1})
	// The unit has no Envoy session, so Dispatch is not written
	// (dispatch.ErrNoActor); the record keeps the attempt.
	if result.Status != tools.StatusError {
		t.Fatalf("file issue: %+v", result)
	}
	rows, err := store.VoiceItems("meeting")
	if err != nil || len(rows) != 1 {
		t.Fatalf("stored rows: %+v, %v", rows, err)
	}
	var args map[string]any
	if rows[0].Arguments == nil {
		t.Fatal("the supplied arguments were not recorded")
	}
	if err := json.Unmarshal([]byte(*rows[0].Arguments), &args); err != nil {
		t.Fatal(err)
	}
	if rows[0].Target != "SMOKE" || args["project"] != "Smoke" {
		t.Fatalf("normalized target %q, supplied arguments %#v", rows[0].Target, args)
	}
}

// TestAFilingIsReviewedByTheBackendModel fails if the unit's file_issue files
// without the review of its project, or if the review does not ask
// voice.backend_model at medium reasoning effort, on the provider
// voice.gptlive.model names with its credential, by the settings saved last.
// The engine is Deepgram's: the review does not depend on which voice runs.
func TestAFilingIsReviewedByTheBackendModel(t *testing.T) {
	const keyEnv = "EXAMPLE_LIVE_KEY"
	type request struct {
		path, auth string
		Model      string `json:"model"`
		Effort     string `json:"reasoning_effort"`
	}
	asked := make(chan request, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := request{path: r.URL.Path, auth: r.Header.Get("Authorization")}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("the review's request: %v", err)
		}
		asked <- got
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"{\"evidence\":\"\",\"kind\":\"none\",\"verdict\":\"no\"}"}}]}`))
	}))
	defer srv.Close()
	held := fixedConfig(config.Config{
		Providers: map[string]config.Provider{
			"office-live": {API: config.APIOpenAI, URL: srv.URL + "/v1", Auth: config.ProviderAuth{Kind: config.AuthAPIKey, Env: keyEnv}},
		},
		ProviderKeys: map[string]string{keyEnv: "sk-1"},
		Voice:        config.Voice{Engine: config.VoiceEngineDGAgent, BackendModel: "gpt-before", GPTLive: config.GPTLive{Model: "office-live/gpt-live-example"}},
	})
	store := voiceStore(t)
	if err := store.CreateSession("meeting", time.Now()); err != nil {
		t.Fatal(err)
	}
	client, err := dispatch.NewClient("http://localhost", "dispatch-token", http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	set := voiceFunctions(client, store, nil, nil, &unitAgents{lifetime: &envoyLifetime{}},
		voiceFunctionOptions{projectKeys: func() []string { return []string{"GARDEN"} }, namesProject: projectReview(&held)})
	held.Voice.BackendModel = "gpt-backend-example"
	result := set.Run(context.Background(), tools.Call{ID: "file", Name: "file_issue", Args: json.RawMessage(`{"project":"GARDEN","title":"The gate sticks"}`),
		SessionID: "meeting", Exchange: 1, Heard: "Wispr, file an issue: the gate sticks."})
	if result.Status != tools.StatusRefused {
		t.Fatalf("a filing the review says no to: %+v; want a refusal", result)
	}
	want := request{path: "/v1/chat/completions", auth: "Bearer sk-1", Model: "gpt-backend-example", Effort: "medium"}
	if got := <-asked; got != want || len(asked) != 0 {
		t.Fatalf("the review sent %+v and %d more; want one request %+v", got, len(asked), want)
	}
	// Control: with a review that says yes, the same call gets as far as the
	// write, which needs an Envoy session the unit here does not have.
	passed := voiceFunctions(client, store, nil, nil, &unitAgents{lifetime: &envoyLifetime{}}, voiceFunctionOptions{namesProject: roomNamedIt})
	if result := passed.Run(context.Background(), tools.Call{ID: "file-2", Name: "file_issue", Args: json.RawMessage(`{"project":"GARDEN","title":"The gate sticks"}`),
		SessionID: "meeting", Exchange: 2}); result.Status != tools.StatusError || strings.Contains(result.Output, "checked") {
		t.Fatalf("the same filing with a review that says yes: %+v; want the write's own error", result)
	}
}

// TestTheRequestCheckAsksTheBackendModel fails if the unit's file_issue, when
// the room said more than one line, does not ask voice.backend_model at medium
// reasoning effort, twice for the one reading, whether the request still
// stands, with that question's own prompt and the line that marks what the
// room said later, or files when the answer is that the request falls.
func TestTheRequestCheckAsksTheBackendModel(t *testing.T) {
	const keyEnv = "EXAMPLE_LIVE_KEY"
	type request struct {
		Model    string `json:"model"`
		Effort   string `json:"reasoning_effort"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	asked := make(chan request, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got request
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("the check's request: %v", err)
		}
		asked <- got
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"{\"evidence\":\"after Monday\",\"kind\":\"ends\",\"verdict\":\"falls\"}"}}]}`))
	}))
	defer srv.Close()
	held := fixedConfig(config.Config{
		Providers: map[string]config.Provider{
			"office-live": {API: config.APIOpenAI, URL: srv.URL + "/v1", Auth: config.ProviderAuth{Kind: config.AuthAPIKey, Env: keyEnv}},
		},
		ProviderKeys: map[string]string{keyEnv: "sk-1"},
		Voice:        config.Voice{Engine: config.VoiceEngineDGAgent, BackendModel: "gpt-backend-example", GPTLive: config.GPTLive{Model: "office-live/gpt-live-example"}},
	})
	store := voiceStore(t)
	if err := store.CreateSession("meeting", time.Now()); err != nil {
		t.Fatal(err)
	}
	client, err := dispatch.NewClient("http://localhost", "dispatch-token", http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	set := voiceFunctions(client, store, nil, nil, &unitAgents{lifetime: &envoyLifetime{}},
		voiceFunctionOptions{projectKeys: func() []string { return []string{"GARDEN"} }, namesProject: roomNamedIt, requestStands: requestStands(&held)})
	talk := tools.Talk{Lines: []tools.Line{
		{Seq: 1, Exchange: 1, Words: "Wispr, file an issue in GARDEN: the gate sticks."},
		{Seq: 2, Exchange: 1, Words: "Better after Monday, when the gate is painted."},
	}}
	result := set.Run(context.Background(), tools.Call{ID: "file", Name: "file_issue", Args: json.RawMessage(`{"project":"GARDEN","title":"The gate sticks"}`),
		SessionID: "meeting", Exchange: 1, Talk: func(int) tools.Talk { return talk }})
	if result.Status != tools.StatusRefused || !strings.Contains(result.Output, `Tell the room exactly this: \"`+tools.KeySentence("GARDEN")+`\"`) {
		t.Fatalf("a filing whose request falls: %+v; want a refusal that asks for the key", result)
	}
	// The request check is asked twice for each reading; here there is one.
	// A check asked less often fails here after a while, not at the timeout.
	var got, again request
	for i, r := range []*request{&got, &again} {
		select {
		case *r = <-asked:
		case <-time.After(10 * time.Second):
			t.Fatalf("the check was asked %d times; want twice", i)
		}
	}
	if got.Model != "gpt-backend-example" || got.Effort != "medium" || again.Model != got.Model || again.Effort != got.Effort || len(asked) != 0 {
		t.Fatalf("the check asked %s at %q, %s at %q, and %d more times; want gpt-backend-example at medium, twice", got.Model, got.Effort, again.Model, again.Effort, len(asked))
	}
	if len(got.Messages) != 2 || !strings.Contains(got.Messages[0].Content, "would they still file this issue") || strings.Contains(got.Messages[0].Content, "Do you mean the GARDEN project?") ||
		!strings.Contains(got.Messages[1].Content, `"(checking the request)"`) {
		t.Fatalf("the check's messages %+v; want the request check's prompt, and the question with the line that marks the later words", got.Messages)
	}
}
