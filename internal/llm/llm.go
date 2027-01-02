package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/providers"
)

const ModelNotReportedByProvider = "not reported by provider"

// maxAnswerTokens caps the tokens of an answer the OpenAI and Anthropic
// clients ask for; Anthropic's Messages API needs a cap, and its client has
// always sent this one. Without a cap, claude-haiku-4-5 through the model
// gateway's OpenAI API wrote one summary of 64,529 characters, ".jl"
// repeated, for 6 min 42 s.
const maxAnswerTokens = 8192

// reported is the model a client's answers name, which a summary records
// as its model.
type reported struct {
	mu    sync.RWMutex
	model string
}

// ReportedModel returns the model the latest successful answer named,
// ModelNotReportedByProvider when it named none, and "" before any answer.
// The configured model never stands in for one: a gateway may serve a
// request under another name.
func (r *reported) ReportedModel() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.model
}

func (r *reported) record(model string) {
	model = strings.TrimSpace(model)
	if model == "" {
		model = ModelNotReportedByProvider
	}
	r.mu.Lock()
	r.model = model
	r.mu.Unlock()
}

type Message struct {
	Role    string
	Content string
}

type Client interface {
	Complete(ctx context.Context, messages []Message) (string, error)
	CompleteJSON(ctx context.Context, messages []Message, schema map[string]any) (json.RawMessage, error)
}

// Option is an optional setting of every request a Client makes.
type Option func(*settings)

// settings are the optional settings of a client's requests.
type settings struct {
	// temperature is the sampling temperature each request asks at; nil
	// sends none, so the model answers at its provider's default.
	temperature *float32
	// effort is the reasoning effort each request asks for; "" sends none,
	// so the model reasons at its own default.
	effort string
}

// WithTemperature has every request of the client ask at temperature t. A
// client built without it sends no temperature at all, and the model answers
// at its provider's default.
func WithTemperature(t float32) Option {
	return func(s *settings) { s.temperature = &t }
}

// WithReasoningEffort has every request of an OpenAI API client ask for
// reasoning effort e, such as low. The clients of the other APIs do not send
// it.
func WithReasoningEffort(e string) Option {
	return func(s *settings) { s.effort = e }
}

// NewClient returns the client of model on provider p, by the wire API p
// speaks: the OpenAI API's chat completions, Anthropic's Messages API, or
// Gemini on Vertex AI or the Gemini API. Every request goes to p's base URL
// and carries p's credential, and the settings opts give.
func NewClient(p *providers.Provider, model string, opts ...Option) (Client, error) {
	var s settings
	for _, o := range opts {
		o(&s)
	}
	switch p.API {
	case config.APIOpenAI:
		return newOpenAIClient(p, model, s), nil
	case config.APIAnthropic:
		return newAnthropicClient(p, model, s), nil
	case config.APIVertex, config.APIGemini:
		return newGeminiClient(p, model, s)
	default:
		return nil, fmt.Errorf("provider %q speaks the %s API; a text client needs openai, anthropic, vertex or gemini", p.Name, p.API)
	}
}

// JSONSchema builds a JSON Schema object for use with CompleteJSON.
// It creates an object schema with the given properties (each mapping name to type string).
// All properties are marked as required.
func JSONSchema(properties map[string]string) map[string]any {
	props := make(map[string]any, len(properties))
	required := make([]string, 0, len(properties))
	for name, typ := range properties {
		props[name] = map[string]any{"type": typ}
		required = append(required, name)
	}
	sort.Strings(required)
	return map[string]any{
		"type":                 "object",
		"properties":           props,
		"required":             required,
		"additionalProperties": false,
	}
}
