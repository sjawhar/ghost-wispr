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

// projectOf resolves the project a file_issue call gives against the latest
// snapshot, which it returns too.
func (s *Set) projectOf(project string) (key string, keys []string, found bool) {
	if s.actConfig.ProjectKeys != nil {
		keys = s.actConfig.ProjectKeys()
	}
	if len(keys) != 0 {
		project = strings.TrimSpace(project)
	}
	key, found = projectKey(project, keys)
	return key, keys, found
}

// projectKeyInstructions describes the snapshot at session open. Admission
// resolves the call against the latest snapshot, which can since have changed.
func projectKeyInstructions(keys []string, person bool) string {
	who := "the room"
	if person {
		who = "the caller"
	}
	instructions := "Supply the project's key, not its name. If the project is unclear, ask " + who + "."
	if len(keys) != 0 {
		instructions += " Current project keys: " + strings.Join(keys, ", ") + "."
	}
	return instructions
}
