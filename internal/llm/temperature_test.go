package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/providers"
)

// bodies keeps the JSON body of each request a fake provider was sent.
type bodies struct {
	mu   sync.Mutex
	sent []map[string]any
}

func (b *bodies) record(t *testing.T, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("read the request body: %v", err)
		return
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Errorf("the request body is no JSON object (%v): %s", err, raw)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sent = append(b.sent, body)
}

func (b *bodies) all() []map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sent
}

// temperatureOf is the temperature a request body asks at, by its API's
// place for it: the top level of a chat completion and of a message,
// generationConfig of a Gemini call; ok is false when the body sends none.
// A Gemini body with a temperature at its top level is reported as sent
// too, wherever it stands.
func temperatureOf(api string, body map[string]any) (value any, ok bool) {
	if value, ok := body["temperature"]; ok {
		return value, true
	}
	if api == config.APIVertex || api == config.APIGemini {
		generation, _ := body["generationConfig"].(map[string]any)
		value, ok := generation["temperature"]
		return value, ok
	}
	return nil, false
}

// TestAClientAsksNoTemperatureUnlessGivenOne fails if a client of any wire
// API, built as every caller but the replay's judge builds it (no
// WithTemperature), sends a temperature at all, 0 included, in Complete or
// CompleteJSON: each caller has always run at its provider's default. It
// also fails if a client given WithTemperature, 0 or 0.25, does not send
// that temperature in both calls, on the OpenAI API (where go-openai leaves
// out a 0, so 0 goes as the smallest float32), Anthropic's Messages API,
// Vertex AI and the Gemini API.
func TestAClientAsksNoTemperatureUnlessGivenOne(t *testing.T) {
	providersOf := []struct {
		api      string
		provider func(t *testing.T, url string) *providers.Provider
		answer   func(w http.ResponseWriter, text string)
	}{
		{config.APIOpenAI, func(t *testing.T, url string) *providers.Provider {
			return gatewayProvider(t, config.APIOpenAI, url+"/v1", &idTokens{})
		}, chatCompletion},
		{config.APIAnthropic, func(t *testing.T, url string) *providers.Provider { return keyProvider(t, config.APIAnthropic, url) }, anthropicMessage},
		{config.APIVertex, func(t *testing.T, url string) *providers.Provider { return vertexProvider(t, url, "us-central1") }, geminiAnswer},
		{config.APIGemini, func(t *testing.T, url string) *providers.Provider { return keyProvider(t, config.APIGemini, url) }, geminiAnswer},
	}
	for _, p := range providersOf {
		for _, c := range []struct {
			name string
			opts []Option
			want *float64 // nil: no temperature sent
		}{
			{"no temperature", nil, nil},
			{"temperature 0", []Option{WithTemperature(0)}, new(float64)},
			{"temperature 0.25", []Option{WithTemperature(0.25)}, func() *float64 { v := 0.25; return &v }()},
		} {
			t.Run(fmt.Sprintf("%s, %s", p.api, c.name), func(t *testing.T) {
				var got bodies
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					got.record(t, r)
					p.answer(w, `{"answer":"ok"}`)
				}))
				defer srv.Close()
				client, err := NewClient(p.provider(t, srv.URL), "model-x", c.opts...)
				if err != nil {
					t.Fatal(err)
				}
				messages := []Message{{Role: "system", Content: "Answer briefly."}, {Role: "user", Content: "ping"}}
				if _, err := client.Complete(context.Background(), messages); err != nil {
					t.Fatalf("Complete: %v", err)
				}
				if _, err := client.CompleteJSON(context.Background(), messages, JSONSchema(map[string]string{"answer": "string"})); err != nil {
					t.Fatalf("CompleteJSON: %v", err)
				}
				sent := got.all()
				if len(sent) != 2 {
					t.Fatalf("%d requests, want 2", len(sent))
				}
				for i, call := range []string{"Complete", "CompleteJSON"} {
					value, ok := temperatureOf(p.api, sent[i])
					switch {
					case c.want == nil && ok:
						t.Errorf("%s sent temperature %v; a client given none must send none", call, value)
					case c.want != nil && !ok:
						t.Errorf("%s sent no temperature; want %v", call, *c.want)
					case c.want != nil:
						if f, isNumber := value.(float64); !isNumber || math.Abs(f-*c.want) > 1e-6 {
							t.Errorf("%s sent temperature %v; want %v", call, value, *c.want)
						}
					}
				}
			})
		}
	}
}

// TestAnOpenAIClientAsksTheEffortItIsGiven fails if an OpenAI API client given
// WithReasoningEffort does not send it in Complete and CompleteJSON, or if one
// given none sends one: a model with no reasoning refuses the field.
func TestAnOpenAIClientAsksTheEffortItIsGiven(t *testing.T) {
	for _, c := range []struct {
		opts []Option
		want any
	}{
		{nil, nil},
		{[]Option{WithReasoningEffort("medium")}, "medium"},
	} {
		var got bodies
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got.record(t, r)
			chatCompletion(w, `{"answer":"ok"}`)
		}))
		client, err := NewClient(gatewayProvider(t, config.APIOpenAI, srv.URL+"/v1", &idTokens{}), "model-x", c.opts...)
		if err != nil {
			t.Fatal(err)
		}
		messages := []Message{{Role: "user", Content: "ping"}}
		if _, err := client.Complete(context.Background(), messages); err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if _, err := client.CompleteJSON(context.Background(), messages, JSONSchema(map[string]string{"answer": "string"})); err != nil {
			t.Fatalf("CompleteJSON: %v", err)
		}
		srv.Close()
		sent := got.all()
		if len(sent) != 2 || sent[0]["reasoning_effort"] != c.want || sent[1]["reasoning_effort"] != c.want {
			t.Errorf("sent %v; want reasoning_effort %v in both requests", sent, c.want)
		}
	}
}
