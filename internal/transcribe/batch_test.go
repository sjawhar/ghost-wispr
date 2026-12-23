package transcribe

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestBatchRefinement_DeepgramSubmissionAndTranscriptExtraction(t *testing.T) {
	tempDir := t.TempDir()
	audioPath := filepath.Join(tempDir, "session.mp3")
	if err := os.WriteFile(audioPath, []byte("fake-audio"), 0o644); err != nil {
		t.Fatalf("write temp audio: %v", err)
	}

	var gotAuth string
	var gotBody []byte

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("expected POST request, got %s", r.Method)
		}
		if r.URL.Path != "/v1/listen" {
			t.Fatalf("expected /v1/listen path, got %s", r.URL.Path)
		}
		if gotModel := r.URL.Query().Get("model"); gotModel != "nova-3" {
			t.Fatalf("expected model query nova-3, got %q", gotModel)
		}
		gotAuth = r.Header.Get("Authorization")
		var err error
		gotBody, err = io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request body: %v", err)
		}
		_, _ = w.Write([]byte(`{"metadata":{"models":["provider-id"],"model_info":{"provider-id":{"name":"general-nova","arch":"nova-3"}}},"results":{"channels":[{"alternatives":[{"transcript":"refined transcript"}]}]}}`))
	}))
	defer server.Close()

	client := NewDeepgramBatchTranscriber(DeepgramBatchConfig{
		APIKey:  "test-key",
		Model:   "nova-3",
		BaseURL: server.URL,
	})

	got, err := client.Transcribe(context.Background(), audioPath)
	if err != nil {
		t.Fatalf("Transcribe returned error: %v", err)
	}
	if got.Transcript != "refined transcript" {
		t.Fatalf("expected refined transcript, got %q", got.Transcript)
	}
	if gotAuth != "Token test-key" {
		t.Fatalf("expected authorization header %q, got %q", "Token test-key", gotAuth)
	}
	if string(gotBody) != "fake-audio" {
		t.Fatalf("expected raw audio body %q, got %q", "fake-audio", string(gotBody))
	}
}

func TestBatchRequestsFillerWordsAndDiarization(t *testing.T) {
	audioPath := filepath.Join(t.TempDir(), "session.mp3")
	if err := os.WriteFile(audioPath, []byte("fake-audio"), 0o644); err != nil {
		t.Fatal(err)
	}

	var fillerWords, diarize string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fillerWords = r.URL.Query().Get("filler_words")
		diarize = r.URL.Query().Get("diarize")
		_, _ = w.Write([]byte(`{"metadata":{"models":["provider-id"],"model_info":{"provider-id":{"name":"general-nova","arch":"nova-3"}}},"results":{"channels":[{"alternatives":[{"transcript":"um hello","words":[{"word":"um","start":0,"end":0.2,"speaker":3},{"word":"hello","start":0.2,"end":0.5,"speaker":3}]}]}]}}`))
	}))
	defer server.Close()

	result, err := NewDeepgramBatchTranscriber(DeepgramBatchConfig{BaseURL: server.URL}).Transcribe(context.Background(), audioPath)
	if err != nil {
		t.Fatal(err)
	}
	if fillerWords != "true" || diarize != "true" {
		t.Fatalf("batch query filler_words=%q diarize=%q, want both true", fillerWords, diarize)
	}
	if len(result.Words) == 0 {
		t.Fatal("batch result has no words")
	}
	speaker := reflect.ValueOf(result.Words[0]).FieldByName("Speaker")
	if !speaker.IsValid() || speaker.Kind() != reflect.Int || speaker.Int() != 3 {
		t.Fatalf("batch word speaker = %v, want 3", speaker)
	}
}

