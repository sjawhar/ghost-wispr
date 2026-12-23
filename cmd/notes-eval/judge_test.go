package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/llm"
)

// modelClient is a model that answers every JSON call with answer, or fails
// with err, and keeps the messages and schema of each call.
type modelClient struct {
	answer  string
	err     error
	mu      sync.Mutex
	sent    []llm.Message
	schemas []map[string]any
}

func (m *modelClient) Complete(context.Context, []llm.Message) (string, error) {
	return "", errors.New("the judge asks for JSON")
}

func (m *modelClient) CompleteJSON(_ context.Context, messages []llm.Message, schema map[string]any) (json.RawMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, messages...)
	m.schemas = append(m.schemas, schema)
	if m.err != nil {
		return nil, m.err
	}
	return json.RawMessage(m.answer), nil
}

// TestTheJudgeComparesTheTwoEntries fails if the judge's user message does
// not hold the listed entry's and the notes entry's words and each one's
// kind (the system prompt names every kind, so it cannot show which); if
// its answer is not read as its verdict; or if its JSON schema is not the
// fixed {same, why} shape.
func TestTheJudgeComparesTheTwoEntries(t *testing.T) {
	for _, c := range []struct {
		listedKind, notesKind kind
		answer                string
		same                  bool
	}{
		{kindAction, kindAction, `{"same": true, "why": "Both are the map of the spring beds."}`, true},
		{kindDecision, kindDecision, `{"same": false, "why": "One is about soil tests, the other about the tomato beds."}`, false},
		{kindAction, kindQuestion, `{"same": true, "why": "Finding out is the deliverable."}`, true},
		{kindDecision, kindQuestion, `{"same": false, "why": "Another matter."}`, false},
	} {
		name := string(c.listedKind) + " and " + string(c.notesKind)
		model := &modelClient{answer: c.answer}
		got, err := (&judge{client: model}).same(t.Context(), c.listedKind, c.notesKind, "Draw the planting map for the spring beds", "Map the spring beds")
		if err != nil || got != c.same {
			t.Fatalf("%s: verdict %v (%v); want %v", name, got, err, c.same)
		}
		var user string
		for _, m := range model.sent {
			if m.Role == "user" {
				user += m.Content
			}
		}
		for _, want := range [][]string{{listedPrefix, "Draw the planting map for the spring beds"}, {notesPrefix, "Map the spring beds"}, {"list", string(c.listedKind)}, {"notes", string(c.notesKind)}} {
			if !lineWith(user, want...) {
				t.Errorf("%s: no line of the judge's user message holds %q; it read:\n%s", name, want, user)
			}
		}
		props, _ := model.schemas[0]["properties"].(map[string]any)
		if len(props) != 2 || props["same"] == nil || props["why"] == nil || model.schemas[0]["additionalProperties"] != false {
			t.Errorf("%s: schema %v; want the fixed {same, why} object", name, model.schemas[0])
		}
	}
}

// TestAJudgeAnswerThatIsNoVerdictIsRefused fails if the judge takes as a
// verdict an answer that is not exactly one {same, why} object with a
// reason, or a model error; the error must not carry a transport error's
// URL, which can hold a key.
func TestAJudgeAnswerThatIsNoVerdictIsRefused(t *testing.T) {
	for _, c := range []struct {
		name   string
		answer string
	}{
		{"prose", "Probably the same."},
		{"no same", `{"why": "Both are the plan."}`},
		{"no reason", `{"same": true, "why": " "}`},
		{"another field", `{"same": true, "why": "Same.", "confidence": 0.9}`},
		{"two objects", `{"same": true, "why": "Same."} {"same": false, "why": "No."}`},
		{"a trailing brace", `{"same": true, "why": "Same."}}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got, err := (&judge{client: &modelClient{answer: c.answer}}).same(t.Context(), kindAction, kindAction, "a", "b"); err == nil {
				t.Errorf("the answer %q was read as the verdict %v; want no verdict", c.answer, got)
			}
		})
	}
	t.Run("control: one verdict object", func(t *testing.T) {
		if got, err := (&judge{client: &modelClient{answer: ` {"same": true, "why": "Same."}` + "\n"}}).same(t.Context(), kindAction, kindAction, "a", "b"); err != nil || !got {
			t.Errorf("verdict %v (%v); want the same", got, err)
		}
	})
	t.Run("a model error loses its URL", func(t *testing.T) {
		_, err := (&judge{client: &modelClient{err: transportError("https://generativelanguage.example/v1?key=AIza-secret")}}).same(t.Context(), kindAction, kindAction, "a", "b")
		if err == nil || strings.Contains(err.Error(), "AIza-secret") {
			t.Errorf("the error is %v; want one without the URL's key", err)
		}
	})
}

// transportError is the error an HTTP client gives when it cannot reach u.
func transportError(u string) error {
	return &url.Error{Op: "Post", URL: u, Err: errors.New("connection refused")}
}
