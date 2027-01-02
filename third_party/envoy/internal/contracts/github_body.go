package contracts

import "strings"

const GithubBodyHeadroom = 8 << 10

func GithubBodyMarker(item Envelope, input GithubEnvelopeInput, bodyBytes int, reason string) Envelope {
	owner, repo := githubRepo(input.Body)
	marker := githubBodyObject(input.Event, input.Body)
	marker.BodyOmitted = reason
	marker.BodyBytes = int64(bodyBytes)
	marker.Event = input.Event
	marker.Action = stringValue(input.Body["action"])
	marker.Delivery = input.Delivery
	marker.Repository = owner + "/" + repo
	item.GithubEvent = input.Event
	item.GithubBody = ""
	item.GithubBodyOmitted = &marker
	return item
}

func githubBodyObject(event string, body map[string]any) EnvelopeGithubBodyOmitted {
	switch event {
	case "pull_request":
		return EnvelopeGithubBodyOmitted{ObjectID: nestedNumberString(body, "pull_request", "id"), Number: githubNumber(event, body), HeadSha: nestedString(body, "pull_request", "head", "sha")}
	case "pull_request_review":
		return EnvelopeGithubBodyOmitted{ObjectID: nestedNumberString(body, "review", "id"), Number: githubNumber(event, body), HeadSha: nestedString(body, "review", "commit_id")}
	case "push":
		after := stringValue(body["after"])
		if ZeroCommitID(after) {
			after = ""
		}
		return EnvelopeGithubBodyOmitted{
			ObjectName:  stringValue(body["ref"]),
			HeadSha:     after,
			Before:      stringValue(body["before"]),
			Pusher:      nestedString(body, "pusher", "name"),
			Sender:      nestedString(body, "sender", "login"),
			HeadSubject: truncateWithEllipsis(FirstNonEmptyLine(nestedString(body, "head_commit", "message")), maxEnvelopeTextRunes),
		}
	case "issues":
		return EnvelopeGithubBodyOmitted{ObjectID: nestedNumberString(body, "issue", "id"), Number: githubNumber(event, body)}
	case "issue_comment", "pull_request_review_comment":
		return EnvelopeGithubBodyOmitted{ObjectID: nestedNumberString(body, "comment", "id"), Number: githubNumber(event, body)}
	case "sub_issues":
		side := GithubSubIssueSide(body)
		return EnvelopeGithubBodyOmitted{ObjectID: nestedNumberString(body, side, "id"), Number: githubNumber(event, body)}
	}
	return EnvelopeGithubBodyOmitted{}
}

// GithubSubIssueSide is the issue of a sub_issues delivery that is its repository's: "sub_issue"
// where its action is parent_issue_added or parent_issue_removed, which GitHub sends to the
// sub-issue's repository, else "parent_issue". The delivery's subject names that issue's number, and
// its body (githubbody.Project) and marker carry that issue alone: the other can be another
// repository's. Every reader of the delivery picks the issue by this, from the body as the listener
// decodes it (encoding/json into a map), by the exact key "action".
func GithubSubIssueSide(body map[string]any) string {
	if strings.HasPrefix(stringValue(body["action"]), "parent_issue_") {
		return "sub_issue"
	}
	return "parent_issue"
}
