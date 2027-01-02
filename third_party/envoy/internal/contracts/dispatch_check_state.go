package contracts

import "encoding/json"

// CheckResultSourcesField is the member of a check.state_changed payload that says where each of its results was recorded.
// Dispatch stores it while anything may be hidden from somebody, for the listener, which cannot look a result up.
const CheckResultSourcesField = "result_sources"

// ListenerFields are the members of an event's payload that Dispatch stores for the listener alone, because they name projects
// that a reader of the event may not see. No answer of Dispatch and no frame that a session gets has one.
func ListenerFields() []string { return []string{CheckResultSourcesField, UndeliveredProjectsField} }

// DispatchCheckResultSource is the project of the issue that recorded a result, and the role that the result counts for.
type DispatchCheckResultSource struct {
	Project string `json:"project"`
	Role    string `json:"role"`
}

// KeepDispatchCheckResults leaves in a check.state_changed payload the results that keep accepts and the roles that one of them
// counts for, and takes out where they were recorded. The state stays: it is one for every reader. It reports a change.
func KeepDispatchCheckResults(payload map[string]json.RawMessage, keep func(index int, result string) (role string, kept bool)) (bool, error) {
	_, changed := payload[CheckResultSourcesField]
	delete(payload, CheckResultSourcesField)
	results, err := textsOf(payload["results"])
	if err != nil {
		return false, err
	}
	kept, counted := make([]string, 0, len(results)), map[string]bool{}
	for index, result := range results {
		if role, shown := keep(index, result); shown {
			kept = append(kept, result)
			counted[role] = true
		}
	}
	if len(kept) == len(results) {
		return changed, nil
	}
	roles, err := textsOf(payload["roles"])
	if err != nil {
		return false, err
	}
	shown := make([]string, 0, len(roles))
	for _, role := range roles {
		if counted[role] {
			shown = append(shown, role)
		}
	}
	if payload["results"], err = json.Marshal(kept); err != nil {
		return false, err
	}
	if payload["roles"], err = json.Marshal(shown); err != nil {
		return false, err
	}
	return true, nil
}

// HideDispatchCheckResults keeps the results of a check.state_changed payload that a project which sees accepts recorded, and where
// they were recorded, for the next listener that judges the event. A payload that does not say where they were recorded is of a time
// when nothing could be hidden, or of an earlier release: it keeps all of them if keepsUnsourced, and otherwise those that sees
// accepts for the project "".
func HideDispatchCheckResults(payload map[string]json.RawMessage, sees func(project string) bool, keepsUnsourced bool) (bool, error) {
	raw, named := payload[CheckResultSourcesField]
	if !named && keepsUnsourced {
		return false, nil
	}
	var sources []DispatchCheckResultSource
	if named {
		if err := json.Unmarshal(raw, &sources); err != nil {
			return false, err
		}
	}
	kept, hidden := []DispatchCheckResultSource{}, false
	if _, err := KeepDispatchCheckResults(payload, func(index int, _ string) (string, bool) {
		var source DispatchCheckResultSource
		if index < len(sources) {
			source = sources[index]
		}
		shown := sees(source.Project)
		if shown {
			kept = append(kept, source)
		} else {
			hidden = true
		}
		return source.Role, shown
	}); err != nil || !named {
		return hidden, err
	}
	payload[CheckResultSourcesField] = raw
	if hidden {
		var err error
		if payload[CheckResultSourcesField], err = json.Marshal(kept); err != nil {
			return false, err
		}
	}
	return hidden, nil
}

func textsOf(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var texts []string
	if err := json.Unmarshal(raw, &texts); err != nil {
		return nil, err
	}
	return texts, nil
}
