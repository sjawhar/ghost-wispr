package contracts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/sjawhar/envoy/internal/prtext"
)

// DispatchPayloadSummary is the one-line summary in an outbox envelope. A listener uses the
// projected detail when the original event text is not visible to its recipient.
func DispatchPayloadSummary(owner, kind, detail string) string {
	summary := owner + " " + strings.ReplaceAll(kind, ".", " ")
	if detail != "" {
		summary += ": " + detail
	}
	summary = strings.Join(strings.Fields(summary), " ")
	var runes int
	for index := range summary {
		if runes == 160 {
			return string([]rune(summary[:index]))
		}
		runes++
	}
	return summary
}

func IsDispatchIssueEvent(kind string) bool { return strings.HasPrefix(kind, "issue.") }

// StrategicPriorityFields are the members of an issue, and of an event of one, that tell its strategic priorities. No message
// that Dispatch publishes has one.
func StrategicPriorityFields() []string { return []string{"advances", "advances_revision"} }

const (
	dispatchPlanRecorded    = "plan.recorded"
	dispatchArtifactVersion = "artifact.version"
)

// DispatchArtifactAttributionEvent reports whether an event of a document names agents in its payload.
func DispatchArtifactAttributionEvent(kind string) bool {
	switch kind {
	case "artifact.created", "artifact.renamed", "artifact.removed", dispatchArtifactVersion:
		return true
	default:
		return false
	}
}

// DispatchWorkflowActorScoped reports whether an event can name a foreign project actor.
func DispatchWorkflowActorScoped(kind string) bool {
	switch kind {
	case "workflow.task.changed", "workflow.report.accepted", "handoff.recorded", "milestone.recorded", dispatchPlanRecorded:
		return true
	default:
		return DispatchArtifactAttributionEvent(kind)
	}
}

// DispatchWorkflowActor holds the fields that can identify the project executing a task. Alone says that the text gives the agent's id
// and has no place for its project, as the act of a person.
type DispatchWorkflowActor struct {
	Kind, ID, Project, ActingSession string
	Alone                            bool
}

// Sessions are the ids that the actor gives for its agent.
func (actor DispatchWorkflowActor) Sessions() []string {
	return slices.DeleteFunc([]string{actor.ID, actor.ActingSession}, func(id string) bool { return id == "" })
}

// Projects are the projects that the actor itself names: its own, and that of a project's daemon.
func (actor DispatchWorkflowActor) Projects() []string {
	projects := []string{actor.Project}
	for _, session := range actor.Sessions() {
		project, _ := strings.CutPrefix(session, LegionDaemonSessionPrefix)
		if project != session {
			projects = append(projects, project)
		}
	}
	return slices.DeleteFunc(projects, func(project string) bool { return project == "" })
}

// HiddenFrom reports whether the actor names a foreign project outside the recipient's scope.
func (actor DispatchWorkflowActor) HiddenFrom(source string, sees func(string) bool) bool {
	if actor.Kind != "session" {
		return false
	}
	return slices.ContainsFunc(actor.Projects(), func(project string) bool { return project != source && !sees(project) })
}

// DispatchHiddenWorkflowActorID is the system actor shown where an event's actual actor is private.
const DispatchHiddenWorkflowActorID = "dispatch"

// DispatchEventProjection identifies an event that needs actor or payload projection.
type DispatchEventProjection string

func ProjectableDispatchEvent(kind string) DispatchEventProjection {
	if IsDispatchIssueEvent(kind) || DispatchWorkflowActorScoped(kind) ||
		strings.HasPrefix(kind, "ask.") || strings.HasPrefix(kind, "artifact.") ||
		strings.HasPrefix(kind, "comment.") || strings.HasPrefix(kind, "suggestion.") ||
		strings.HasPrefix(kind, "message.") || kind == "references.published" || kind == "step.recorded" || kind == "document.retired" {
		return DispatchEventProjection(kind)
	}
	return ""
}

func (projection DispatchEventProjection) Needed() bool { return projection != "" }