// TestDeepgramBatchTranscriptionOptsOutOfModelImprovement fails if a
// pre-recorded request, with the configured model or another one (the
// refinement and the check after a deletion's cut ask with the model a
// recording was heard with), asks Deepgram without mip_opt_out=true. Without
// it, Deepgram's Model Improvement Program may keep the office audio and its
// transcript after processing, for training, and a deleted segment would live
// on at Deepgram.
func TestDeepgramBatchTranscriptionOptsOutOfModelImprovement(t *testing.T) {
	audioPath := filepath.Join(t.TempDir(), "session.mp3")
	if err := os.WriteFile(audioPath, []byte("fake-audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	var query url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		_, _ = w.Write([]byte(`{"metadata":{"models":["nova-3"],"model_info":{"nova-3":{"name":"general-nova-3","arch":"nova-3"}}},"results":{"channels":[{"alternatives":[{"transcript":"hello"}]}]}}`))
	}))
	t.Cleanup(server.Close)

	configured := NewDeepgramBatchTranscriber(DeepgramBatchConfig{Model: "nova-3", BaseURL: server.URL})
	for _, tc := range []struct {
		name        string
		transcriber BatchTranscriber
	}{
		{"the configured model", configured},
		{"another model", configured.(ModelSelector).WithModel("nova-2")},
	} {
		query = nil
		if _, err := tc.transcriber.Transcribe(context.Background(), audioPath); err != nil {
			t.Fatalf("%s: Transcribe: %v", tc.name, err)
		}
		if got := query["mip_opt_out"]; !slices.Equal(got, []string{"true"}) {
			t.Fatalf("%s: Deepgram was asked with mip_opt_out %q (query %v), want [\"true\"]", tc.name, got, query)
		}
	}
}

func TestBatchReturnsWordTimestamps(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("testdata", "deepgram", "prerecorded_words.json"))
	if err != nil {
		t.Fatalf("read Deepgram response fixture: %v", err)
	}

	apiKey := "test-key"

	audioPath := filepath.Join(t.TempDir(), "session.mp3")
	if err := os.WriteFile(audioPath, []byte("fake-audio"), 0o644); err != nil {
		t.Fatalf("write temp audio: %v", err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(fixture)
	}))
	defer server.Close()

	client := NewDeepgramBatchTranscriber(DeepgramBatchConfig{
		APIKey:  apiKey,
		Model:   "nova-3",
		BaseURL: server.URL,
	})
	transcribed, err := client.Transcribe(context.Background(), audioPath)
	if err != nil {
		t.Fatalf("Transcribe returned error: %v", err)
	}
	words := transcribed.Words

	want := []TimestampedWord{
		{Text: "Hello,", Start: 0.12, End: 0.48},
		{Text: "office", Start: 0.53, End: 0.91},
		{Text: "recorder.", Start: 0.96, End: 1.62},
	}
	if len(words) != len(want) {
		t.Fatalf("word count = %d, want %d", len(words), len(want))
	}
	for i, expected := range want {
		if words[i] != expected {
			t.Errorf("word %d = %#v, want %#v", i, words[i], expected)
		}
	}

	result, err := client.Transcribe(context.Background(), audioPath)
	if err != nil {
		t.Fatalf("Transcribe returned error: %v", err)
	}
	if result.Transcript != "Hello, office recorder." {
		t.Fatalf("Transcribe returned %q, want fixture transcript", result.Transcript)
	}
	if result.Model != "nova-3" {
		t.Fatalf("Transcribe reported model %q, want the fixture's nova-3", result.Model)
	}
}

