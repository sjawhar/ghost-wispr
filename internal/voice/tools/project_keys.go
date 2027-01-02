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

// projectOf resolves the project a file_issue call gives against c's look at
// the project keys: the latest snapshot when c first asks, and the same one
// after that, so that the review and admitAct judge one list of keys.
func (s *Set) projectOf(c *Call, project string) (key string, found bool) {
	if !c.keysRead {
		if s.actConfig.ProjectKeys != nil {
			c.keys = s.actConfig.ProjectKeys()
		}
		c.keysRead = true
	}
	if len(c.keys) != 0 {
		project = strings.TrimSpace(project)
	}
	return projectKey(project, c.keys)
}

// projectKeyInstructions describes the snapshot at session open. Admission
// resolves the call against the latest snapshot, which can since have changed.
func projectKeyInstructions(keys []string) string {
	instructions := "Supply the project's key, not its name. If the project is unclear, ask the room."
	if len(keys) != 0 {
		instructions += " Current project keys: " + strings.Join(keys, ", ") + "."
	}
	return instructions
}
