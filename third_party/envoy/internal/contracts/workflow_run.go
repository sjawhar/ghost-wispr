package contracts

import (
	"strconv"
	"strings"
)

// GithubWorkflowRunObservation maps a workflow run of owner/repo, as a workflow_run delivery's
// workflow_run object or Dispatch's read of it (GET …/actions/runs/{id}, or …/attempts/{n} for one
// attempt) gives it, to what it says of its GitHub Actions check suite, with no pull request
// (Number empty). ok is false where it names no suite id, no event or no head commit.
func GithubWorkflowRunObservation(owner, repo string, run map[string]any) (SuiteEventObservation, bool) {
	observation := SuiteEventObservation{
		Owner:        owner,
		Repo:         repo,
		SHA:          stringValue(run["head_sha"]),
		SuiteID:      nestedNumberString(run, "check_suite_id"),
		Event:        truncateWithEllipsis(stringValue(run["event"]), maxEnvelopeTextRunes),
		Name:         truncateWithEllipsis(stringValue(run["name"]), maxEnvelopeTextRunes),
		Path:         stringValue(run["path"]),
		RunID:        nestedNumberString(run, "id"),
		RunStartedAt: truncateWithEllipsis(stringValue(run["run_started_at"]), maxEnvelopeTextRunes),
		RunEndedAt:   GithubWorkflowRunEnd(stringValue(run["status"]), stringValue(run["updated_at"])),
	}
	if observation.SHA == "" || observation.SuiteID == "" || observation.Event == "" {
		return SuiteEventObservation{}, false
	}
	if attempt, err := strconv.Atoi(nestedNumberString(run, "run_attempt")); err == nil && attempt > 0 {
		observation.Attempt = attempt
	}
	return observation, true
}

// GithubWorkflowRunEnd returns when the attempt that a workflow run shows ended: its updated_at once
// its status is completed, and nothing before.
func GithubWorkflowRunEnd(status, updatedAt string) string {
	if status != "completed" {
		return ""
	}
	return truncateWithEllipsis(updatedAt, maxEnvelopeTextRunes)
}

// GithubPostedRunURL reports whether url is the page of a check run that a workflow posted through the
// API, https://github.com/<owner>/<repo>/runs/<id>. A job's page names its workflow run instead:
// .../actions/runs/<run>/job/<id>.
func GithubPostedRunURL(url string) bool {
	path, hosted := strings.CutPrefix(url, "https://github.com/")
	owner, path, _ := strings.Cut(path, "/")
	repository, path, _ := strings.Cut(path, "/")
	id, posted := strings.CutPrefix(path, "runs/")
	return hosted && owner != "" && repository != "" && posted && id != "" && strings.Trim(id, "0123456789") == ""
}

// GithubJobRunURL reports whether url is GitHub's page of the Actions job that the check run id is.
func GithubJobRunURL(url string, id uint64) bool {
	match := githubActionsJobURL.FindStringSubmatch(url)
	return match != nil && match[2] == strconv.FormatUint(id, 10)
}
