package gptlive_test

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

var promptFunctionName = regexp.MustCompile(`\b[a-z]+(?:_[a-z]+)+\b|\bagents\b`)

func checkPromptRoutes(prompt string, functions []tools.Function) error {
	declared := make(map[string]bool, len(functions))
	for _, function := range functions {
		declared[function.Name] = true
	}
	for _, name := range promptFunctionName.FindAllString(prompt, -1) {
		if !declared[name] {
			return fmt.Errorf("backend instructions name undeclared function %q", name)
		}
	}
	if !declared["file_issue"] && strings.Contains(prompt, "becomes an issue") {
		return fmt.Errorf("backend instructions retain stale routing phrase %q without file_issue", "becomes an issue")
	}
	writes := declared["file_issue"] || declared["comment"] || declared["ask_person"] || declared["put_notes"]
	for _, capability := range []struct {
		available bool
		refusal   string
	}{
		{writes, "Wispr cannot yet write to Dispatch."},
		{declared["ask_agent"], "Wispr cannot yet message an agent."},
	} {
		want := 1
		if capability.available {
			want = 0
		}
		if got := strings.Count(prompt, capability.refusal); got != want {
			return fmt.Errorf("backend instructions contain %q %d times, want %d", capability.refusal, got, want)
		}
	}
	return nil
}

func TestPromptRouteControlsRejectUndeclaredAndStaleInstructions(t *testing.T) {
	gptlive.RunParallel(t)
	functions := []tools.Function{function("agents"), function("ask_agent"), function("tell_agent")}
	const valid = "Wispr cannot yet write to Dispatch. For any question of code or GitHub, use ask_agent to reach the agent that owns the work."
	for _, tc := range []struct{ name, prompt, want string }{
		{"undeclared function", valid + " Use file_issue.", "file_issue"},
		{"unknown function", valid + " Use undeclared_route.", "undeclared_route"},
		{"stale issue routing", valid + " The question becomes an issue.", "becomes an issue"},
		{"missing refusal", "Use ask_agent.", "Wispr cannot yet write to Dispatch."},
		{"duplicate refusal", valid + " Wispr cannot yet write to Dispatch.", "Wispr cannot yet write to Dispatch."},
		{"control: declared agent route", valid, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkPromptRoutes(tc.prompt, functions)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("route control = %v, want a failure naming %q", err, tc.want)
			}
		})
	}
}
