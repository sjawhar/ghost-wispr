package contracts

import (
	"encoding/json"
	"maps"
	"slices"
)

const (
	DispatchChildAdded    = "child.added"
	DispatchChildRemoved  = "child.removed"
	DispatchChildStatus   = "child.status"
	DispatchChildKeyField = "child_key"
)

// DispatchChildEventTypes names the parent-owned events that also expose the child's project.
// Both the listener and the activity queries must apply the child's visibility to these events.
func DispatchChildEventTypes() []string {
	return []string{DispatchChildAdded, DispatchChildRemoved, DispatchChildStatus}
}

func IsDispatchChildEvent(kind string) bool {
	return slices.Contains(DispatchChildEventTypes(), kind)
}

// IsDispatchResultEvent reports whether an event tells of a check result. It belongs to the check's issue, and its
// payload names the issue that recorded the result.
func IsDispatchResultEvent(kind string) bool {
	return kind == "result.recorded" || kind == "result.retracted"
}

// DispatchReceiptEventTypes names the events that tell what became of one delivery. The payload of each names the delivery's target and
// the session that it reached.
func DispatchReceiptEventTypes() []string {
	return []string{"comment.delivery", "message.delivery", "message.accepted", "message.withdrawn"}
}

func IsDispatchReceiptEvent(kind string) bool {
	return slices.Contains(DispatchReceiptEventTypes(), kind)
}

// UndeliveredProjectsField is the member of a role.undelivered payload that has the projects of the event which reached no
// session: a reader must see each of them. An empty entry stands for a condition that no project's key tells. Dispatch stores it
// while anything may be hidden from somebody, for the listener, which cannot look that event up.
const UndeliveredProjectsField = "event_projects"

// DispatchSecondIssueField is the payload member that names an event's second issue, whose project a reader must see
// beside that of the event's own issue. It is empty for an event that has none.
func DispatchSecondIssueField(kind string) string {
	switch {
	case IsDispatchChildEvent(kind):
		return DispatchChildKeyField
	case IsDispatchResultEvent(kind):
		return "issue"
	}
	return ""
}

var resultMembersThatStay = []string{"result_id", "supersedes", "check_issue", "check_artifact_id", "check_block_id", "check_version", "when"}

// HideDispatchResult leaves in the payload of a result event the check and the ids of results, for a reader who sees the check and not
// the result. The ids stay since Legion's daemon refuses a retraction that names no result, and every route answers for such an id as for
// one that never existed. Every other member goes, so one that a payload gains later is withheld until it is named above. It reports a change.
func HideDispatchResult(payload map[string]json.RawMessage) bool {
	before := len(payload)
	maps.DeleteFunc(payload, func(member string, _ json.RawMessage) bool { return !slices.Contains(resultMembersThatStay, member) })
	return len(payload) != before
}
