package tools

// Routing is what a voice's instructions say of the functions it was given:
// where work goes that needs one of them, how a requested write starts when a
// write or undo is declared, the meeting practices when their functions are
// declared, and, for each capability whose function is not declared, that
// Wispr cannot do it yet. Both voices build their instructions with it from
// Start.Functions, so no voice names a function it was not given.
func Routing(functions []Function) []string {
	declared := declaredNames(functions)
	var lines []string
	if declared["file_issue"] {
		lines = append(lines, IssueOnRequest)
	}
	writes := declared["file_issue"] || declared["comment"] || declared["ask_person"] || declared["put_notes"] || declared["file_item"]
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
	if declared["meeting_issue"] {
		lines = append(lines, "For the issue a meeting is about, use meeting_issue.")
	}
	if handOff := HandOff(functions); handOff != "" {
		question := "any question of code or GitHub"
		if declared["github_file"] || declared["github_pulls"] || declared["github_pull"] || declared["github_commits"] {
			question = "a question that needs a code search"
		}
		lines = append(lines, "For "+question+", use "+handOff+".")
	}
	return append(lines, practices(declared)...)
}

// IssueOnRequest is where work goes that the meeting cannot do or answer: to
// an issue only when someone asks Wispr to start one, since Ghost Wispr
// writes to Dispatch only on a person's request.
const IssueOnRequest = `For work that is too long for the meeting, or a question Wispr cannot answer, tell the room that someone can say "Wispr, start an issue …"; call file_issue only when someone asks Wispr to start an issue.`

// HandOff is where a question Wispr cannot answer with its own functions
// leaves the meeting, as a route of the instructions: to the agent that owns
// the work through ask_agent; "" when it is not declared. A new issue is no
// hand-off: Wispr files one only when someone asks (IssueOnRequest).
func HandOff(functions []Function) string {
	if declaredNames(functions)["ask_agent"] {
		return "ask_agent to reach the agent that owns the work"
	}
	return ""
}

const readWholeTranscript = "call meeting_transcript, then call it again with from set to the next it gives, until it gives no next"

func practices(declared map[string]bool) []string {
	if !declared["open_items"] || !declared["meeting_transcript"] || !declared["record_items"] || !declared["settle_item"] || !declared["end_meeting"] {
		return nil
	}
	lines := []string{
		`Wispr helps a meeting with three practices, each only when someone asks for it, and never starts one by itself. "Wispr, stop" ends any of them at once: say nothing more of it.`,
		`"Start the meeting": call open_items, then read the items still open from earlier meetings, those past their date first, each with its owner and date, in under a minute. If the meeting names no issue, ask which issue it is about.`,
		`"What have we decided?": ` + readWholeTranscript + `. Then call record_items once for each decision, with its status and its time, then read each decision with its status.`,
		`"Wrap up", in under 3 minutes: ` + readWholeTranscript + `. Then call record_items once for each decision, action item and open question. Read each decision with its status and ask the room to correct any. Then for each action item say its owner, the deliverable and its date; ask the owner "Yours?", ask "By when?" where no date was said, and ask the room for an owner where there is none; call settle_item once the owner says yes and there is a date. Then for each open question ask who finds out, and call settle_item with that person. Then call end_meeting.`,
		`A decision's status is one of decided, agreed direction, proposed, disputed, set aside and open. Give each date as YYYY-MM-DD, from the today the functions give.`,
	}
	if declared["file_item"] {
		lines = append(lines, `"File these": call file_item once for each action item whose owner said yes with a date, and each open question with who finds out. An item that is not settled is not filed.`)
	}
	return lines
}

func declaredNames(functions []Function) map[string]bool {
	declared := make(map[string]bool, len(functions))
	for i := range functions {
		declared[functions[i].Name] = true
	}
	return declared
}