// Apply returns a replacement only when the event has details outside the reader's projects.
// It may change the decoded fields, not stored, the JSON they were decoded from, whose member
// order the replacement keeps. An event of any kind has its references_changed filtered, and the
// member goes with its last entry: the event of a text that names no item has none. An entry that
// tells no project stays only where seesUnplaced takes it. The members
// that say that a list was cut go too, unless seesCutReferences answers that the reader sees every project.
// RedactDispatchActors hides the session actors.
func (projection DispatchEventProjection) Apply(stored json.RawMessage, payload map[string]json.RawMessage, sees func(project string) bool, seesUnknownReplySource, seesCutReferences func() bool, seesUnplaced func(DispatchReference) bool) (json.RawMessage, error) {
	referencesHidden, err := redactEventReferences(payload, sees, seesCutReferences, seesUnplaced)
	if err != nil {
		return nil, err
	}
	detailsHidden, err := projection.redactDetails(payload, sees, seesUnknownReplySource)
	if err != nil || !referencesHidden && !detailsHidden {
		return nil, err
	}
	return EncodeInStoredOrder(stored, payload)
}

func (projection DispatchEventProjection) redactDetails(payload map[string]json.RawMessage, sees func(string) bool, seesUnknownReplySource func() bool) (bool, error) {
	switch kind := string(projection); {
	case IsDispatchIssueEvent(kind):
		stopHidden := kind == DispatchIssueStopped && hideStoppingIssue(payload, sees)
		changed, err := redactDispatchIssueEvent(kind, payload, sees)
		return changed || stopHidden, err
	case kind == dispatchPlanRecorded:
		return projectDispatchPlanEvent(payload, sees)
	case kind == "artifact.approved", kind == "artifact.changes_requested":
		hidden := hiddenDispatchIssueKey(payload["parent_issue_key"], sees)
		if hidden {
			delete(payload, "parent_issue_key")
		}
		return hidden, nil
	case strings.HasPrefix(kind, "comment."), strings.HasPrefix(kind, "suggestion."), strings.HasPrefix(kind, "message."):
		return projectDispatchCommentEvent(payload, sees, seesUnknownReplySource)
	}
	return false, nil
}

func hideStoppingIssue(payload map[string]json.RawMessage, sees func(string) bool) bool {
	if !hiddenDispatchIssueKey(payload[DispatchStopByField], sees) {
		return false
	}
	delete(payload, DispatchStopByField)
	delete(payload, DispatchStopBySeqField)
	return true
}

