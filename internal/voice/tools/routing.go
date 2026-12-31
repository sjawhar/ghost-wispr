package tools

import "strings"

// Routing is what a voice's instructions say of the functions it was given:
// where work goes that needs one of them, how a requested write starts when a
// write or undo is declared, and, for each capability whose function is not
// declared, that Wispr cannot do it yet. Both voices build their instructions
// with it from Start.Functions, so no voice names a function it was not given.
// projectGuidance is the voice's own text for a request that names no project:
// ProjectGuidance or DeepgramProjectGuidance.
func Routing(functions []Function, projectGuidance string) []string {
	declared := declaredNames(functions)
	var lines []string
	if declared["file_issue"] {
		lines = append(lines,
			"For work that is too long for the meeting, use file_issue.",
			IssueGuidance+" "+projectGuidance)
	}
	writes := declared["file_issue"] || declared["comment"] || declared["ask_person"] || declared["put_notes"]
	if writes || declared["undo"] {
		lines = append(lines, WriteGuidance)
	}
	if !writes {
		lines = append(lines, "Wispr cannot yet write to Dispatch.")
	}
	if declared["agents"] && declared["ask_agent"] && declared["tell_agent"] {
		lines = append(lines, "For work owned by an agent, use agents, ask_agent, tell_agent.")
	}
	if !declared["ask_agent"] {
		lines = append(lines, "Wispr cannot yet message an agent.")
	}
	if handOff := HandOff(functions); handOff != "" {
		question := "any question of code or GitHub"
		if declared["github_file"] || declared["github_pulls"] || declared["github_pull"] || declared["github_commits"] {
			question = "a question that needs a code search"
		}
		lines = append(lines, "For "+question+", use "+handOff+".")
	}
	return lines
}

// HandOff is where a question Wispr cannot answer with its own functions
// leaves the meeting, as a route of the instructions: to the agent that owns
// the work through ask_agent, to a new issue through file_issue, or either;
// "" when neither function is declared.
func HandOff(functions []Function) string {
	declared := declaredNames(functions)
	routes := make([]string, 0, 2)
	if declared["ask_agent"] {
		routes = append(routes, "ask_agent to reach the agent that owns the work")
	}
	if declared["file_issue"] {
		routes = append(routes, "file_issue so it becomes an issue")
	}
	return strings.Join(routes, ", or ")
}

func declaredNames(functions []Function) map[string]bool {
	declared := make(map[string]bool, len(functions))
	for i := range functions {
		declared[functions[i].Name] = true
	}
	return declared
}
