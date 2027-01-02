package contracts

import (
	"encoding/json"
	"slices"
)

// SourceProjects returns the projects of what an event's payload still speaks of without naming a project once
// WithoutReferenceProjects has read it: the results of a check, if isCheck, and the changed references whose address shows none.
// They are sorted, each once. It returns none where one of those projects is not known, so that whoever reads the text later takes
// the whole of it for unknown.
func SourceProjects(payload map[string]json.RawMessage, isCheck bool) []string {
	var projects []string
	if isCheck {
		results, err := textsOf(payload["results"])
		var sources []DispatchCheckResultSource
		if raw := payload[CheckResultSourcesField]; err != nil || len(raw) > 0 && json.Unmarshal(raw, &sources) != nil || len(sources) != len(results) {
			return nil
		}
		for _, source := range sources {
			projects = append(projects, source.Project)
		}
	}
	var changed []DispatchReference
	if raw := payload[referencesChanged]; len(raw) > 0 && json.Unmarshal(raw, &changed) != nil {
		return nil
	}
	for _, reference := range changed {
		given := reference.Project
		reference.Project = nil
		if !slices.Contains(reference.NamedProjects(), "") {
			continue
		}
		if given == nil {
			return nil
		}
		projects = append(projects, *given)
	}
	if slices.ContainsFunc(projects, func(project string) bool { return !projectKey.MatchString(project) }) {
		return nil
	}
	slices.Sort(projects)
	return slices.Compact(projects)
}