func TestBatchWordsFallsBackToRawWord(t *testing.T) {
	audioPath := filepath.Join(t.TempDir(), "session.mp3")
	if err := os.WriteFile(audioPath, []byte("fake-audio"), 0o644); err != nil {
		t.Fatalf("write temp audio: %v", err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"metadata":{"models":["nova-3"],"model_info":{"nova-3":{"name":"general-nova-3","arch":"nova-3"}}},"results":{"channels":[{"alternatives":[{"words":[{"word":"fallback","start":0.2,"end":0.8}]}]}]}}`))
	}))
	defer server.Close()

	client := NewDeepgramBatchTranscriber(DeepgramBatchConfig{BaseURL: server.URL})
	result, err := client.Transcribe(context.Background(), audioPath)
	if err != nil {
		t.Fatalf("Transcribe returned error: %v", err)
	}
	words := result.Words
	if len(words) != 1 || words[0] != (TimestampedWord{Text: "fallback", Start: 0.2, End: 0.8}) {
		t.Fatalf("Words = %#v, want the raw-word fallback", words)
	}
}

func TestBatchRefinement_DeepgramNonOKFails(t *testing.T) {
	tempDir := t.TempDir()
	audioPath := filepath.Join(tempDir, "session.mp3")
	if err := os.WriteFile(audioPath, []byte("fake-audio"), 0o644); err != nil {
		t.Fatalf("write temp audio: %v", err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "rate limited", http.StatusTooManyRequests)
	}))
	defer server.Close()

	client := NewDeepgramBatchTranscriber(DeepgramBatchConfig{
		APIKey:  "test-key",
		Model:   "nova-3",
		BaseURL: server.URL,
	})

	_, err := client.Transcribe(context.Background(), audioPath)
	if err == nil {
		t.Fatal("expected error when Deepgram returns non-200")
	}
}

// A Deepgram error keeps Deepgram's status and error code, never its message
// or body: Deepgram's message is its own text, which can quote what it was
// sent, and the error is logged and kept as the session's refinement error.
func TestADeepgramErrorKeepsOnlyItsStatusAndCode(t *testing.T) {
	const planted = "quokkaplantedroomword"
	audioPath := filepath.Join(t.TempDir(), "session.mp3")
	if err := os.WriteFile(audioPath, []byte("fake-audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"err_code":"INVALID_QUERY_PARAMETER","err_msg":"Could not use ` + planted + `","request_id":"r-1"}`,
		`not JSON: ` + planted,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(body))
		}))
		_, err := NewDeepgramBatchTranscriber(DeepgramBatchConfig{BaseURL: server.URL}).Transcribe(context.Background(), audioPath)
		server.Close()
		if err == nil {
			t.Fatalf("no error from an answer of status 400 with body %s", body)
		}
		if strings.Contains(err.Error(), planted) {
			t.Errorf("the error quotes Deepgram's answer: %v", err)
		}
		if !strings.Contains(err.Error(), "400") {
			t.Errorf("the error %q does not name status 400", err)
		}
		if strings.HasPrefix(body, "{") && !strings.Contains(err.Error(), "INVALID_QUERY_PARAMETER") {
			t.Errorf("the error %q does not name Deepgram's code", err)
		}
	}
}

func TestBatchRefinementReportsDeepgramResponseModel(t *testing.T) {
	const (
		configuredModel = "configured-refinement-model"
		providerModel   = "provider-refinement-model"
	)
	audioPath := filepath.Join(t.TempDir(), "session.mp3")
	if err := os.WriteFile(audioPath, []byte("fake-audio"), 0o644); err != nil {
		t.Fatalf("write audio: %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"metadata": map[string]any{
				"models": []string{"provider-id"},
				"model_info": map[string]any{
					"provider-id": map[string]string{"name": "provider-internal-name", "arch": providerModel},
				},
			},
			"results": map[string]any{
				"channels": []any{map[string]any{
					"alternatives": []any{map[string]string{"transcript": "refined transcript"}},
				}},
			},
		})
	}))
	t.Cleanup(server.Close)

	client := NewDeepgramBatchTranscriber(DeepgramBatchConfig{Model: configuredModel, BaseURL: server.URL})
	result, err := client.Transcribe(context.Background(), audioPath)
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if result.Model != providerModel {
		t.Fatalf("reported model = %q, want provider value %q, not configured %q", result.Model, providerModel, configuredModel)
	}
}

