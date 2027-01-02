package contracts

import (
	"encoding/json"
	"slices"
	"strings"
)

// DispatchStatusCommentActor is the system author of generated parent and child status comments.
const DispatchStatusCommentActor = "parent-status-rule"

// The SQL search and the Go readers use the same grammar for older generated comments.
const (
	DispatchStatusCommentIntroPrefix     = "Dispatch "
	DispatchStatusCommentIntroDelimiters = " ,."
	DispatchStatusCommentRepairPrefix    = "Dispatch's parent status rule (R24): "
	DispatchStatusCommentHiddenRepair    = "Dispatch changed this issue because of an issue."
	DispatchStatusCommentBulletPrefix    = "- "
	DispatchStatusCommentMovePrefix      = "moved from `"
	DispatchStatusCommentUnlinkPrefix    = "removed from "
	DispatchStatusCommentHiddenIssue     = "an issue"
	DispatchStatusCommentHiddenMove      = "- an issue moved (`include_children`)"
	DispatchStatusCommentHiddenUnlink    = "- an issue was removed (`unlink_children`)"
	DispatchStatusCommentHiddenBullet    = "- an issue"
)

func DispatchStatusCommentIntroPhrases() [5]string {
	return [...]string{"'s status change of ", " with ", "Dispatch removed this issue from ", "reopened ", "because "}
}

func IsDispatchStatusCommentActor(kind, id string) bool {
	return kind == "system" && id == DispatchStatusCommentActor
}

// RedactDispatchStatusComment leaves the visible steps of a generated status comment intact.
// Callers must verify its system author first: a person's text can contain the same words.
// The text can also be one block of the comment, without the introductory paragraph.
func RedactDispatchStatusComment(body string, sees func(project string) bool) (string, bool) {
	hidden := func(key string) bool {
		project, ok := IssueProject(key)
		return ok && !sees(project)
	}
	var result strings.Builder
	changed := false
	offset := 0
	for line := range strings.SplitSeq(body, "\n") {
		projected := line
		if rest, repair := strings.CutPrefix(line, DispatchStatusCommentRepairPrefix); repair {
			end := strings.IndexAny(rest, DispatchStatusCommentIntroDelimiters)
			if end < 0 {
				end = len(rest)
			}
			if hidden(rest[:end]) {
				projected = DispatchStatusCommentHiddenRepair
			}
		} else if rest, bullet := strings.CutPrefix(line, DispatchStatusCommentBulletPrefix); bullet {
			key, verb, _ := strings.Cut(rest, " ")
			if hidden(key) {
				switch {
				case strings.HasPrefix(verb, DispatchStatusCommentMovePrefix):
					projected = DispatchStatusCommentHiddenMove
				case strings.HasPrefix(verb, DispatchStatusCommentUnlinkPrefix):
					projected = DispatchStatusCommentHiddenUnlink
				default:
					projected = DispatchStatusCommentHiddenBullet
				}
			}
		} else if strings.HasPrefix(line, DispatchStatusCommentIntroPrefix) {
			for _, phrase := range DispatchStatusCommentIntroPhrases() {
				before, after, found := strings.Cut(projected, phrase)
				if !found {
					continue
				}
				end := strings.IndexAny(after, DispatchStatusCommentIntroDelimiters)
				if end < 0 {
					end = len(after)
				}
				if end > 0 && hidden(after[:end]) {
					projected = before + phrase + DispatchStatusCommentHiddenIssue + after[end:]
				}
			}
		}
		if !changed && projected != line {
			result.Grow(len(body))
			result.WriteString(body[:offset])
			changed = true
		}
		if changed {
			result.WriteString(projected)
			if offset+len(line) < len(body) {
				result.WriteByte('\n')
			}
		}
		offset += len(line) + 1
	}
	if !changed {
		return body, false
	}
	return result.String(), true
}

// DispatchStatusCommentProjects is the set a reader must see to read an extract from body,
// which is known to be a generated status comment. A quote can omit the issue key, so the
// event uses the source's projects rather than guessing them from the quote itself.
func DispatchStatusCommentProjects(body string) []string {
	var projects []string
	RedactDispatchStatusComment(body, func(project string) bool {
		if !slices.Contains(projects, project) {
			projects = append(projects, project)
		}
		return true
	})
	slices.Sort(projects)
	return projects
}

func projectDispatchCommentEvent(payload map[string]json.RawMessage, sees func(project string) bool, seesUnknownReplySource func() bool) (bool, error) {
	var author struct{ Kind, ID string }
	changed := false
	if json.Unmarshal(payload["author"], &author) == nil && IsDispatchStatusCommentActor(author.Kind, author.ID) {
		changed = redactDispatchStatusCommentPayload(payload, sees)
	}
	replyChanged, err := redactDispatchReplyBlock(payload, sees, seesUnknownReplySource)
	return changed || replyChanged, err
}

func redactDispatchStatusCommentPayload(payload map[string]json.RawMessage, sees func(project string) bool) bool {
	changed := false
	var body string
	if json.Unmarshal(payload["body"], &body) == nil {
		if projected, redacted := RedactDispatchStatusComment(body, sees); redacted {
			payload["body"], _ = json.Marshal(projected)
			changed = true
		}
	}
	return changed
}

// ReplyBlockProjectsField lists the source projects on new events. A present empty list
// identifies a source that needs no extra project. An older event has no list.
const ReplyBlockProjectsField = "reply_block_projects"

func redactDispatchReplyBlock(payload map[string]json.RawMessage, sees func(string) bool, seesUnknownSource func() bool) (bool, error) {
	raw := payload["reply_block"]
	if len(raw) == 0 || string(raw) == "null" {
		return false, nil
	}
	var block map[string]json.RawMessage
	if err := json.Unmarshal(raw, &block); err != nil {
		return false, err
	}
	var node string
	if json.Unmarshal(block["node"], &node) != nil || !strings.HasPrefix(node, "comment/") {
		return false, nil
	}
	var projects []string
	known := json.Unmarshal(payload[ReplyBlockProjectsField], &projects) == nil && projects != nil
	if known {
		if !slices.ContainsFunc(projects, func(project string) bool { return !sees(project) }) {
			return false, nil
		}
	} else if seesUnknownSource != nil && seesUnknownSource() {
		return false, nil
	}
	delete(payload, ReplyBlockProjectsField)
	block["text"] = json.RawMessage(`""`)
	delete(block, "quote")
	delete(block, "occurrence")
	projected, err := EncodeInStoredOrder(raw, block)
	if err != nil {
		return false, err
	}
	payload["reply_block"] = projected
	return true, nil
}
