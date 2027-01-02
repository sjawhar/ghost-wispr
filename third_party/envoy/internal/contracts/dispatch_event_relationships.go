package contracts

import (
	"encoding/json"
	"strings"
)

// DispatchEventRelationships selects the issues outside the reader's projects that an event names: the event of an issue, a check
// result, a comment or a plan, and the agents of such projects in the event of a document. `envoy-dispatch issue-records` applies it
// to the event of a check result. Everything else applies DispatchEventProjection, which covers more kinds and more names.
type DispatchEventRelationships string

func ProjectableDispatchRelationships(kind string) DispatchEventRelationships {
	if IsDispatchIssueEvent(kind) || IsDispatchResultEvent(kind) || DispatchWorkflowActorScoped(kind) ||
		strings.HasPrefix(kind, "comment.") || strings.HasPrefix(kind, "suggestion.") {
		return DispatchEventRelationships(kind)
	}
	return ""
}

func (relationships DispatchEventRelationships) Needed() bool { return relationships != "" }

// NeedsPayload reports whether the payload can name something hidden. Of the other events only the actor can.
func (relationships DispatchEventRelationships) NeedsPayload() bool {
	kind := string(relationships)
	return kind == dispatchPlanRecorded || DispatchArtifactAttributionEvent(kind) || relationships.Needed() && !DispatchWorkflowActorScoped(kind)
}

// Apply returns a replacement only when the event has details outside the reader's projects.
// It may change the decoded fields, not stored, the JSON they were decoded from, whose member
// order the replacement keeps.
func (relationships DispatchEventRelationships) Apply(stored json.RawMessage, payload map[string]json.RawMessage, source string, sees func(project string) bool, seesUnknownReplySource func() bool) (json.RawMessage, error) {
	if !relationships.NeedsPayload() {
		return nil, nil
	}
	kind, namesHidden := string(relationships), false
	var changed bool
	var err error
	switch {
	case IsDispatchIssueEvent(kind):
		namesHidden = redactNamedReferences(payload, sees)
		changed, err = redactDispatchIssueEvent(kind, payload, sees)
	case IsDispatchResultEvent(kind):
		changed = hiddenDispatchIssueKey(payload[DispatchSecondIssueField(kind)], sees) && HideDispatchResult(payload)
	case kind == dispatchPlanRecorded:
		changed, err = projectDispatchPlanEvent(payload, sees)
	case DispatchArtifactAttributionEvent(kind):
		shown, hidden, err := RedactDispatchActors(stored, source, sees, func(string) bool { return true })
		if err != nil || !hidden {
			return nil, err
		}
		return shown, nil
	default:
		var author struct{ Kind, ID string }
		if json.Unmarshal(payload["author"], &author) == nil && IsDispatchStatusCommentActor(author.Kind, author.ID) {
			namesHidden = redactNamedReferences(payload, sees)
		}
		changed, err = projectDispatchCommentEvent(payload, sees, seesUnknownReplySource)
	}
	if err != nil || !changed && !namesHidden {
		return nil, err
	}
	return EncodeInStoredOrder(stored, payload)
}

func redactNamedReferences(payload map[string]json.RawMessage, sees func(string) bool) bool {
	hidden := func(key string) bool {
		project, ok := IssueProject(key)
		return ok && !sees(project)
	}
	redacted := redactIssueEventList(payload, "references_changed", func(value json.RawMessage) bool {
		var reference struct {
			Kind     string `json:"kind"`
			ID       string `json:"id"`
			IssueKey string `json:"issue_key"`
			Ref      string `json:"ref"`
		}
		if json.Unmarshal(value, &reference) != nil {
			return true
		}
		if (reference.Kind == "issue" && hidden(reference.ID)) || hidden(reference.IssueKey) {
			return true
		}
		address, dispatch := strings.CutPrefix(reference.Ref, "dispatch://")
		if dispatch && hiddenDispatchAddress(address, sees) {
			return true
		}
		return reference.Kind == "block" && hiddenDispatchAddress(reference.ID, sees)
	})
	if redacted && string(payload["references_changed"]) == "[]" {
		delete(payload, "references_changed")
	}
	return redacted
}

func hiddenDispatchAddress(address string, sees func(string) bool) bool {
	project := addressProject(address)
	return project != "" && !sees(project)
}