// TestDeepgramResponseModelIsItsOneTranscriptionModel fails if a refinement
// reports any model but the transcription model of Deepgram's answer, accepts
// an answer whose transcription model cannot be told apart, or refuses one
// with an error that quotes Deepgram's strings: the error is logged, and kept
// on GET /api/status when a model pin fails.
func TestDeepgramResponseModelIsItsOneTranscriptionModel(t *testing.T) {
	const (
		transcriptionID = "058450e4-8111-486c-9a37-2fa6fd7b145a"
		detectorID      = "4663b642-2a35-4f64-aead-49bd93f91ec0"
		planted         = "quokka planted room word"
		notPlain        = "deepgram response metadata.model_info names its transcription model in no plain token"
	)
	// The metadata Deepgram answers a refinement's request with: an entity
	// detector, with no arch, beside the transcription model.
	transcription := map[string]string{"name": "general-nova-3", "version": "2026-12-10.24791", "arch": "nova-3"}
	detector := map[string]string{"name": "entity-detector", "version": "2026-10-16.69379"}
	audioPath := filepath.Join(t.TempDir(), "session.mp3")
	if err := os.WriteFile(audioPath, []byte("fake-audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		models  []string
		info    map[string]map[string]string
		want    string
		refusal string
	}{
		{"the transcription model and an entity detector", []string{transcriptionID, detectorID},
			map[string]map[string]string{transcriptionID: transcription, detectorID: detector}, "nova-3", ""},
		{"one arch alone", []string{transcriptionID},
			map[string]map[string]string{transcriptionID: transcription}, "nova-3", ""},
		{"one arch under two ids", []string{"id-1", "id-2"},
			map[string]map[string]string{"id-1": {"arch": "nova-3"}, "id-2": transcription}, "nova-3", ""},
		{"two archs", []string{"id-1", "id-2"},
			map[string]map[string]string{"id-1": {"arch": "nova-3"}, "id-2": {"arch": "nova-2"}}, "",
			"deepgram response must report exactly one transcription model, got 2"},
		{"no arch and one model", []string{"id-1"},
			map[string]map[string]string{"id-1": {"name": "nova-2-example"}}, "nova-2-example", ""},
		{"no arch and one name under two ids", []string{"id-1", "id-2"},
			map[string]map[string]string{"id-1": {"name": "nova-2-example"}, "id-2": {"name": "nova-2-example"}}, "nova-2-example", ""},
		{"no arch and two models", []string{"id-1", "id-2"},
			map[string]map[string]string{"id-1": {"name": "general-nova-3"}, "id-2": {"name": "entity-detector"}}, "",
			"deepgram response names 2 models and none carries an arch in metadata.model_info, so no transcription model can be told apart"},
		{"an auxiliary entry whose id is missing from model_info", []string{transcriptionID, planted},
			map[string]map[string]string{transcriptionID: transcription}, "",
			"deepgram response metadata.models[1] names no model in metadata.model_info"},
		{"no models", nil,
			map[string]map[string]string{transcriptionID: transcription}, "", "deepgram response missing metadata.models"},
		{"an arch in no plain token", []string{"id-1"},
			map[string]map[string]string{"id-1": {"arch": planted}}, "", notPlain},
		{"no arch and a name in no plain token", []string{"id-1"},
			map[string]map[string]string{"id-1": {"name": planted}}, "", notPlain},
		{"an auxiliary name in no plain token beside one arch", []string{transcriptionID, "id-2"},
			map[string]map[string]string{transcriptionID: transcription, "id-2": {"name": planted}}, "nova-3", ""},
		{"an auxiliary entry with no name beside one arch", []string{transcriptionID, "id-2"},
			map[string]map[string]string{transcriptionID: transcription, "id-2": {}}, "nova-3", ""},
		{"no arch and no name", []string{planted},
			map[string]map[string]string{planted: {}}, "",
			"deepgram response metadata.model_info for metadata.models[0] has no model identity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer, err := json.Marshal(map[string]any{
				"metadata": map[string]any{"models": tc.models, "model_info": tc.info},
				"results": map[string]any{"channels": []any{map[string]any{
					"alternatives": []any{map[string]string{"transcript": "hello"}},
				}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(answer)
			}))
			t.Cleanup(server.Close)

			result, err := NewDeepgramBatchTranscriber(DeepgramBatchConfig{Model: "nova-3", BaseURL: server.URL}).Transcribe(context.Background(), audioPath)
			if tc.refusal == "" {
				if err != nil || result.Model != tc.want {
					t.Fatalf("Transcribe = model %q, %v; want model %q", result.Model, err, tc.want)
				}
				return
			}
			if err == nil || err.Error() != tc.refusal {
				t.Fatalf("Transcribe = model %q, %v; want the refusal %q", result.Model, err, tc.refusal)
			}
			deepgramStrings := slices.Clone(tc.models)
			for id, info := range tc.info {
				deepgramStrings = append(deepgramStrings, id)
				for _, value := range info {
					deepgramStrings = append(deepgramStrings, value)
				}
			}
			for _, s := range deepgramStrings {
				if strings.Contains(tc.refusal, s) {
					t.Errorf("the wanted refusal %q quotes Deepgram's %q", tc.refusal, s)
				}
			}
		})
	}
}
