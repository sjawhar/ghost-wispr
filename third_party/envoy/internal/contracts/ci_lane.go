package contracts

const CITopicPrefix = "notifications.ci."

func IsCILaneEvent(event string) bool {
	return event == GithubWorkflowJob || event == GithubWorkflowRun
}

func GithubCISubject(owner, repo, kind string) string {
	return CITopicPrefix + SanitizeSubjectSegment(owner) + "." + SanitizeSubjectSegment(repo) + "." + kind
}

func GithubCIEnvelope(input GithubEnvelopeInput, raw []byte) Envelope {
	owner, repo := githubRepo(input.Body)
	item := githubCIEnvelope(input, GithubCISubject(owner, repo, input.Event), githubCISummary(input.Event, stringValue(input.Body["action"]), input.Body))
	item.Payload = string(raw)
	return item
}

func GithubCIMarkerEnvelope(input GithubEnvelopeInput, bodyBytes int, reason string) Envelope {
	owner, repo := githubRepo(input.Body)
	return githubCIMarkerEnvelope(input, GithubCISubject(owner, repo, input.Event), stringValue(input.Body["action"]), bodyBytes, reason)
}
