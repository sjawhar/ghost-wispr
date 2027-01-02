package native

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ValidFollowedSubject reports whether subject is a topic that a session can follow: a subject of
// the notifications, with wildcards only where NATS reads them as such.
func ValidFollowedSubject(subject string) bool {
	if !strings.HasPrefix(subject, "notifications.") || len(subject) > SubjectMaxBytes || !utf8.ValidString(subject) {
		return false
	}
	if strings.ContainsFunc(subject, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return false
	}
	tokens := strings.Split(subject, ".")
	for i, token := range tokens {
		switch {
		case token == "":
			return false
		case strings.Contains(token, "*") && token != "*":
			return false
		case strings.Contains(token, ">") && (token != ">" || i != len(tokens)-1):
			return false
		}
	}
	return true
}

// ListedTopicsSize is the bytes of the JSON text of the list topics, which ListedTopicsMaxBytes bounds in
// a session's stored list and in the record of its move.
func ListedTopicsSize(topics []string) int {
	size := len("[")
	for _, topic := range topics {
		size += ListedTopicSize(topic)
	}
	return max(size, len("[]"))
}

// ListedTopicSize is what topic adds to a list: its JSON string, and the comma or the bracket after it. A
// topic that moves within the list, from those followed to those taken off, keeps its size.
func ListedTopicSize(topic string) int {
	return len(appendJSONString(nil, topic)) + 1
}

// FollowKind is what the native path does with a topic.
type FollowKind int

const (
	// Taken is a topic that the native path serves.
	Taken FollowKind = iota
	// Direct is a name of the session itself or of its own task subagent. The native path brings
	// what is sent there as the session's direct mail, so no list holds the topic.
	Direct
	// NothingToday is a refused topic that the listener's consumer does not serve either.
	NothingToday
	// OnlyOldPath is a refused topic that the listener's consumer serves, so a session that follows
	// it loses messages on the native path.
	OnlyOldPath
)

// Refusal is why the native path does not take a topic. Reason is empty for a topic that is Taken or
// Direct, and else one of the words that the read service gives a session's library, such as
// SessionTopicReasonPrivateLane.
type Refusal struct {
	Kind   FollowKind
	Reason string
}

const (
	envoyTopicPrefix      = "notifications.envoy."
	githubRateTopicPrefix = envoyTopicPrefix + "github_rate."
	rawCITopicPrefix      = "notifications.ci."
)

// FollowRefusal reports whether the native path takes topic for the session sessionID. It refuses
// a topic only where all that the topic matches is refused: notifications.> is taken, and brings
// what the session may read.
func FollowRefusal(sessionID, topic string) Refusal {
	if !ValidFollowedSubject(topic) {
		return Refusal{NothingToday, SessionTopicReasonNotATopic}
	}
	tokens := strings.Split(topic, ".")
	under := func(prefix string) bool { return strings.HasPrefix(topic, prefix) }
	switch {
	case under(rawCITopicPrefix):
		return Refusal{NothingToday, SessionTopicReasonRawCi}
	case under(githubTopicPrefix) && len(tokens) > 4 && tokens[4] == "ci":
		return Refusal{OnlyOldPath, SessionTopicReasonCiNotYet}
	case isDirectNameOf(sessionID, topic):
		return Refusal{Kind: Direct}
	case under(agentTopicPrefix) && !strings.ContainsAny(agentName(topic), ".*>"):
		return Refusal{NothingToday, SessionTopicReasonNameOfAnotherSession}
	case under(githubRateTopicPrefix):
		return Refusal{}
	case under(agentTopicPrefix), under(roleTopicPrefix), under(legionTopicPrefix), under(envoyTopicPrefix), under(DispatchAgentPrefix), under(GithubMergeStatePrefix):
		return Refusal{NothingToday, SessionTopicReasonPrivateLane}
	}
	return Refusal{}
}

func isDirectNameOf(sessionID, topic string) bool {
	if !ValidNativeSessionID(sessionID) {
		return false
	}
	if strings.HasPrefix(topic, agentTopicPrefix) {
		name := agentName(topic)
		parent, _ := TaskSubagentOwner(name)
		return name == sessionID || parent == sessionID
	}
	form, ok := PerSessionFormOf(topic)
	return ok && form.Session == sessionID || slices.Contains(PerSessionFormFilters(sessionID), topic)
}

func agentName(topic string) string {
	rest := strings.TrimPrefix(topic, agentTopicPrefix)
	project, name, found := strings.Cut(rest, ".")
	if found && (project == noProject || project == "*" || projectKeyPattern.MatchString(project)) {
		return name
	}
	return rest
}
