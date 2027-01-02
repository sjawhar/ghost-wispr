package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// unitFunctions is the unit's function set, as main.go builds it
// (voiceFunctions over its Dispatch client and Envoy agents; see
// timelineProductFor), with stand-ins where a config gives no Dispatch token
// or Envoy URL: which dependencies are present decides what the set
// declares, and no function runs here.
func unitFunctions(t *testing.T, cfg *config.Config) []tools.Function {
	t.Helper()
	c := *cfg
	c.DispatchToken = cmp.Or(c.DispatchToken, "unit-function-set")
	c.Voice.DispatchURL = cmp.Or(c.Voice.DispatchURL, "https://dispatch.invalid")
	c.Voice.EnvoyURL = cmp.Or(c.Voice.EnvoyURL, "http://127.0.0.1:9")
	logger := slog.New(slog.DiscardHandler)
	set := voiceFunctions(unitDispatch(&c, logger), timelineNoRecord{}, nil, timelineNoRecord{}, newUnitAgents(&c, &envoyLifetime{}, logger),
		voiceFunctionOptions{projectKeys: func() []string { return []string{"INFRA", "LINUX"} }})
	functions := set.Functions()
	names := make([]string, len(functions))
	for i := range functions {
		names[i] = functions[i].Name
	}
	t.Logf("the unit's %d functions: %s", len(functions), strings.Join(names, " "))
	return functions
}

// TestTheMeetingNamesEveryFunctionOfTheUnit fails if the unit has a function
// that internal/config/meeting.yaml does not name, which no voice would then
// have, or if the file names one the unit does not have.
func TestTheMeetingNamesEveryFunctionOfTheUnit(t *testing.T) {
	meeting, _, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range unitFunctions(t, &meeting) {
		names = append(names, f.Name)
	}
	slices.Sort(names)
	if want := slices.Sorted(slices.Values(meeting.Voice.Tools)); len(want) == 0 || !slices.Equal(names, want) {
		t.Fatalf("the unit has the functions %q, and the voice of a meeting is given %q: name each in internal/config/meeting.yaml", names, want)
	}
}

// keywordsOutside lists each keyword of each function's parameters that is
// not in set, as "function: where: keyword", and each property that is not a
// schema object. Every object reached through properties is a schema; the
// value of every other keyword is data, which a keyword outside the set
// already reports. Parameters left empty are tools' {} (dgagent's
// noParameters).
func keywordsOutside(functions []tools.Function, set []string) []string {
	var out []string
	var walk func(fn, where string, schema map[string]any)
	walk = func(fn, where string, schema map[string]any) {
		for _, keyword := range slices.Sorted(maps.Keys(schema)) {
			if !slices.Contains(set, keyword) {
				out = append(out, fmt.Sprintf("%s: %s: %s", fn, where, keyword))
				continue
			}
			if keyword != "properties" {
				continue
			}
			properties, ok := schema[keyword].(map[string]any)
			if !ok {
				out = append(out, fmt.Sprintf("%s: %s: properties is not an object", fn, where))
				continue
			}
			for name, v := range properties {
				property, ok := v.(map[string]any)
				if !ok {
					out = append(out, fmt.Sprintf("%s: property %q is not a schema object", fn, name))
					continue
				}
				walk(fn, fmt.Sprintf("property %q", name), property)
			}
		}
	}
	for i := range functions {
		f := &functions[i]
		if len(f.Parameters) == 0 {
			continue
		}
		var schema map[string]any
		if err := json.Unmarshal(f.Parameters, &schema); err != nil {
			out = append(out, fmt.Sprintf("%s: the parameters are not a JSON object: %v", f.Name, err))
			continue
		}
		walk(f.Name, "the schema", schema)
	}
	return out
}