// WithoutMembers is stored, an encoded object, less the members with these names. It is stored itself
// where the object holds none of them.
func WithoutMembers(stored []byte, names ...string) ([]byte, error) {
	if !slices.ContainsFunc(names, func(name string) bool { return bytes.Contains(stored, []byte(`"`+name+`"`)) }) {
		return stored, nil
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(stored, &members); err != nil {
		return nil, err
	}
	held := len(members)
	for _, name := range names {
		delete(members, name)
	}
	if len(members) == held {
		return stored, nil
	}
	return EncodeInStoredOrder(stored, members)
}

// EncodeInStoredOrder encodes members in the order of stored, the object they were decoded from,
// so that a redacted object has the shape of one with nothing to redact. A name that stored repeats
// is written once, where it first stands. A member that stored does not hold comes last.
func EncodeInStoredOrder(stored []byte, members map[string]json.RawMessage) (json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(stored))
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(members))
	listed := make(map[string]bool, len(members))
	for decoder.More() {
		name, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		if name := name.(string); !listed[name] {
			listed[name] = true
			names = append(names, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(members)) {
		if !listed[name] {
			names = append(names, name)
		}
	}
	encoded := append(make([]byte, 0, len(stored)), '{')
	for _, name := range names {
		value, kept := members[name]
		if !kept {
			continue
		}
		if len(encoded) > 1 {
			encoded = append(encoded, ',')
		}
		text, err := json.Marshal(name)
		if err != nil {
			return nil, err
		}
		encoded = append(append(append(encoded, text...), ':'), value...)
	}
	return append(encoded, '}'), nil
}

func rewriteObject(fields map[string]json.RawMessage, field string, rewrite func(map[string]json.RawMessage) (bool, error)) (bool, error) {
	raw := fields[field]
	if len(raw) == 0 {
		return false, nil
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return false, err
	}
	changed, err := rewrite(object)
	if err != nil || !changed {
		return false, err
	}
	fields[field], err = EncodeInStoredOrder(raw, object)
	return err == nil, err
}

func rewriteObjects(fields map[string]json.RawMessage, field string, rewrite func(map[string]json.RawMessage) (bool, error)) (bool, error) {
	raw := fields[field]
	if len(raw) == 0 {
		return false, nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return false, err
	}
	changed := false
	for index, entry := range entries {
		held := map[string]json.RawMessage{field: entry}
		rewritten, err := rewriteObject(held, field, rewrite)
		if err != nil {
			return false, err
		}
		if rewritten {
			entries[index], changed = held[field], true
		}
	}
	if !changed {
		return false, nil
	}
	var err error
	fields[field], err = json.Marshal(entries)
	return err == nil, err
}

func decodeDispatchActor(raw json.RawMessage) (DispatchWorkflowActor, error) {
	var fields struct {
		Kind    string `json:"kind"`
		ID      string `json:"id"`
		Project string `json:"project"`
		Act     struct {
			Session string `json:"session"`
		} `json:"act"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return DispatchWorkflowActor{}, err
	}
	return DispatchWorkflowActor{Kind: fields.Kind, ID: fields.ID, Project: fields.Project, ActingSession: fields.Act.Session}, nil
}

func hiddenDispatchIssueKey(value json.RawMessage, sees func(project string) bool) bool {
	var key string
	if len(value) == 0 {
		return false
	}
	if json.Unmarshal(value, &key) != nil {
		return true
	}
	project, ok := IssueProject(key)
	return ok && !sees(project)
}

func redactDispatchIssueEvent(kind string, payload map[string]json.RawMessage, sees func(project string) bool) (bool, error) {
	hidden := func(key string) bool {
		project, ok := IssueProject(key)
		return ok && !sees(project)
	}
	hiddenKey := func(value json.RawMessage) bool { return hiddenDispatchIssueKey(value, sees) }
	changed := false
	nullKey := func(field string) {
		if !hiddenKey(payload[field]) {
			return
		}
		payload[field] = json.RawMessage(`null`)
		changed = true
	}
	nullKey("parent")
	nullKey("priority_from")
	if kind == "issue.pull_request_attribution_changed" {
		nullKey("from")
		nullKey("to")
		var reason string
		if json.Unmarshal(payload["reason"], &reason) == nil && slices.ContainsFunc(prtext.Keys(strings.ToUpper(reason)), hidden) {
			delete(payload, "reason")
			changed = true
		}
	}
	for _, field := range [...]string{"ancestors", "blocked_by", "needs", "unmet_blockers"} {
		changed = redactIssueEventList(payload, field, hiddenKey) || changed
	}
	if raw := payload["cause"]; len(raw) != 0 {
		var cause struct{ Issue string }
		err := json.Unmarshal(raw, &cause)
		isWord := kind == DispatchIssueStopped && raw[0] == '"'
		if (err != nil && !isWord) || hidden(cause.Issue) {
			delete(payload, "cause")
			delete(payload, "reason")
			changed = true
		}
	}
	if kind == "issue.closed" {
		folded, err := rewriteObject(payload, "close", func(closed map[string]json.RawMessage) (bool, error) {
			if !hiddenKey(closed["folded_into"]) {
				return false, nil
			}
			delete(closed, "folded_into")
			delete(closed, "reason")
			return true, nil
		})
		if err != nil {
			return false, err
		}
		changed = changed || folded
	}
	if raw := payload["forced"]; len(raw) != 0 {
		var forced map[string]json.RawMessage
		if json.Unmarshal(raw, &forced) != nil {
			delete(payload, "forced")
			changed = true
		} else if redactIssueEventList(forced, "past", hiddenKey) {
			encoded, err := EncodeInStoredOrder(raw, forced)
			if err != nil {
				return false, err
			}
			payload["forced"] = encoded
			changed = true
		}
	}
	return changed, nil
}

func redactEventReferences(payload map[string]json.RawMessage, sees func(string) bool, seesCutReferences func() bool, seesUnplaced func(DispatchReference) bool) (bool, error) {
	changed := false
	if _, cut := payload[referencesChangedTruncated]; cut && (seesCutReferences == nil || !seesCutReferences()) {
		delete(payload, referencesChangedTruncated)
		delete(payload, referencesChangedTruncatedKinds)
		changed = true
	}
	raw := payload[referencesChanged]
	if len(raw) == 0 {
		return changed, nil
	}
	var values []json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		return false, err
	}
	kept := make([]json.RawMessage, 0, len(values))
	for _, value := range values {
		var reference DispatchReference
		if err := json.Unmarshal(value, &reference); err != nil {
			return false, err
		}
		if reference.Kind == "" {
			return false, fmt.Errorf("reference change has no kind")
		}
		if !slices.ContainsFunc(reference.NamedProjects(), func(project string) bool {
			return project == "" && (seesUnplaced == nil || !seesUnplaced(reference)) || project != "" && !sees(project)
		}) {
			kept = append(kept, value)
		}
	}
	if len(kept) == len(values) {
		return changed, nil
	}
	if len(kept) == 0 {
		delete(payload, referencesChanged)
		return true, nil
	}
	payload[referencesChanged], _ = json.Marshal(kept)
	return true, nil
}

func redactIssueEventList(payload map[string]json.RawMessage, field string, hidden func(json.RawMessage) bool) bool {
	raw := payload[field]
	if len(raw) == 0 {
		return false
	}
	var values []json.RawMessage
	if json.Unmarshal(raw, &values) != nil {
		payload[field] = json.RawMessage(`[]`)
		return true
	}
	if len(values) == 0 {
		return false
	}
	kept := slices.DeleteFunc(values, hidden)
	if len(kept) == len(values) {
		return false
	}
	payload[field], _ = json.Marshal(kept)
	return true
}

func projectDispatchPlanEvent(payload map[string]json.RawMessage, sees func(string) bool) (bool, error) {
	return rewriteObjects(payload, "tasks", func(task map[string]json.RawMessage) (bool, error) {
		return projectDispatchPlanTask(task, sees)
	})
}

// RetainDispatchPlanList encodes a typed subsequence with the original JSON values.
func RetainDispatchPlanList[T comparable](stored json.RawMessage, kept []T) (json.RawMessage, error) {
	var elements []json.RawMessage
	if err := json.Unmarshal(stored, &elements); err != nil {
		return nil, err
	}
	retained := elements[:0]
	for _, element := range elements {
		if len(retained) == len(kept) {
			break
		}
		var value T
		if err := json.Unmarshal(element, &value); err != nil {
			return nil, err
		}
		if value == kept[len(retained)] {
			retained = append(retained, element)
		}
	}
	if len(retained) != len(kept) {
		return nil, fmt.Errorf("projected plan references are not a subsequence of the stored list")
	}
	return json.Marshal(retained)
}

func projectDispatchPlanTask(task map[string]json.RawMessage, sees func(string) bool) (bool, error) {
	changed := hiddenDispatchIssueKey(task["child_issue"], sees)
	if changed {
		delete(task, "child_issue")
	}
	hiddenNeeds := make(map[string]bool)
	for _, field := range []string{"qualified_needs", "dependency_inputs"} {
		raw, present := task[field]
		if !present {
			continue
		}
		var references []struct {
			Issue     string `json:"issue"`
			Reference string `json:"reference"`
		}
		if err := json.Unmarshal(raw, &references); err != nil {
			return false, err
		}
		kept := references[:0]
		for _, target := range references {
			project, known := IssueProject(target.Issue)
			if !known || field == "qualified_needs" && target.Reference == "" {
				return false, fmt.Errorf("unreadable plan target in %s", field)
			}
			if sees(project) {
				kept = append(kept, target)
			} else if field == "qualified_needs" {
				hiddenNeeds[target.Reference] = true
			}
		}
		if len(kept) != len(references) {
			retained, err := RetainDispatchPlanList(raw, kept)
			if err != nil {
				return false, err
			}
			task[field] = retained
			changed = true
		}
	}
	if raw, present := task["needs"]; present {
		var needs []string
		if err := json.Unmarshal(raw, &needs); err != nil {
			return false, err
		}
		kept := slices.DeleteFunc(needs, func(ref string) bool {
			if hiddenNeeds[ref] {
				return true
			}
			address, dispatch := strings.CutPrefix(ref, "dispatch://")
			issue, _, document := strings.Cut(address, "/")
			project, qualified := IssueProject(issue)
			return qualified && (dispatch || document) && !sees(project)
		})
		if len(kept) != len(needs) {
			retained, err := RetainDispatchPlanList(raw, kept)
			if err != nil {
				return false, err
			}
			task["needs"] = retained
			changed = true
		}
	}
	return changed, nil
}
