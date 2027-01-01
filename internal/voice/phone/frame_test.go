package phone

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// shape is the JSON text's field paths with their types, in the order they
// are encoded: "session.model string". Array elements are [0], [1], ….
func shape(t *testing.T, raw []byte) []string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out []string
	var walk func(path string) error
	walk = func(path string) error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch v := tok.(type) {
		case json.Delim:
			switch v {
			case '{':
				if path != "" {
					out = append(out, path+" object")
				}
				for dec.More() {
					key, err := dec.Token()
					if err != nil {
						return err
					}
					p := key.(string)
					if path != "" {
						p = path + "." + p
					}
					if err := walk(p); err != nil {
						return err
					}
				}
				_, err = dec.Token()
				return err
			case '[':
				out = append(out, path+" array")
				for i := 0; dec.More(); i++ {
					if err := walk(fmt.Sprintf("%s[%d]", path, i)); err != nil {
						return err
					}
				}
				_, err = dec.Token()
				return err
			}
		case string:
			out = append(out, path+" string")
		case json.Number:
			out = append(out, path+" number")
		case bool:
			out = append(out, path+" boolean")
		case nil:
			out = append(out, path+" null")
		}
		return nil
	}
	if err := walk(""); err != nil {
		t.Fatalf("the frame is not JSON: %v", err)
	}
	return out
}

// TestTheFirstFrameHasTheStructureTheGatewayExpects fails if the first frame
// Ghost Wispr's GPT-Live client encodes for the phone voice, with no earlier
// turns and with some, has other field names, types or order than the ones
// sent to the model gateway's owner (INFRA-5156) from the source. It runs
// the real encoder against the stand-in server: no network.
func TestTheFirstFrameHasTheStructureTheGatewayExpects(t *testing.T) {
	head := []string{
		"type string",
		"session object",
		"session.model string",
		"session.instructions string",
		"session.store boolean",
		"session.delegation object",
		"session.delegation.type string",
		"session.delegation.responses object",
		"session.delegation.responses.model string",
		"session.delegation.responses.instructions string",
		"session.delegation.responses.tools array",
		"session.delegation.responses.tools[0] object",
		"session.delegation.responses.tools[0].type string",
		"session.delegation.responses.tools[1] object",
		"session.delegation.responses.tools[1].type string",
		"session.delegation.responses.tools[1].name string",
		"session.delegation.responses.tools[1].description string",
		"session.delegation.responses.tools[1].parameters object",
		"session.delegation.responses.tools[1].parameters.type string",
		"session.delegation.responses.tools[1].parameters.properties object",
		"session.delegation.responses.tool_choice string",
		"session.delegation.responses.parallel_tool_calls boolean",
		"session.delegation.responses.reasoning object",
		"session.delegation.responses.reasoning.effort string",
		"session.delegation.responses.service_tier string",
		"session.audio object",
		"session.audio.format object",
		"session.audio.format.type string",
		"session.audio.format.rate number",
	}
	input := []string{
		"session.input array",
		"session.input[0] object",
		"session.input[0].type string",
		"session.input[0].role string",
		"session.input[0].content array",
		"session.input[0].content[0] object",
		"session.input[0].content[0].type string",
		"session.input[0].content[0].text string",
	}
	for _, tc := range []struct {
		name  string
		turns []voice.SeedTurn
		want  []string
	}{
		{"no earlier turns", nil, head},
		{"earlier turns", []voice.SeedTurn{{Role: "user", Text: "What waits for me?", At: time.Now()}}, append(append([]string{}, head...), input...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := gptlivetest.NewServer(t)
			v, err := gptlive.New(&gptlive.Config{URL: server.URL(), Model: "gpt-live-1.1", BackendModel: "gpt-6-luna", OpenBound: gptlivetest.NoOpenBound,
				Token: func(context.Context) (string, error) { return "access-token", nil }, Instructions: "You are Wispr, on a phone call.", BackendInstructions: "You are Wispr, on a phone call."})
			if err != nil {
				t.Fatal(err)
			}
			speaker := NewSpeaker(func(bool, []byte) error { return nil })
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return speaker, SpeakerRate, nil }})
			defer func() { _ = out.Close() }()
			start := &voice.Start{SessionID: "phone-test", Seed: voice.Seed{Turns: tc.turns}, Audio: make(chan audio.Frame), Out: out,
				Functions: []tools.Function{{Name: "inbox", Description: "List the asks.", Parameters: json.RawMessage(`{"type":"object","properties":{}}`)}}}
			opened := make(chan voice.Conversation, 1)
			go func() {
				conv, err := v.Open(t.Context(), start)
				if err != nil {
					t.Error(err)
				}
				opened <- conv
			}()
			conn := server.Connection(t)
			event := conn.Start(t)
			if conv := <-opened; conv != nil {
				defer func() { _ = conv.Close() }()
			}
			got := shape(t, event.Raw)
			if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Fatalf("the first frame's structure is\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
			if !bytes.HasSuffix(bytes.TrimRight(event.Raw, "\n"), []byte("}")) {
				t.Fatalf("the first frame is not one JSON object: %q", event.Raw)
			}
		})
	}
}
