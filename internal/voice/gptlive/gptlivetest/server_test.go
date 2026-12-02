package gptlivetest

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gorilla/websocket"
)

func TestFunctionCallSendsArgumentJSONAsAString(t *testing.T) {
	server := NewServer(t)
	client, response, err := websocket.DefaultDialer.Dial(server.URL(), http.Header{"Authorization": {"Bearer access-token"}})
	if err != nil {
		t.Fatal(err)
	}
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	defer func() { _ = client.Close() }()
	conn := server.Connection(t)
	const args = `{"query":"a \"quoted\" question\nwith Unicode 界"}`
	conn.FunctionCall("delegation-1", "call-1", "dispatch_search", json.RawMessage(args))
	var envelope struct {
		Type         string `json:"type"`
		DelegationID string `json:"delegation_id"`
		Event        struct {
			Type string `json:"type"`
			Item struct {
				Type      string `json:"type"`
				Arguments string `json:"arguments"`
			} `json:"item"`
		} `json:"event"`
	}
	if err := client.ReadJSON(&envelope); err != nil {
		t.Fatalf("function arguments must be a JSON string, not an object: %v", err)
	}
	if envelope.Type != "response.event" || envelope.DelegationID != "delegation-1" || envelope.Event.Type != "response.output_item.done" || envelope.Event.Item.Type != "function_call" || envelope.Event.Item.Arguments != args {
		t.Fatalf("function call wire envelope = %+v", envelope)
	}
}

func TestDecoderRejectsInvalidOutputsAndMissingNullDelegation(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		valid     bool
	}{
		{"output control", `{"type":"response.item.create","item":{"type":"function_call_output","call_id":"call","output":"result"}}`, true},
		{"wrong output discriminator", `{"type":"response.item.create","item":{"type":"function_call","call_id":"call","output":"result"}}`, false},
		{"missing output", `{"type":"response.item.create","item":{"type":"function_call_output","call_id":"call"}}`, false},
		{"extra output field", `{"type":"response.item.create","item":{"type":"function_call_output","call_id":"call","output":"result","name":"tool"}}`, false},
		{"null control", `{"type":"session.thinking.append","delegation_id":null,"content":"context"}`, true},
		{"omitted delegation", `{"type":"session.thinking.append","content":"context"}`, false},
		{"non-null delegation", `{"type":"session.thinking.append","delegation_id":"delegation","content":"context"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeClientEvent([]byte(tc.raw))
			if (err == nil) != tc.valid {
				t.Fatalf("decode valid=%t error=%v, want valid=%t", err == nil, err, tc.valid)
			}
		})
	}
}
