package gptlive_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
)

func TestFunctionCallsAreLoggedAtArrivalWithoutArguments(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	conversation, conn, _, _ := open(t, function("dispatch_search"))
	defer closeConversation(t, conversation)
	conn.DelegationCreated("delegation", "response")
	conn.ResponseCreated("delegation", "response")
	before := time.Now()
	conn.FunctionCall("delegation", "valid", "dispatch_search", json.RawMessage(`{"query":"redwood-marker"}`))
	waitEvent(t, conversation, voice.Call)
	conn.FunctionCall("delegation", "unknown", "not_declared", json.RawMessage(`{"text":"redwood-marker"}`))
	waitEvent(t, conversation, voice.Err)
	after := time.Now()

	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	var found []string
	for _, line := range lines {
		if strings.Contains(line, "redwood-marker") {
			t.Fatalf("function arguments reached logs: %s", line)
		}
		var row struct {
			Message string    `json:"msg"`
			Level   string    `json:"level"`
			Name    string    `json:"name"`
			At      time.Time `json:"at"`
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatalf("invalid log line %q: %v", line, err)
		}
		if row.Message != "gptlive function call" {
			continue
		}
		if row.Level != "INFO" || row.At.Before(before) || row.At.After(after) {
			t.Fatalf("call log level or arrival time: %+v", row)
		}
		found = append(found, row.Name)
	}
	if len(found) != 2 || found[0] != "dispatch_search" || found[1] != "not_declared" {
		t.Fatalf("logged calls = %v, want both names in arrival order", found)
	}
}

func TestDuplicateFunctionItemsReachTheToolBoundary(t *testing.T) {
	gptlive.RunParallel(t)
	conversation, conn, _, _ := open(t, function("ask_person"))
	defer closeConversation(t, conversation)
	conn.DelegationCreated("delegation", "response")
	conn.ResponseCreated("delegation", "response")
	for range 2 {
		conn.FunctionCall("delegation", "same-call", "ask_person", json.RawMessage(`{"person":"Sam"}`))
	}
	first := waitEvent(t, conversation, voice.Call)
	second := waitEvent(t, conversation, voice.Call)
	if first.Call.ID != "same-call" || second.Call.ID != "same-call" {
		t.Fatalf("duplicate items became calls %q and %q", first.Call.ID, second.Call.ID)
	}
}
