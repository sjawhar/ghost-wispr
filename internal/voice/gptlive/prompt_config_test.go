package gptlive

import (
	"slices"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// TestConfiguredInstructionsKeepTheEngineRulesInOrder fails if a configured
// value does not give exactly the configured text, then the engine's own
// rules in their order (GPT-Live's ending with tools.WriteControlGuidance;
// the backend's before its routes to the functions), or if either lacks this
// voice's text for a request that names no project, or if the backend's
// file_issue is declared without that text.
func TestConfiguredInstructionsKeepTheEngineRulesInOrder(t *testing.T) {
	runParallel(t)
	const live, backend = "PHONE-LIVE", "PHONE-BACKEND"
	if got, want := liveInstructionsWith(live), live+"\n\n"+liveEngine; got != want {
		t.Errorf("GPT-Live's instructions = %q, want %q", got, want)
	}
	if !strings.HasSuffix(liveInstructionsWith(live), tools.WriteControlGuidance) {
		t.Error("GPT-Live's configured instructions lose tools.WriteControlGuidance")
	}
	functions := []tools.Function{{Name: "comment"}, {Name: "file_issue"}}
	want := strings.Join(append(append([]string{backend}, backendEngine...), tools.Routing(functions, tools.ProjectGuidance)...), "\n")
	if got := backendInstructionsWith(backend, functions); got != want {
		t.Errorf("the backend's instructions = %q, want %q", got, want)
	}
	for name, prompt := range map[string]string{"GPT-Live's": liveInstructionsWith(live), "the backend's": backendInstructionsWith(backend, functions)} {
		if !strings.Contains(prompt, tools.ProjectGuidance) {
			t.Errorf("%s instructions lack tools.ProjectGuidance: %q", name, prompt)
		}
	}
	declared := delegationTools(tools.New(&tools.Config{Writer: struct{ tools.Writer }{}}).Functions())
	if i := slices.IndexFunc(declared, func(d tool) bool { return d.Name == "file_issue" }); i < 0 || !strings.Contains(declared[i].Description, tools.ProjectGuidance) {
		t.Errorf("the backend's file_issue is not declared with tools.ProjectGuidance: %+v", declared)
	}
	if got, want := liveInstructionsWith(""), liveMeeting+"\n\n"+liveEngine; got != want || got != liveInstructions {
		t.Error("control: the unset value does not give the meeting voice's own text followed by the engine's")
	}
}
