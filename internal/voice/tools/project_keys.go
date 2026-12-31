package tools

import "strings"

// projectKey resolves only an exact key, ignoring case. A name or an ambiguous
// match must be clarified by the room, never guessed. Until the Pi has a
// snapshot, Dispatch decides whether the original argument is valid.
func projectKey(input string, keys []string) (string, bool) {
	if len(keys) == 0 {
		return input, true
	}
	match := ""
	for _, key := range keys {
		if strings.EqualFold(input, key) {
			if match != "" {
				return "", false
			}
			match = key
		}
	}
	return match, match != ""
}

// projectKeyInstructions describes the snapshot at session open. Admission
// resolves the call against the latest snapshot, which can since have changed.
func projectKeyInstructions(keys []string) string {
	instructions := "Supply the project's key, not its name. " + ProjectGuidance + " If the project is unclear, ask the room."
	if len(keys) != 0 {
		instructions += " Current project keys: " + strings.Join(keys, ", ") + "."
	}
	return instructions
}
