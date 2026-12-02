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