// TestTheUnitsFunctionsUseGeminisKeywords fails if a schema of the unit's
// function set, built as main.go builds it from the Pi's config, uses a
// keyword outside the closed set a google think entry carries
// (dgagent.GeminiKeywords). The Deepgram voice refuses such Settings, so a new
// function with another keyword fails here, in CI, rather than in the room.
// It fails too if the Deepgram voice does not open with the set, or its
// google entry does not declare all 14 functions without
// additionalProperties.
func TestTheUnitsFunctionsUseGeminisKeywords(t *testing.T) {
	cfg, _, err := config.Load(filepath.Join("..", "..", "deploy", "pi", "files", "ghost-wispr.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	functions := unitFunctions(t, &cfg)
	set := dgagent.GeminiKeywords()
	if out := keywordsOutside(functions, set); len(out) > 0 {
		t.Fatalf("the unit's functions use keywords outside the set a google think entry carries (%s):\n%s", strings.Join(set, ", "), strings.Join(out, "\n"))
	}
	t.Run("the Deepgram voice opens with them", func(t *testing.T) {
		settings, err := openDeepgramWith(t, functions)
		if err != nil {
			t.Fatalf("the Deepgram voice did not open with the unit's functions: %v", err)
		}
		google := 0
		for _, think := range settings.Agent.Think {
			if think.Provider.Type != "google" {
				continue
			}
			google++
			if len(think.Functions) != len(functions) {
				t.Errorf("the google entry declares %d functions, want %d", len(think.Functions), len(functions))
			}
			for _, f := range think.Functions {
				if strings.Contains(string(f.Parameters), `"additionalProperties":`) {
					t.Errorf("the google entry's %s carries the keyword additionalProperties: %s", f.Name, f.Parameters)
				}
			}
		}
		if google != 1 {
			t.Fatalf("the Settings carry %d google think entries, want 1", google)
		}
	})
	t.Run("control: a function with a keyword outside the set", func(t *testing.T) {
		planted := tools.Function{Name: "planted", Parameters: json.RawMessage(`{"type":"object","properties":{"tags":{"type":"array","items":{"type":"string"}},"kind":{"type":"string","enum":["a"]}},"additionalProperties":false}`)}
		out := keywordsOutside(slices.Concat(functions, []tools.Function{planted}), set)
		want := []string{`planted: property "kind": enum`, `planted: property "tags": items`}
		slices.Sort(out)
		if !slices.Equal(out, want) {
			t.Fatalf("the check reports %q for the planted function, want %q", out, want)
		}
	})
}

// openDeepgramWith opens the Deepgram voice over a test server with
// functions, and returns the Settings it sent, or Open's error. The wait ends
// when Open returns or fails, before or after it connects; dgagenttest.Wait
// only guards a hang.
func openDeepgramWith(t *testing.T, functions []tools.Function) (dgagenttest.SettingsMessage, error) {
	t.Helper()
	srv := dgagenttest.NewServer(t)
	v, err := dgagent.New(&dgagent.Config{APIKey: "k", URL: srv.URL(), OpenBound: dgagenttest.NoOpenBound})
	if err != nil {
		t.Fatal(err)
	}
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, context.Canceled }})
	t.Cleanup(func() { _ = out.Close() })
	opened := make(chan error, 1)
	var conv voice.Conversation
	go func() {
		var err error
		conv, err = v.Open(t.Context(), &voice.Start{SessionID: "unit-functions", Out: out, Functions: functions})
		opened <- err
	}()
	conn, err := srv.ConnectionOrError(t, opened)
	if err != nil {
		return dgagenttest.SettingsMessage{}, err
	}
	if conn == nil {
		t.Fatal("the Deepgram voice's Open returned before a session connected")
	}
	settings := conn.Start(t)
	select {
	case err := <-opened:
		if err != nil {
			return settings, err
		}
	case <-time.After(dgagenttest.Wait):
		t.Fatal("the Deepgram voice did not return from Open after SettingsApplied")
	}
	t.Cleanup(func() { _ = conv.Close() })
	return settings, nil
}

// TestTheDeepgramOpenCheckEndsWithARefusal fails if the open that
// TestTheUnitsFunctionsUseGeminisKeywords checks waits out its guard when the
// Deepgram voice refuses the functions before it connects: the wait must end
// with the refusal.
func TestTheDeepgramOpenCheckEndsWithARefusal(t *testing.T) {
	refused := []tools.Function{{Name: "refused", Description: "A function a google think entry cannot declare.", Parameters: json.RawMessage(`{"type":"object","properties":{"kind":{"type":"string","enum":["a"]}}}`)}}
	if _, err := openDeepgramWith(t, refused); err == nil || !strings.Contains(err.Error(), `"enum"`) {
		t.Fatalf("the open ended with %v, want the refusal of the enum keyword", err)
	}
}
