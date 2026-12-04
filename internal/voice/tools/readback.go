package tools

// ReadBack names the operation and destination, never its content.
func ReadBack(a *Act) string {
	switch a.Kind {
	case "file_issue":
		if a.Parent != "" {
			return "I will file an issue in " + a.Target + " under " + a.Parent + ". Say cancel to stop."
		}
		return "I will file an issue in " + a.Target + ". Say cancel to stop."
	case "comment":
		return "I will comment on " + a.Target + ". Say cancel to stop."
	case "ask_person":
		return "I will open an ask for " + a.For + " on " + a.Target + "; it waits on " + a.Target + "'s assignee. Say cancel to stop."
	case "put_notes":
		return "I will put the notes of this meeting on " + a.Target + ". Say cancel to stop."
	case "undo":
		return "I will undo " + a.Target + ". Say cancel to stop."
	default:
		return "I will make a write. Say cancel to stop."
	}
}
