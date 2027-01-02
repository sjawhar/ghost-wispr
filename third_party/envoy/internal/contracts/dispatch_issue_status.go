package contracts

import "slices"

// IssueStatusTriage is the status of a newly created issue.
const IssueStatusTriage = "triage"

var issueStatuses = []string{
	IssueStatusTriage,
	"icebox",
	"backlog",
	"todo",
	"in_progress",
	"testing",
	"needs_review",
	"retro",
	"done",
}

// IssueStatuses returns a copy of the Legion issue statuses in lifecycle order.
func IssueStatuses() []string {
	return slices.Clone(issueStatuses)
}

var issueStatusSet = func() map[string]struct{} {
	statuses := make(map[string]struct{}, len(issueStatuses))
	for _, status := range issueStatuses {
		statuses[status] = struct{}{}
	}
	return statuses
}()

// IsIssueStatus reports whether status belongs to the Legion lifecycle.
func IsIssueStatus(status string) bool {
	_, ok := issueStatusSet[status]
	return ok
}
