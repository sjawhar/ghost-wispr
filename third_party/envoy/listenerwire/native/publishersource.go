package native

import "strings"

// PublisherSourceTableVersion goes up by one with each change of a row: the shared vectors name the
// version they were written for.
const PublisherSourceTableVersion = 10

// ForgedSourceReason identifies a source refused on its first-published subject.
const ForgedSourceReason = "forged_source"

const senderClaimedSource = "agent"

// ProgramTopicPrefix begins the topics kept for the deployment's programs. The source program
// stands on them alone, and no other source does.
const ProgramTopicPrefix = "notifications.team.program."

var publisherSourceLanes = map[string][]string{
	"dispatch":        {"notifications.dispatch.", "envoy.roles.v1.send.dispatch.", "notifications.envoy.github_rate.", "private.*.notifications.dispatch.record."},
	"github":          {"notifications.github.", "notifications.ci."},
	"dispatch-repair": {"notifications.github."},
	"envoy":           {BrokerWakePrefix, NoticePrefix, "notifications.github."},
	"slack":           {"notifications.slack."},
	"whatsapp":        {"notifications.whatsapp."},
	"ghostwispr":      {"notifications.ghostwispr."},
	"legion-daemon":   {"notifications.envoy.github_rate."},
	"program":         {ProgramTopicPrefix},
}

// PublisherSourceAllowed reports whether source may appear on originSubject.
func PublisherSourceAllowed(source, originSubject string) bool {
	for _, lane := range publisherSourceLanes[source] {
		if onPublisherLane(lane, originSubject) {
			return true
		}
	}
	return (source == "" || source == senderClaimedSource) && !strings.HasPrefix(originSubject, ProgramTopicPrefix)
}

func onPublisherLane(lane, subject string) bool {
	before, after, ofProject := strings.Cut(lane, "*.")
	if !ofProject {
		return strings.HasPrefix(subject, lane)
	}
	rest, under := strings.CutPrefix(subject, before)
	project, rest, _ := strings.Cut(rest, ".")
	return under && projectKeyPattern.MatchString(project) && strings.HasPrefix(rest, after)
}
