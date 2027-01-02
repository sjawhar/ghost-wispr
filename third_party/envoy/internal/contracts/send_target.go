package contracts

import (
	"strings"

	"github.com/sjawhar/envoy/listenerwire/native"
)

// TakeoverKeyPrefix opens the dedupe key of a listener's takeover copy of a message alone.
const TakeoverKeyPrefix = "agent.takeover."

// TakeoverTarget reports whether a send to session takes a dedupe key that TakeoverKeyPrefix
// opens, so the listener's send route refuses session as its target.
func TakeoverTarget(session string) bool {
	return strings.HasPrefix(AgentSendDedupeKey(session, ""), TakeoverKeyPrefix)
}

// ServiceSendTarget reports whether the listener's send route takes session as the target of a
// message whose source is not an agent, such as the broker's receipt for a request: a NATS
// subject token (native.ValidSubjectToken), no takeover target (TakeoverTarget), and no task
// subagent address, which takes plain agent messages alone.
func ServiceSendTarget(session string) bool {
	return native.ValidSubjectToken(session) && !TakeoverTarget(session) && !strings.HasPrefix(session, TaskSubagentPrefix)
}
